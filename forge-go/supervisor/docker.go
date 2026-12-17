package supervisor

import (
	"context"
	"encoding/json"
	"errors"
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

	"github.com/rustic-ai/forge/forge-go/agentlog"
	"github.com/rustic-ai/forge/forge-go/helper/envvars"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/messaging"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/telemetry"
)

type DockerSupervisor struct {
	cli              *client.Client
	statusStore      AgentStatusStore
	managed          map[string]*ManagedAgent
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
		managed:          make(map[string]*ManagedAgent),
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

// statusNodeID is the node id this supervisor writes in statuses, launch events and metrics: the
// node that runs it, so the node's handler recognises its own launches. "local-docker" is kept
// only for a supervisor built without one.
func (d *DockerSupervisor) statusNodeID() string {
	if d.nodeID != "" {
		return d.nodeID
	}
	return "local-docker"
}

func (d *DockerSupervisor) reporter() launchReporter {
	return launchReporter{statusStore: d.statusStore, publisher: d.launchPublisher, nodeID: d.statusNodeID()}
}

// endStoppedLaunch ends a launch that a stop or fence overtook before its container ran. A fenced
// launch stays listed as fenced until its stop.
func (d *DockerSupervisor) endStoppedLaunch(agent *ManagedAgent, bridge *AgentMessagingBridge) error {
	if bridge != nil {
		bridge.Close()
	}
	agent.SetState(StateStopped)
	removeLaunchFile(agent.LaunchFile)
	return fmt.Errorf("agent %s not started: %w", agent.ID, ErrLaunchStopped)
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
func applyLaunchMounts(containerCfg *container.Config, hostCfg *container.HostConfig, entry *registry.AgentRegistryEntry, agent *ManagedAgent) {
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

	beforePull(ctx)
	out, err := d.cli.ImagePull(ctx, imageRef, client.ImagePullOptions{})
	if err != nil {
		err = fmt.Errorf("failed to pull image %s: %w", imageRef, err)
		return newLaunchErrorWith(launchevents.ReasonImageUnavailable, dockerCause(err, true), err)
	}
	defer func() { _ = out.Close() }()

	if err := pullStreamError(out); err != nil {
		err = fmt.Errorf("failed to pull image %s: %w", imageRef, err)
		return newLaunchErrorWith(launchevents.ReasonImageUnavailable, dockerCause(err, true), err)
	}
	return nil
}

// labelLaunch labels a container with the node and launch it runs for, so the node's orphan sweep
// finds it after a restart.
func (d *DockerSupervisor) labelLaunch(cfg *container.Config, launchID string) {
	if cfg.Labels == nil {
		cfg.Labels = map[string]string{}
	}
	if d.nodeID != "" {
		cfg.Labels[DockerLabelNode] = d.nodeID
	}
	if launchID != "" {
		cfg.Labels[DockerLabelLaunch] = launchID
	}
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
		if heldLaunchState(existing.GetState()) {
			d.mu.Unlock()
			return &AlreadyManagedError{GuildID: guildID, AgentID: agentSpec.ID, LaunchID: existing.GetLaunchID(), Generation: existing.GetGeneration()}
		}
		delete(d.managed, key)
	}
	agent := NewManagedAgent(guildID, agentSpec.ID)
	agent.LaunchID = launch.LaunchID
	agent.Attempt = launch.Attempt
	agent.Generation = launch.Generation
	d.managed[key] = agent
	manifestPath, err := d.launchFiles.write(guildID, agentSpec.ID, launch)
	if err != nil {
		d.mu.Unlock()
		return failLaunch(agent, launchevents.ReasonInternalError, fileLaunchError(fmt.Errorf("failed to write launch manifest for agent %s: %w", agentSpec.ID, err)))
	}
	agent.LaunchFile = manifestPath
	d.mu.Unlock()

	entry, err := reg.LookupFor(agentSpec.ClassName, agentSpec.App())
	if err != nil {
		return failLaunch(agent, launchevents.ReasonAgentClassNotFound, err)
	}

	imageRef := entry.Image
	if imageRef == "" {
		imageRef = "ghcr.io/astral-sh/uv:python3.13-bookworm-slim"
	}

	if err := d.ensureImage(ctx, imageRef); err != nil {
		return failLaunch(agent, launchevents.ReasonImageUnavailable, fmt.Errorf("failed to resolve container image: %w", err))
	}

	workDir, err := d.ensureAgentWorkDir(guildID, agentSpec.ID)
	if err != nil {
		return failLaunch(agent, launchevents.ReasonInternalError, fileLaunchError(fmt.Errorf("failed to prepare working directory for agent %s: %w", agentSpec.ID, err)))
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
			return failLaunch(agent, launchevents.ReasonDependencyInstall, err)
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
			return failLaunch(agent, launchevents.ReasonInternalError, misconfigured(fmt.Errorf("supervisor-zmq transport requires a messaging backend")))
		}

		var bridgeErr error
		bridge, bridgeErr = NewAgentMessagingBridgeWithMode(ctx, guildID, agentSpec.ID, "", d.msgBackend, d.zmqBridgeMode)
		if bridgeErr != nil {
			return failLaunch(agent, launchevents.ReasonInternalError, bridgeLaunchError(fmt.Errorf("failed to create agent messaging bridge: %w", bridgeErr)))
		}

		env, err = applySupervisorTransportEnv(env, bridge, launch.MessagingProperties())
		if err != nil {
			bridge.Close()
			return failLaunch(agent, launchevents.ReasonInternalError, misconfigured(fmt.Errorf("failed to configure supervisor transport env: %w", err)))
		}
	}

	containerCfg, hostCfg := BuildContainerConfig(agentSpec, entry, guildID, imageRef, cmd, env)
	d.labelLaunch(containerCfg, launch.LaunchID)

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
		closeBridge(bridge)
		return failLaunch(agent, launchevents.ReasonLaunchConfigTooLarge, fmt.Errorf("agent %s not started: %w", agentSpec.ID, err))
	}

	// A stop or fence that arrived while the image was pulled (or the launch prepared) ends the
	// launch here: no container is created for an agent that was stopped.
	if agent.IsStopRequested() || ctx.Err() != nil {
		return d.endStoppedLaunch(agent, bridge)
	}
	// Docker creates a missing bind source as a root-owned directory: bind the manifest only
	// while it is the regular file this launch wrote.
	if err := checkLaunchFileForBind(agent.LaunchFile); err != nil {
		closeBridge(bridge)
		return failLaunch(agent, launchevents.ReasonInternalError, fileLaunchError(fmt.Errorf("agent %s not started: %w", agentSpec.ID, err)))
	}

	beforeExec(ctx)
	containerID, err := d.createAndStart(ctx, agent, containerCfg, hostCfg)
	if err != nil {
		if errors.Is(err, ErrLaunchStopped) {
			return d.endStoppedLaunch(agent, bridge)
		}
		closeBridge(bridge)
		return failLaunch(agent, launchevents.ReasonContainerCreateFailed, err)
	}

	if bridge != nil {
		d.setBridge(guildID, agentSpec.ID, bridge)
	}

	putLaunchStatus(ctx, d.statusStore, guildID, agentSpec.ID, launchStatusOf(agent, StateRunning, d.statusNodeID(), -1))

	go d.streamLogs(context.Background(), guildID, agentSpec.ID, agent.GetLaunchID(), containerID)
	go d.pollStats(context.Background(), guildID, agentSpec.ID, containerID)
	go d.monitorContainer(context.Background(), guildID, agent, agentSpec, reg, env)

	return nil
}

func closeBridge(bridge *AgentMessagingBridge) {
	if bridge != nil {
		bridge.Close()
	}
}

// createAndStart creates and starts a launch's container. The container is recorded before it
// starts, under the launch's lock a stop or fence reads it with: either the stop sees it and
// removes it, or this launch sees the stop and does (ErrLaunchStopped).
func (d *DockerSupervisor) createAndStart(ctx context.Context, agent *ManagedAgent, containerCfg *container.Config, hostCfg *container.HostConfig) (string, error) {
	resp, err := d.cli.ContainerCreate(ctx, client.ContainerCreateOptions{Config: containerCfg, HostConfig: hostCfg})
	if err != nil {
		return "", newLaunchErrorWith(launchevents.ReasonContainerCreateFailed, dockerCause(err, false), fmt.Errorf("failed to create container: %w", err))
	}
	if agent.startedContainer(resp.ID) {
		_, _ = d.cli.ContainerRemove(context.WithoutCancel(ctx), resp.ID, client.ContainerRemoveOptions{Force: true})
		return "", ErrLaunchStopped
	}
	startBootTime := time.Now()
	if _, err := d.cli.ContainerStart(ctx, resp.ID, client.ContainerStartOptions{}); err != nil {
		_, _ = d.cli.ContainerRemove(ctx, resp.ID, client.ContainerRemoveOptions{Force: true})
		return "", newLaunchErrorWith(launchevents.ReasonContainerCreateFailed, dockerCause(err, false), fmt.Errorf("failed to start container: %w", err))
	}
	telemetry.ObserveSupervisorBootDuration(d.statusNodeID(), "docker", time.Since(startBootTime))
	if !agent.markRunning() {
		// Stopped or fenced while the container started: remove it, whichever saw it first.
		_, _ = d.cli.ContainerRemove(context.WithoutCancel(ctx), resp.ID, client.ContainerRemoveOptions{Force: true})
		return "", ErrLaunchStopped
	}
	return resp.ID, nil
}

func (d *DockerSupervisor) monitorContainer(ctx context.Context, guildID string, agent *ManagedAgent, agentSpec *protocol.AgentSpec, reg *registry.Registry, env []string) {
	guildID = normalizeGuildID(guildID)
	logger := slog.With("agent_id", agent.ID, "guild_id", guildID, "node_id", d.statusNodeID())

	containerID := agent.container()
	wait := d.cli.ContainerWait(ctx, containerID, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})

	select {
	case result := <-wait.Result:
		agent.LastExitAt = time.Now()
		exitCode := fmt.Sprintf("%d", result.StatusCode)
		telemetry.AddAgentExitCode(guildID, agent.ID, d.statusNodeID(), exitCode)
		logger.Warn("container exited", "exit_code", result.StatusCode)

	case err := <-wait.Error:
		agent.LastExitAt = time.Now()
		agent.setLastError(err)
		logger.Error("container wait failed", "error", err)
		telemetry.AddAgentExitCode(guildID, agent.ID, d.statusNodeID(), "error")
	}

	d.stopBridge(guildID, agent.ID)

	if agent.IsStopRequested() {
		d.endStoppedRun(ctx, guildID, agent)
		return
	}

	launchID := agent.GetLaunchID()
	result, _ := readLaunchResult(agent.WorkDir, launchID)
	if startup, terminal := terminalStartupFailure(result); terminal {
		reason := startup.Reason
		_, _ = d.cli.ContainerRemove(ctx, containerID, client.ContainerRemoveOptions{Force: true})
		_ = failLaunch(agent, reason, newLaunchErrorWith(reason, startup.Cause, fmt.Errorf("agent startup failed: %s", reason)))
		d.reporter().forLaunch(agent.Attempt, agent.Generation).failed(ctx, guildID, agent.ID, launchID, reason, startup.Cause, fmt.Sprintf("agent startup failed (%s)", reason), !result.Reported, nil)
		logger.Error("agent startup failed; not restarting", "reason", reason)
		return
	}

	agent.SetState(StateRestarting)
	if agent.GetState() != StateRestarting {
		return // fenced or stopped meanwhile: it writes no status
	}
	putLaunchStatus(ctx, d.statusStore, guildID, agent.ID, launchStatusOf(agent, StateRestarting, d.statusNodeID(), 0))

	if shouldResetRestarts(ctx, d.msgBackend, guildID, agent.ID, launchID, agent.StartedAt) {
		agent.RestartCount = 0
	}
	agent.RestartCount++

	delay := ComputeBackoff(agent.RestartCount)
	if delay == 0 {
		_ = failLaunch(agent, launchevents.ReasonCrashLoop, fmt.Errorf("agent exceeded max restart attempts"))
		attempt := agent.RestartCount
		d.reporter().forLaunch(agent.Attempt, agent.Generation).failed(ctx, guildID, agent.ID, launchID, launchevents.ReasonCrashLoop, "", fmt.Sprintf("agent exited %d times before it stayed up", attempt-1), true, &attempt)
		logger.Error("agent exceeded max restart attempts, giving up")
		return
	}
	if result != nil && result.Phase == string(launchevents.PhaseFailed) {
		reason := result.Reason
		if reason == "" {
			reason = launchevents.ReasonAgentInitFailed
		}
		d.reporter().retrying(ctx, guildID, agent.ID, launchID, reason, launchevents.ReadCauseOrNone(result.Cause), fmt.Sprintf("agent startup failed (%s); restarting", reason), agent.RestartCount, delay)
	}

	logger.Info("container crashed, restarting", "delay", delay, "attempt", agent.RestartCount)

	select {
	case <-time.After(delay):
		if agent.IsStopRequested() {
			return
		}
		_, _ = d.cli.ContainerRemove(ctx, containerID, client.ContainerRemoveOptions{Force: true})

		if err := d.relaunchContainer(ctx, guildID, agent, agentSpec, reg, env); err != nil {
			if errors.Is(err, ErrLaunchStopped) {
				return // stopped or fenced while it restarted; the stop owns the rest
			}
			logger.Error("failed to restart container", "error", err)
			reason := LaunchFailureReason(err, launchevents.ReasonContainerCreateFailed)
			_ = failLaunch(agent, reason, err)
			attempt := agent.RestartCount
			d.reporter().forLaunch(agent.Attempt, agent.Generation).failed(ctx, guildID, agent.ID, launchID, reason, LaunchFailureCause(err), err.Error(), true, &attempt)
		}

	case <-agent.stopCh:
		d.endStoppedRun(ctx, guildID, agent)
	}
}

// endStoppedRun ends a running launch its stop or fence overtook. A fenced launch stays listed as
// fenced and writes no status until its stop.
func (d *DockerSupervisor) endStoppedRun(ctx context.Context, guildID string, agent *ManagedAgent) {
	if agent.GetState() == StateFenced {
		return
	}
	agent.SetState(StateStopped)
	deleteLaunchStatus(ctx, d.statusStore, guildID, agent.ID, agent.GetLaunchID(), agent.GetGeneration())
}

func (d *DockerSupervisor) relaunchContainer(ctx context.Context, guildID string, agent *ManagedAgent, agentSpec *protocol.AgentSpec, reg *registry.Registry, env []string) error {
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
	d.labelLaunch(containerCfg, agent.LaunchID)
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

	containerID, err := d.createAndStart(ctx, agent, containerCfg, hostCfg)
	if err != nil {
		closeBridge(bridge)
		return err
	}

	if bridge != nil {
		d.setBridge(guildID, agent.ID, bridge)
	}

	putLaunchStatus(ctx, d.statusStore, guildID, agent.ID, launchStatusOf(agent, StateRunning, d.statusNodeID(), -1))

	go d.streamLogs(context.Background(), guildID, agent.ID, agent.GetLaunchID(), containerID)
	go d.pollStats(context.Background(), guildID, agent.ID, containerID)
	go d.monitorContainer(context.Background(), guildID, agent, agentSpec, reg, env)

	return nil
}

func (d *DockerSupervisor) streamLogs(ctx context.Context, guildID, agentID, launchID, containerID string) {
	logKey := agentlog.Key{GuildID: guildID, AgentID: agentID, LaunchID: launchID}
	logger := slog.With("agent_id", agentID, "guild_id", guildID, "node_id", d.statusNodeID())

	options := client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Follow: true}
	out, err := d.cli.ContainerLogs(ctx, containerID, options)
	if err != nil {
		logger.Error("failed to attach to container logs", "error", err)
		return
	}
	defer func() { _ = out.Close() }()

	stdoutReader, stdoutWriter := io.Pipe()
	stderrReader, stderrWriter := io.Pipe()

	go drainAgentOutput(stdoutReader, logger, slog.LevelInfo, "agent_stdout", agentlog.Default.Writer(logKey, agentlog.SourceStdout))

	go drainAgentOutput(stderrReader, logger, slog.LevelError, "agent_stderr", agentlog.Default.Writer(logKey, agentlog.SourceStderr))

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
			if !exists || agent.GetState() != StateRunning {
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
					telemetry.SetAgentCPUCores(guildID, agentID, d.statusNodeID(), cpuPct)
				}
				telemetry.SetAgentMemoryBytes(guildID, agentID, d.statusNodeID(), float64(v.MemoryStats.Usage))
			}
			_ = stats.Body.Close()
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

	if containerID := agent.container(); containerID != "" {
		timeout := 5
		_, err := d.cli.ContainerStop(ctx, containerID, client.ContainerStopOptions{Timeout: &timeout})
		if err != nil {
			slog.Warn("failed to stop container", "container_id", containerID, "error", err)
		}

		_, _ = d.cli.ContainerRemove(ctx, containerID, client.ContainerRemoveOptions{Force: true})
	}

	d.stopBridge(guildID, agentID)
	removeLaunchFile(agent.LaunchFile)
	agent.MarkStopped()

	deleteLaunchStatus(ctx, d.statusStore, agent.GuildID, agent.ID, agent.GetLaunchID(), agent.GetGeneration())

	return nil
}

// ManagedLaunch implements LaunchTracker.
func (d *DockerSupervisor) ManagedLaunch(guildID, agentID string) (HeldLaunch, bool) {
	d.mu.RLock()
	agent, exists := d.managed[scopedAgentKey(normalizeGuildID(guildID), agentID)]
	d.mu.RUnlock()
	if !exists || !heldLaunchState(agent.GetState()) {
		return HeldLaunch{}, false
	}
	return HeldLaunch{LaunchID: agent.GetLaunchID(), Generation: agent.GetGeneration()}, true
}

func (d *DockerSupervisor) Status(ctx context.Context, guildID, agentID string) (string, error) {
	key := scopedAgentKey(guildID, agentID)
	d.mu.RLock()
	agent, exists := d.managed[key]
	d.mu.RUnlock()

	if !exists {
		return "", fmt.Errorf("agent %s not managed by docker supervisor in guild %s", agentID, normalizeGuildID(guildID))
	}

	return string(agent.GetState()), nil
}

func (d *DockerSupervisor) StopAll(ctx context.Context) error {
	d.mu.RLock()
	agents := make([]*ManagedAgent, 0, len(d.managed))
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

// ListManaged lists the launches this supervisor holds, for the node's inventory. A container has
// no PID on the node.
func (d *DockerSupervisor) ListManaged() []ManagedLaunchInfo {
	out := listManagedAgents(&d.mu, d.managed)
	for i := range out {
		out[i].PID = -1
	}
	return out
}

// Fence kills every container at once with docker kill, without the stop grace (docker stop would
// stop them one after another), and keeps each listed as fenced until its stop.
func (d *DockerSupervisor) Fence(ctx context.Context) {
	fenceManagedAgents(&d.mu, d.managed, func(agent *ManagedAgent) {
		containerID := agent.container()
		if containerID == "" || d.cli == nil {
			return
		}
		killCtx, cancel := context.WithTimeout(ctx, fenceKillWait)
		defer cancel()
		if _, err := d.cli.ContainerKill(killCtx, containerID, client.ContainerKillOptions{Signal: "SIGKILL"}); err != nil {
			slog.Warn("fence: failed to kill container", "container_id", containerID, "error", err)
		}
	})
}
