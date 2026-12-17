package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/redis/go-redis/v9"
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/mem"

	"github.com/rustic-ai/forge/forge-go/agentlog"
	"github.com/rustic-ai/forge/forge-go/api"
	"github.com/rustic-ai/forge/forge-go/control"
	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/helper/logging"
	"github.com/rustic-ai/forge/forge-go/infraevents"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/logstore"
	"github.com/rustic-ai/forge/forge-go/messaging"
	"github.com/rustic-ai/forge/forge-go/nodestate"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/scheduler"
	"github.com/rustic-ai/forge/forge-go/secrets"
	"github.com/rustic-ai/forge/forge-go/supervisor"
	"github.com/rustic-ai/forge/forge-go/telemetry"
	"github.com/rustic-ai/forge/forge-go/version"
)

const embeddedWorkloadShutdownTimeout = 10 * time.Second

// registrationRetryInterval is how often a node the server refused as older registers again.
var registrationRetryInterval = 5 * time.Second

// errNodeRefusedAsOlder is a server's 426: this node runs an older Forge than the server. Its
// message is the server's, naming both versions.
type errNodeRefusedAsOlder struct{ detail string }

func (e *errNodeRefusedAsOlder) Error() string { return e.detail }

// registerNodeUntilAccepted registers the node, and while the server refuses it as older, logs the
// refusal and keeps trying until it is accepted or ctx ends (agent-state-authority.md, "Upgrade
// order"). Any other failure is returned at once.
func registerNodeUntilAccepted(ctx context.Context, serverURL string, payload []byte, log *slog.Logger) error {
	logged := ""
	for {
		err := registerNode(ctx, serverURL, payload)
		var refused *errNodeRefusedAsOlder
		if !errors.As(err, &refused) {
			return err
		}
		if refused.detail != logged {
			log.Error("Server refused this node", "reason", refused.detail)
			logged = refused.detail
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(registrationRetryInterval):
		}
	}
}

func registerNode(ctx context.Context, serverURL string, payload []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/nodes/register", serverURL), bytes.NewBuffer(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusUpgradeRequired {
		var reply struct {
			Detail string `json:"detail"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&reply)
		if reply.Detail == "" {
			reply.Detail = fmt.Sprintf("this Forge node (%s) is older than the server; upgrade nodes before servers", version.Version)
		}
		return &errNodeRefusedAsOlder{detail: reply.Detail}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("server returned non-2xx status during registration: %d", resp.StatusCode)
	}
	return nil
}

func deregisterNode(ctx context.Context, serverURL, nodeID string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, fmt.Sprintf("%s/nodes/%s", serverURL, nodeID), nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("server returned unexpected status during deregistration: %d", resp.StatusCode)
	}
	return nil
}

type NodeHeartbeatPayload struct {
	ReadyDependencyProfiles []string `json:"ready_dependency_profiles"`
}

func StartClient(ctx context.Context, config *ClientConfig) error {
	log := logging.FromContext(ctx, slog.Default()).With("node_id", config.NodeID)
	if err := dependencies.ValidateMode(config.DependencyPrewarmMode); err != nil {
		return err
	}
	sec := config.SecretProvider
	if sec == nil {
		var names []string
		var unsafe bool
		var err error
		sec, names, unsafe, err = secrets.NewProviderChain(config.SecretProviders)
		if err != nil {
			return fmt.Errorf("configure secret providers: %w", err)
		}
		if unsafe {
			log.Warn("UNSAFE SECRET PROVIDERS ENABLED; runtime credentials may be read outside the OS keychain", "providers", strings.Join(names, ","))
		}
		defer sec.Clear()
	}

	if config.CPUs <= 0 {
		config.CPUs = runtime.NumCPU()
	}
	if config.Memory <= 0 {
		config.Memory = 8192
	}
	if config.GPUs < 0 {
		config.GPUs = 0
	}
	readyProfiles := append([]string{}, config.ReadyDependencyProfiles...)
	var readyMu sync.Mutex // guards readyProfiles, shared by the heartbeat and the node lease
	if config.ReadinessProvider != nil {
		var err error
		readyProfiles, err = config.ReadinessProvider()
		if err != nil {
			return fmt.Errorf("evaluate dependency readiness: %w", err)
		}
	} else if !config.ReadinessProvided {
		// Profiles live in the server's store; this node can run any.
		readyProfiles = []string{api.AllDependencyProfiles}
	}

	log.Info("Starting Forge client daemon",
		"server_url", config.ServerURL,
		"redis_url", config.RedisURL,
		"nats_url", config.NATSUrl,
		"cpus", config.CPUs,
		"memory_mb", config.Memory,
		"gpus", config.GPUs,
	)

	var controlPlane control.ControlPlane
	var statusStore supervisor.AgentStatusStore
	var leaseStore nodestate.LeaseStore
	var msgBackend messaging.Backend
	if config.NATSUrl != "" {
		_ = os.Setenv("NATS_URL", config.NATSUrl)
		nc, err := nats.Connect(config.NATSUrl)
		if err != nil {
			return fmt.Errorf("failed to connect to NATS at %s: %w", config.NATSUrl, err)
		}
		defer nc.Close()
		natsCP, err := control.NewNATSControlTransport(nc)
		if err != nil {
			return fmt.Errorf("failed to create NATS control transport: %w", err)
		}
		natsStatus, err := supervisor.NewNATSAgentStatusStore(nc)
		if err != nil {
			return fmt.Errorf("failed to create NATS agent status store: %w", err)
		}
		natsLeases, err := nodestate.NewNATSLeaseStore(nc)
		if err != nil {
			return fmt.Errorf("failed to create NATS node lease store: %w", err)
		}
		leaseStore = natsLeases
		natsBackend, err := messaging.NewNATSBackend(nc)
		if err != nil {
			return fmt.Errorf("failed to create NATS messaging backend: %w", err)
		}
		controlPlane = natsCP
		statusStore = natsStatus
		msgBackend = natsBackend
	} else if config.RedisURL != "" {
		rdb := redis.NewClient(&redis.Options{Addr: config.RedisURL})
		defer func() { _ = rdb.Close() }()
		if err := rdb.Ping(ctx).Err(); err != nil {
			return fmt.Errorf("failed to connect to redis at %s: %w", config.RedisURL, err)
		}
		controlPlane = control.NewRedisControlTransport(rdb)
		statusStore = supervisor.NewRedisAgentStatusStore(rdb)
		leaseStore = nodestate.NewRedisLeaseStore(rdb)
		msgBackend = messaging.NewRedisBackend(rdb)
		// rusticai-forge leaves Redis out: agents and guild managers get it
		// from the host that runs them on Redis.
		registry.AddHostExtraDeps(protocol.RedisMessagingPackage)
	} else {
		return fmt.Errorf("either --redis or --nats URL is required for distributed client mode")
	}

	// The node writes its launches' lines and its preparation units' outcomes to the shared log
	// store, which every server reads (launch-verdicts-and-agent-status.md, "Logs for one agent").
	// A node that can't open it runs without it, and doesn't advertise it.
	logStoreLocation := config.LogStore
	if logStoreLocation == "" {
		logStoreLocation = logstore.ConfiguredLocation()
	}
	logStore, err := logstore.Open(ctx, logStoreLocation)
	if err != nil {
		log.Error("Could not open the log store; this node's lines won't be kept", "error", err)
		logStore = nil
	} else {
		defer func() { _ = logStore.Close() }()
		log.Info("Writing lines to the log store", "log_store", logStore.Location())
	}

	metricsListener, err := net.Listen("tcp", config.MetricsAddr)
	if err != nil {
		return fmt.Errorf("start client metrics listener on %s: %w", config.MetricsAddr, err)
	}
	defer func() { _ = metricsListener.Close() }()

	reqPayload := api.NodeRegistrationRequest{
		NodeID:                  config.NodeID,
		ForgeVersion:            version.Version,
		ReadyDependencyProfiles: readyProfiles,
		Capabilities: func() []string {
			caps := []string{protocol.LaunchCausesCapability}
			if logStore != nil {
				caps = append(caps, protocol.LogStoreCapability)
			}
			if dependencies.SupportsRuntimePreparation(config.DependencyPrewarmMode, registry.UVPython()) {
				caps = append(caps, protocol.RuntimePreparationV1Capability)
			}
			return caps
		}(),
		Capacity: scheduler.ResourceCapacity{
			CPUs:   config.CPUs,
			Memory: config.Memory,
			GPUs:   config.GPUs,
		},
	}
	body, _ := json.Marshal(reqPayload)
	if err := registerNodeUntilAccepted(ctx, config.ServerURL, body, log); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("failed to register with server: %w", err)
	}

	reg, err := registry.Load("", config.OAuthManager)
	if err != nil {
		return fmt.Errorf("failed to load agent registry: %w", err)
	}
	// Overrides saved in this process reload it at once; a save elsewhere is
	// seen when the overrides file changes.
	defer registry.FollowOverrides(reg)()
	if injectFS := os.Getenv("FORGE_INJECT_FS"); injectFS != "" {
		for _, fsEntry := range strings.Split(injectFS, ",") {
			parts := strings.SplitN(strings.TrimSpace(fsEntry), ":", 2)
			mode := "rw"
			if len(parts) == 2 {
				mode = parts[1]
			}
			for _, className := range reg.ClassNames() {
				_ = reg.InjectFilesystem(className, registry.FilesystemPermission{Path: parts[0], Mode: mode})
			}
		}
	}
	if injectNet := os.Getenv("FORGE_INJECT_NET"); injectNet != "" {
		nets := strings.Split(injectNet, ",")
		for i := range nets {
			nets[i] = strings.TrimSpace(nets[i])
		}
		for _, className := range reg.ClassNames() {
			_ = reg.InjectNetwork(className, nets)
		}
	}
	infraPublisher, err := infraevents.NewPublisher(msgBackend)
	if err != nil {
		return fmt.Errorf("failed to create infra event publisher: %w", err)
	}
	var dependencyPrewarmer *dependencies.Coordinator
	if dependencies.Enabled(config.DependencyPrewarmMode) {
		dependencyPrewarmer, err = dependencies.NewCoordinator(dependencies.Config{
			Context: ctx, Registry: reg, Publisher: infraPublisher, NodeID: config.NodeID,
		})
		if err != nil {
			return fmt.Errorf("initialize dependency prewarmer: %w", err)
		}
	}
	launchPublisher, err := launchevents.NewPublisher(msgBackend)
	if err != nil {
		return fmt.Errorf("failed to create launch event publisher: %w", err)
	}
	// No launch of a previous run is managed by this node any more: what it left running is
	// stopped, before the node writes its first record, and its manifests go. The leader re-places
	// those launches as node_lost when the new incarnation's inventory omits them.
	if err := supervisor.SweepOrphans(ctx, config.DataDir, config.NodeID); err != nil {
		slog.Warn("Could not stop what the previous run left running", "error", err)
	}
	if err := supervisor.SweepDockerOrphans(ctx, config.NodeID); err != nil {
		slog.Warn("Could not remove containers the previous run left", "error", err)
	}
	supervisorFactory := buildOrgSupervisorFactory(statusStore, config.DefaultSupervisor, config.DefaultTransport, msgBackend, infraPublisher, launchPublisher, config.DataDir, config.NodeID, config.AttachProcessTree, config.ZMQBridgeMode)
	nodeQueueKey := "forge:control:node:" + config.NodeID
	// The node's lease and inventory, written to the store by the node itself in a goroutine of
	// its own: no server is on its path (agent-state-authority.md, "The node's lease and
	// inventory, in the store"). The handler checks every stamped spawn against it.
	var queueHandler *control.ControlQueueHandler
	nodeLease := nodestate.NewLease(nodestate.LeaseConfig{
		Store:        leaseStore,
		NodeID:       config.NodeID,
		ForgeVersion: version.Version,
		UVVersion:    dependencyPrewarmer.UVVersion(),
		Capabilities: reqPayload.Capabilities,
		LogStore: func() string {
			if logStore == nil {
				return ""
			}
			return logStore.Location()
		}(),
		Capacity: nodestate.Capacity{CPUs: config.CPUs, Memory: config.Memory, GPUs: config.GPUs},
		ReadyProfiles: func() []string {
			readyMu.Lock()
			defer readyMu.Unlock()
			return append([]string(nil), readyProfiles...)
		},
		Inventory: func() ([]nodestate.RunningLaunch, []nodestate.RefusedLaunch) {
			return queueHandler.Inventory()
		},
		KeepStatuses: func(ctx context.Context, running []nodestate.RunningLaunch) {
			queueHandler.KeepStatuses(ctx, running)
		},
		Fence:  func(ctx context.Context) { queueHandler.Fence(ctx) },
		Exempt: config.LeaseExempt,
	})
	queueHandler = control.NewControlQueueHandlerWithQueueFactory(controlPlane, reg, sec, supervisorFactory, nil, nodeQueueKey,
		control.WithStatusStore(statusStore),
		control.WithNodeID(config.NodeID),
		control.WithManagerAPIAddress(config.ServerURL),
		control.WithInfraEventPublisher(infraPublisher),
		control.WithLaunchEventPublisher(launchPublisher),
		control.WithStopAgentsOnExit(config.StopAgentsOnExit),
		control.WithDependencyPrewarmer(dependencyPrewarmer),
		control.WithNodeLease(nodeLease),
		control.WithLogStore(logStore),
	)
	// Lines are written until the node's workloads have stopped, so their last lines are kept.
	shipCtx, stopShipping := context.WithCancel(context.Background())
	shipped := make(chan struct{})
	if logStore != nil {
		go func() {
			defer close(shipped)
			(&agentlog.Shipper{Book: agentlog.Default, Store: logStore, NodeID: config.NodeID}).Run(shipCtx)
		}()
	} else {
		close(shipped)
	}
	defer func() {
		stopShipping()
		<-shipped
	}()
	go nodeLease.Run(ctx)
	// The node takes commands only once its first claim succeeded: before it, no stamp can name
	// this incarnation, and nothing it launched would be listed under a record the leader reads.
	go func() {
		select {
		case <-nodeLease.Claimed():
			if err := queueHandler.Start(ctx); err != nil {
				log.Error("Failed to start node queue listener", "error", err)
			}
		case <-ctx.Done():
		}
	}()
	log.Info("Node lease started", "incarnation", nodeLease.Incarnation())
	if dependencyPrewarmer != nil {
		dependencyPrewarmer.WarmPython()
	}

	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()

		client := &http.Client{Timeout: 3 * time.Second}
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if config.ReadinessProvider != nil {
					updated, err := config.ReadinessProvider()
					readyMu.Lock()
					if err != nil {
						log.Error("Failed to update dependency readiness; reporting no ready profiles", "error", err)
						readyProfiles = nil
					} else {
						readyProfiles = updated
					}
					readyMu.Unlock()
				}
				readyMu.Lock()
				hbBody, _ := json.Marshal(NodeHeartbeatPayload{ReadyDependencyProfiles: readyProfiles})
				readyMu.Unlock()
				hbURL := fmt.Sprintf("%s/nodes/%s/heartbeat", config.ServerURL, config.NodeID)
				req, _ := http.NewRequestWithContext(ctx, http.MethodPost, hbURL, bytes.NewReader(hbBody))
				req.Header.Set("Content-Type", "application/json")
				if r, err := client.Do(req); err == nil {
					status := r.StatusCode
					_ = r.Body.Close()
					if status >= 200 && status < 300 {
						log.Debug("Sent heartbeat", "node_id", config.NodeID)
						continue
					}
					if status == http.StatusNotFound {
						reqPayload.ReadyDependencyProfiles = readyProfiles
						registrationBody, _ := json.Marshal(reqPayload)
						if err := registerNode(ctx, config.ServerURL, registrationBody); err != nil {
							log.Warn("Node not found during heartbeat and re-registration failed", "error", err, "node_id", config.NodeID)
						} else {
							log.Info("Node re-registered after heartbeat miss", "node_id", config.NodeID)
						}
						continue
					}
					log.Warn("Server returned non-2xx heartbeat status", "status", status, "node_id", config.NodeID)
				} else {
					log.Warn("Failed to send heartbeat to server", "error", err)
				}
			}
		}
	}()

	go func() {
		metricsTicker := time.NewTicker(15 * time.Second)
		defer metricsTicker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-metricsTicker.C:
				if cpuPercent, err := cpu.Percent(0, false); err == nil && len(cpuPercent) > 0 {
					telemetry.SetNodeCPUUtilization(config.NodeID, cpuPercent[0])
				}
				if virtMem, err := mem.VirtualMemory(); err == nil {
					telemetry.SetNodeRAMBytes(config.NodeID, float64(virtMem.Used))
				}
				if diskUsage, err := disk.Usage("/"); err == nil {
					telemetry.SetNodeDiskFreeBytes(config.NodeID, float64(diskUsage.Free))
				}
			}
		}
	}()

	metricsMux := http.NewServeMux()
	metricsMux.Handle("GET /metrics", telemetry.PrometheusHandler())
	metricsMux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status": "ok"}`))
	})
	metricsMux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status": "ready"}`))
	})

	metricsServer := &http.Server{
		Addr:    config.MetricsAddr,
		Handler: metricsMux,
	}

	go func() {
		log.Info("Starting client metrics server", "address", metricsListener.Addr().String())
		if err := metricsServer.Serve(metricsListener); err != nil && err != http.ErrServerClosed {
			log.Error("Metrics server failed", "error", err)
		}
	}()

	log.Info("Forge client node registered and ready, awaiting workloads", "node_id", config.NodeID)

	<-ctx.Done()

	log.Info("Forge client shutting down.")
	log.Info("Stopping embedded client workloads before client exit.")
	workloadShutdownCtx, cancelWorkloadShutdown := context.WithTimeout(
		context.Background(),
		embeddedWorkloadShutdownTimeout,
	)
	workloadShutdownErr := queueHandler.StopWithContext(workloadShutdownCtx)
	cancelWorkloadShutdown()
	if workloadShutdownErr != nil {
		log.Error("Embedded client workload shutdown failed.", "error", workloadShutdownErr)
	} else {
		log.Info("Embedded client workloads stopped.")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := deregisterNode(shutdownCtx, config.ServerURL, config.NodeID); err != nil {
		log.Warn("Failed to deregister node during shutdown", "error", err)
	}
	_ = metricsServer.Shutdown(shutdownCtx)

	return workloadShutdownErr
}
