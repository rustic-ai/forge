package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/agentlog"
	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/helper/envvars"
	"github.com/rustic-ai/forge/forge-go/infraevents"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/lockedenv"
	"github.com/rustic-ai/forge/forge-go/logstore"
	"github.com/rustic-ai/forge/forge-go/nodestate"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/secrets"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

const defaultOrganizationID = "default-org"

type SupervisorFactory func(orgID string) supervisor.AgentSupervisor

// ControlQueueHandler wiring layer connecting the control transport to the localized ProcessSupervisor.
type ControlQueueHandler struct {
	managerAPIAddress   string // the node's address of Forge, given to the guild managers it starts
	registry            *registry.Registry
	secrets             secrets.SecretProvider
	sup                 supervisor.AgentSupervisor
	supByOrg            map[string]supervisor.AgentSupervisor
	supMu               sync.RWMutex
	supFactory          SupervisorFactory
	agentOrg            map[string]string
	agentMu             sync.RWMutex
	store               store.Store
	listener            *ControlQueueListener
	responder           *ControlQueueResponder
	infraPublisher      *infraevents.Publisher
	launchPublisher     *launchevents.Publisher
	statusStore         supervisor.AgentStatusStore
	nodeID              string
	stopAgentsOnExit    bool
	dependencyPrewarmer *dependencies.Coordinator
	inventory           nodeInventory
	lease               NodeLease
	// logStore is where the node writes its preparation units' outcomes; nil writes none.
	logStore *logstore.Store

	// Preparation watch timings; zero means the defaults.
	preparingAfter      time.Duration
	preparingEventEvery time.Duration
}

// NewControlQueueHandler creates a fully integrated control handler.
func NewControlQueueHandler(
	cp ControlPlane,
	reg *registry.Registry,
	sec secrets.SecretProvider,
	sup supervisor.AgentSupervisor,
	db store.Store,
	opts ...HandlerOption,
) *ControlQueueHandler {
	return NewControlQueueHandlerWithQueue(cp, reg, sec, sup, db, ControlQueueRequestKey, opts...)
}

// NewControlQueueHandlerWithFactory creates a handler that builds per-org supervisors via the factory.
func NewControlQueueHandlerWithFactory(
	cp ControlPlane,
	reg *registry.Registry,
	sec secrets.SecretProvider,
	factory SupervisorFactory,
	db store.Store,
	opts ...HandlerOption,
) *ControlQueueHandler {
	return NewControlQueueHandlerWithQueueFactory(cp, reg, sec, factory, db, ControlQueueRequestKey, opts...)
}

// NewControlQueueHandlerWithQueue creates a control handler bound to a specific queue key.
func NewControlQueueHandlerWithQueue(
	cp ControlPlane,
	reg *registry.Registry,
	sec secrets.SecretProvider,
	sup supervisor.AgentSupervisor,
	db store.Store,
	queueKey string,
	opts ...HandlerOption,
) *ControlQueueHandler {
	return newControlQueueHandler(cp, reg, sec, sup, nil, db, queueKey, opts...)
}

// NewControlQueueHandlerWithQueueFactory creates a handler with per-org factory bound to a specific queue key.
func NewControlQueueHandlerWithQueueFactory(
	cp ControlPlane,
	reg *registry.Registry,
	sec secrets.SecretProvider,
	factory SupervisorFactory,
	db store.Store,
	queueKey string,
	opts ...HandlerOption,
) *ControlQueueHandler {
	return newControlQueueHandler(cp, reg, sec, nil, factory, db, queueKey, opts...)
}

// HandlerOption configures optional ControlQueueHandler fields.
type HandlerOption func(*ControlQueueHandler)

// WithStatusStore sets the AgentStatusStore used for cross-node idempotency and ack writes.
func WithStatusStore(ss supervisor.AgentStatusStore) HandlerOption {
	return func(h *ControlQueueHandler) { h.statusStore = ss }
}

// WithNodeID sets the node identifier written into ack status entries.
func WithNodeID(id string) HandlerOption {
	return func(h *ControlQueueHandler) { h.nodeID = id }
}

func WithInfraEventPublisher(p *infraevents.Publisher) HandlerOption {
	return func(h *ControlQueueHandler) { h.infraPublisher = p }
}

// WithLaunchEventPublisher sets the publisher of the typed launch events (core's
// AgentLaunchEvent) the handler reports each failed launch and its preparation with.
func WithLaunchEventPublisher(p *launchevents.Publisher) HandlerOption {
	return func(h *ControlQueueHandler) { h.launchPublisher = p }
}

// WithStopAgentsOnExit controls whether Stop() terminates all managed agents.
// When false (default), Stop() only halts the listener — agents keep running.
func WithStopAgentsOnExit(v bool) HandlerOption {
	return func(h *ControlQueueHandler) { h.stopAgentsOnExit = v }
}

// WithNodeLease gives the handler the node's lease, which a stamped spawn or prepare command is
// checked against before the node takes it.
func WithNodeLease(lease NodeLease) HandlerOption {
	return func(h *ControlQueueHandler) { h.lease = lease }
}

// WithDependencyPrewarmer enables dependency gating without changing any
// supervisor's native launch contract.
// WithLogStore makes the node write each preparation unit's outcome and output to the log store.
func WithLogStore(st *logstore.Store) HandlerOption {
	return func(h *ControlQueueHandler) { h.logStore = st }
}

func WithDependencyPrewarmer(prewarmer *dependencies.Coordinator) HandlerOption {
	return func(h *ControlQueueHandler) { h.dependencyPrewarmer = prewarmer }
}

func newControlQueueHandler(
	cp ControlPlane,
	reg *registry.Registry,
	sec secrets.SecretProvider,
	sup supervisor.AgentSupervisor,
	factory SupervisorFactory,
	db store.Store,
	queueKey string,
	opts ...HandlerOption,
) *ControlQueueHandler {
	listener := NewControlQueueListenerWithQueue(cp, queueKey)
	responder := NewControlQueueResponder(cp)

	handler := &ControlQueueHandler{
		registry:   reg,
		secrets:    sec,
		sup:        sup,
		supFactory: factory,
		supByOrg:   make(map[string]supervisor.AgentSupervisor),
		agentOrg:   make(map[string]string),
		store:      db,
		listener:   listener,
		responder:  responder,
	}

	for _, opt := range opts {
		opt(handler)
	}

	listener.OnSpawn = handler.handleSpawn
	listener.OnStop = handler.handleStop
	listener.OnPrepareRuntime = handler.handlePrepareRuntime

	return handler
}

func (h *ControlQueueHandler) handlePrepareRuntime(ctx context.Context, req *protocol.PrepareRuntimeRequest) {
	prepareCtx, done, v := h.admitPrepare(ctx, req)
	switch v {
	case verdictDeposed:
		slog.Warn("refusing a prepare command from a deposed leader", "request_id", req.RequestID)
		return
	case verdictStaleEpoch:
		slog.Info("dropping a stale prepare command", "request_id", req.RequestID)
		h.sendError(ctx, req.RequestID, staleEpoch)
		return
	}
	defer done()
	ctx = prepareCtx
	if h.dependencyPrewarmer == nil {
		err := errors.New("dependency preparation is unavailable on this worker")
		h.writePreparationOutcome(ctx, req, false, err)
		h.sendPrepareFailure(ctx, req, err)
		return
	}
	metadata := dependencies.Metadata{
		GuildID: req.GuildID, AgentID: req.AgentSpec.ID,
		OrganizationID: req.OrganizationID, RequestID: req.RequestID,
	}
	var err error
	cached := false
	switch req.Kind {
	case protocol.PrepareRuntimePython:
		cached = h.dependencyPrewarmer.PythonPrepared()
		err = h.dependencyPrewarmer.PreparePython(ctx)
	case protocol.PrepareRuntimeAgentEnvironment:
		// The organization's overrides for its app apply, no other's.
		req.AgentSpec.SetAppOrg(req.OrganizationID)
		entry, lookupErr := h.registry.LookupFor(req.AgentSpec.ClassName, req.AgentSpec.App())
		if lookupErr != nil {
			err = lookupErr
		} else {
			cached = h.dependencyPrewarmer.LockedPrepared(entry, &req.AgentSpec)
			err = h.dependencyPrewarmer.PrepareLocked(ctx, metadata, entry, &req.AgentSpec)
		}
	default:
		err = fmt.Errorf("unsupported runtime preparation kind %q", req.Kind)
	}
	h.writePreparationOutcome(ctx, req, cached, err)
	if err != nil {
		h.sendPrepareFailure(ctx, req, err)
		return
	}
	if err := h.responder.SendResponse(ctx, req.RequestID, &protocol.PrepareRuntimeResponse{
		RequestID: req.RequestID, Success: true, NodeID: h.nodeID, Cached: cached,
	}); err != nil {
		slog.Error("failed to send runtime preparation response", "request_id", req.RequestID, "error", err)
	}
}

// sendPrepareFailure answers a failed preparation with its failure, classified, and the error's text
// as before, which an older server reads.
func (h *ControlQueueHandler) sendPrepareFailure(ctx context.Context, req *protocol.PrepareRuntimeRequest, err error) {
	if err := h.responder.SendResponse(ctx, req.RequestID, &protocol.PrepareRuntimeResponse{
		RequestID: req.RequestID, Success: false, NodeID: h.nodeID,
		Error: err.Error(), Failure: prepareFailure(req.Kind, err),
	}); err != nil {
		slog.Error("failed to send runtime preparation failure", "request_id", req.RequestID, "error", err)
	}
}

// Start spawns the background Redis BRPOP polling loop
func (h *ControlQueueHandler) Start(ctx context.Context) error {
	go h.listener.Start(ctx)
	return nil
}

// Stop terminates the background listener blocking routine and logs any
// workload cleanup failure.
func (h *ControlQueueHandler) Stop() {
	if err := h.StopWithContext(context.Background()); err != nil {
		slog.Warn("failed to stop managed agents during control handler shutdown", "error", err)
	}
}

// StopWithContext terminates the listener and, when configured, waits for all
// owned workloads to stop. Standalone clients leave stopAgentsOnExit disabled,
// so their agents continue running across client restarts.
func (h *ControlQueueHandler) StopWithContext(ctx context.Context) error {
	h.listener.Stop()
	if !h.stopAgentsOnExit {
		return nil
	}

	supervisors := make([]supervisor.AgentSupervisor, 0, len(h.supByOrg)+1)
	if h.supFactory == nil {
		if h.sup != nil {
			supervisors = append(supervisors, h.sup)
		}
	} else {
		h.supMu.RLock()
		for _, sup := range h.supByOrg {
			supervisors = append(supervisors, sup)
		}
		h.supMu.RUnlock()
	}

	var errs []error
	for _, sup := range supervisors {
		if err := sup.StopAll(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (h *ControlQueueHandler) sendError(ctx context.Context, requestID, detail string) {
	if err := h.responder.SendError(ctx, requestID, detail); err != nil {
		slog.Error("failed to send control error response", "request_id", requestID, "detail", detail, "error", err)
	}
}

func shouldSuppressSpawnResponse(req *protocol.SpawnRequest) bool {
	return req != nil && req.ResponseMode == protocol.SpawnResponseModeNone
}

// handleSpawn orchestrates booting an agent based on the remote SpawnRequest
func (h *ControlQueueHandler) handleSpawn(ctx context.Context, req *protocol.SpawnRequest) {
	if req.LaunchID == "" {
		req.LaunchID = launchevents.NewLaunchID()
	}
	slog.Info("handleSpawn: received spawn request", "agent_id", req.AgentSpec.ID, "class", req.AgentSpec.ClassName, "guild", req.GuildID, "request_id", req.RequestID, "launch_id", req.LaunchID)
	_ = h.infraPublisher.Emit(ctx, infraevents.EmitParams{
		Kind:             "agent.spawn.received",
		Severity:         infraevents.SeverityInfo,
		GuildID:          req.GuildID,
		AgentID:          req.AgentSpec.ID,
		OrganizationID:   req.OrganizationID,
		RequestID:        req.RequestID,
		NodeID:           h.nodeID,
		SourceComponent:  "forge-go.control-handler",
		SourceInstanceID: h.nodeID,
		Message:          "spawn request received",
	})

	var guildSpec *protocol.GuildSpec
	var guildOrgID string
	if h.store != nil {
		guildModel, err := h.store.GetGuild(req.GuildID)
		if err == nil {
			slog.Info("handleSpawn: guild store lookup OK", "guild", req.GuildID)
			guildOrgID = guildModel.OrganizationID
			guildSpec = store.ToGuildSpec(guildModel)
		} else {
			slog.Warn("handleSpawn: guild store lookup failed, using spawn payload fallback", "guild", req.GuildID, "error", err)
		}
	}
	if guildSpec == nil {
		guildSpec = extractGuildSpec(req.ClientProperties)
	}
	if guildSpec == nil {
		guildSpec = extractGuildSpec(req.AgentSpec.Properties)
	}
	if guildSpec == nil {
		// Last-resort stub for guilds this node knows nothing about (no store row, no
		// guild_spec in the spawn payload). It goes into the launch manifest and is
		// validated by rustic-ai core, whose GuildSpec requires a non-empty name and
		// description and a list-typed `agents` — so the stub must satisfy those or the
		// agent process dies on a validation error before it runs.
		name := req.GuildID
		if name == "" {
			name = "unknown-guild"
		}
		if len(name) > 64 {
			name = name[:64]
		}
		guildSpec = &protocol.GuildSpec{
			ID:          req.GuildID,
			Name:        name,
			Description: "Guild " + name,
			Agents:      []protocol.AgentSpec{},
			Properties: map[string]interface{}{
				"messaging": protocol.DefaultMessaging(),
			},
		}
	}
	// Specs recovered from the payload can also carry a nil `agents`; Normalize turns it
	// into an empty list (among other defaulting) so core validation accepts it.
	guildSpec.Normalize()

	restoreForgeFields(&req.AgentSpec, guildSpec, req.GuildID)

	if req.MessagingConfig != nil {
		if guildSpec.Properties == nil {
			guildSpec.Properties = make(map[string]interface{})
		}
		guildSpec.Properties["messaging"] = map[string]interface{}{
			"backend_module": req.MessagingConfig.BackendModule,
			"backend_class":  req.MessagingConfig.BackendClass,
			"backend_config": req.MessagingConfig.BackendConfig,
		}
	}

	orgID := h.resolveOrganizationForSpawn(req, guildOrgID)
	// Every lookup of the agent's class from here (this handler's and the
	// supervisor's) sees the overrides of the organization whose chat runs
	// it: the stored guild's, else the spawn's.
	appOrg := guildOrgID
	if appOrg == "" {
		appOrg = orgID
	}
	req.AgentSpec.SetAppOrg(appOrg)
	// The launch's lines are written under the organization of the chat that runs it.
	agentlog.Default.SetOrganization(logKeyOf(req), appOrg)
	sup := h.supervisorForOrganization(orgID)

	// The node takes the spawn only while it holds its lease and the stamp is its own, and dedupes
	// it by (launch id, generation) against what it holds (agent-state-authority.md, "A spawn
	// sent before a fence or restart never starts" and "One generation per launch"). A taken
	// spawn is listed as starting in the same step, before it writes any status.
	adm := h.admit(ctx, req, orgID, sup)
	switch adm.verdict {
	case verdictDeposed:
		slog.Warn("handleSpawn: refusing a spawn from a deposed leader", "agent_id", req.AgentSpec.ID, "launch_id", req.LaunchID)
		return
	case verdictStaleEpoch:
		h.dropStaleEpochSpawn(ctx, req)
		return
	case verdictAtCap:
		slog.Warn("handleSpawn: the node's inventory is at its cap; taking no new launch",
			"agent_id", req.AgentSpec.ID, "launch_id", req.LaunchID, "cap_bytes", nodestate.RecordCap)
		return
	case verdictPreparing:
		slog.Info("handleSpawn: launch already preparing", "agent_id", req.AgentSpec.ID, "launch_id", req.LaunchID)
		h.answerAlreadyRunning(ctx, req)
		return
	case verdictOvertaken:
		h.dropStaleSpawn(ctx, req, adm.held.LaunchID, adm.held.Generation)
		return
	case verdictRunning, verdictAnotherLaunchRuns:
		h.handleAlreadyManaged(ctx, req, orgID, sup, &supervisor.AlreadyManagedError{
			GuildID: req.GuildID, AgentID: req.AgentSpec.ID, LaunchID: adm.held.LaunchID, Generation: adm.held.Generation,
		})
		return
	}
	prep := adm.prep
	defer prep.end()
	ctx = prep.ctx
	Accepted(ctx)

	if sup == nil {
		h.reportLaunchFailure(ctx, req, launchevents.ReasonSandboxUnavailable, nil, "spawn rejected because no supervisor is available", "no_supervisor_available",
			"no supervisor available for organization")
		return
	}
	if adm.stopHeld {
		slog.Info("handleSpawn: stopping a lower generation of the launch before its new one starts",
			"agent_id", req.AgentSpec.ID, "launch_id", req.LaunchID, "generation", req.Generation)
		if err := sup.Stop(ctx, req.GuildID, req.AgentSpec.ID); err != nil {
			slog.Warn("handleSpawn: failed to stop the held lower generation", "agent_id", req.AgentSpec.ID, "error", err)
		}
	}

	entry, err := h.registry.LookupFor(req.AgentSpec.ClassName, req.AgentSpec.App())
	if err != nil {
		slog.Error("handleSpawn: registry lookup failed", "class", req.AgentSpec.ClassName, "error", err)
		h.reportLaunchFailure(ctx, req, launchevents.ReasonAgentClassNotFound, err, "spawn rejected because registry lookup failed", "registry_lookup_failed",
			fmt.Sprintf("failed to lookup agent class %s from registry: %v", req.AgentSpec.ClassName, err))
		return
	}
	slog.Info("handleSpawn: registry lookup OK", "agent_id", req.AgentSpec.ID, "entry_id", entry.ID)

	// ACK: the first status of this launch, guarded. A higher generation holding the key (the
	// launch was placed again, here or elsewhere) or a failure of this generation makes the spawn
	// stale: it is dropped, so it never launches.
	if h.statusStore != nil {
		written, err := h.statusStore.PutStatusGuarded(ctx, req.GuildID, req.AgentSpec.ID,
			h.launchStatus(req, "starting"), supervisor.StatusTTL)
		if err != nil {
			slog.Warn("handleSpawn: failed to write starting status", "agent_id", req.AgentSpec.ID, "error", err)
		} else if !written {
			current, _ := h.statusStore.GetStatus(ctx, req.GuildID, req.AgentSpec.ID)
			var currentLaunch string
			var currentGeneration int64
			if current != nil {
				currentLaunch, currentGeneration = current.LaunchID, current.Generation
			}
			h.dropStaleSpawn(ctx, req, currentLaunch, currentGeneration)
			return
		}
	}
	// Dependency preparation and image pulls can take minutes: a slow preparation is listed as
	// preparing, and the guild manager's launch deadline kept alive, until the process starts.
	preparing := h.watchPreparing(ctx, req)
	defer preparing.stop()

	// A locked agent that runs in a container gets its lock's pins there; a
	// host environment built for it would never be used.
	inContainer := supervisor.RunsInContainer(sup, entry)
	lockedInContainer := inContainer && req.AgentSpec.ForgeLock != nil
	if h.dependencyPrewarmer != nil && entry.Runtime == registry.RuntimeUVX && !lockedInContainer {
		metadata := dependencies.Metadata{
			GuildID: req.GuildID, AgentID: req.AgentSpec.ID, OrganizationID: orgID, RequestID: req.RequestID,
		}
		preparing.enter(launchevents.StagePackages)
		prepareErr := h.dependencyPrewarmer.PreparePython(ctx)
		if prepareErr == nil {
			if req.AgentSpec.ID == req.GuildID+"#manager_agent" {
				prepareErr = h.dependencyPrewarmer.PrepareGuild(ctx, metadata, entry, req.AgentSpec.ForgeExtraDeps, h.withoutContainerLockedAgents(sup, guildSpec, appOrg))
			} else {
				prepareErr = h.dependencyPrewarmer.PrepareLocked(ctx, metadata, entry, &req.AgentSpec)
			}
		}
		if prepareErr != nil {
			slog.Error("handleSpawn: dependency preparation failed", "agent_id", req.AgentSpec.ID, "error", prepareErr)
			preparing.stop()
			h.reportLaunchFailure(ctx, req, launchevents.ReasonDependencyInstall, prepareErr, "spawn rejected because dependency preparation failed", "dependency_preparation_failed",
				prepareErr.Error())
			return
		}
	}

	launchSpec := withNodeManagerAddress(req.AgentSpec, req.GuildID, h.managerAPIAddress)
	launch, err := envvars.BuildAgentLaunch(ctx, req.LaunchID, guildSpec, &launchSpec, req.Requirements, h.secrets, orgID, envvars.SignIns{User: req.SignInUser, Personal: req.PersonalSignIns})
	launch.Attempt = req.Attempt
	launch.Generation = req.Generation
	if err != nil {
		reason := launchevents.ReasonInternalError
		legacy := "env_build_failed"
		var needs []launchevents.CredentialNeed
		var missingCredential *envvars.MissingCredentialError
		var expiredCredential *envvars.ExpiredCredentialError
		if errors.As(err, &missingCredential) {
			reason = launchevents.ReasonCredentialMissing
			legacy = "credential_missing"
			needs = credentialNeeds(missingCredential.Needs)
		} else if errors.As(err, &expiredCredential) {
			reason = launchevents.ReasonCredentialExpired
			legacy = "credential_expired"
			needs = credentialNeeds([]envvars.MissingCredential{{Kind: "oauth", Name: expiredCredential.Provider, Label: expiredCredential.Label}})
		}
		slog.Error("handleSpawn: launch build failed", "agent_id", req.AgentSpec.ID, "error", err)
		preparing.stop()
		h.reportLaunchFailureNeeding(ctx, req, reason, err, needs, "spawn rejected because environment build failed", legacy,
			fmt.Sprintf("failed to build environment variables: %v", err))
		return
	}

	slog.Info("handleSpawn: launch built OK", "agent_id", req.AgentSpec.ID, "launch_id", launch.LaunchID, "env_count", len(launch.Env))
	// The values Forge injects never leave the node in the launch's lines.
	agentlog.Default.SetSecrets(logKeyOf(req), agentlog.SecretValues(launch.Env))

	launchCtx := supervisor.WithBeforePull(supervisor.WithBeforeExec(ctx, preparing.stop),
		func() { preparing.enter(launchevents.StageImage) })
	err = sup.Launch(launchCtx, req.GuildID, &req.AgentSpec, h.registry, launch)
	preparing.stop()
	if err != nil {
		if alreadyManaged, ok := asAlreadyManaged(err, req.GuildID, req.AgentSpec.ID); ok {
			// Another spawn won the race to the supervisor after this one wrote its status:
			// clear it, for the running launch to write its own on its next tick.
			h.clearOwnStatus(ctx, req)
			h.handleAlreadyManaged(ctx, req, orgID, sup, alreadyManaged)
			return
		}
		if errors.Is(err, supervisor.ErrLaunchStopped) {
			// A stop overtook the launch: nothing failed and nothing runs. Clear what this
			// launch wrote while it prepared; the stop already cleared the agent's status.
			slog.Info("handleSpawn: launch stopped before the agent started", "agent_id", req.AgentSpec.ID, "launch_id", req.LaunchID)
			h.clearOwnStatus(ctx, req)
			if !shouldSuppressSpawnResponse(req) {
				h.sendError(ctx, req.RequestID, "agent was stopped before it started")
			}
			return
		}
		slog.Error("handleSpawn: supervisor launch failed", "agent_id", req.AgentSpec.ID, "org", orgID, "error", err)
		h.reportLaunchFailure(ctx, req, supervisor.LaunchFailureReason(err, launchevents.ReasonExecFailed), err, "spawn rejected by supervisor", "supervisor_launch_failed",
			fmt.Sprintf("failed to launch process via supervisor: %v", err))
		return
	}
	prep.handOver()
	h.recordAgentOrganization(req.GuildID, req.AgentSpec.ID, orgID)
	slog.Info("handleSpawn: supervisor launch OK", "agent_id", req.AgentSpec.ID, "org", orgID)
	if !inContainer {
		h.recordLockedEnvironment(ctx, req, entry)
	}
	h.publishLaunchEvent(ctx, launchevents.Progress(req.GuildID, req.AgentSpec.ID, req.LaunchID, launchevents.PhaseStarted, "agent process started"))

	msg := &protocol.SpawnResponse{
		RequestID: req.RequestID,
		Success:   true,
		Message:   "agent process spawned successfully",
	}

	if pSup, ok := sup.(*supervisor.ProcessSupervisor); ok {
		nodeID, _ := os.Hostname()
		if nodeID == "" {
			nodeID = "localhost"
		}
		msg.NodeID = nodeID

		// The launch succeeded, so a PID exists. Prefer the live PID, but fall
		// back to the PID captured at launch: a short-lived agent may already
		// have exited (clearing the live PID and flipping state to restarting)
		// by the time we read it, and we must not report success with PID 0.
		for retries := 0; retries < 5; retries++ {
			if pid, err := pSup.GetPID(ctx, req.GuildID, req.AgentSpec.ID); err == nil && pid > 0 {
				msg.PID = pid
				break
			}
			if pid, err := pSup.GetLaunchPID(ctx, req.GuildID, req.AgentSpec.ID); err == nil && pid > 0 {
				msg.PID = pid
				break
			}
			time.Sleep(100 * time.Millisecond)
		}

		if msg.PID <= 0 {
			if !shouldSuppressSpawnResponse(req) {
				h.sendError(ctx, req.RequestID, "timed out waiting to retrieve valid PID for spawned agent")
			}
			return
		}
	}

	if !shouldSuppressSpawnResponse(req) {
		_ = h.responder.SendResponse(ctx, req.RequestID, msg)
	}
}

func (h *ControlQueueHandler) emitSpawnRejected(ctx context.Context, req *protocol.SpawnRequest, message string, detail map[string]any) error {
	return h.infraPublisher.Emit(ctx, infraevents.EmitParams{
		Kind:             "agent.spawn.rejected",
		Severity:         infraevents.SeverityError,
		GuildID:          req.GuildID,
		AgentID:          req.AgentSpec.ID,
		OrganizationID:   req.OrganizationID,
		RequestID:        req.RequestID,
		NodeID:           h.nodeID,
		SourceComponent:  "forge-go.control-handler",
		SourceInstanceID: h.nodeID,
		Message:          message,
		Detail:           detail,
	})
}

func (h *ControlQueueHandler) handleStop(ctx context.Context, req *protocol.StopRequest) {
	// Stops are checked by token only: they name their launch, so a stale one stops nothing it
	// shouldn't.
	if !h.commandCurrent(stampOf(ctx)) {
		slog.Warn("handleStop: refusing a stop from a deposed leader", "agent_id", req.AgentID, "launch_id", req.LaunchID)
		return
	}
	orgID := h.resolveOrganizationForStop(req)
	sup := h.supervisorForOrganization(orgID)
	if sup == nil {
		h.sendError(ctx, req.RequestID, "no supervisor available for organization")
		return
	}

	// A stop naming a generation stops launches of that generation or lower, never a higher one;
	// a stop that finds nothing to stop is done.
	h.forgetAgentLaunches(req)
	if stopReaches(sup, req) {
		err := sup.Stop(ctx, req.GuildID, req.AgentID)
		h.endAgentContext(orgID, req.GuildID, req.AgentID)
		if err != nil {
			h.sendError(ctx, req.RequestID, fmt.Sprintf("failed to stop agent %s: %v", req.AgentID, err))
			return
		}
	}
	h.forgetAgentOrganization(req.GuildID, req.AgentID)

	msg := &protocol.StopResponse{
		RequestID: req.RequestID,
		Success:   true,
		Message:   "agent process stopped gracefully",
	}

	_ = h.responder.SendResponse(ctx, req.RequestID, msg)
}

func normalizeOrganizationID(orgID string) string {
	if strings.TrimSpace(orgID) == "" {
		return defaultOrganizationID
	}
	return orgID
}

func organizationFromValue(v interface{}) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func (h *ControlQueueHandler) resolveOrganizationForSpawn(req *protocol.SpawnRequest, guildOrgID string) string {
	if orgID := strings.TrimSpace(req.OrganizationID); orgID != "" {
		return orgID
	}
	if orgID := organizationFromValue(req.ClientProperties["organization_id"]); orgID != "" {
		return orgID
	}
	if req.AgentSpec.Properties != nil {
		if orgID := organizationFromValue(req.AgentSpec.Properties["organization_id"]); orgID != "" {
			return orgID
		}
	}
	if orgID := strings.TrimSpace(guildOrgID); orgID != "" {
		return orgID
	}
	return defaultOrganizationID
}

func (h *ControlQueueHandler) resolveOrganizationForStop(req *protocol.StopRequest) string {
	if orgID := strings.TrimSpace(req.OrganizationID); orgID != "" {
		return orgID
	}

	key := agentKey(req.GuildID, req.AgentID)
	h.agentMu.RLock()
	if orgID, ok := h.agentOrg[key]; ok && orgID != "" {
		h.agentMu.RUnlock()
		return orgID
	}
	h.agentMu.RUnlock()

	if h.store != nil {
		if guildModel, err := h.store.GetGuild(req.GuildID); err == nil && strings.TrimSpace(guildModel.OrganizationID) != "" {
			return guildModel.OrganizationID
		}
	}

	return defaultOrganizationID
}

func (h *ControlQueueHandler) supervisorForOrganization(orgID string) supervisor.AgentSupervisor {
	orgID = normalizeOrganizationID(orgID)
	if h.supFactory == nil {
		return h.sup
	}

	h.supMu.RLock()
	sup, ok := h.supByOrg[orgID]
	h.supMu.RUnlock()
	if ok {
		return sup
	}

	created := h.supFactory(orgID)
	if created == nil {
		return nil
	}

	h.supMu.Lock()
	if existing, exists := h.supByOrg[orgID]; exists {
		h.supMu.Unlock()
		return existing
	}
	h.supByOrg[orgID] = created
	h.supMu.Unlock()
	return created
}

func (h *ControlQueueHandler) recordAgentOrganization(guildID, agentID, orgID string) {
	if h.supFactory == nil {
		return
	}
	h.agentMu.Lock()
	h.agentOrg[agentKey(guildID, agentID)] = normalizeOrganizationID(orgID)
	h.agentMu.Unlock()
}

func (h *ControlQueueHandler) forgetAgentOrganization(guildID, agentID string) {
	if h.supFactory == nil {
		return
	}
	h.agentMu.Lock()
	delete(h.agentOrg, agentKey(guildID, agentID))
	h.agentMu.Unlock()
}

// extractGuildSpec attempts to unmarshal a guild spec from a properties map.
func extractGuildSpec(props map[string]interface{}) *protocol.GuildSpec {
	gsRaw, ok := props["guild_spec"]
	if !ok || gsRaw == nil {
		return nil
	}
	gsBytes, err := json.Marshal(gsRaw)
	if err != nil {
		return nil
	}
	var parsed protocol.GuildSpec
	if err := json.Unmarshal(gsBytes, &parsed); err != nil {
		return nil
	}
	return &parsed
}

// withoutContainerLockedAgents returns spec without the locked agents that
// run in a container under sup, so guild preparation doesn't build host
// environments for them.
func (h *ControlQueueHandler) withoutContainerLockedAgents(sup supervisor.AgentSupervisor, spec *protocol.GuildSpec, orgID string) *protocol.GuildSpec {
	if sup == nil || spec == nil {
		return spec
	}
	filtered := *spec
	filtered.Agents = make([]protocol.AgentSpec, 0, len(spec.Agents))
	for _, agent := range spec.Agents {
		if agent.ForgeLock != nil {
			if entry, err := h.registry.LookupFor(agent.ClassName, agent.AppFor(orgID)); err == nil && supervisor.RunsInContainer(sup, entry) {
				continue
			}
		}
		filtered.Agents = append(filtered.Agents, agent)
	}
	return &filtered
}

// recordLockedEnvironment stores what this node built for a locked agent,
// when the status store keeps environment records, so the guild SBOM can
// describe agents on every node.
func (h *ControlQueueHandler) recordLockedEnvironment(ctx context.Context, req *protocol.SpawnRequest, entry *registry.AgentRegistryEntry) {
	lock := req.AgentSpec.ForgeLock
	if lock == nil || entry.Runtime != registry.RuntimeUVX {
		return
	}
	records, ok := h.statusStore.(supervisor.EnvironmentRecordStore)
	if !ok {
		return
	}
	record, err := lockedenv.RecordFor(lock, registry.AgentRequirements(entry, req.AgentSpec.ForgeExtraDeps), h.nodeID)
	if err != nil {
		slog.Warn("handleSpawn: locked environment not found after launch", "agent_id", req.AgentSpec.ID, "error", err)
		return
	}
	if err := records.WriteEnvironment(ctx, req.GuildID, req.AgentSpec.ID, record); err != nil {
		slog.Warn("handleSpawn: failed to record locked environment", "agent_id", req.AgentSpec.ID, "error", err)
	}
}

// restoreForgeFields gives a spawned agent what Forge stored for it: its app
// version, its lock and its dependency bindings. rustic-ai core's AgentSpec
// doesn't model Forge's extensions, so the Python guild manager drops them
// when it re-serializes the spec, and the bindings Forge resolved for an
// agent are Forge's, not the caller's. Extra dependencies are restored only
// when the spawn carries none. guildSpec is the stored guild; an agent it
// doesn't hold is left as it is.
func restoreForgeFields(agent *protocol.AgentSpec, guildSpec *protocol.GuildSpec, guildID string) {
	for i := range guildSpec.Agents {
		stored := &guildSpec.Agents[i]
		if stored.ID != agent.ID {
			continue
		}
		if len(agent.ForgeExtraDeps) == 0 && len(stored.ForgeExtraDeps) > 0 {
			agent.ForgeExtraDeps = append([]string(nil), stored.ForgeExtraDeps...)
		}
		if stored.ForgeLock != nil {
			copied := *stored.ForgeLock
			agent.ForgeLock = &copied
		}
		if stored.ForgeApp != nil {
			copied := *stored.ForgeApp
			agent.ForgeApp = &copied
		}
		if len(stored.DependencyMap) > 0 {
			agent.DependencyMap = make(map[string]protocol.DependencySpec, len(stored.DependencyMap))
			for key, dep := range stored.DependencyMap {
				agent.DependencyMap[key] = dep
			}
		}
		slog.Debug("handleSpawn: restored Forge's fields from the stored agent", "agent_id", agent.ID, "guild", guildID)
		return
	}
}
