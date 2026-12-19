package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/redis/go-redis/v9"
	"github.com/rustic-ai/forge/forge-go/api"
	"github.com/rustic-ai/forge/forge-go/control"
	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/embed"
	"github.com/rustic-ai/forge/forge-go/filesystem"
	"github.com/rustic-ai/forge/forge-go/forgepath"
	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/logstore"
	"github.com/rustic-ai/forge/forge-go/messaging"
	"github.com/rustic-ai/forge/forge-go/nodestate"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/scheduler"
	"github.com/rustic-ai/forge/forge-go/scheduler/leader"
	"github.com/rustic-ai/forge/forge-go/secrets"
	"github.com/rustic-ai/forge/forge-go/supervisor"
	"github.com/rustic-ai/forge/forge-go/telemetry"
	"github.com/rustic-ai/forge/forge-go/version"
)

const defaultEmbeddedRedisAddr = "127.0.0.1:6379"

func StartServer(ctx context.Context, cfg *ServerConfig) error {
	if cfg.LeaderElectionMode == "raft" {
		return fmt.Errorf("leader election mode %q is gone: the database's leader lease makes the leader", cfg.LeaderElectionMode)
	}
	if err := dependencies.ValidateMode(cfg.ClientDependencyPrewarmMode); err != nil {
		return err
	}
	serverCtx, cancelServer := context.WithCancel(ctx)
	defer cancelServer()

	l := slog.Default()
	defer l.Info("Forge server completely shut down")
	l.Info("Starting Forge distributed server", "listen", cfg.ListenAddress)
	secretProvider, providerNames, unsafeProviders, err := secrets.NewProviderChain(cfg.SecretProviders)
	if err != nil {
		return fmt.Errorf("configure secret providers: %w", err)
	}
	defer secretProvider.Clear()
	credentialRegistry, err := registry.Load("", nil)
	if err != nil {
		return fmt.Errorf("load agent credential declarations: %w", err)
	}
	defer registry.FollowOverrides(credentialRegistry)()
	// The API server resolves a spawn's OAuth providers for the guild's
	// organization, once its secure stores are up (oauth-providers.md §4,
	// "Agent nodes get the provider in the spawn request").
	var signInProviders atomic.Pointer[api.Server]
	if unsafeProviders {
		l.Warn("UNSAFE SECRET PROVIDERS ENABLED; runtime credentials may be read outside the OS keychain", "providers", strings.Join(providerNames, ","))
	}

	driverName, dbDSN := store.ResolveDriverAndDSN(cfg.DatabaseURL)
	l.Info("Connecting to database", "url", cfg.DatabaseURL, "driver", driverName)
	_ = os.Setenv("FORGE_DATABASE_URL", cfg.DatabaseURL)
	_ = os.Setenv("FORGE_MANAGER_API_BASE_URL", deriveManagerAPIBaseURL(cfg.ListenAddress, cfg.ManagerAPIBaseURL))
	db, err := store.NewGormStore(driverName, dbDSN)
	if err != nil {
		return fmt.Errorf("database connection failed: %w", err)
	}
	defer func() { _ = db.Close() }()
	if count, err := dependencies.SyncBuiltins(db, cfg.ImplementationsDir); err != nil {
		return fmt.Errorf("load dependency implementations from %s: %w", cfg.ImplementationsDir, err)
	} else if count > 0 {
		l.Info("Loaded built-in dependency implementations", "dir", cfg.ImplementationsDir, "count", count)
	}
	hostDefaults, err := dependencies.UseHostDefaultsFile()
	if err != nil {
		return fmt.Errorf("read dependency defaults: %w", err)
	}
	if len(hostDefaults) > 0 {
		l.Info("Loaded dependency defaults", "count", len(hostDefaults))
	}
	if err := api.MirrorAgentOverrides(db); err != nil {
		return fmt.Errorf("write agent overrides: %w", err)
	}

	// Determine backend and start only the required embedded servers.
	backend := strings.ToLower(strings.TrimSpace(cfg.Backend))
	if backend == "" {
		backend = "redis"
	}

	var (
		redisClient *redis.Client
		redisAddr   string
		natsURL     string
		// Set when this server booted its own NATS, which no other node shares.
		ownsEmbeddedNATS bool
	)

	switch backend {
	case "redis":
		redisAddr = cfg.RedisURL
		if redisAddr == "" {
			embeddedAddr := strings.TrimSpace(cfg.EmbeddedRedisAddr)
			if embeddedAddr == "" {
				embeddedAddr = defaultEmbeddedRedisAddr
			}
			l.Info("No redis address provided. Booting Embedded Miniredis...", "bind_addr", embeddedAddr)
			mredis, err := embed.StartEmbeddedRedisAt(embeddedAddr)
			if err != nil {
				return fmt.Errorf("failed to start miniredis: %w", err)
			}
			defer mredis.Close()
			redisAddr = mredis.Addr()
			l.Info("Embedded miniredis started", "redis_addr", redisAddr)
			redisClient = mredis.Client()
		} else {
			l.Info("Using external redis", "redis_addr", redisAddr)
			redisClient = redis.NewClient(&redis.Options{Addr: redisAddr})
		}
		if host, port, err := net.SplitHostPort(redisAddr); err == nil {
			_ = os.Setenv("REDIS_HOST", host)
			_ = os.Setenv("REDIS_PORT", port)
		}
		natsURL = cfg.NATSUrl // allow external NATS with Redis backend

	case "nats":
		natsURL = cfg.NATSUrl
		if natsURL == "" {
			l.Info("No NATS address provided with --backend nats. Booting Embedded NATS...", "bind_addr", cfg.EmbeddedNATSAddr)
			embeddedNATS, err := embed.StartPersistentEmbeddedNATSAt(cfg.EmbeddedNATSAddr)
			if err != nil {
				return fmt.Errorf("failed to start embedded NATS: %w", err)
			}
			defer embeddedNATS.Close()
			natsURL = embeddedNATS.ClientURL()
			ownsEmbeddedNATS = true
			l.Info("Embedded NATS started", "nats_url", natsURL)
		}
		if cfg.RedisURL != "" {
			redisAddr = cfg.RedisURL
			l.Info("Using external redis for leader election", "redis_addr", redisAddr)
			redisClient = redis.NewClient(&redis.Options{Addr: redisAddr})
			if host, port, err := net.SplitHostPort(redisAddr); err == nil {
				_ = os.Setenv("REDIS_HOST", host)
				_ = os.Setenv("REDIS_PORT", port)
			}
		}

	default:
		return fmt.Errorf("unsupported backend %q; must be \"redis\" or \"nats\"", backend)
	}

	defer func() {
		if redisClient != nil {
			_ = redisClient.Close()
		}
	}()

	telemetryRuntime, err := telemetry.Start(serverCtx, telemetry.Config{
		Enabled:          cfg.TelemetryEnabled,
		Mode:             cfg.TelemetryMode,
		EndpointURL:      cfg.TelemetryEndpoint,
		ServiceName:      cfg.TelemetryServiceName,
		ServiceVersion:   version.Version,
		SQLiteBinaryPath: cfg.TelemetrySQLiteBinary,
		SQLiteDBPath:     cfg.TelemetrySQLiteDBPath,
		SQLitePort:       cfg.TelemetrySQLitePort,
	})
	if err != nil {
		return fmt.Errorf("failed to initialize telemetry: %w", err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := telemetryRuntime.Shutdown(shutdownCtx); err != nil {
			l.Error("Telemetry shutdown failed", "error", err)
		}
	}()

	// Build messaging backend and control plane. Both share the same transport (Redis or NATS).
	var (
		msgBackend   messaging.Backend
		controlPlane control.ControlPlane
		statusStore  supervisor.AgentStatusStore
		nodeRecords  nodestate.LeaseStore
	)

	if natsURL != "" {
		nc, err := nats.Connect(natsURL)
		if err != nil {
			return fmt.Errorf("failed to connect to NATS at %s: %w", natsURL, err)
		}
		natsBackend, err := messaging.NewNATSBackend(nc)
		if err != nil {
			nc.Close()
			return fmt.Errorf("failed to create NATS messaging backend: %w", err)
		}
		natsCP, err := control.NewNATSControlTransport(nc)
		if err != nil {
			nc.Close()
			return fmt.Errorf("failed to create NATS control transport: %w", err)
		}
		natsStatus, err := supervisor.NewNATSAgentStatusStore(nc)
		if err != nil {
			nc.Close()
			return fmt.Errorf("failed to create NATS agent status store: %w", err)
		}
		if ownsEmbeddedNATS {
			// The embedded NATS keeps its data across restarts. Statuses still there
			// belong to agents of the previous run, which ended with it; left alone,
			// they read as running until their lease expires and a relaunch of
			// those guilds is skipped.
			if removed, err := natsStatus.Clear(serverCtx); err != nil {
				l.Warn("Could not clear agent statuses left by the previous run", "error", err)
			} else if removed > 0 {
				l.Info("Cleared agent statuses left by the previous run", "count", removed)
			}
		}
		natsLeases, err := nodestate.NewNATSLeaseStore(nc)
		if err != nil {
			nc.Close()
			return fmt.Errorf("failed to create NATS node lease store: %w", err)
		}
		nodeRecords = natsLeases
		msgBackend = natsBackend
		controlPlane = natsCP
		statusStore = natsStatus
		_ = os.Setenv("NATS_URL", natsURL)
		_ = os.Setenv(protocol.EnvMessagingModule, protocol.NATSMessagingModule)
		_ = os.Setenv(protocol.EnvMessagingClass, protocol.NATSMessagingClass)
		l.Info("Using NATS messaging + control plane", "nats_url", natsURL)
	} else {
		msgBackend = messaging.NewRedisBackend(redisClient)
		controlPlane = control.NewRedisControlTransport(redisClient)
		statusStore = supervisor.NewRedisAgentStatusStore(redisClient)
		nodeRecords = nodestate.NewRedisLeaseStore(redisClient)
		// rusticai-forge leaves Redis out: agents and guild managers get it
		// from the host that runs them on Redis.
		registry.AddHostExtraDeps(protocol.RedisMessagingPackage)
		l.Info("Using Redis messaging + control plane")
	}

	switch strings.ToLower(strings.TrimSpace(cfg.StateStore)) {
	case "":
	case "diskcache":
		_ = os.Setenv("RUSTIC_AI_STATE_MANAGER", guild.DiskCacheStateManagerClass)
	case "nats":
		// Guild managers reach the server through NATS_URL, which only a NATS
		// backend sets.
		if backend != "nats" {
			return fmt.Errorf(`--state-store nats needs --backend nats`)
		}
		_ = os.Setenv("RUSTIC_AI_STATE_MANAGER", guild.NATSStateManagerClass)
		// The state manager connects to the servers its config names, not to
		// NATS_URL. Guilds store no config of their own (an embedded server's
		// port changes between runs), so they read this one, set at each start.
		stateConfig, err := json.Marshal(map[string]interface{}{"servers": []string{natsURL}})
		if err != nil {
			return fmt.Errorf("encoding the NATS state manager config: %w", err)
		}
		_ = os.Setenv(guild.StateManagerConfigEnv, string(stateConfig))
	default:
		return fmt.Errorf(`unknown state store %q: want "diskcache" or "nats"`, cfg.StateStore)
	}

	var wg sync.WaitGroup
	nodeID := serverNodeID(cfg)
	elector := leader.NewDBElector(leader.DBElectorConfig{
		DB:         db,
		Holder:     nodeID,
		APIAddress: deriveManagerAPIBaseURL(cfg.ListenAddress, cfg.ManagerAPIBaseURL),
		SQLite:     driverName == store.DriverSQLite,
	})
	// Placements are durable: the map is a cache of the placements table, written under the
	// leader token (agent-state-authority.md, "Placements are durable").
	scheduler.GlobalPlacementMap.SetDurable(db, elector.Token)
	scheduler.GlobalPreparedPlacementMap.SetDurable(db, elector.Token)
	// Preparations live in the HTTP server's memory: a term that starts before it exists holds none.
	var preparations atomic.Pointer[api.Server]
	scheduler.GlobalPreparedPlacementMap.SetHeld(func(preparationID string) bool {
		server := preparations.Load()
		return server != nil && server.HoldsLaunchPreparation(preparationID)
	})
	intakeTransport, ok := controlPlane.(control.IntakeTransport)
	if !ok {
		return fmt.Errorf("control plane %T can't keep requests until their writes commit", controlPlane)
	}
	term := newLeaderTerm()
	leading := termElector{elector, term}
	// Reports typed launch events (rusticai-core's launch protocol) to guilds.
	launchPublisher, err := launchevents.NewPublisher(msgBackend)
	if err != nil {
		return fmt.Errorf("failed to create launch event publisher: %w", err)
	}

	builtInNode := builtInNodeID(cfg)
	reconciler := scheduler.NewReconciler(scheduler.GlobalNodeRegistry, scheduler.GlobalPlacementMap, controlPlane, leading, statusStore, scheduler.DefaultReconcilerConfig(),
		scheduler.WithNodeRecords(nodeRecords),
		scheduler.WithLeaderToken(elector.Token),
		scheduler.WithPreparedPlacements(scheduler.GlobalPreparedPlacementMap),
		scheduler.WithLaunchPublisher(launchPublisher), scheduler.WithGuildStore(fencedGuildStore{Store: db, token: elector.Token}),
		scheduler.WithGenerations(fencedGenerations{db: db, token: elector.Token}), scheduler.WithBuiltInNode(builtInNode))
	// Every term, the first included, starts before the lease is first tried: a term acquired at
	// once on SQLite is never missed.
	elector.OnNewTerm(func(token int64) {
		term.begin(serverCtx, token, elector.Token, func(termCtx context.Context) error {
			return startLeaderTerm(termCtx, db, intakeTransport, reconciler, token, elector.Token,
				driverName == store.DriverSQLite && !term.hadTerm())
		})
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := elector.Acquire(serverCtx); err != nil && err != context.Canceled {
			slog.Default().Error("Leader lease failed", "error", err)
		}
	}()
	// On clean shutdown the lease is released, guarded by its token, once intake has stopped.
	defer func() { _ = elector.Resign(context.Background()) }()

	queueListener := control.NewIntakeListener(intakeTransport, control.ControlQueueRequestKey, nodeID)
	queueListener.Active = leading.IsLeader
	responder := control.NewControlQueueResponder(controlPlane)

	queueListener.OnSpawn = func(ctx context.Context, req *protocol.SpawnRequest) error {
		agentID := req.AgentSpec.ID
		// Every launch carries an id: its status, events and placement name it.
		if req.LaunchID == "" {
			req.LaunchID = launchevents.NewLaunchID()
		}
		// Dependency profile placement is Forge-owned. Never trust a profile list
		// supplied by a spawn caller; reload the persisted launch metadata below.
		req.DependencyProfiles = nil

		// The same launch again is a no-op; a new launch replaces a placement unless a launch of
		// the agent is still live, in which case the reply names the live launch, so a relaunch or
		// Retry of a live agent ends with it running.
		switch admission, liveLaunch := reconciler.AdmitSpawn(ctx, req); admission {
		case scheduler.SpawnDuplicate:
			slog.Default().Info("Skipping duplicate spawn, launch already tracked",
				"guild", req.GuildID, "agent", agentID, "launch_id", req.LaunchID)
			_ = responder.SendResponse(ctx, req.RequestID, &protocol.SpawnResponse{
				RequestID: req.RequestID,
				Success:   true,
				Message:   "spawn request already accepted",
				LaunchID:  liveLaunch,
			})
			return nil
		case scheduler.SpawnRefused:
			_ = responder.SendResponse(ctx, req.RequestID, &protocol.SpawnResponse{
				RequestID: req.RequestID,
				Success:   true,
				Message:   "the agent runs under its live launch",
				LaunchID:  liveLaunch,
			})
			return nil
		}

		gm, err := db.GetGuild(req.GuildID)
		if err != nil {
			_ = responder.SendError(ctx, req.RequestID, "failed to load persisted guild for spawn dispatch")
			return nil
		}
		// A spawn for a guild that is stopping or stopped is dropped.
		if gm.Status == store.GuildStatusStopping || gm.Status == store.GuildStatusStopped {
			slog.Default().Info("Dropping a spawn for a stopped guild", "guild", req.GuildID, "agent", agentID, "status", gm.Status)
			_ = responder.SendError(ctx, req.RequestID, fmt.Sprintf("guild %s is %s", req.GuildID, gm.Status))
			return nil
		}
		// The messaging configuration, guild spec and organization come from the database, never
		// from the caller, so a minimal spawn works and a caller's spec can't bypass what the
		// store holds (agent-state-authority.md, "Intake rebuilds the spec from the database").
		req.OrganizationID = gm.OrganizationID
		req.MessagingConfig = &protocol.MessagingConfig{
			BackendModule: gm.BackendModule,
			BackendClass:  gm.BackendClass,
			BackendConfig: map[string]interface{}(gm.BackendConfig),
		}
		// Distributed workers may not have DB access. Attach the full guild spec so the
		// runtime can build FORGE_GUILD_JSON from the spawn payload alone. The node reads only
		// guild_spec and organization_id from client_properties, so the caller's are replaced.
		req.ClientProperties = protocol.JSONB{
			"guild_spec":      store.ToGuildSpec(gm),
			"organization_id": gm.OrganizationID,
		}

		managerID := gm.ID + "#manager_agent"
		if agentID == managerID {
			// Rebuild the Guild Manager's spec from the persisted guild instead of
			// trusting the queued payload. Its stored row leaves out the manager API
			// token, which BuildGuildManagerSpawnRequest takes from the environment.
			managerRequest, buildErr := guild.BuildPersistedGuildManagerSpawnRequest(gm)
			if buildErr != nil {
				_ = responder.SendError(ctx, req.RequestID, "failed to rebuild persisted guild manager for spawn dispatch")
				return nil
			}
			req.AgentSpec = managerRequest.AgentSpec
		} else {
			persistedAgent, loadErr := db.GetAgent(req.GuildID, agentID)
			if loadErr != nil {
				_ = responder.SendError(ctx, req.RequestID, "failed to load persisted agent for spawn dispatch")
				return nil
			}
			// The persisted record is authoritative for both the clean runtime spec and
			// Forge-owned placement metadata. Caller-supplied values never reach workers.
			req.AgentSpec = *store.ToAgentSpec(persistedAgent)
			req.DependencyProfiles = persistedAgent.LaunchDependencyProfiles()
			// Agents stored before rows carried their app version get it
			// from the guild's app record.
			if req.AgentSpec.ForgeApp == nil {
				req.AgentSpec.ForgeApp = guild.AppRefForAgent(gm.Properties, agentID)
			}
			// The guild's organization runs it: its app overrides apply.
			req.AgentSpec.SetAppOrg(gm.OrganizationID)
		}

		// No agent with an effect the guild's creator hasn't agreed to starts, whoever enqueued
		// it: the check reads the stored guild, never a caller's map (effect-consent.md, "A
		// refusal at intake"). A check that can't run redelivers the request. Re-placements and
		// retries the leader dispatches don't come through here, so a launch already accepted
		// continues.
		refusal, err := api.SpawnEffectRefusal(db, credentialRegistry, api.DeploymentFor(cfg.WithClient), gm, &req.AgentSpec, req.DependencyProfiles)
		if err != nil {
			return fmt.Errorf("check the spawn's effects: %w", err)
		}
		if refusal != "" {
			slog.Default().Info("Refusing a spawn with effects not agreed", "guild", req.GuildID, "agent", agentID, "detail", refusal)
			event := launchevents.FailedWith(req.GuildID, agentID, req.LaunchID, launchevents.ReasonSpawnRejected, launchevents.CauseConsentRequired, refusal)
			if err := launchPublisher.Publish(ctx, event); err != nil {
				slog.Default().Warn("Could not publish a consent refusal", "guild", req.GuildID, "agent", agentID, "error", err)
			}
			_ = responder.SendRefusal(ctx, req.RequestID, refusal, string(launchevents.ReasonSpawnRejected), string(launchevents.CauseConsentRequired))
			return nil
		}

		resolvedRequirements, err := api.ResolveAgentCredentialRequirements(&req.AgentSpec, store.ToGuildSpec(gm).DependencyMap, req.DependencyProfiles, credentialRegistry, db, gm.OrganizationID)
		if err != nil {
			_ = responder.SendError(ctx, req.RequestID, fmt.Sprintf("failed to resolve agent credential requirements: %v", err))
			return nil
		}
		providerSource := signInProviders.Load()
		if providerSource == nil {
			return fmt.Errorf("the OAuth providers aren't loaded yet")
		}
		spawnProviders, signInRefusal := providerSource.SpawnOAuthProviders(gm, resolvedRequirements)
		kept, signInUser, personal := resolvedRequirements, "", []string(nil)
		if signInRefusal == "" {
			kept, signInUser, personal, signInRefusal = api.SpawnSignIns(gm, resolvedRequirements, spawnProviders)
		}
		if signInRefusal != "" {
			slog.Default().Info("Refusing a spawn whose sign-in it can't use", "guild", req.GuildID, "agent", agentID, "detail", signInRefusal)
			event := launchevents.FailedWith(req.GuildID, agentID, req.LaunchID, launchevents.ReasonCredentialMissing, "", signInRefusal)
			if err := launchPublisher.Publish(ctx, event); err != nil {
				slog.Default().Warn("Could not publish a sign-in refusal", "guild", req.GuildID, "agent", agentID, "error", err)
			}
			_ = responder.SendRefusal(ctx, req.RequestID, signInRefusal, string(launchevents.ReasonCredentialMissing), "")
			return nil
		}
		req.Requirements = kept
		req.SignInUser, req.PersonalSignIns = signInUser, personal
		req.OAuthProviders = spawnProviders

		req.ResponseMode = protocol.SpawnResponseModeNone
		payloadBytes, err := json.Marshal(req)
		if err != nil {
			_ = responder.SendError(ctx, req.RequestID, fmt.Sprintf("failed to serialize accepted spawn request: %v", err))
			return nil
		}
		// A new launch gets its generation here, minted in the fenced write of its placement row;
		// retries and re-placements get theirs from the reconciler, in that row
		// (agent-state-authority.md, "One generation per launch"). A new launch of the guild
		// manager clears the guild's launch error in the same write. A refused write redelivers
		// the request in its place, and the spawn is answered only after the write commits.
		accepted, err := scheduler.GlobalPlacementMap.Accept(req.GuildID, agentID, payloadBytes, agentID == managerID)
		if err != nil {
			return fmt.Errorf("accept the spawn: %w", err)
		}
		_ = responder.SendResponse(ctx, req.RequestID, &protocol.SpawnResponse{
			RequestID: req.RequestID,
			Success:   true,
			Message:   "spawn request accepted",
			LaunchID:  accepted.LaunchID,
		})

		go func() {
			if err := reconciler.DispatchAccepted(serverCtx, req.GuildID, agentID); err != nil {
				slog.Default().Warn("Accepted spawn dispatch deferred to reconciler", "guild", req.GuildID, "agent", agentID, "error", err)
			}
		}()
		return nil
	}
	// A stop turns the agent's placement into a stopping tombstone, or tombstones every inventory
	// listing of the agent when no placement holds it, and is sent once that write commits.
	queueListener.OnStop = func(ctx context.Context, req *protocol.StopRequest) error {
		return reconciler.ApplyStop(ctx, req)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		queueListener.Run(serverCtx)
		slog.Default().Info("Control queue listener shut down")
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		reconciler.Start(serverCtx)
		slog.Default().Info("Node reconciler shut down")
	}()

	fsRoot := strings.TrimSpace(cfg.DataDir)
	if fsRoot == "" {
		fsRoot = forgepath.Resolve("data")
	} else if fsRoot == "~" {
		homeDir, _ := os.UserHomeDir()
		fsRoot = homeDir
	} else if strings.HasPrefix(fsRoot, "~/") {
		homeDir, _ := os.UserHomeDir()
		fsRoot = filepath.Join(homeDir, fsRoot[2:])
	}
	fsBasePath := filepath.Join(fsRoot, "workspaces")
	if err := os.MkdirAll(fsBasePath, 0755); err != nil {
		return fmt.Errorf("failed to create filesystem workspace base path: %w", err)
	}
	if strings.TrimSpace(os.Getenv("FORGE_FILESYSTEM_GLOBAL_ROOT")) == "" {
		_ = os.Setenv("FORGE_FILESYSTEM_GLOBAL_ROOT", fsBasePath)
	}
	resolver := filesystem.NewFileSystemResolver(fsBasePath)
	fileStore := filesystem.NewLocalFileStore(resolver)
	maxFileUploadBytes := cfg.MaxFileUploadBytes
	if maxFileUploadBytes == 0 {
		maxFileUploadBytes = filesystem.DefaultMaxFileUploadBytes
	}

	// Every replica reads the agents' lines from the log store the nodes write
	// (launch-verdicts-and-agent-status.md, "Logs for one agent"); hosted Forge shares one.
	logStore, err := logstore.Open(serverCtx, logstore.ConfiguredLocation())
	if err != nil {
		return fmt.Errorf("open the log store: %w", err)
	}
	defer func() { _ = logStore.Close() }()
	l.Info("Reading agent lines from the log store", "log_store", logStore.Location())

	httpServer := api.NewServer(db, statusStore, controlPlane, msgBackend, fileStore, cfg.ListenAddress).
		WithDataDir(fsRoot).
		WithMaxFileUploadBytes(maxFileUploadBytes).
		WithObservability(cfg.TelemetryMode, cfg.TelemetrySQLiteDBPath).
		WithLaunchPreparationControl(controlPlane).
		WithLeadership(serverLeadership{elector: leading, db: db}).
		WithLeaderDecisions(reconciler).
		WithAgentLog(reconciler, logStore).
		WithBuiltInNode(cfg.WithClient)
	preparations.Store(httpServer)
	if err := httpServer.ValidateConfiguration(); err != nil {
		return err
	}
	if err := httpServer.PrepareUploadDirectory(); err != nil {
		return fmt.Errorf("prepare upload directory: %w", err)
	}
	if err := httpServer.WithSecureStores(secretProvider); err != nil {
		return fmt.Errorf("initialize secure stores: %w", err)
	}
	defer httpServer.ClearSecureCaches()
	signInProviders.Store(httpServer)
	serviceErr := make(chan error, 2)
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := httpServer.Start(serverCtx); err != nil {
			l.Error("HTTP API exited with error", "error", err)
			select {
			case serviceErr <- err:
			default:
			}
			return
		}
		if serverCtx.Err() == nil {
			select {
			case serviceErr <- fmt.Errorf("HTTP API exited unexpectedly"):
			default:
			}
		}
	}()

	var (
		cancelClient         context.CancelFunc
		embeddedClientNodeID string
	)
	if cfg.WithClient {
		readyProfiles, err := httpServer.ReadyDependencyProfiles()
		if err != nil {
			return fmt.Errorf("evaluate embedded client dependency readiness: %w", err)
		}
		clientServerURL := deriveManagerAPIBaseURL(cfg.ListenAddress, "")
		clientMetricsAddr := strings.TrimSpace(cfg.ClientMetricsAddr)
		if clientMetricsAddr == "" {
			clientMetricsAddr = ":9091"
		}
		clientCfg := &ClientConfig{
			// The built-in node of the leading replica never fences: it lives and dies with its server.
			LeaseExempt:             elector.IsLeader,
			ServerURL:               clientServerURL,
			RedisURL:                redisAddr,
			NATSUrl:                 natsURL,
			DataDir:                 cfg.DataDir,
			CPUs:                    cfg.ClientCPUs,
			Memory:                  cfg.ClientMemory,
			GPUs:                    cfg.ClientGPUs,
			NodeID:                  builtInNode,
			MetricsAddr:             clientMetricsAddr,
			DefaultSupervisor:       cfg.ClientDefaultSupervisor,
			DefaultTransport:        cfg.ClientDefaultTransport,
			ZMQBridgeMode:           cfg.ClientZMQBridgeMode,
			DependencyPrewarmMode:   cfg.ClientDependencyPrewarmMode,
			AttachProcessTree:       true, // Embedded client: attach for reliable cleanup
			StopAgentsOnExit:        true, // Embedded client: kill agents on server exit
			OAuthManager:            httpServer.OAuthManager(),
			SecretProvider:          secretProvider,
			SecretProviders:         cfg.SecretProviders,
			ReadyDependencyProfiles: readyProfiles,
			ReadinessProvided:       true,
			ReadinessProvider: func() ([]string, error) {
				return httpServer.ReadyDependencyProfiles()
			},
		}
		l.Info("In-process Forge client enabled",
			"server_url", clientServerURL,
			"node_id", clientCfg.NodeID,
			"metrics_addr", clientCfg.MetricsAddr,
		)
		clientCtx, clientCancel := context.WithCancel(serverCtx)
		cancelClient = clientCancel
		embeddedClientNodeID = clientCfg.NodeID
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := waitForServerReady(clientCtx, clientServerURL, 5*time.Second); err != nil {
				if !errors.Is(err, context.Canceled) {
					l.Error("Failed waiting for server readiness before starting in-process client", "error", err)
					select {
					case serviceErr <- err:
					default:
					}
				}
				return
			}
			if err := StartClient(clientCtx, clientCfg); err != nil {
				if !errors.Is(err, context.Canceled) {
					l.Error("In-process client exited with error", "error", err)
					select {
					case serviceErr <- err:
					default:
					}
				}
				return
			}
			if clientCtx.Err() == nil {
				select {
				case serviceErr <- fmt.Errorf("in-process client exited unexpectedly"):
				default:
				}
			}
		}()
	}

	var runErr error
	select {
	case <-serverCtx.Done():
	case runErr = <-serviceErr:
		cancelServer()
	}

	l.Info("Received cancellation signal. Commencing graceful shutdown...")
	if cancelClient != nil {
		if embeddedClientNodeID != "" {
			scheduler.GlobalNodeRegistry.Deregister(embeddedClientNodeID)
			l.Info("Embedded client node deregistered during server shutdown", "node_id", embeddedClientNodeID)
		}
		cancelClient()
	}

	wg.Wait()

	return runErr
}

// serverNodeID names this server replica in the leader row.
func serverNodeID(cfg *ServerConfig) string {
	hostname, _ := os.Hostname()
	return fmt.Sprintf("server-%s-%s", hostname, cfg.ListenAddress)
}

func deriveManagerAPIBaseURL(listenAddress, explicit string) string {
	explicit = strings.TrimSpace(explicit)
	if explicit != "" {
		return strings.TrimRight(explicit, "/")
	}

	normalized := strings.TrimSpace(listenAddress)
	if normalized == "" {
		return "http://127.0.0.1:9090"
	}
	if strings.HasPrefix(normalized, "http://") || strings.HasPrefix(normalized, "https://") {
		return strings.TrimRight(normalized, "/")
	}
	if strings.HasPrefix(normalized, ":") {
		return "http://127.0.0.1" + normalized
	}
	return "http://" + normalized
}

func waitForServerReady(ctx context.Context, baseURL string, timeout time.Duration) error {
	client := &http.Client{Timeout: 1 * time.Second}
	deadline := time.Now().Add(timeout)
	readyURL := strings.TrimRight(baseURL, "/") + "/readyz"

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout waiting for server readiness at %s", readyURL)
		}

		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, readyURL, nil)
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// builtInNodeID is the node id of this server's built-in node (--with-client): --client-node-id,
// else the hostname. It is empty when the server runs no built-in node.
func builtInNodeID(cfg *ServerConfig) string {
	if !cfg.WithClient {
		return ""
	}
	if id := strings.TrimSpace(cfg.ClientNodeID); id != "" {
		return id
	}
	hostname, _ := os.Hostname()
	return hostname
}
