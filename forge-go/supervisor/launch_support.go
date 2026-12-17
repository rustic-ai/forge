package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/rustic-ai/forge/forge-go/agentlog"
	"github.com/rustic-ai/forge/forge-go/forgepath"
	"github.com/rustic-ai/forge/forge-go/helper/envvars"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/messaging"
)

// LaunchError is a failed launch with core's reason and, when the failure was classified, its
// cause (launch-verdicts-and-agent-status.md, "A cause beside the reason").
type LaunchError struct {
	Reason launchevents.Reason
	Cause  launchevents.Cause
	Err    error
}

func (e *LaunchError) Error() string { return e.Err.Error() }
func (e *LaunchError) Unwrap() error { return e.Err }

// Terminal reports whether no retry clears this failure: the cause's verdict when it has one,
// the reason's otherwise.
func (e *LaunchError) Terminal() bool { return launchevents.Verdict(e.Reason, e.Cause) }

func newLaunchError(reason launchevents.Reason, err error) error {
	return newLaunchErrorWith(reason, "", err)
}

// newLaunchErrorWith is newLaunchError with the failure's cause. An error that already carries a
// launch failure keeps it.
func newLaunchErrorWith(reason launchevents.Reason, cause launchevents.Cause, err error) error {
	if err == nil {
		return nil
	}
	var existing *LaunchError
	if errors.As(err, &existing) {
		return err
	}
	return &LaunchError{Reason: reason, Cause: cause, Err: err}
}

// fileLaunchError is an internal_error from writing a launch's files or preparing its directory,
// with the os error's cause.
func fileLaunchError(err error) error {
	return newLaunchErrorWith(launchevents.ReasonInternalError, launchevents.CauseForFileError(err), err)
}

// misconfigured is an internal_error from Forge's own configuration, which can't launch any agent.
func misconfigured(err error) error {
	return newLaunchErrorWith(launchevents.ReasonInternalError, launchevents.CauseForgeMisconfigured, err)
}

// bridgeLaunchError is a failure to create the agent's messaging bridge: network or timeout when
// the error is one, else unknown.
func bridgeLaunchError(err error) error {
	cause := launchevents.CauseForNetworkError(err)
	if cause == "" {
		cause = launchevents.CauseUnknown
	}
	return newLaunchErrorWith(launchevents.ReasonInternalError, cause, err)
}

// LaunchFailureReason returns the reason a launch error carries, or fallback.
func LaunchFailureReason(err error, fallback launchevents.Reason) launchevents.Reason {
	var launchErr *LaunchError
	if errors.As(err, &launchErr) {
		return launchErr.Reason
	}
	return fallback
}

// LaunchFailureCause returns the cause a launch error carries, or the cause of a classified error
// it wraps (a uv failure), or "" when it has none.
func LaunchFailureCause(err error) launchevents.Cause {
	var launchErr *LaunchError
	if errors.As(err, &launchErr) && launchErr.Cause != "" {
		return launchErr.Cause
	}
	var classified interface{ LaunchCause() launchevents.Cause }
	if errors.As(err, &classified) {
		return classified.LaunchCause()
	}
	return ""
}

// ErrLaunchStopped ends a launch that a stop of the agent overtook before its process or
// container ran. It is not a launch failure: the agent was stopped.
var ErrLaunchStopped = errors.New("launch stopped before the agent started")

// AlreadyManagedError refuses a launch of an agent this supervisor already runs.
type AlreadyManagedError struct {
	GuildID    string
	AgentID    string
	LaunchID   string
	Generation int64
}

func (e *AlreadyManagedError) Error() string {
	return fmt.Sprintf("agent %s is already managed in guild %s", e.AgentID, e.GuildID)
}

// HeldLaunch names the launch a supervisor runs for an agent.
type HeldLaunch struct {
	LaunchID   string
	Generation int64
}

// LaunchTracker is implemented by supervisors that can tell, before a launch, whether they
// already run the agent. ManagedLaunch returns the running launch and true while the agent is
// managed and neither stopped nor failed.
type LaunchTracker interface {
	ManagedLaunch(guildID, agentID string) (launch HeldLaunch, managed bool)
}

// ManagedLaunch asks sup whether it already runs the agent. A supervisor that cannot tell
// reports false; its Launch still refuses a duplicate with an AlreadyManagedError.
func ManagedLaunch(sup AgentSupervisor, guildID, agentID string) (HeldLaunch, bool) {
	tracker, ok := sup.(LaunchTracker)
	if !ok || !hasSupervisor(sup) {
		return HeldLaunch{}, false
	}
	return tracker.ManagedLaunch(guildID, agentID)
}

// putLaunchStatus writes a launch's status through the guard (agent-state-authority.md,
// "Guarded status"), with the one status TTL: a status of a higher generation, or a failure of
// this one, stays.
func putLaunchStatus(ctx context.Context, store AgentStatusStore, guildID, agentID string, status *AgentStatusJSON) {
	if store == nil {
		return
	}
	if _, err := store.PutStatusGuarded(ctx, guildID, agentID, status, StatusTTL); err != nil {
		slog.Warn("failed to write agent status", "guild_id", guildID, "agent_id", agentID,
			"launch_id", status.LaunchID, "generation", status.Generation, "state", status.State, "error", err)
	}
}

// launchStatusOf is the status of an agent's launch in a live state, under nodeID.
func launchStatusOf(agent *ManagedAgent, state AgentState, nodeID string, pid int) *AgentStatusJSON {
	return &AgentStatusJSON{
		State: string(state), NodeID: nodeID, PID: pid, Timestamp: time.Now(),
		LaunchID: agent.GetLaunchID(), Attempt: agent.Attempt, Generation: agent.GetGeneration(),
	}
}

// deleteLaunchStatus removes the agent's status only while it is this launch's and generation's.
func deleteLaunchStatus(ctx context.Context, store AgentStatusStore, guildID, agentID, launchID string, generation int64) {
	if store == nil {
		return
	}
	if _, err := store.DeleteStatusGuarded(ctx, guildID, agentID, launchID, generation); err != nil {
		slog.Warn("failed to remove agent status", "guild_id", guildID, "agent_id", agentID,
			"launch_id", launchID, "generation", generation, "error", err)
	}
}

// Launch size limits. Linux caps each argument and environment string at MAX_ARG_STRLEN
// (32 pages, 131072 bytes including the terminating NUL) and their total at a quarter of the
// stack limit; macOS caps the total at ARG_MAX (1 MiB); Windows caps the command line and
// each environment variable at 32767 characters.
const (
	MaxLaunchStringBytes = 131071
	pointerBytes         = 8
)

type launchLimits struct {
	perString int
	total     int
	// commandLine is Windows' limit on the joined command line, 0 elsewhere.
	commandLine int
}

func launchLimitsFor(goos string) launchLimits {
	switch goos {
	case "linux":
		return launchLimits{perString: MaxLaunchStringBytes, total: 2 * 1024 * 1024}
	case "darwin":
		return launchLimits{perString: MaxLaunchStringBytes, total: 1024 * 1024}
	case "windows":
		return launchLimits{perString: 32767, commandLine: 32767}
	default:
		return launchLimits{perString: MaxLaunchStringBytes, total: 256 * 1024}
	}
}

// checkLaunchSize refuses an argument vector and environment that the platform would reject
// with E2BIG, naming the variable or argument at fault and its size.
func checkLaunchSize(argv, env []string) error {
	return checkLaunchSizeFor(runtime.GOOS, argv, env)
}

func checkLaunchSizeFor(goos string, argv, env []string) error {
	limits := launchLimitsFor(goos)
	total := 0
	for _, entry := range env {
		if len(entry) > limits.perString {
			name, _, _ := strings.Cut(entry, "=")
			return tooLarge(fmt.Sprintf("environment variable %s is %d bytes; the limit is %d bytes per variable", name, len(entry), limits.perString))
		}
		total += len(entry) + 1 + pointerBytes
	}
	commandLine := 0
	for i, arg := range argv {
		if len(arg) > limits.perString {
			return tooLarge(fmt.Sprintf("argument %d is %d bytes; the limit is %d bytes per argument", i, len(arg), limits.perString))
		}
		total += len(arg) + 1 + pointerBytes
		commandLine += len(arg) + 3
	}
	if limits.total > 0 && total > limits.total {
		return tooLarge(fmt.Sprintf("arguments and environment are %d bytes; the limit is %d bytes", total, limits.total))
	}
	if limits.commandLine > 0 && commandLine > limits.commandLine {
		return tooLarge(fmt.Sprintf("the command line is %d characters; the limit is %d", commandLine, limits.commandLine))
	}
	return nil
}

func tooLarge(message string) error {
	return &LaunchError{Reason: launchevents.ReasonLaunchConfigTooLarge, Err: errors.New("launch config too large: " + message)}
}

// classifyStartError wraps an error from starting a process with the reason its errno gives.
func classifyStartError(err error) error {
	return newLaunchErrorWith(launchevents.ReasonForStartError(err), launchevents.CauseForStartError(err), err)
}

type beforePullKey struct{}

// WithBeforePull returns a context whose launch calls fn just before the supervisor pulls the
// agent's image, which it does only when the image isn't there: the control handler publishes the
// image stage then.
func WithBeforePull(ctx context.Context, fn func()) context.Context {
	return context.WithValue(ctx, beforePullKey{}, fn)
}

func beforePull(ctx context.Context) {
	if fn, ok := ctx.Value(beforePullKey{}).(func()); ok && fn != nil {
		fn()
	}
}

type beforeExecKey struct{}

// WithBeforeExec returns a context whose launch calls fn once, just before the supervisor
// starts the agent's process or container. The control handler stops renewing its
// "preparing" lease there, so it never overwrites the running status.
func WithBeforeExec(ctx context.Context, fn func()) context.Context {
	return context.WithValue(ctx, beforeExecKey{}, fn)
}

func beforeExec(ctx context.Context) {
	if fn, ok := ctx.Value(beforeExecKey{}).(func()); ok && fn != nil {
		fn()
	}
}

// resolveDataRoot resolves a node's data directory, as the process supervisor always has.
func resolveDataRoot(dataDir string) string {
	root := strings.TrimSpace(dataDir)
	switch {
	case root == "":
		root = forgepath.Resolve("data")
	case root == "~":
		homeDir, _ := os.UserHomeDir()
		root = homeDir
	case strings.HasPrefix(root, "~/"):
		homeDir, _ := os.UserHomeDir()
		root = filepath.Join(homeDir, root[2:])
	}
	return filepath.Clean(root)
}

func launchFileBase(dataDir string) string {
	return filepath.Join(resolveDataRoot(dataDir), "launch")
}

// defaultLaunchNodeID scopes the launch files of a supervisor that was given no node id.
const defaultLaunchNodeID = "local"

// launchFiles keeps the manifest files of a supervisor's launches, at
// <data dir>/launch/<node>/<org>/<guild>/<agent>/launch-<launch_id>.json. The node level keeps
// nodes that share a data directory out of each other's files.
type launchFiles struct {
	base   string
	nodeID string
	orgID  string
}

func newLaunchFiles(dataDir, nodeID, orgID string) launchFiles {
	if strings.TrimSpace(orgID) == "" {
		orgID = "default-org"
	}
	return launchFiles{base: launchFileBase(dataDir), nodeID: launchNodeID(nodeID), orgID: orgID}
}

func launchNodeID(nodeID string) string {
	if strings.TrimSpace(nodeID) == "" {
		return defaultLaunchNodeID
	}
	return nodeID
}

// nodeDir is the directory of this node's launch files.
func (f launchFiles) nodeDir() string {
	return filepath.Join(f.base, sanitizePathComponent(f.nodeID))
}

func (f launchFiles) agentDir(guildID, agentID string) string {
	return filepath.Join(f.nodeDir(), sanitizePathComponent(f.orgID), sanitizePathComponent(guildID), sanitizePathComponent(agentID))
}

// write stores a launch's manifest, atomically, as a 0600 file in a 0700 directory, and
// removes the files of the agent's earlier launches. It returns the file's path.
func (f launchFiles) write(guildID, agentID string, launch envvars.AgentLaunch) (string, error) {
	if launch.LaunchID == "" {
		return "", fmt.Errorf("launch of agent %s has no launch id", agentID)
	}
	dir := f.agentDir(guildID, agentID)
	if launch.Manifest.GuildSpec == nil || launch.Manifest.AgentSpec == nil {
		// A launch without specs (its environment carries them) has no manifest.
		_ = os.RemoveAll(dir)
		return "", nil
	}
	content, err := launch.MarshalManifest()
	if err != nil {
		return "", fmt.Errorf("encode launch manifest: %w", err)
	}
	for _, d := range []string{f.base, f.nodeDir(), filepath.Dir(filepath.Dir(dir)), filepath.Dir(dir), dir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return "", fmt.Errorf("create launch directory: %w", err)
		}
		_ = os.Chmod(d, 0o700)
	}
	name := "launch-" + sanitizePathComponent(launch.LaunchID) + ".json"
	if entries, err := os.ReadDir(dir); err == nil {
		for _, entry := range entries {
			if entry.Name() != name {
				_ = os.RemoveAll(filepath.Join(dir, entry.Name()))
			}
		}
	}
	tmp, err := os.CreateTemp(dir, ".launch-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create launch manifest: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return "", fmt.Errorf("protect launch manifest: %w", err)
	}
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		cleanup()
		return "", fmt.Errorf("write launch manifest: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return "", fmt.Errorf("write launch manifest: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return "", fmt.Errorf("write launch manifest: %w", err)
	}
	path := filepath.Join(dir, name)
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return "", fmt.Errorf("store launch manifest: %w", err)
	}
	return path, nil
}

// launchFileDepth is how many directories a launch file sits below the launch directory:
// node, organization, guild and agent.
const launchFileDepth = 4

// removeLaunchFile deletes one launch's manifest, never another launch's.
func removeLaunchFile(path string) {
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		slog.Warn("failed to remove launch manifest", "path", path, "error", err)
	}
	_ = os.Remove(path + processRecordSuffix)
	// Prune the agent's, guild's, organization's and node's directories once empty: deleting a
	// guild stops every one of its workloads, so its directory goes with its last launch.
	// os.Remove leaves a directory that still holds another launch's file, and the walk stops
	// below the launch directory itself.
	dir := filepath.Dir(path)
	for i := 0; i < launchFileDepth; i++ {
		if err := os.Remove(dir); err != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
}

// SweepLaunchFiles removes every launch manifest of one node under its data directory. A node
// calls it at start, before it launches anything: no launch of its previous run is managed any
// more. Other nodes' files, in a data directory they share, stay.
func SweepLaunchFiles(dataDir, nodeID string) error {
	return os.RemoveAll(newLaunchFiles(dataDir, nodeID, "").nodeDir())
}

// RemoveGuildLaunchFiles removes the launch manifests of one guild, on every node that shares
// the data directory, when the guild is deleted.
func RemoveGuildLaunchFiles(dataDir, orgID, guildID string) error {
	if strings.TrimSpace(guildID) == "" {
		return nil
	}
	files := newLaunchFiles(dataDir, "", orgID)
	nodes, err := os.ReadDir(files.base)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var errs []error
	for _, node := range nodes {
		if !node.IsDir() {
			continue
		}
		dir := filepath.Join(files.base, node.Name(), sanitizePathComponent(files.orgID), sanitizePathComponent(normalizeGuildID(guildID)))
		if err := os.RemoveAll(dir); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// launchEnvironment returns the environment an agent process starts with: the launch's own,
// the manifest's path as the agent sees it, and, for runtimes that may not read the manifest,
// the legacy variables that fit.
func launchEnvironment(launch envvars.AgentLaunch, manifestPath string, legacy bool) []string {
	env := append([]string{}, launch.Env...)
	if manifestPath != "" {
		env = upsertEnv(env, envvars.EnvLaunchManifest, manifestPath)
	}
	if launch.LaunchID != "" {
		env = upsertEnv(env, envvars.EnvLaunchID, launch.LaunchID)
	}
	if legacy {
		extra, err := launch.LegacyEnv()
		if err != nil {
			slog.Warn("could not build legacy launch variables", "launch_id", launch.LaunchID, "error", err)
		}
		for _, entry := range extra {
			name, _, _ := strings.Cut(entry, "=")
			if len(entry) > MaxLaunchStringBytes {
				slog.Warn("legacy launch variable left out: too large", "launch_id", launch.LaunchID, "variable", name, "bytes", len(entry))
				continue
			}
			if lookupEnvValue(env, name) != "" {
				continue
			}
			env = append(env, entry)
		}
	}
	return env
}

// launchResult is what forge-python's runner writes on a startup failure, in
// .forge/launch-result-<launch_id>.json under its working directory.
type launchResult struct {
	Phase    string              `json:"phase"`
	Reason   launchevents.Reason `json:"reason"`
	Reported bool                `json:"reported"`
	// Cause is core's cause of a startup failure, when it classified it; a cause this node doesn't
	// know is read as unknown.
	Cause string `json:"cause,omitempty"`
}

func launchResultPath(workDir, launchID string) string {
	return filepath.Join(workDir, ".forge", "launch-result-"+sanitizePathComponent(launchID)+".json")
}

// readLaunchResult reads and removes a launch's result file.
func readLaunchResult(workDir, launchID string) (*launchResult, bool) {
	if workDir == "" || launchID == "" {
		return nil, false
	}
	path := launchResultPath(workDir, launchID)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	_ = os.Remove(path)
	var result launchResult
	if err := json.Unmarshal(data, &result); err != nil {
		slog.Warn("unreadable launch result", "path", path, "error", err)
		return nil, false
	}
	if result.Reason != "" && !launchevents.IsKnown(result.Reason) {
		result.Reason = launchevents.MapLegacyReason(string(result.Reason))
	}
	return &result, true
}

// startupFailure is the failure a launch result file reports.
type startupFailure struct {
	Reason launchevents.Reason
	Cause  launchevents.Cause
}

// terminalStartupFailure returns the failure of a result file and whether it ends the launch: the
// cause's verdict when it has one, the reason's otherwise.
func terminalStartupFailure(result *launchResult) (startupFailure, bool) {
	if result == nil || result.Phase != string(launchevents.PhaseFailed) || result.Reason == "" {
		return startupFailure{}, false
	}
	f := startupFailure{Reason: result.Reason}
	if result.Cause != "" {
		f.Cause = launchevents.ReadCause(result.Cause)
	}
	return f, launchevents.Verdict(f.Reason, f.Cause)
}

// agentReachedReady reports whether this launch of the agent published its ready event. It
// reads the guild's lifecycle topic only when the agent exits, so it costs nothing while the
// agent runs. Without a backend or a launch id, readiness cannot be known: the caller then
// falls back to the agent's run time alone.
func agentReachedReady(ctx context.Context, backend messaging.Backend, guildID, agentID, launchID string) (ready bool, known bool) {
	if backend == nil || launchID == "" {
		return false, false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	msgs, err := backend.GetMessagesForTopic(ctx, guildID, launchevents.Topic)
	if err != nil {
		return false, false
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Format != launchevents.EventFormat {
			continue
		}
		var event launchevents.Event
		if json.Unmarshal(msgs[i].Payload, &event) != nil {
			continue
		}
		if event.AgentID == agentID && event.LaunchID == launchID && event.Phase == launchevents.PhaseReady {
			return true, true
		}
	}
	return false, true
}

// shouldResetRestarts decides whether an exit starts a fresh run of restarts: only an agent
// that became ready and then ran stably earns one. Before it is ready, every exit counts
// toward crash_loop however long the start took.
func shouldResetRestarts(ctx context.Context, backend messaging.Backend, guildID, agentID, launchID string, startedAt time.Time) bool {
	if time.Since(startedAt) <= StableTime {
		return false
	}
	ready, known := agentReachedReady(ctx, backend, guildID, agentID, launchID)
	if !known {
		return true
	}
	return ready
}

// launchReporter writes a launch's failed status and publishes its typed event.
type launchReporter struct {
	statusStore AgentStatusStore
	publisher   *launchevents.Publisher
	nodeID      string
	// launchAttempt and launchGeneration are the placement attempt and generation the reported
	// launch runs.
	launchAttempt    int
	launchGeneration int64
}

// forLaunch returns the reporter for a launch's placement attempt and generation.
func (r launchReporter) forLaunch(attempt int, generation int64) launchReporter {
	r.launchAttempt = attempt
	r.launchGeneration = generation
	return r
}

func (r launchReporter) failed(ctx context.Context, guildID, agentID, launchID string, reason launchevents.Reason, cause launchevents.Cause, message string, publish bool, attempt *int) {
	terminal := launchevents.Verdict(reason, cause)
	logKey := agentlog.Key{GuildID: guildID, AgentID: agentID, LaunchID: launchID}
	agentlog.Default.Append(logKey, agentlog.SourceForge, fmt.Sprintf("launch failed (%s): %s", reason, message))
	agentlog.Default.End(logKey)
	putLaunchStatus(ctx, r.statusStore, guildID, agentID, &AgentStatusJSON{
		State: "failed", NodeID: r.nodeID, Timestamp: time.Now(),
		LaunchID: launchID, Attempt: r.launchAttempt, Generation: r.launchGeneration,
		Reason: string(reason), Terminal: terminal, Message: launchevents.CutMessage(message),
		Cause: string(cause), Fingerprint: launchevents.Fingerprint(reason, cause, message),
	})
	if publish && r.publisher != nil && launchID != "" {
		event := launchevents.FailedWith(guildID, agentID, launchID, reason, cause, message)
		if attempt != nil {
			a := *attempt
			maxAttempts := MaxRetries
			event.Attempt = &a
			event.MaxAttempts = &maxAttempts
		}
		if err := r.publisher.Publish(ctx, event); err != nil {
			slog.Warn("failed to publish launch event", "guild_id", guildID, "agent_id", agentID, "launch_id", launchID, "error", err)
		}
	}
}

// retrying publishes a node restart of a launch: the node restarts the agent's process itself,
// so the event is marked node_restart and its attempt counts restarts, not placements.
func (r launchReporter) retrying(ctx context.Context, guildID, agentID, launchID string, reason launchevents.Reason, cause launchevents.Cause, message string, attempt int, delay time.Duration) {
	if r.publisher == nil || launchID == "" {
		return
	}
	agentlog.Default.Append(agentlog.Key{GuildID: guildID, AgentID: agentID, LaunchID: launchID}, agentlog.SourceForge,
		fmt.Sprintf("restarting the agent in %s (restart %d): %s", delay.Round(time.Second), attempt, message))
	event := launchevents.Progress(guildID, agentID, launchID, launchevents.PhaseRetrying, message)
	reasonCopy := reason
	event.Reason = &reasonCopy
	event.Cause = launchevents.CausePtr(cause)
	event.Detail[launchevents.DetailScope] = launchevents.ScopeNodeRestart
	retryIn := delay.Seconds()
	event.RetryInS = &retryIn
	maxAttempts := MaxRetries
	event.Attempt = &attempt
	event.MaxAttempts = &maxAttempts
	next := time.Now().Add(delay).UTC().Format("2006-01-02T15:04:05.000000+00:00")
	event.NextRetryAt = &next
	if err := r.publisher.Publish(ctx, event); err != nil {
		slog.Warn("failed to publish launch event", "guild_id", guildID, "agent_id", agentID, "launch_id", launchID, "error", err)
	}
}
