package supervisor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/rustic-ai/forge/forge-go/helper/envvars"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/messaging"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/telemetry"
)

type DockerAgent struct {
	ID           string
	GuildID      string
	ContainerID  string
	State        AgentState
	RestartCount int
	StartedAt    time.Time
	LastExitAt   time.Time
	LastError    error
	// LaunchID is the launch this agent runs; LaunchFile its manifest on the host and
	// WorkDir the host directory bound as its working directory.
	LaunchID   string
	LaunchFile string
	WorkDir    string
	// Attempt is the placement attempt of the launch, recorded in the statuses it reports.
	Attempt  int
	stopCh   chan struct{}
	stopOnce sync.Once
}

func (a *DockerAgent) RequestStop() {
	a.stopOnce.Do(func() { close(a.stopCh) })
}

func (a *DockerAgent) IsStopRequested() bool {
	select {
	case <-a.stopCh:
		return true
	default:
		return false
	}
}

type DockerSupervisor struct {
	cli              *client.Client
	statusStore      AgentStatusStore
	managed          map[string]*DockerAgent
	bridges          map[string]*AgentMessagingBridge
	mu               sync.RWMutex
	msgBackend       messaging.Backend
	defaultTransport protocol.AgentTransportMode
	zmqBridgeMode    BridgeTransportMode
	launchPublisher  *launchevents.Publisher
	dataDir          string
	orgID            string
	nodeID           string
	launchFiles      launchFiles
}

const (
	// containerLaunchDir holds the launch manifest inside a container, bound read-only.
	containerLaunchDir = "/forge/launch"
	// containerWorkDir is the agent's working directory inside a container, bound writable
	// from the host so the supervisor reads the runner's launch result.
	containerWorkDir = "/forge/work"

	containerUVCacheDir         = "/tmp/forge-uv-cache"
	containerUVPythonInstallDir = "/tmp/forge-python"
)

func remapUVRuntimePathsForContainer(env []string) ([]string, string) {
	var hostUVCacheDir string
	for i, value := range env {
		switch {
		case strings.HasPrefix(value, "UV_CACHE_DIR="):
			hostUVCacheDir = strings.TrimPrefix(value, "UV_CACHE_DIR=")
			env[i] = "UV_CACHE_DIR=" + containerUVCacheDir
		case strings.HasPrefix(value, "UV_PYTHON_INSTALL_DIR="):
			env[i] = "UV_PYTHON_INSTALL_DIR=" + containerUVPythonInstallDir
		}
	}
	return env, hostUVCacheDir
}

// DockerSupervisorOption configures a DockerSupervisor.
type DockerSupervisorOption func(*DockerSupervisor)

// WithDockerDefaultTransport sets the default agent transport mode.
func WithDockerDefaultTransport(mode string) DockerSupervisorOption {
	return func(d *DockerSupervisor) {
		d.defaultTransport = protocol.NormalizeAgentTransportMode(mode)
	}
}

// WithDockerMessagingBackend sets the messaging backend used for ZMQ bridges.
func WithDockerMessagingBackend(backend messaging.Backend) DockerSupervisorOption {
	return func(d *DockerSupervisor) {
		d.msgBackend = backend
	}
}

// WithDockerZMQBridgeMode sets whether ZMQ bridges use IPC or TCP.
func WithDockerZMQBridgeMode(mode BridgeTransportMode) DockerSupervisorOption {
	return func(d *DockerSupervisor) {
		d.zmqBridgeMode = mode
	}
}

// WithDockerDataDir sets the node's data directory, which holds launch manifests and agents'
// working directories.
func WithDockerDataDir(dataDir string) DockerSupervisorOption {
	return func(d *DockerSupervisor) {
		d.dataDir = dataDir
	}
}

// WithDockerNodeID scopes this supervisor's launch files to the node that runs it.
func WithDockerNodeID(nodeID string) DockerSupervisorOption {
	return func(d *DockerSupervisor) {
		d.nodeID = nodeID
	}
}

// WithDockerOrganizationID sets the organization whose agents this supervisor runs.
func WithDockerOrganizationID(orgID string) DockerSupervisorOption {
	return func(d *DockerSupervisor) {
		if strings.TrimSpace(orgID) != "" {
			d.orgID = orgID
		}
	}
}

// WithDockerLaunchEventPublisher publishes the typed launch events of failures found after
// Launch returns.
func WithDockerLaunchEventPublisher(pub *launchevents.Publisher) DockerSupervisorOption {
	return func(d *DockerSupervisor) {
		d.launchPublisher = pub
	}
}

func NewDockerSupervisor(statusStore AgentStatusStore, opts ...DockerSupervisorOption) (*DockerSupervisor, error) {
	cli, err := client.New(client.FromEnv, client.WithAPIVersion("1.44"))
	if err != nil {
		return nil, fmt.Errorf("failed to create docker client: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if _, err := cli.Ping(ctx, client.PingOptions{}); err != nil {
		return nil, fmt.Errorf("docker daemon is unreachable: %w", err)
	}

	d := &DockerSupervisor{
		cli:              cli,
		statusStore:      statusStore,
		managed:          make(map[string]*DockerAgent),
		bridges:          make(map[string]*AgentMessagingBridge),
		defaultTransport: protocol.AgentTransportDirect,
		zmqBridgeMode:    BridgeTransportIPC,
		orgID:            "default-org",
	}
	for _, opt := range opts {
		if opt != nil {
			opt(d)
		}
	}
	d.launchFiles = newLaunchFiles(d.dataDir, d.nodeID, d.orgID)
	return d, nil
}

func (d *DockerSupervisor) reporter() launchReporter {
	return launchReporter{statusStore: d.statusStore, publisher: d.launchPublisher, nodeID: "local-docker"}
}

func (d *DockerSupervisor) failLaunch(agent *DockerAgent, err error) {
	d.mu.Lock()
	agent.State = StateFailed
	agent.LastError = err
	d.mu.Unlock()
	removeLaunchFile(agent.LaunchFile)
}

// endStoppedLaunch ends a launch that a stop overtook before its container ran.
func (d *DockerSupervisor) endStoppedLaunch(agent *DockerAgent) {
	d.mu.Lock()
	agent.State = StateStopped
	d.mu.Unlock()
	removeLaunchFile(agent.LaunchFile)
}

// checkLaunchFileForBind refuses a manifest path that is not a regular file. Binding a missing
// path would make Docker create a root-owned directory in its place.
func checkLaunchFileForBind(path string) error {
	if path == "" {
		return nil
	}
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("launch manifest %s is missing: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("launch manifest %s is not a regular file", path)
	}
	return nil
}

func containerManifestPath(launchID string) string {
	return containerLaunchDir + "/launch-" + sanitizePathComponent(launchID) + ".json"
}

// ensureAgentWorkDir creates the host directory bound as the agent's working directory.
func (d *DockerSupervisor) ensureAgentWorkDir(guildID, agentID string) (string, error) {
	workDir := filepath.Join(resolveProcessWorkDirBase(d.dataDir), sanitizePathComponent(d.orgID), sanitizePathComponent(guildID), sanitizePathComponent(agentID))
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return "", err
	}
	return workDir, nil
}

// applyLaunchMounts binds the launch manifest read-only and the agent's working directory
// writable. Agents run by Forge's runner start in that directory, where the runner writes its
// launch result; a custom image keeps its own working directory.
func applyLaunchMounts(containerCfg *container.Config, hostCfg *container.HostConfig, entry *registry.AgentRegistryEntry, agent *DockerAgent) {
	if agent.LaunchFile != "" {
		hostCfg.Binds = append(hostCfg.Binds, fmt.Sprintf("%s:%s:ro,z", agent.LaunchFile, containerManifestPath(agent.LaunchID)))
	}
	if agent.WorkDir != "" {
		hostCfg.Binds = append(hostCfg.Binds, fmt.Sprintf("%s:%s:rw,z", agent.WorkDir, containerWorkDir))
		containerCfg.Env = append(containerCfg.Env, "FORGE_AGENT_WORKDIR="+containerWorkDir)
		if entry.Runtime != registry.RuntimeDocker {
			containerCfg.WorkingDir = containerWorkDir
		}
	}
}

func (d *DockerSupervisor) Available() bool {
	if d.cli == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := d.cli.Ping(ctx, client.PingOptions{})
	return err == nil
}

func (d *DockerSupervisor) ensureImage(ctx context.Context, imageRef string) error {
	_, err := d.cli.ImageInspect(ctx, imageRef)
	if err == nil {
		return nil
	}

	out, err := d.cli.ImagePull(ctx, imageRef, client.ImagePullOptions{})
	if err != nil {
		return fmt.Errorf("failed to pull image %s: %w", imageRef, err)
	}
	defer func() { _ = out.Close() }()

	_, _ = io.Copy(io.Discard, out)
	return nil
}

func BuildContainerConfig(agentSpec *protocol.AgentSpec, entry *registry.AgentRegistryEntry,
	guildID string, imageRef string, cmd []string, env []string) (*container.Config, *container.HostConfig) {

	containerCfg := &container.Config{
		Image:      imageRef,
		Env:        append(env, "HOME=/tmp"),
		Entrypoint: []string{},
		WorkingDir: "/",
	}

	if currentUser, err := user.Current(); err == nil {
		containerCfg.User = fmt.Sprintf("%s:%s", currentUser.Uid, currentUser.Gid)
	}

	if len(cmd) > 0 {
		containerCfg.Cmd = cmd
	}
	containerCfg.Labels = map[string]string{
		"ai.forge.agent": agentSpec.ID,
		"ai.forge.guild": guildID,
	}

	hostCfg := &container.HostConfig{}

	if len(entry.Network) == 0 || (len(entry.Network) == 1 && entry.Network[0] == "none") {
		hostCfg.NetworkMode = "none"
	} else if len(entry.Network) == 1 && entry.Network[0] == "host" {
		hostCfg.NetworkMode = "host"
	} else {
		hostCfg.NetworkMode = "bridge"
	}

	if agentSpec.Resources.NumCPUs != nil && *agentSpec.Resources.NumCPUs > 0 {
		hostCfg.NanoCPUs = int64(*agentSpec.Resources.NumCPUs * 1e9)
	}

	var binds []string
	for _, fs := range entry.Filesystem {
		mode := "ro"
		if fs.Mode == "rw" {
			mode = "rw"
		}
		binds = append(binds, fmt.Sprintf("%s:%s:%s,z", fs.Path, fs.Path, mode))
	}
	hostCfg.Binds = binds

	return containerCfg, hostCfg
}

func (d *DockerSupervisor) Launch(ctx context.Context, guildID string, agentSpec *protocol.AgentSpec, reg *registry.Registry, launch envvars.AgentLaunch) error {
	guildID = normalizeGuildID(guildID)
	launch = ensureLaunchID(launch)
	key := scopedAgentKey(guildID, agentSpec.ID)
	d.mu.Lock()
	if existing, exists := d.managed[key]; exists {
		if existing.State != StateStopped && existing.State != StateFailed {
			d.mu.Unlock()
			return &AlreadyManagedError{GuildID: guildID, AgentID: agentSpec.ID, LaunchID: existing.LaunchID}
		}
		delete(d.managed, key)
	}
	agent := &DockerAgent{
		ID:       agentSpec.ID,
		GuildID:  guildID,
		State:    StateStarting,
		LaunchID: launch.LaunchID,
		Attempt:  launch.Attempt,
		stopCh:   make(chan struct{}),
	}
	d.managed[key] = agent
	manifestPath, err := d.launchFiles.write(guildID, agentSpec.ID, launch)
	if err != nil {
		agent.State = StateFailed
		agent.LastError = err
		d.mu.Unlock()
		return newLaunchError(launchevents.ReasonInternalError, fmt.Errorf("failed to write launch manifest for agent %s: %w", agentSpec.ID, err))
	}
	agent.LaunchFile = manifestPath
	d.mu.Unlock()

	entry, err := reg.LookupFor(agentSpec.ClassName, agentSpec.App())
	if err != nil {
		d.failLaunch(agent, err)
		return newLaunchError(launchevents.ReasonAgentClassNotFound, err)
	}

	imageRef := entry.Image
	if imageRef == "" {
		imageRef = "ghcr.io/astral-sh/uv:python3.13-bookworm-slim"
	}

	if err := d.ensureImage(ctx, imageRef); err != nil {
		d.failLaunch(agent, err)
		return newLaunchError(launchevents.ReasonImageUnavailable, fmt.Errorf("failed to resolve container image: %w", err))
	}

	workDir, err := d.ensureAgentWorkDir(guildID, agentSpec.ID)
	if err != nil {
		d.failLaunch(agent, err)
		return newLaunchError(launchevents.ReasonInternalError, fmt.Errorf("failed to prepare working directory for agent %s: %w", agentSpec.ID, err))
	}
	agent.WorkDir = workDir

	manifestInContainer := ""
	if agent.LaunchFile != "" {
		manifestInContainer = containerManifestPath(launch.LaunchID)
	}
	env := launchEnvironment(launch, manifestInContainer, entry.Runtime == registry.RuntimeDocker)
	env = append(env, "UV_PROJECT_ENVIRONMENT=/tmp/.venv")

	// Host UV paths are not necessarily valid inside the container. Preserve the
	// package cache through a bind mount, but keep managed Python installations
	// container-local because host and container platforms may differ.
	env, uvCacheDir := remapUVRuntimePathsForContainer(env)

	var cmd []string
	if entry.Runtime == registry.RuntimeDocker {
		if entry.Executable != "" {
			cmd = append(cmd, entry.Executable)
		}
		cmd = append(cmd, entry.Args...)
	} else {
		resolved, err := resolveContainerCommand(entry, agentSpec)
		if err != nil {
			d.failLaunch(agent, err)
			return newLaunchError(launchevents.ReasonDependencyInstall, err)
		}
		cmd = resolved
	}

	if len(cmd) > 0 {
		base := filepath.Base(cmd[0])
		if base == "uvx" || base == "uvx.exe" {
			cmd = append([]string{"uv", "tool", "run"}, cmd[1:]...)
		}
	}

	// Create ZMQ bridge when transport requires it.
	var bridge *AgentMessagingBridge
	transport := transportFromEnv(env, d.defaultTransport)
	if transport == protocol.AgentTransportSupervisorZMQ {
		if d.msgBackend == nil {
			err := fmt.Errorf("supervisor-zmq transport requires a messaging backend")
			d.failLaunch(agent, err)
			return newLaunchError(launchevents.ReasonInternalError, err)
		}

		var bridgeErr error
		bridge, bridgeErr = NewAgentMessagingBridgeWithMode(ctx, guildID, agentSpec.ID, "", d.msgBackend, d.zmqBridgeMode)
		if bridgeErr != nil {
			d.failLaunch(agent, bridgeErr)
			return newLaunchError(launchevents.ReasonInternalError, fmt.Errorf("failed to create agent messaging bridge: %w", bridgeErr))
		}

		env, err = applySupervisorTransportEnv(env, bridge, launch.MessagingProperties())
		if err != nil {
			bridge.Close()
			d.failLaunch(agent, err)
			return newLaunchError(launchevents.ReasonInternalError, fmt.Errorf("failed to configure supervisor transport env: %w", err))
		}
	}

	containerCfg, hostCfg := BuildContainerConfig(agentSpec, entry, guildID, imageRef, cmd, env)

	// Mount the UV cache directory so repeated runs reuse cached packages.
	if uvCacheDir != "" {
		if err := os.MkdirAll(uvCacheDir, 0o755); err == nil {
			hostCacheDir := uvCacheDir
			if resolved, resolveErr := filepath.EvalSymlinks(uvCacheDir); resolveErr == nil {
				hostCacheDir = resolved
			}
			hostCfg.Binds = append(hostCfg.Binds, fmt.Sprintf("%s:%s:rw,z", hostCacheDir, containerUVCacheDir))
		}
	}

	// Adjust container config for bridge connectivity.
	if bridge != nil {
		if bridge.Mode() == BridgeTransportIPC {
			// Volume-mount the socket file into the container.
			hostCfg.Binds = append(hostCfg.Binds, fmt.Sprintf("%s:%s:rw", bridge.SocketPath(), bridge.SocketPath()))
		} else if bridge.Mode() == BridgeTransportTCP && hostCfg.NetworkMode == "none" {
			// TCP bridge requires host network for loopback access.
			hostCfg.NetworkMode = "host"
		}
	}

	applyLaunchMounts(containerCfg, hostCfg, entry, agent)

	// The agent runs on Linux inside the container, whatever the host.
	if err := checkLaunchSizeFor("linux", containerCfg.Cmd, containerCfg.Env); err != nil {
		if bridge != nil {
			bridge.Close()
		}
		d.failLaunch(agent, err)
		return fmt.Errorf("agent %s not started: %w", agentSpec.ID, err)
	}

	// A stop that arrived while the image was pulled (or the launch prepared) ends the launch
	// here: no container is created for an agent that was stopped.
	if agent.IsStopRequested() || ctx.Err() != nil {
		if bridge != nil {
			bridge.Close()
		}
		d.endStoppedLaunch(agent)
		return fmt.Errorf("agent %s not started: %w", agentSpec.ID, ErrLaunchStopped)
	}
	// Docker creates a missing bind source as a root-owned directory: bind the manifest only
	// while it is the regular file this launch wrote.
	if err := checkLaunchFileForBind(agent.LaunchFile); err != nil {
		if bridge != nil {
			bridge.Close()
		}
		d.failLaunch(agent, err)
		return newLaunchError(launchevents.ReasonInternalError, fmt.Errorf("agent %s not started: %w", agentSpec.ID, err))
	}

	beforeExec(ctx)
	resp, err := d.cli.ContainerCreate(ctx, client.ContainerCreateOptions{Config: containerCfg, HostConfig: hostCfg})
	if err != nil {
		if bridge != nil {
			bridge.Close()
		}
		d.failLaunch(agent, err)
		return newLaunchError(launchevents.ReasonContainerCreateFailed, fmt.Errorf("failed to create container: %w", err))
	}

	// Record the container before starting it, under the lock Stop reads it with: a Stop either
	// sees the container and removes it, or this launch sees the stop and does.
	d.mu.Lock()
	agent.ContainerID = resp.ID
	stopped := agent.IsStopRequested()
	d.mu.Unlock()
	if stopped {
		if bridge != nil {
			bridge.Close()
		}
		_, _ = d.cli.ContainerRemove(context.WithoutCancel(ctx), resp.ID, client.ContainerRemoveOptions{Force: true})
		d.endStoppedLaunch(agent)
		return fmt.Errorf("agent %s not started: %w", agentSpec.ID, ErrLaunchStopped)
	}

	startBootTime := time.Now()
	if _, err := d.cli.ContainerStart(ctx, resp.ID, client.ContainerStartOptions{}); err != nil {
		if bridge != nil {
			bridge.Close()
		}
		_, _ = d.cli.ContainerRemove(ctx, resp.ID, client.ContainerRemoveOptions{Force: true})
		d.failLaunch(agent, err)
		return newLaunchError(launchevents.ReasonContainerCreateFailed, fmt.Errorf("failed to start container: %w", err))
	}
	telemetry.ObserveSupervisorBootDuration("local-node", "docker", time.Since(startBootTime))

	d.mu.Lock()
	stopped = agent.IsStopRequested()
	if !stopped {
		agent.State = StateRunning
		agent.StartedAt = time.Now()
	}
	d.mu.Unlock()
	if stopped {
		// Stopped while the container started: Stop saw the container id and removes it.
		if bridge != nil {
			bridge.Close()
		}
		_, _ = d.cli.ContainerRemove(context.WithoutCancel(ctx), resp.ID, client.ContainerRemoveOptions{Force: true})
		d.endStoppedLaunch(agent)
		return fmt.Errorf("agent %s not started: %w", agentSpec.ID, ErrLaunchStopped)
	}

	if bridge != nil {
		d.setBridge(guildID, agentSpec.ID, bridge)
	}

	if d.statusStore != nil {
		_ = d.statusStore.WriteStatus(ctx, normalizeGuildID(guildID), agentSpec.ID, &AgentStatusJSON{State: "running", NodeID: "local-docker", PID: -1, Timestamp: time.Now(), LaunchID: agent.LaunchID}, 30*time.Second)
	}

	go d.streamLogs(context.Background(), guildID, agentSpec.ID, resp.ID)
	go d.pollStats(context.Background(), guildID, agentSpec.ID, resp.ID)
	go d.monitorContainer(context.Background(), guildID, agent, agentSpec, reg, env)

	return nil
}

func (d *DockerSupervisor) monitorContainer(ctx context.Context, guildID string, agent *DockerAgent, agentSpec *protocol.AgentSpec, reg *registry.Registry, env []string) {
	guildID = normalizeGuildID(guildID)
	logger := slog.With("agent_id", agent.ID, "guild_id", guildID, "node_id", "local-docker")

	wait := d.cli.ContainerWait(ctx, agent.ContainerID, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})

	select {
	case result := <-wait.Result:
		agent.LastExitAt = time.Now()
		exitCode := fmt.Sprintf("%d", result.StatusCode)
		telemetry.AddAgentExitCode(guildID, agent.ID, "local-docker", exitCode)
		logger.Warn("container exited", "exit_code", result.StatusCode)

	case err := <-wait.Error:
		agent.LastExitAt = time.Now()
		agent.LastError = err
		logger.Error("container wait failed", "error", err)
		telemetry.AddAgentExitCode(guildID, agent.ID, "local-docker", "error")
	}

	d.stopBridge(guildID, agent.ID)

	if agent.IsStopRequested() {
		d.mu.Lock()
		agent.State = StateStopped
		d.mu.Unlock()
		if d.statusStore != nil {
			_ = d.statusStore.DeleteStatus(ctx, guildID, agent.ID)
		}
		return
	}

	launchID := agent.LaunchID
	result, _ := readLaunchResult(agent.WorkDir, launchID)
	if reason, terminal := terminalStartupFailure(result); terminal {
		_, _ = d.cli.ContainerRemove(ctx, agent.ContainerID, client.ContainerRemoveOptions{Force: true})
		d.failLaunch(agent, fmt.Errorf("agent startup failed: %s", reason))
		d.reporter().forAttempt(agent.Attempt).failed(ctx, guildID, agent.ID, launchID, reason, fmt.Sprintf("agent startup failed (%s)", reason), !result.Reported, nil)
		logger.Error("agent startup failed; not restarting", "reason", reason)
		return
	}

	d.mu.Lock()
	agent.State = StateRestarting
	d.mu.Unlock()

	if d.statusStore != nil {
		_ = d.statusStore.WriteStatus(ctx, guildID, agent.ID, &AgentStatusJSON{State: "restarting", Timestamp: time.Now(), LaunchID: launchID}, RestartingStatusTTL)
	}

	if shouldResetRestarts(ctx, d.msgBackend, guildID, agent.ID, launchID, agent.StartedAt) {
		agent.RestartCount = 0
	}
	agent.RestartCount++

	delay := ComputeBackoff(agent.RestartCount)
	if delay == 0 {
		d.failLaunch(agent, fmt.Errorf("agent exceeded max restart attempts"))
		attempt := agent.RestartCount
		d.reporter().forAttempt(agent.Attempt).failed(ctx, guildID, agent.ID, launchID, launchevents.ReasonCrashLoop, fmt.Sprintf("agent exited %d times before it stayed up", attempt-1), true, &attempt)
		logger.Error("agent exceeded max restart attempts, giving up")
		return
	}
	if result != nil && result.Phase == string(launchevents.PhaseFailed) {
		reason := result.Reason
		if reason == "" {
			reason = launchevents.ReasonAgentInitFailed
		}
		d.reporter().retrying(ctx, guildID, agent.ID, launchID, reason, fmt.Sprintf("agent startup failed (%s); restarting", reason), agent.RestartCount, delay)
	}

	logger.Info("container crashed, restarting", "delay", delay, "attempt", agent.RestartCount)

	select {
	case <-time.After(delay):
		if agent.IsStopRequested() {
			return
		}
		_, _ = d.cli.ContainerRemove(ctx, agent.ContainerID, client.ContainerRemoveOptions{Force: true})

		if err := d.relaunchContainer(ctx, guildID, agent, agentSpec, reg, env); err != nil {
			logger.Error("failed to restart container", "error", err)
			d.failLaunch(agent, err)
			attempt := agent.RestartCount
			d.reporter().forAttempt(agent.Attempt).failed(ctx, guildID, agent.ID, launchID, LaunchFailureReason(err, launchevents.ReasonContainerCreateFailed), err.Error(), true, &attempt)
		}

	case <-agent.stopCh:
		d.mu.Lock()
		agent.State = StateStopped
		d.mu.Unlock()
		if d.statusStore != nil {
			_ = d.statusStore.DeleteStatus(ctx, guildID, agent.ID)
		}
	}
}

func (d *DockerSupervisor) relaunchContainer(ctx context.Context, guildID string, agent *DockerAgent, agentSpec *protocol.AgentSpec, reg *registry.Registry, env []string) error {
	entry, err := reg.LookupFor(agentSpec.ClassName, agentSpec.App())
	if err != nil {
		return err
	}

	imageRef := entry.Image
	if imageRef == "" {
		imageRef = "ghcr.io/astral-sh/uv:python3.13-bookworm-slim"
	}

	var cmd []string
	if entry.Runtime == registry.RuntimeDocker {
		if entry.Executable != "" {
			cmd = append(cmd, entry.Executable)
		}
		cmd = append(cmd, entry.Args...)
	} else {
		resolved, err := resolveContainerCommand(entry, agentSpec)
		if err != nil {
			return err
		}
		cmd = resolved
	}

	if len(cmd) > 0 {
		base := filepath.Base(cmd[0])
		if base == "uvx" || base == "uvx.exe" {
			cmd = append([]string{"uv", "tool", "run"}, cmd[1:]...)
		}
	}

	// Recreate bridge for the new container when transport is supervisor-zmq.
	var bridge *AgentMessagingBridge
	transport := transportFromEnv(env, d.defaultTransport)
	if transport == protocol.AgentTransportSupervisorZMQ && d.msgBackend != nil {
		bridge, err = NewAgentMessagingBridgeWithMode(ctx, guildID, agent.ID, "", d.msgBackend, d.zmqBridgeMode)
		if err != nil {
			return fmt.Errorf("failed to create agent messaging bridge: %w", err)
		}
		env, err = applySupervisorTransportEnv(env, bridge, nil)
		if err != nil {
			bridge.Close()
			return fmt.Errorf("failed to configure supervisor transport env: %w", err)
		}
	}

	containerCfg, hostCfg := BuildContainerConfig(agentSpec, entry, guildID, imageRef, cmd, env)
	applyLaunchMounts(containerCfg, hostCfg, entry, agent)
	if err := checkLaunchSizeFor("linux", containerCfg.Cmd, containerCfg.Env); err != nil {
		if bridge != nil {
			bridge.Close()
		}
		return err
	}

	if bridge != nil {
		if bridge.Mode() == BridgeTransportIPC {
			hostCfg.Binds = append(hostCfg.Binds, fmt.Sprintf("%s:%s:rw", bridge.SocketPath(), bridge.SocketPath()))
		} else if bridge.Mode() == BridgeTransportTCP && hostCfg.NetworkMode == "none" {
			hostCfg.NetworkMode = "host"
		}
	}

	resp, err := d.cli.ContainerCreate(ctx, client.ContainerCreateOptions{Config: containerCfg, HostConfig: hostCfg})
	if err != nil {
		if bridge != nil {
			bridge.Close()
		}
		return newLaunchError(launchevents.ReasonContainerCreateFailed, fmt.Errorf("failed to create container: %w", err))
	}

	if _, err := d.cli.ContainerStart(ctx, resp.ID, client.ContainerStartOptions{}); err != nil {
		if bridge != nil {
			bridge.Close()
		}
		_, _ = d.cli.ContainerRemove(ctx, resp.ID, client.ContainerRemoveOptions{Force: true})
		return newLaunchError(launchevents.ReasonContainerCreateFailed, fmt.Errorf("failed to start container: %w", err))
	}

	d.mu.Lock()
	agent.ContainerID = resp.ID
	agent.State = StateRunning
	agent.StartedAt = time.Now()
	d.mu.Unlock()

	if bridge != nil {
		d.setBridge(guildID, agent.ID, bridge)
	}

	if d.statusStore != nil {
		_ = d.statusStore.WriteStatus(ctx, guildID, agent.ID, &AgentStatusJSON{State: "running", NodeID: "local-docker", PID: -1, Timestamp: time.Now(), LaunchID: agent.LaunchID}, 30*time.Second)
	}

	go d.streamLogs(context.Background(), guildID, agent.ID, resp.ID)
	go d.pollStats(context.Background(), guildID, agent.ID, resp.ID)
	go d.monitorContainer(context.Background(), guildID, agent, agentSpec, reg, env)

	return nil
}

func (d *DockerSupervisor) streamLogs(ctx context.Context, guildID, agentID, containerID string) {
	logger := slog.With("agent_id", agentID, "guild_id", guildID, "node_id", "local-docker")

	options := client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Follow: true}
	out, err := d.cli.ContainerLogs(ctx, containerID, options)
	if err != nil {
		logger.Error("failed to attach to container logs", "error", err)
		return
	}
	defer func() { _ = out.Close() }()

	stdoutReader, stdoutWriter := io.Pipe()
	stderrReader, stderrWriter := io.Pipe()

	go drainAgentOutput(stdoutReader, logger, slog.LevelInfo, "agent_stdout")

	go drainAgentOutput(stderrReader, logger, slog.LevelError, "agent_stderr")

	_, _ = stdcopy.StdCopy(stdoutWriter, stderrWriter, out)
	_ = stdoutWriter.Close()
	_ = stderrWriter.Close()
}

func (d *DockerSupervisor) pollStats(ctx context.Context, guildID, agentID, containerID string) {
	guildID = normalizeGuildID(guildID)
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			key := scopedAgentKey(guildID, agentID)
			d.mu.RLock()
			agent, exists := d.managed[key]
			d.mu.RUnlock()
			if !exists || agent.State != StateRunning {
				return
			}

			stats, err := d.cli.ContainerStats(ctx, containerID, client.ContainerStatsOptions{
				// One sample, plus the previous one so PreCPUStats is filled
				// for the CPU delta, as the old stream=false call returned.
				IncludePreviousSample: true,
			})
			if err != nil {
				continue
			}

			var v container.StatsResponse
			if err := json.NewDecoder(stats.Body).Decode(&v); err == nil {
				cpuDelta := v.CPUStats.CPUUsage.TotalUsage - v.PreCPUStats.CPUUsage.TotalUsage
				systemDelta := v.CPUStats.SystemUsage - v.PreCPUStats.SystemUsage

				if systemDelta > 0 && cpuDelta > 0 {
					cpuPct := (float64(cpuDelta) / float64(systemDelta)) * float64(len(v.CPUStats.CPUUsage.PercpuUsage)) * 100.0
					telemetry.SetAgentCPUCores(guildID, agentID, "local-docker", cpuPct)
				}
				telemetry.SetAgentMemoryBytes(guildID, agentID, "local-docker", float64(v.MemoryStats.Usage))
			}
			_ = stats.Body.Close()

			if d.statusStore != nil {
				_ = d.statusStore.RefreshStatus(ctx, guildID, agentID, 30*time.Second)
			}
		}
	}
}

func (d *DockerSupervisor) Stop(ctx context.Context, guildID, agentID string) error {
	key := scopedAgentKey(guildID, agentID)
	d.mu.RLock()
	agent, exists := d.managed[key]
	d.mu.RUnlock()

	if !exists {
		return fmt.Errorf("agent %s not managed by docker supervisor in guild %s", agentID, normalizeGuildID(guildID))
	}

	agent.RequestStop()

	d.mu.RLock()
	containerID := agent.ContainerID
	d.mu.RUnlock()
	if containerID != "" {
		timeout := 5
		_, err := d.cli.ContainerStop(ctx, containerID, client.ContainerStopOptions{Timeout: &timeout})
		if err != nil {
			slog.Warn("failed to stop container", "container_id", containerID, "error", err)
		}

		_, _ = d.cli.ContainerRemove(ctx, containerID, client.ContainerRemoveOptions{Force: true})
	}

	d.stopBridge(guildID, agentID)
	removeLaunchFile(agent.LaunchFile)

	d.mu.Lock()
	agent.State = StateStopped
	d.mu.Unlock()

	if d.statusStore != nil {
		_ = d.statusStore.DeleteStatus(ctx, agent.GuildID, agent.ID)
	}

	return nil
}

// ManagedLaunch implements LaunchTracker.
func (d *DockerSupervisor) ManagedLaunch(guildID, agentID string) (string, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	agent, exists := d.managed[scopedAgentKey(normalizeGuildID(guildID), agentID)]
	if !exists || agent.State == StateStopped || agent.State == StateFailed {
		return "", false
	}
	return agent.LaunchID, true
}

func (d *DockerSupervisor) Status(ctx context.Context, guildID, agentID string) (string, error) {
	key := scopedAgentKey(guildID, agentID)
	d.mu.RLock()
	agent, exists := d.managed[key]
	d.mu.RUnlock()

	if !exists {
		return "", fmt.Errorf("agent %s not managed by docker supervisor in guild %s", agentID, normalizeGuildID(guildID))
	}

	return string(agent.State), nil
}

func (d *DockerSupervisor) StopAll(ctx context.Context) error {
	d.mu.RLock()
	agents := make([]*DockerAgent, 0, len(d.managed))
	for _, agent := range d.managed {
		agents = append(agents, agent)
	}
	d.mu.RUnlock()

	var lastErr error
	for _, agent := range agents {
		if err := d.Stop(ctx, agent.GuildID, agent.ID); err != nil {
			lastErr = err
		}
	}
	return lastErr
}

func (d *DockerSupervisor) setBridge(guildID, agentID string, bridge *AgentMessagingBridge) {
	key := scopedAgentKey(guildID, agentID)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.bridges[key] = bridge
}

func (d *DockerSupervisor) stopBridge(guildID, agentID string) {
	key := scopedAgentKey(guildID, agentID)
	d.mu.Lock()
	bridge := d.bridges[key]
	delete(d.bridges, key)
	d.mu.Unlock()
	if bridge != nil {
		bridge.Close()
	}
}
