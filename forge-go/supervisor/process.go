package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/shirou/gopsutil/v4/process"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"

	"github.com/rustic-ai/forge/forge-go/agentlog"
	"github.com/rustic-ai/forge/forge-go/filesystem"
	"github.com/rustic-ai/forge/forge-go/helper/envvars"
	"github.com/rustic-ai/forge/forge-go/infraevents"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/messaging"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/telemetry"
)

type ProcessSupervisor struct {
	mu                     sync.RWMutex
	agents                 map[string]*ManagedAgent
	bridges                map[string]*AgentMessagingBridge
	statusStore            AgentStatusStore
	msgBackend             messaging.Backend
	infraPublisher         *infraevents.Publisher
	launchPublisher        *launchevents.Publisher
	workDirBase            string
	dataDir                string
	launchFiles            launchFiles
	orgID                  string
	nodeID                 string
	defaultTransport       protocol.AgentTransportMode
	detachGroup            bool
	terminationGracePeriod time.Duration
	terminationKillWait    time.Duration
}

type ProcessSupervisorOption func(*ProcessSupervisor)

func WithWorkDirBase(dataDir string) ProcessSupervisorOption {
	return func(p *ProcessSupervisor) {
		p.workDirBase = resolveProcessWorkDirBase(dataDir)
		p.dataDir = dataDir
	}
}

// WithLaunchEventPublisher publishes the typed launch events of failures found after Launch
// returns (exits, restarts, crash loops).
func WithLaunchEventPublisher(pub *launchevents.Publisher) ProcessSupervisorOption {
	return func(p *ProcessSupervisor) {
		p.launchPublisher = pub
	}
}

// WithNodeID scopes this supervisor's launch files to the node that runs it.
func WithNodeID(nodeID string) ProcessSupervisorOption {
	return func(p *ProcessSupervisor) {
		p.nodeID = nodeID
	}
}

func WithOrganizationID(orgID string) ProcessSupervisorOption {
	return func(p *ProcessSupervisor) {
		if strings.TrimSpace(orgID) != "" {
			p.orgID = orgID
		}
	}
}

func WithAttachedProcessTree() ProcessSupervisorOption {
	return func(p *ProcessSupervisor) {
		p.detachGroup = false
	}
}

func withProcessTerminationTimeouts(gracePeriod, killWait time.Duration) ProcessSupervisorOption {
	return func(p *ProcessSupervisor) {
		p.terminationGracePeriod = gracePeriod
		p.terminationKillWait = killWait
	}
}

func WithDefaultAgentTransport(mode string) ProcessSupervisorOption {
	return func(p *ProcessSupervisor) {
		p.defaultTransport = protocol.NormalizeAgentTransportMode(mode)
	}
}

func WithMessagingBackend(b messaging.Backend) ProcessSupervisorOption {
	return func(p *ProcessSupervisor) {
		p.msgBackend = b
	}
}

func WithInfraEventPublisher(pub *infraevents.Publisher) ProcessSupervisorOption {
	return func(p *ProcessSupervisor) {
		p.infraPublisher = pub
	}
}

func NewProcessSupervisor(statusStore AgentStatusStore, opts ...ProcessSupervisorOption) *ProcessSupervisor {
	p := &ProcessSupervisor{
		agents:                 make(map[string]*ManagedAgent),
		bridges:                make(map[string]*AgentMessagingBridge),
		statusStore:            statusStore,
		workDirBase:            resolveProcessWorkDirBase(""),
		orgID:                  "default-org",
		defaultTransport:       protocol.AgentTransportDirect,
		detachGroup:            true,
		terminationGracePeriod: processTerminationGracePeriod,
		terminationKillWait:    processTerminationKillWait,
	}

	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	p.launchFiles = newLaunchFiles(p.dataDir, p.nodeID, p.orgID)

	return p
}

// statusNodeID is the node id this supervisor writes in statuses, launch events and metrics: the
// node that runs it, so the node's handler recognises its own launches. "local-node" is kept
// only for a supervisor built without one.
func (p *ProcessSupervisor) statusNodeID() string {
	if p.nodeID != "" {
		return p.nodeID
	}
	return "local-node"
}

func (p *ProcessSupervisor) reporter() launchReporter {
	return launchReporter{statusStore: p.statusStore, publisher: p.launchPublisher, nodeID: p.statusNodeID()}
}

func (p *ProcessSupervisor) Launch(ctx context.Context, guildID string, agentSpec *protocol.AgentSpec, reg *registry.Registry, launch envvars.AgentLaunch) error {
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
	agent.messagingProps = launch.MessagingProperties()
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

	env := launchEnvironment(launch, manifestPath, entry.Runtime == registry.RuntimeBinary)
	if err := p.startProcess(ctx, guildID, agent, agentSpec, runtimeCmd, env); err != nil {
		removeLaunchFile(agent.LaunchFile)
		if errors.Is(err, ErrLaunchStopped) {
			return err
		}
		_ = p.emitProcessEvent(ctx, guildID, agent.ID, "agent.process.failed", infraevents.SeverityError, "agent process failed before startup completed", nil, map[string]any{
			"error": err.Error(),
		})
		return err
	}
	return nil
}

// ensureLaunchID gives a launch without an id one, so its manifest and events have one.
func ensureLaunchID(launch envvars.AgentLaunch) envvars.AgentLaunch {
	if launch.LaunchID == "" {
		launch.LaunchID = launchevents.NewLaunchID()
	}
	if launch.Manifest.LaunchID == "" {
		launch.Manifest.LaunchID = launch.LaunchID
	}
	if launch.Manifest.SchemaVersion == 0 {
		launch.Manifest.SchemaVersion = envvars.ManifestSchemaVersion
	}
	return launch
}

func (p *ProcessSupervisor) startProcess(ctx context.Context, guildID string, agent *ManagedAgent, agentSpec *protocol.AgentSpec, runtimeCmd []string, env []string) error {
	ctx, span := otel.Tracer("forge.supervisor").Start(ctx, "supervisor.spawn")
	defer span.End()

	_ = p.emitProcessEvent(ctx, guildID, agent.ID, "agent.process.starting", infraevents.SeverityInfo, "agent process starting", nil, nil)

	if len(runtimeCmd) == 0 {
		_ = p.emitProcessEvent(ctx, guildID, agent.ID, "agent.process.start_failed", infraevents.SeverityError, "agent process start failed", nil, map[string]any{
			"reason": "empty_runtime_command",
		})
		return failLaunch(agent, launchevents.ReasonExecFailed, fmt.Errorf("runtimeCmd is empty"))
	}

	// A spawn/request context controls launch preparation, not the lifetime of
	// the resulting workload. The supervisor exclusively owns process shutdown;
	// tying the command to this context races automatic cancellation against
	// Stop/StopAll and sends duplicate signals to agents.
	cmd := exec.Command(runtimeCmd[0], runtimeCmd[1:]...)

	workDir, err := p.ensureAgentWorkDir(guildID, agent.ID)
	if err != nil {
		_ = p.emitProcessEvent(ctx, guildID, agent.ID, "agent.process.start_failed", infraevents.SeverityError, "agent process start failed", nil, map[string]any{
			"error":  err.Error(),
			"reason": "workdir_prepare_failed",
		})
		return failLaunch(agent, launchevents.ReasonInternalError, fileLaunchError(fmt.Errorf("failed to prepare working directory for agent %s: %w", agent.ID, err)))
	}

	cmd.Dir = workDir
	agent.WorkDir = workDir
	env = append([]string{}, env...)
	if transport := transportFromEnv(env, p.defaultTransport); transport == protocol.AgentTransportSupervisorZMQ {
		if p.msgBackend == nil {
			_ = p.emitProcessEvent(ctx, guildID, agent.ID, "agent.process.start_failed", infraevents.SeverityError, "agent process start failed", nil, map[string]any{
				"reason": "missing_messaging_backend",
			})
			return failLaunch(agent, launchevents.ReasonInternalError, misconfigured(fmt.Errorf("supervisor-zmq transport requires a messaging backend")))
		}

		bridge, err := NewAgentMessagingBridge(ctx, guildID, agent.ID, workDir, p.msgBackend)
		if err != nil {
			_ = p.emitProcessEvent(ctx, guildID, agent.ID, "agent.process.start_failed", infraevents.SeverityError, "agent process start failed", nil, map[string]any{
				"error":  err.Error(),
				"reason": "bridge_create_failed",
			})
			return failLaunch(agent, launchevents.ReasonInternalError, bridgeLaunchError(fmt.Errorf("failed to create agent messaging bridge: %w", err)))
		}

		env, err = applySupervisorTransportEnv(env, bridge, agent.messagingProps)
		if err != nil {
			bridge.Close()
			_ = p.emitProcessEvent(ctx, guildID, agent.ID, "agent.process.start_failed", infraevents.SeverityError, "agent process start failed", nil, map[string]any{
				"error":  err.Error(),
				"reason": "transport_env_config_failed",
			})
			return failLaunch(agent, launchevents.ReasonInternalError, misconfigured(fmt.Errorf("failed to configure supervisor transport env: %w", err)))
		}
		p.setBridge(guildID, agent.ID, bridge)
	}
	cmd.Env = agentProcessEnvironment(env)

	propagator := otel.GetTextMapPropagator()
	carrier := propagation.MapCarrier{}
	propagator.Inject(ctx, carrier)
	if tp, ok := carrier["traceparent"]; ok {
		cmd.Env = append(cmd.Env, fmt.Sprintf("TRACEPARENT=%s", tp))
	}

	cmd.Env = append(cmd.Env, processWorkDirEnv(workDir)...)

	if err := checkLaunchSize(cmd.Args, cmd.Env); err != nil {
		p.stopBridge(guildID, agent.ID)
		_ = p.emitProcessEvent(ctx, guildID, agent.ID, "agent.process.start_failed", infraevents.SeverityError, "agent process start failed", nil, map[string]any{
			"error":  err.Error(),
			"reason": string(launchevents.ReasonLaunchConfigTooLarge),
		})
		return failLaunch(agent, launchevents.ReasonLaunchConfigTooLarge, fmt.Errorf("agent %s not started: %w", agent.ID, err))
	}

	stdoutPipe, _ := cmd.StdoutPipe()
	stderrPipe, _ := cmd.StderrPipe()

	configureCommandForProcessGroup(cmd, p.detachGroup)

	if agent.IsStopRequested() {
		p.stopBridge(guildID, agent.ID)
		return fmt.Errorf("agent %s not started: %w", agent.ID, ErrLaunchStopped)
	}
	beforeExec(ctx)
	startBootTime := time.Now()
	if err := cmd.Start(); err != nil {
		p.stopBridge(guildID, agent.ID)
		_ = p.emitProcessEvent(ctx, guildID, agent.ID, "agent.process.start_failed", infraevents.SeverityError, "agent process start failed", nil, map[string]any{
			"error":  err.Error(),
			"reason": "cmd_start_failed",
		})
		return failLaunch(agent, launchevents.ReasonExecFailed, classifyStartError(fmt.Errorf("failed to start agent process %s: %w", agent.ID, err)))
	}

	telemetry.ObserveSupervisorBootDuration(p.statusNodeID(), "process", time.Since(startBootTime))

	pid, pgid := cmd.Process.Pid, processGroupID(cmd.Process.Pid)
	if agent.started(pid, pgid) {
		// A stop or fence came while the process started and found no PID to kill.
		p.stopBridge(guildID, agent.ID)
		_ = terminateProcessTreeWithTimeout(pid, pgid, p.detachGroup, 0, fenceKillWait)
		_ = cmd.Wait()
		agent.ClearPID()
		return fmt.Errorf("agent %s not started: %w", agent.ID, ErrLaunchStopped)
	}
	recordAgentProcess(agent, guildID)
	agent.SetState(StateRunning)
	_ = p.emitProcessEvent(ctx, guildID, agent.ID, "agent.process.started", infraevents.SeverityInfo, "agent process started", nil, map[string]any{
		"pid": cmd.Process.Pid,
	})

	logger := slog.With("agent_id", agent.ID, "guild_id", guildID, "node_id", p.statusNodeID())

	go drainAgentOutput(stdoutPipe, logger, slog.LevelInfo, "agent_stdout", agentlog.Default.Writer(agent.logKey(), agentlog.SourceStdout))
	go drainAgentOutput(stderrPipe, logger, slog.LevelError, "agent_stderr", agentlog.Default.Writer(agent.logKey(), agentlog.SourceStderr))

	_ = applyResourceLimits(cmd.Process.Pid, agentSpec)

	putLaunchStatus(ctx, p.statusStore, guildID, agent.ID, launchStatusOf(agent, StateRunning, p.statusNodeID(), pid))

	go p.monitorProcess(guildID, agent, agentSpec, cmd, runtimeCmd, env)

	return nil
}

func (p *ProcessSupervisor) ensureAgentWorkDir(guildID, agentID string) (string, error) {
	workDir := p.resolveAgentWorkDir(guildID, agentID)
	tmpDir := filepath.Join(workDir, "tmp")
	cacheDir := filepath.Join(workDir, ".cache")
	dataDir := filepath.Join(workDir, ".local", "share")

	for _, dir := range []string{workDir, tmpDir, cacheDir, dataDir} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return "", err
		}
	}

	return workDir, nil
}

func (p *ProcessSupervisor) resolveAgentWorkDir(guildID, agentID string) string {
	resolver := filesystem.NewFileSystemResolver(p.workDirBase)
	return resolver.ResolvePath(
		sanitizePathComponent(p.orgID),
		sanitizePathComponent(guildID),
		sanitizePathComponent(agentID),
	)
}

func processWorkDirEnv(workDir string) []string {
	tmpDir := filepath.Join(workDir, "tmp")
	cacheDir := filepath.Join(workDir, ".cache")
	dataDir := filepath.Join(workDir, ".local", "share")

	return []string{
		"FORGE_AGENT_WORKDIR=" + workDir,
		"HOME=" + workDir,
		"USERPROFILE=" + workDir,
		"TMPDIR=" + tmpDir,
		"TMP=" + tmpDir,
		"TEMP=" + tmpDir,
		"XDG_CACHE_HOME=" + cacheDir,
		"XDG_DATA_HOME=" + dataDir,
	}
}

func resolveProcessWorkDirBase(dataDir string) string {
	return filepath.Join(resolveDataRoot(dataDir), "agents")
}

func sanitizePathComponent(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "unknown"
	}

	var b strings.Builder
	for _, r := range value {
		switch {
		case unicode.IsLetter(r), unicode.IsDigit(r):
			b.WriteRune(r)
		case strings.ContainsRune("._-#@=", r):
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}

	sanitized := strings.Trim(b.String(), " ._")
	if sanitized == "" || sanitized == "." || sanitized == ".." {
		return "unknown"
	}

	return sanitized
}

func (p *ProcessSupervisor) monitorProcess(guildID string, agent *ManagedAgent, agentSpec *protocol.AgentSpec, cmd *exec.Cmd, runtimeCmd []string, env []string) {
	guildID = normalizeGuildID(guildID)
	ctx, lifecycleSpan := otel.Tracer("forge.supervisor").Start(context.Background(), "agent.lifecycle")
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
								telemetry.SetAgentCPUCores(guildID, agent.ID, p.statusNodeID(), cpuPct)
							}
							if memInfo, err := proc.MemoryInfo(); err == nil {
								telemetry.SetAgentMemoryBytes(guildID, agent.ID, p.statusNodeID(), float64(memInfo.RSS))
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

	telemetry.AddAgentExitCode(guildID, agent.ID, p.statusNodeID(), exitCode)

	if agent.IsStopRequested() {
		// Stop owns the terminal transition. The launcher can exit before a
		// descendant, so the process group must be drained before the agent is
		// reported as stopped.
		return
	}

	processGroupID := agent.GetProcessGroupID()
	if processGroupID > 0 {
		if cleanupErr := terminateProcessTreeWithTimeout(
			0,
			processGroupID,
			p.detachGroup,
			p.terminationGracePeriod,
			p.terminationKillWait,
		); cleanupErr != nil {
			agent.setLastError(cleanupErr)
			agent.Fail(launchevents.ReasonInternalError, "", cleanupErr.Error())
			_ = p.emitProcessEvent(ctx, guildID, agent.ID, "agent.process.failed", infraevents.SeverityError, "agent process tree survived launcher exit", nil, map[string]any{
				"error":            cleanupErr.Error(),
				"process_group_id": processGroupID,
			})
			return
		}
		agent.ClearProcessGroupID()
	}

	_ = p.emitProcessEvent(ctx, guildID, agent.ID, "agent.process.exited", infraevents.SeverityWarn, "agent process exited", nil, map[string]any{
		"exit_code":      exitCode,
		"stop_requested": false,
	})

	launchID := agent.GetLaunchID()
	result, _ := readLaunchResult(agent.WorkDir, launchID)
	if startup, terminal := terminalStartupFailure(result); terminal {
		reason := startup.Reason
		// The runner found a failure no restart clears (a bad spec, a missing class or
		// credential): stop here and report it, unless the agent already did.
		agent.setLastError(fmt.Errorf("agent startup failed: %s", reason))
		agent.Fail(reason, startup.Cause, fmt.Sprintf("agent startup failed (%s)", reason))
		removeLaunchFile(agent.LaunchFile)
		_ = p.emitProcessEvent(ctx, guildID, agent.ID, "agent.process.failed", infraevents.SeverityError, "agent process failed during startup", nil, map[string]any{
			"exit_code": exitCode,
			"reason":    string(reason),
		})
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
		_ = p.emitProcessEvent(ctx, guildID, agent.ID, "agent.process.failed", infraevents.SeverityError, "agent process failed after retry exhaustion", &agent.RestartCount, map[string]any{
			"exit_code": exitCode,
		})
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
	_ = p.emitProcessEvent(ctx, guildID, agent.ID, "agent.process.restarting", infraevents.SeverityWarn, "agent process restarting after unexpected exit", &agent.RestartCount, map[string]any{
		"delay_ms":  delay.Milliseconds(),
		"exit_code": exitCode,
	})

	select {
	case <-time.After(delay):
		if !agent.IsStopRequested() {
			if err := p.startProcess(ctx, guildID, agent, agentSpec, runtimeCmd, env); err != nil {
				if errors.Is(err, ErrLaunchStopped) {
					return // stopped or fenced while it restarted; the stop owns the rest
				}
				slog.Error("failed to restart process-managed agent", "guild_id", guildID, "agent_id", agent.ID, "error", err)
				agent.Fail(LaunchFailureReason(err, launchevents.ReasonExecFailed), LaunchFailureCause(err), err.Error())
				removeLaunchFile(agent.LaunchFile)
				_ = p.emitProcessEvent(ctx, guildID, agent.ID, "agent.process.failed", infraevents.SeverityError, "agent process failed during restart", &agent.RestartCount, map[string]any{
					"error": err.Error(),
				})
				attempt := agent.RestartCount
				p.reporter().forLaunch(agent.Attempt, agent.Generation).failed(ctx, guildID, agent.ID, launchID, LaunchFailureReason(err, launchevents.ReasonExecFailed), LaunchFailureCause(err), err.Error(), true, &attempt)
			}
		}
	case <-agent.stopCh:
		if agent.GetState() == StateFenced {
			return // fenced: it stays listed as fenced and writes no status
		}
		agent.SetState(StateStopped)
		_ = p.emitProcessEvent(ctx, guildID, agent.ID, "agent.process.stopped", infraevents.SeverityInfo, "agent process stopped", nil, map[string]any{
			"exit_code": exitCode,
		})
		deleteLaunchStatus(ctx, p.statusStore, guildID, agent.ID, agent.GetLaunchID(), agent.GetGeneration())
	}
}

func (p *ProcessSupervisor) Stop(ctx context.Context, guildID, agentID string) error {
	key := scopedAgentKey(guildID, agentID)
	p.mu.RLock()
	agent, exists := p.agents[key]
	p.mu.RUnlock()

	if !exists {
		return fmt.Errorf("agent %s not managed in guild %s", agentID, normalizeGuildID(guildID))
	}

	agent.RequestStop()
	pid := agent.GetPID()
	processGroupID := agent.GetProcessGroupID()
	startedAt := time.Now()
	slog.Info("stopping owned agent process tree",
		"guild_id", normalizeGuildID(guildID),
		"agent_id", agentID,
		"pid", pid,
		"process_group_id", processGroupID,
	)

	if pid > 0 || processGroupID > 0 {
		if err := terminateProcessTreeWithTimeout(
			pid,
			processGroupID,
			p.detachGroup,
			p.terminationGracePeriod,
			p.terminationKillWait,
		); err != nil {
			slog.Error("owned agent process tree shutdown failed",
				"guild_id", normalizeGuildID(guildID),
				"agent_id", agentID,
				"pid", pid,
				"process_group_id", processGroupID,
				"duration", time.Since(startedAt),
				"error", err,
			)
			return err
		}
		if err := waitForAgentExit(ctx, agent, pid); err != nil {
			return err
		}
	}
	agent.ClearProcessGroupID()
	agent.MarkStopped()
	_ = p.emitProcessEvent(ctx, guildID, agent.ID, "agent.process.stopped", infraevents.SeverityInfo, "agent process stopped", nil, nil)

	removeLaunchFile(agent.LaunchFile)

	deleteLaunchStatus(ctx, p.statusStore, agent.GuildID, agent.ID, agent.GetLaunchID(), agent.GetGeneration())
	deleteLaunchStatus(ctx, p.statusStore, unknownGuildKey, agent.ID, agent.GetLaunchID(), agent.GetGeneration())
	slog.Info("owned agent process tree stopped",
		"guild_id", normalizeGuildID(guildID),
		"agent_id", agentID,
		"pid", pid,
		"process_group_id", processGroupID,
		"duration", time.Since(startedAt),
	)

	return nil
}

func waitForAgentExit(ctx context.Context, agent *ManagedAgent, pid int) error {
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		if pid <= 0 || !processExists(pid) || agent.GetPID() == 0 {
			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("timed out waiting for agent process %d to exit", pid)
		case <-ticker.C:
		}
	}
}

// ManagedLaunch implements LaunchTracker.
func (p *ProcessSupervisor) ManagedLaunch(guildID, agentID string) (HeldLaunch, bool) {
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

func (p *ProcessSupervisor) Status(ctx context.Context, guildID, agentID string) (string, error) {
	key := scopedAgentKey(guildID, agentID)
	p.mu.RLock()
	agent, exists := p.agents[key]
	p.mu.RUnlock()

	if !exists {
		return "unknown", nil
	}
	return string(agent.GetState()), nil
}

func (p *ProcessSupervisor) GetPID(ctx context.Context, guildID, agentID string) (int, error) {
	key := scopedAgentKey(guildID, agentID)
	p.mu.RLock()
	agent, exists := p.agents[key]
	p.mu.RUnlock()

	if !exists {
		return 0, fmt.Errorf("agent %s not managed in guild %s", agentID, normalizeGuildID(guildID))
	}

	return agent.GetPID(), nil
}

// GetLaunchPID returns the PID captured at the agent's most recent launch, which
// stays valid even after a short-lived process exits (unlike GetPID, which is
// cleared on exit).
func (p *ProcessSupervisor) GetLaunchPID(ctx context.Context, guildID, agentID string) (int, error) {
	key := scopedAgentKey(guildID, agentID)
	p.mu.RLock()
	agent, exists := p.agents[key]
	p.mu.RUnlock()

	if !exists {
		return 0, fmt.Errorf("agent %s not managed in guild %s", agentID, normalizeGuildID(guildID))
	}

	return agent.GetLaunchPID(), nil
}

func (p *ProcessSupervisor) StopAll(ctx context.Context) error {
	p.mu.RLock()
	agents := make([]*ManagedAgent, 0, len(p.agents))
	for _, agent := range p.agents {
		agents = append(agents, agent)
	}
	p.mu.RUnlock()

	errCh := make(chan error, len(agents))
	var wg sync.WaitGroup
	for _, agent := range agents {
		agent := agent
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := p.Stop(ctx, agent.GuildID, agent.ID); err != nil {
				slog.Warn("failed to stop agent", "guild_id", agent.GuildID, "agent_id", agent.ID, "error", err)
				errCh <- err
			}
		}()
	}
	wg.Wait()
	close(errCh)

	var errs []error
	for err := range errCh {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (p *ProcessSupervisor) setBridge(guildID, agentID string, bridge *AgentMessagingBridge) {
	key := scopedAgentKey(guildID, agentID)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.bridges[key] = bridge
}

func (p *ProcessSupervisor) stopBridge(guildID, agentID string) {
	key := scopedAgentKey(guildID, agentID)

	p.mu.Lock()
	bridge := p.bridges[key]
	delete(p.bridges, key)
	p.mu.Unlock()

	if bridge != nil {
		bridge.Close()
	}
}

func transportFromEnv(env []string, defaultTransport protocol.AgentTransportMode) protocol.AgentTransportMode {
	for _, entry := range env {
		if value, ok := strings.CutPrefix(entry, protocol.EnvForgeAgentTransport+"="); ok {
			return protocol.NormalizeAgentTransportMode(value)
		}
	}
	return defaultTransport
}

// applySupervisorTransportEnv points the agent at its supervisor-zmq bridge. The client set in
// the environment replaces the manifest's as a whole, so it carries the launch's other client
// properties (organization_id) along, from the environment or, failing that, launchProps.
func applySupervisorTransportEnv(env []string, bridge *AgentMessagingBridge, launchProps map[string]interface{}) ([]string, error) {
	configJSON, err := json.Marshal(map[string]interface{}{
		"endpoint": bridge.Endpoint(),
	})
	if err != nil {
		return nil, err
	}

	clientProps := map[string]interface{}{}
	if raw := lookupEnvValue(env, "FORGE_CLIENT_PROPERTIES_JSON"); raw != "" {
		_ = json.Unmarshal([]byte(raw), &clientProps)
	} else {
		for k, v := range launchProps {
			clientProps[k] = v
		}
	}
	clientProps["backend_config"] = map[string]interface{}{
		"endpoint": bridge.Endpoint(),
	}

	clientPropsJSON, err := json.Marshal(clientProps)
	if err != nil {
		return nil, err
	}

	env = upsertEnv(env, protocol.EnvForgeAgentTransport, string(protocol.AgentTransportSupervisorZMQ))
	env = upsertEnv(env, "FORGE_CLIENT_MODULE", protocol.SupervisorZMQBackendModule)
	env = upsertEnv(env, "FORGE_CLIENT_TYPE", protocol.SupervisorZMQBackendClass)
	env = upsertEnv(env, "FORGE_CLIENT_PROPERTIES_JSON", string(clientPropsJSON))
	env = upsertEnv(env, protocol.EnvForgeSupervisorZMQEndpoint, bridge.Endpoint())
	env = upsertEnv(env, protocol.EnvForgeSupervisorZMQConfigJSON, string(configJSON))

	return env, nil
}

func upsertEnv(env []string, key, value string) []string {
	prefix := key + "="
	updated := make([]string, 0, len(env)+1)
	replaced := false
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			if !replaced {
				updated = append(updated, prefix+value)
				replaced = true
			}
			continue
		}
		updated = append(updated, entry)
	}
	if !replaced {
		updated = append(updated, prefix+value)
	}
	return updated
}

func lookupEnvValue(env []string, key string) string {
	prefix := key + "="
	for i := len(env) - 1; i >= 0; i-- {
		if strings.HasPrefix(env[i], prefix) {
			return strings.TrimPrefix(env[i], prefix)
		}
	}
	return ""
}

func (p *ProcessSupervisor) emitProcessEvent(ctx context.Context, guildID, agentID, kind, severity, message string, attempt *int, detail map[string]any) error {
	return p.infraPublisher.Emit(ctx, infraevents.EmitParams{
		Kind:            kind,
		Severity:        severity,
		GuildID:         guildID,
		AgentID:         agentID,
		OrganizationID:  p.orgID,
		SourceComponent: "forge-go.supervisor.process",
		Attempt:         attempt,
		Message:         message,
		Detail:          detail,
	})
}

// ListManaged lists the launches this supervisor holds, for the node's inventory.
func (p *ProcessSupervisor) ListManaged() []ManagedLaunchInfo {
	return listManagedAgents(&p.mu, p.agents)
}

// Fence kills every launch without the stop grace; each stays listed as fenced until its stop.
func (p *ProcessSupervisor) Fence(_ context.Context) {
	fenceManagedAgents(&p.mu, p.agents, func(agent *ManagedAgent) { killProcessTree(agent, p.detachGroup) })
}
