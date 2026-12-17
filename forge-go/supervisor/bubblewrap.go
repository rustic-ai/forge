//go:build !windows

package supervisor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/shirou/gopsutil/v4/process"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"

	"github.com/rustic-ai/forge/forge-go/agentlog"
	"github.com/rustic-ai/forge/forge-go/helper/envvars"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/messaging"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/telemetry"
)

type BubblewrapSupervisor struct {
	mu               sync.RWMutex
	agents           map[string]*ManagedAgent
	bridges          map[string]*AgentMessagingBridge
	statusStore      AgentStatusStore
	msgBackend       messaging.Backend
	defaultTransport protocol.AgentTransportMode
	zmqBridgeMode    BridgeTransportMode
	launchPublisher  *launchevents.Publisher
	dataDir          string
	orgID            string
	nodeID           string
	launchFiles      launchFiles
}

// BubblewrapSupervisorOption configures a BubblewrapSupervisor.
type BubblewrapSupervisorOption func(*BubblewrapSupervisor)

// WithBubblewrapDefaultTransport sets the default agent transport mode.
func WithBubblewrapDefaultTransport(mode string) BubblewrapSupervisorOption {
	return func(b *BubblewrapSupervisor) {
		b.defaultTransport = protocol.NormalizeAgentTransportMode(mode)
	}
}

// WithBubblewrapMessagingBackend sets the messaging backend used for ZMQ bridges.
func WithBubblewrapMessagingBackend(backend messaging.Backend) BubblewrapSupervisorOption {
	return func(b *BubblewrapSupervisor) {
		b.msgBackend = backend
	}
}

// WithBubblewrapZMQBridgeMode sets whether ZMQ bridges use IPC or TCP.
func WithBubblewrapZMQBridgeMode(mode BridgeTransportMode) BubblewrapSupervisorOption {
	return func(b *BubblewrapSupervisor) {
		b.zmqBridgeMode = mode
	}
}

// WithBubblewrapDataDir sets the node's data directory, which holds launch manifests and
// agents' working directories.
func WithBubblewrapDataDir(dataDir string) BubblewrapSupervisorOption {
	return func(b *BubblewrapSupervisor) {
		b.dataDir = dataDir
	}
}

// WithBubblewrapNodeID scopes this supervisor's launch files to the node that runs it.
func WithBubblewrapNodeID(nodeID string) BubblewrapSupervisorOption {
	return func(b *BubblewrapSupervisor) {
		b.nodeID = nodeID
	}
}

// WithBubblewrapOrganizationID sets the organization whose agents this supervisor runs.
func WithBubblewrapOrganizationID(orgID string) BubblewrapSupervisorOption {
	return func(b *BubblewrapSupervisor) {
		if strings.TrimSpace(orgID) != "" {
			b.orgID = orgID
		}
	}
}

// WithBubblewrapLaunchEventPublisher publishes the typed launch events of failures found
// after Launch returns.
func WithBubblewrapLaunchEventPublisher(pub *launchevents.Publisher) BubblewrapSupervisorOption {
	return func(b *BubblewrapSupervisor) {
		b.launchPublisher = pub
	}
}

func NewBubblewrapSupervisor(statusStore AgentStatusStore, opts ...BubblewrapSupervisorOption) *BubblewrapSupervisor {
	b := &BubblewrapSupervisor{
		agents:           make(map[string]*ManagedAgent),
		bridges:          make(map[string]*AgentMessagingBridge),
		statusStore:      statusStore,
		defaultTransport: protocol.AgentTransportDirect,
		zmqBridgeMode:    BridgeTransportIPC,
		orgID:            "default-org",
	}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	b.launchFiles = newLaunchFiles(b.dataDir, b.nodeID, b.orgID)
	return b
}

// statusNodeID is the node id this supervisor writes in statuses, launch events and metrics: the
// node that runs it, so the node's handler recognises its own launches. "local-node" is kept
// only for a supervisor built without one.
func (p *BubblewrapSupervisor) statusNodeID() string {
	if p.nodeID != "" {
		return p.nodeID
	}
	return "local-node"
}

func (p *BubblewrapSupervisor) reporter() launchReporter {
	return launchReporter{statusStore: p.statusStore, publisher: p.launchPublisher, nodeID: p.statusNodeID()}
}

// ensureAgentWorkDir creates the agent's working directory, where its runner writes its
// launch result; the sandbox binds it writable and starts the agent in it.
func (p *BubblewrapSupervisor) ensureAgentWorkDir(guildID, agentID string) (string, error) {
	workDir := filepath.Join(resolveProcessWorkDirBase(p.dataDir), sanitizePathComponent(p.orgID), sanitizePathComponent(guildID), sanitizePathComponent(agentID))
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return "", err
	}
	return workDir, nil
}

// withLaunchMounts binds the agent's working directory writable and its launch manifest
// read-only, and starts the agent in its working directory. They go after every other bind,
// just before the command, so a writable bind above them cannot make the manifest writable.
func withLaunchMounts(args []string, workDir, manifestPath string) []string {
	sep := len(args)
	for i, arg := range args {
		if arg == "--" {
			sep = i
			break
		}
	}
	var mounts []string
	if workDir != "" {
		mounts = append(mounts, "--bind", workDir, workDir, "--chdir", workDir)
	}
	if manifestPath != "" {
		mounts = append(mounts, "--ro-bind", manifestPath, manifestPath)
	}
	out := make([]string, 0, len(args)+len(mounts))
	out = append(out, args[:sep]...)
	out = append(out, mounts...)
	return append(out, args[sep:]...)
}

func (p *BubblewrapSupervisor) Available() bool {
	_, err := exec.LookPath("bwrap")
	return err == nil
}

func (p *BubblewrapSupervisor) Launch(ctx context.Context, guildID string, agentSpec *protocol.AgentSpec, reg *registry.Registry, launch envvars.AgentLaunch) error {
	guildID = normalizeGuildID(guildID)
	launch = ensureLaunchID(launch)
	key := scopedAgentKey(guildID, agentSpec.ID)
	p.mu.Lock()
	if existing, exists := p.agents[key]; exists {
		state := existing.GetState()
		if heldLaunchState(state) {
			p.mu.Unlock()
			return &AlreadyManagedError{GuildID: guildID, AgentID: agentSpec.ID, LaunchID: existing.GetLaunchID(), Generation: existing.GetGeneration()}
		}
		delete(p.agents, key)
	}

	agent := NewManagedAgent(guildID, agentSpec.ID)
	agent.LaunchID = launch.LaunchID
	agent.Attempt = launch.Attempt
	agent.Generation = launch.Generation
	manifestPath, err := p.launchFiles.write(guildID, agentSpec.ID, launch)
	p.agents[key] = agent
	if err != nil {
		p.mu.Unlock()
		return failLaunch(agent, launchevents.ReasonInternalError, fileLaunchError(fmt.Errorf("failed to write launch manifest for agent %s: %w", agentSpec.ID, err)))
	}
	agent.LaunchFile = manifestPath
	p.mu.Unlock()

	entry, err := reg.LookupFor(agentSpec.ClassName, agentSpec.App())
	if err != nil {
		return failLaunch(agent, launchevents.ReasonAgentClassNotFound, fmt.Errorf("failed to lookup agent class %s: %w", agentSpec.ClassName, err))
	}

	runtimeCmd, err := resolveAgentCommand(ctx, entry, agentSpec)
	if err != nil {
		return failLaunch(agent, launchevents.ReasonDependencyInstall, err)
	}
	if len(runtimeCmd) == 0 {
		return failLaunch(agent, launchevents.ReasonExecFailed, fmt.Errorf("runtimeCmd is empty"))
	}

	workDir, err := p.ensureAgentWorkDir(guildID, agentSpec.ID)
	if err != nil {
		return failLaunch(agent, launchevents.ReasonInternalError, fileLaunchError(fmt.Errorf("failed to prepare working directory for agent %s: %w", agentSpec.ID, err)))
	}
	agent.WorkDir = workDir

	env := launchEnvironment(launch, manifestPath, entry.Runtime == registry.RuntimeBinary)

	// Create ZMQ bridge when transport requires it.
	var bridge *AgentMessagingBridge
	transport := transportFromEnv(env, p.defaultTransport)
	if transport == protocol.AgentTransportSupervisorZMQ {
		if p.msgBackend == nil {
			return failLaunch(agent, launchevents.ReasonInternalError, misconfigured(fmt.Errorf("supervisor-zmq transport requires a messaging backend")))
		}

		bridge, err = NewAgentMessagingBridgeWithMode(ctx, guildID, agentSpec.ID, "", p.msgBackend, p.zmqBridgeMode)
		if err != nil {
			return failLaunch(agent, launchevents.ReasonInternalError, bridgeLaunchError(fmt.Errorf("failed to create agent messaging bridge: %w", err)))
		}

		env, err = applySupervisorTransportEnv(env, bridge, launch.MessagingProperties())
		if err != nil {
			bridge.Close()
			return failLaunch(agent, launchevents.ReasonInternalError, misconfigured(fmt.Errorf("failed to configure supervisor transport env: %w", err)))
		}
	}

	bwrapArgs := withLaunchMounts(p.buildBwrapArgs(entry, runtimeCmd, bridge, env), workDir, manifestPath)

	if err := p.startProcess(ctx, guildID, agent, agentSpec, bwrapArgs, env); err != nil {
		if bridge != nil {
			bridge.Close()
		}
		removeLaunchFile(agent.LaunchFile)
		return err
	}

	if bridge != nil {
		p.setBridge(guildID, agentSpec.ID, bridge)
	}

	return nil
}

func (p *BubblewrapSupervisor) buildBwrapArgs(entry *registry.AgentRegistryEntry, cmd []string, bridge *AgentMessagingBridge, env []string) []string {
	var args []string

	args = append(args,
		"--unshare-all",
		"--ro-bind", "/", "/",
		"--dev", "/dev",
		"--proc", "/proc",
		"--tmpfs", "/tmp",
		"--die-with-parent",
	)

	needsNetwork := len(entry.Network) > 0 && !containsString(entry.Network, "none")

	// TCP bridge requires loopback access.
	if bridge != nil && bridge.Mode() == BridgeTransportTCP {
		needsNetwork = true
	}

	if needsNetwork {
		args = append(args, "--share-net")
	}

	for _, fs := range entry.Filesystem {
		if fs.Mode == "rw" {
			args = append(args, "--bind", fs.Path, fs.Path)
		} else {
			args = append(args, "--ro-bind", fs.Path, fs.Path)
		}
	}

	// IPC bridge: bind-mount the socket directory into the sandbox.
	// This must come after --tmpfs /tmp so it overlays correctly.
	if bridge != nil && bridge.Mode() == BridgeTransportIPC {
		socketDir := filepath.Dir(bridge.SocketPath())
		args = append(args, "--bind", socketDir, socketDir)
	}

	homeDir, _ := os.UserHomeDir()
	if homeDir != "" {
		for _, path := range bubblewrapWritablePaths(homeDir, env) {
			if err := os.MkdirAll(path, 0755); err != nil {
				slog.Warn("failed to create host path for bubblewrap bind", "path", path, "err", err)
				continue
			}
			args = append(args, "--bind", path, path)
		}
	}

	args = append(args, "--")
	args = append(args, cmd...)

	return args
}

func (p *BubblewrapSupervisor) startProcess(ctx context.Context, guildID string, agent *ManagedAgent, agentSpec *protocol.AgentSpec, bwrapArgs []string, env []string) error {
	guildID = normalizeGuildID(guildID)
	ctx, span := otel.Tracer("forge.supervisor").Start(ctx, "supervisor.bwrap.spawn")
	defer span.End()

	cmd := exec.CommandContext(ctx, "bwrap", bwrapArgs...)
	cmd.Env = agentProcessEnvironment(env)

	propagator := otel.GetTextMapPropagator()
	carrier := propagation.MapCarrier{}
	propagator.Inject(ctx, carrier)
	if tp, ok := carrier["traceparent"]; ok {
		cmd.Env = append(cmd.Env, fmt.Sprintf("TRACEPARENT=%s", tp))
	}

	if err := checkLaunchSize(cmd.Args, cmd.Env); err != nil {
		return failLaunch(agent, launchevents.ReasonLaunchConfigTooLarge, fmt.Errorf("agent %s not started: %w", agent.ID, err))
	}

	stdoutPipe, _ := cmd.StdoutPipe()
	stderrPipe, _ := cmd.StderrPipe()

	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}

	if agent.IsStopRequested() {
		return fmt.Errorf("agent %s not started: %w", agent.ID, ErrLaunchStopped)
	}
	beforeExec(ctx)
	startBootTime := time.Now()
	if err := cmd.Start(); err != nil {
		return failLaunch(agent, launchevents.ReasonExecFailed, classifyStartError(fmt.Errorf("failed to start agent process %s: %w", agent.ID, err)))
	}

	telemetry.ObserveSupervisorBootDuration(p.statusNodeID(), "bwrap", time.Since(startBootTime))

	pid, pgid := cmd.Process.Pid, processGroupID(cmd.Process.Pid)
	if agent.started(pid, pgid) {
		// A stop or fence came while the sandbox started and found no PID to kill.
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = cmd.Wait()
		agent.ClearPID()
		return fmt.Errorf("agent %s not started: %w", agent.ID, ErrLaunchStopped)
	}
	recordAgentProcess(agent, guildID)
	agent.SetState(StateRunning)

	logger := slog.With("agent_id", agent.ID, "guild_id", guildID, "node_id", p.statusNodeID(), "supervisor", "bwrap")

	go drainAgentOutput(stdoutPipe, logger, slog.LevelInfo, "agent_stdout", agentlog.Default.Writer(agent.logKey(), agentlog.SourceStdout))
	go drainAgentOutput(stderrPipe, logger, slog.LevelError, "agent_stderr", agentlog.Default.Writer(agent.logKey(), agentlog.SourceStderr))

	_ = applyResourceLimits(cmd.Process.Pid, agentSpec)

	putLaunchStatus(ctx, p.statusStore, guildID, agent.ID, launchStatusOf(agent, StateRunning, p.statusNodeID(), pid))

	go p.monitorProcess(guildID, agent, agentSpec, cmd, bwrapArgs, env)

	return nil
}

func (p *BubblewrapSupervisor) monitorProcess(guildID string, agent *ManagedAgent, agentSpec *protocol.AgentSpec, cmd *exec.Cmd, bwrapArgs []string, env []string) {
	guildID = normalizeGuildID(guildID)
	ctx, lifecycleSpan := otel.Tracer("forge.supervisor").Start(context.Background(), "bwrap.lifecycle")
	defer lifecycleSpan.End()

	ticker := time.NewTicker(10 * time.Second)
	done := make(chan struct{})

	go func() {
		for {
			select {
			case <-ticker.C:
				if agent.GetState() == StateRunning {
					pid := agent.GetPID()
					if pid > 0 {
						if proc, err := process.NewProcess(int32(pid)); err == nil {
							if cpuPct, err := proc.CPUPercent(); err == nil {
								telemetry.SetAgentCPUCores(guildID, agent.ID, "local-node-bwrap", cpuPct)
							}
							if memInfo, err := proc.MemoryInfo(); err == nil {
								telemetry.SetAgentMemoryBytes(guildID, agent.ID, "local-node-bwrap", float64(memInfo.RSS))
							}
						}
					}
				}
			case <-done:
				ticker.Stop()
				return
			}
		}
	}()

	err := cmd.Wait()
	close(done)
	p.stopBridge(guildID, agent.ID)
	agent.ClearPID()

	agent.LastExitAt = time.Now()
	exitCode := "1"
	if err == nil {
		exitCode = "0"
	} else if exitErr, ok := err.(*exec.ExitError); ok {
		exitCode = fmt.Sprintf("%d", exitErr.ExitCode())
	}

	telemetry.AddAgentExitCode(guildID, agent.ID, "local-node-bwrap", exitCode)

	if agent.IsStopRequested() {
		if agent.GetState() == StateFenced {
			return // fenced: it stays listed as fenced and writes no status until its stop
		}
		agent.SetState(StateStopped)
		deleteLaunchStatus(ctx, p.statusStore, guildID, agent.ID, agent.GetLaunchID(), agent.GetGeneration())
		return
	}

	launchID := agent.GetLaunchID()
	result, _ := readLaunchResult(agent.WorkDir, launchID)
	if startup, terminal := terminalStartupFailure(result); terminal {
		reason := startup.Reason
		agent.setLastError(fmt.Errorf("agent startup failed: %s", reason))
		agent.Fail(reason, startup.Cause, fmt.Sprintf("agent startup failed (%s)", reason))
		removeLaunchFile(agent.LaunchFile)
		p.reporter().forLaunch(agent.Attempt, agent.Generation).failed(ctx, guildID, agent.ID, launchID, reason, startup.Cause, fmt.Sprintf("agent startup failed (%s), exit code %s", reason, exitCode), !result.Reported, nil)
		return
	}

	agent.SetState(StateRestarting)
	agent.setLastError(err)
	if agent.GetState() != StateRestarting {
		return // fenced or stopped meanwhile: it writes no status
	}

	putLaunchStatus(ctx, p.statusStore, guildID, agent.ID, launchStatusOf(agent, StateRestarting, p.statusNodeID(), 0))

	if shouldResetRestarts(ctx, p.msgBackend, guildID, agent.ID, launchID, agent.StartedAt) {
		agent.RestartCount = 0
	}

	agent.RestartCount++

	delay := ComputeBackoff(agent.RestartCount)
	if delay == 0 {
		agent.Fail(launchevents.ReasonCrashLoop, "", "agent kept exiting before it stayed up")
		removeLaunchFile(agent.LaunchFile)
		attempt := agent.RestartCount
		p.reporter().forLaunch(agent.Attempt, agent.Generation).failed(ctx, guildID, agent.ID, launchID, launchevents.ReasonCrashLoop, "", fmt.Sprintf("agent exited %d times before it stayed up; last exit code %s", attempt-1, exitCode), true, &attempt)
		return
	}
	if result != nil && result.Phase == string(launchevents.PhaseFailed) {
		reason := result.Reason
		if reason == "" {
			reason = launchevents.ReasonAgentInitFailed
		}
		p.reporter().retrying(ctx, guildID, agent.ID, launchID, reason, launchevents.ReadCauseOrNone(result.Cause), fmt.Sprintf("agent startup failed (%s); restarting", reason), agent.RestartCount, delay)
	}

	slog.Info("agent crashed, restarting", "agent_id", agent.ID, "delay", delay, "attempt", agent.RestartCount)

	select {
	case <-time.After(delay):
		if !agent.IsStopRequested() {
			if err := p.startProcess(ctx, guildID, agent, agentSpec, bwrapArgs, env); err != nil {
				if errors.Is(err, ErrLaunchStopped) {
					return // stopped or fenced while it restarted; the stop owns the rest
				}
				slog.Error("failed to restart bwrap-managed agent", "guild_id", guildID, "agent_id", agent.ID, "error", err)
				agent.Fail(LaunchFailureReason(err, launchevents.ReasonExecFailed), LaunchFailureCause(err), err.Error())
				removeLaunchFile(agent.LaunchFile)
				attempt := agent.RestartCount
				p.reporter().forLaunch(agent.Attempt, agent.Generation).failed(ctx, guildID, agent.ID, launchID, LaunchFailureReason(err, launchevents.ReasonExecFailed), LaunchFailureCause(err), err.Error(), true, &attempt)
			}
		}
	case <-agent.stopCh:
		if agent.GetState() == StateFenced {
			return // fenced: it stays listed as fenced and writes no status
		}
		agent.SetState(StateStopped)
		deleteLaunchStatus(ctx, p.statusStore, guildID, agent.ID, agent.GetLaunchID(), agent.GetGeneration())
	}
}

func (p *BubblewrapSupervisor) Stop(ctx context.Context, guildID, agentID string) error {
	key := scopedAgentKey(guildID, agentID)
	p.mu.RLock()
	agent, exists := p.agents[key]
	p.mu.RUnlock()

	if !exists {
		return fmt.Errorf("agent %s not managed in guild %s", agentID, normalizeGuildID(guildID))
	}

	agent.RequestStop()
	pid := agent.GetPID()

	if pid > 0 {
		pgid, err := syscall.Getpgid(pid)
		if err == nil {
			if killErr := syscall.Kill(-pgid, syscall.SIGTERM); killErr != nil && killErr != syscall.ESRCH {
				slog.Warn("failed to SIGTERM process group", "pid", pid, "pgid", pgid, "error", killErr)
			}
		} else {
			if killErr := syscall.Kill(pid, syscall.SIGTERM); killErr != nil && killErr != syscall.ESRCH {
				slog.Warn("failed to SIGTERM process", "pid", pid, "error", killErr)
			}
		}

		for i := 0; i < 50; i++ {
			if syscall.Kill(pid, 0) != nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}

		if syscall.Kill(pid, 0) == nil {
			if pgid > 0 {
				if killErr := syscall.Kill(-pgid, syscall.SIGKILL); killErr != nil && killErr != syscall.ESRCH {
					slog.Warn("failed to SIGKILL process group", "pid", pid, "pgid", pgid, "error", killErr)
				}
			} else {
				if killErr := syscall.Kill(pid, syscall.SIGKILL); killErr != nil && killErr != syscall.ESRCH {
					slog.Warn("failed to SIGKILL process", "pid", pid, "error", killErr)
				}
			}
		}
	}

	removeLaunchFile(agent.LaunchFile)
	// The stop is what ends a failed or fenced launch's listing.
	agent.MarkStopped()

	deleteLaunchStatus(ctx, p.statusStore, agent.GuildID, agent.ID, agent.GetLaunchID(), agent.GetGeneration())
	deleteLaunchStatus(ctx, p.statusStore, unknownGuildKey, agent.ID, agent.GetLaunchID(), agent.GetGeneration())

	return nil
}

// ManagedLaunch implements LaunchTracker.
func (p *BubblewrapSupervisor) ManagedLaunch(guildID, agentID string) (HeldLaunch, bool) {
	p.mu.RLock()
	agent, exists := p.agents[scopedAgentKey(normalizeGuildID(guildID), agentID)]
	p.mu.RUnlock()
	if !exists {
		return HeldLaunch{}, false
	}
	if state := agent.GetState(); !heldLaunchState(state) {
		return HeldLaunch{}, false
	}
	return HeldLaunch{LaunchID: agent.GetLaunchID(), Generation: agent.GetGeneration()}, true
}

func (p *BubblewrapSupervisor) Status(ctx context.Context, guildID, agentID string) (string, error) {
	key := scopedAgentKey(guildID, agentID)
	p.mu.RLock()
	agent, exists := p.agents[key]
	p.mu.RUnlock()

	if !exists {
		return "unknown", nil
	}
	return string(agent.GetState()), nil
}

func (p *BubblewrapSupervisor) GetPID(ctx context.Context, guildID, agentID string) (int, error) {
	key := scopedAgentKey(guildID, agentID)
	p.mu.RLock()
	agent, exists := p.agents[key]
	p.mu.RUnlock()

	if !exists {
		return 0, fmt.Errorf("agent %s not managed in guild %s", agentID, normalizeGuildID(guildID))
	}

	return agent.GetPID(), nil
}

func (p *BubblewrapSupervisor) StopAll(ctx context.Context) error {
	if p == nil {
		return nil
	}

	p.mu.RLock()
	agents := make([]*ManagedAgent, 0, len(p.agents))
	for _, agent := range p.agents {
		agents = append(agents, agent)
	}
	p.mu.RUnlock()

	var firstErr error
	for _, agent := range agents {
		if err := p.Stop(ctx, agent.GuildID, agent.ID); err != nil {
			slog.Warn("failed to stop agent", "guild_id", agent.GuildID, "agent_id", agent.ID, "error", err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}

	return firstErr
}

func (p *BubblewrapSupervisor) setBridge(guildID, agentID string, bridge *AgentMessagingBridge) {
	key := scopedAgentKey(guildID, agentID)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.bridges[key] = bridge
}

func (p *BubblewrapSupervisor) stopBridge(guildID, agentID string) {
	key := scopedAgentKey(guildID, agentID)
	p.mu.Lock()
	bridge := p.bridges[key]
	delete(p.bridges, key)
	p.mu.Unlock()
	if bridge != nil {
		bridge.Close()
	}
}

func containsString(ss []string, target string) bool {
	for _, s := range ss {
		if s == target {
			return true
		}
	}
	return false
}

func bubblewrapWritablePaths(homeDir string, env []string) []string {
	paths := []string{
		filepath.Join(homeDir, ".local", "share", "uv"),
		filepath.Join(homeDir, ".cache", "uv"),
		filepath.Join(homeDir, ".forge"),
	}

	envMap := make(map[string]string, len(env))
	for _, item := range env {
		key, value, ok := strings.Cut(item, "=")
		if ok {
			envMap[key] = value
		}
	}

	for _, key := range []string{"FORGE_UV_CACHE_DIR", "UV_CACHE_DIR", "XDG_CACHE_HOME", "XDG_DATA_HOME", "TMPDIR"} {
		value := strings.TrimSpace(envMap[key])
		if value == "" && key != "TMPDIR" {
			value = strings.TrimSpace(os.Getenv(key))
		}
		if value := filepath.Clean(value); filepath.IsAbs(value) && value != "/" && value != "." {
			paths = append(paths, value)
		}
	}

	seen := make(map[string]struct{}, len(paths))
	deduped := make([]string, 0, len(paths))
	for _, path := range paths {
		if _, exists := seen[path]; exists {
			continue
		}
		seen[path] = struct{}{}
		deduped = append(deduped, path)
	}

	return deduped
}

// ListManaged lists the launches this supervisor holds, for the node's inventory.
func (p *BubblewrapSupervisor) ListManaged() []ManagedLaunchInfo {
	return listManagedAgents(&p.mu, p.agents)
}

// Fence kills every launch without the stop grace; each stays listed as fenced until its stop.
func (p *BubblewrapSupervisor) Fence(_ context.Context) {
	fenceManagedAgents(&p.mu, p.agents, func(agent *ManagedAgent) { killProcessTree(agent, false) })
}
