//go:build !windows

package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/helper/envvars"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/secrets"
)

type memStatusStore struct {
	mu       sync.Mutex
	statuses map[string]AgentStatusJSON
}

func newMemStatusStore() *memStatusStore {
	return &memStatusStore{statuses: map[string]AgentStatusJSON{}}
}

func (m *memStatusStore) WriteStatus(_ context.Context, guildID, agentID string, status *AgentStatusJSON, _ time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.statuses[guildID+"/"+agentID] = *status
	return nil
}

func (m *memStatusStore) RefreshStatus(context.Context, string, string, time.Duration) error {
	return nil
}

func (m *memStatusStore) GetStatus(_ context.Context, guildID, agentID string) (*AgentStatusJSON, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	status, ok := m.statuses[guildID+"/"+agentID]
	if !ok {
		return nil, nil
	}
	return &status, nil
}

func (m *memStatusStore) DeleteStatus(_ context.Context, guildID, agentID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.statuses, guildID+"/"+agentID)
	return nil
}

type staticSecrets map[string]string

func (s staticSecrets) Resolve(_ context.Context, key string) (string, error) {
	if v, ok := s[key]; ok {
		return v, nil
	}
	return "", secrets.ErrSecretNotFound
}

// shellRegistry registers rustic_ai.core.test.Agent as a binary runtime running script under /bin/sh.
func shellRegistry(t *testing.T, script string) *registry.Registry {
	t.Helper()
	encoded, err := json.Marshal(script)
	require.NoError(t, err)
	return loadDispatcherTestRegistry(t, `
entries:
  - id: TestAgent
    class_name: "rustic_ai.core.test.Agent"
    runtime: binary
    executable: "/bin/sh"
    args: ["-c", `+string(encoded)+`]
`)
}

func largeGuild(guildID string, agentSpec protocol.AgentSpec, bytes int) *protocol.GuildSpec {
	return &protocol.GuildSpec{
		ID: guildID, Name: "Large guild", Description: "A guild whose spec exceeds 128 KiB",
		Agents:     []protocol.AgentSpec{agentSpec},
		Properties: map[string]interface{}{"blob": strings.Repeat("x", bytes)},
	}
}

func buildTestLaunch(t *testing.T, guild *protocol.GuildSpec, agentSpec *protocol.AgentSpec, requirements protocol.CredentialRequirements, provider secrets.SecretProvider) envvars.AgentLaunch {
	t.Helper()
	launch, err := envvars.BuildAgentLaunch(context.Background(), "", guild, agentSpec, requirements, provider, "org-1")
	require.NoError(t, err)
	return launch
}

func launchEventsOf(t *testing.T, backend *recordingInfraBackend, guildID string) []launchevents.Event {
	t.Helper()
	msgs, err := backend.GetMessagesForTopic(context.Background(), guildID, launchevents.Topic)
	require.NoError(t, err)
	events := make([]launchevents.Event, 0, len(msgs))
	for _, msg := range msgs {
		require.Equal(t, launchevents.EventFormat, msg.Format)
		var event launchevents.Event
		require.NoError(t, json.Unmarshal(msg.Payload, &event))
		events = append(events, event)
	}
	return events
}

// A 300 KB guild spec is over Linux's 128 KiB limit on one environment string. It reaches the
// agent through its launch manifest, so the launch starts.
func TestProcessSupervisorLaunchesLargeGuildThroughManifest(t *testing.T) {
	dataDir := t.TempDir()
	reg := shellRegistry(t, `cp "$FORGE_LAUNCH_MANIFEST" "$FORGE_AGENT_WORKDIR/manifest-copy.json"; printf %s "${FORGE_GUILD_JSON:-absent}" > "$FORGE_AGENT_WORKDIR/guild-env"; printf %s "$FORGE_LAUNCH_ID" > "$FORGE_AGENT_WORKDIR/launch-id"; sleep 30`)
	store := newMemStatusStore()
	sup := NewProcessSupervisor(store, WithWorkDirBase(dataDir), WithOrganizationID("org-1"), withProcessTerminationTimeouts(100*time.Millisecond, 2*time.Second))
	t.Cleanup(func() { _ = sup.StopAll(context.Background()) })

	agentSpec := protocol.AgentSpec{ID: "agent-big", Name: "Big", ClassName: "rustic_ai.core.test.Agent"}
	guild := largeGuild("guild-big", agentSpec, 300*1024)
	launch := buildTestLaunch(t, guild, &agentSpec, protocol.NewCredentialRequirements(), staticSecrets{})

	require.NoError(t, sup.Launch(context.Background(), guild.ID, &agentSpec, reg, launch))

	workDir := sup.resolveAgentWorkDir(guild.ID, agentSpec.ID)
	copyPath := filepath.Join(workDir, "manifest-copy.json")
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(workDir, "launch-id"))
		return err == nil
	}, 5*time.Second, 20*time.Millisecond)

	content, err := os.ReadFile(copyPath)
	require.NoError(t, err)
	var manifest envvars.LaunchManifest
	require.NoError(t, json.Unmarshal(content, &manifest))
	assert.Equal(t, envvars.ManifestSchemaVersion, manifest.SchemaVersion)
	assert.Equal(t, launch.LaunchID, manifest.LaunchID)
	require.NotNil(t, manifest.GuildSpec)
	assert.Len(t, manifest.GuildSpec.Properties["blob"], 300*1024)
	assert.Equal(t, agentSpec.ID, manifest.AgentSpec.ID)

	// The spec is too large for the legacy variable, so it was left out.
	guildEnv, err := os.ReadFile(filepath.Join(workDir, "guild-env"))
	require.NoError(t, err)
	assert.Equal(t, "absent", string(guildEnv))
	launchID, err := os.ReadFile(filepath.Join(workDir, "launch-id"))
	require.NoError(t, err)
	assert.Equal(t, launch.LaunchID, string(launchID))

	status, err := store.GetStatus(context.Background(), guild.ID, agentSpec.ID)
	require.NoError(t, err)
	require.NotNil(t, status)
	assert.Equal(t, "running", status.State)
	assert.Equal(t, launch.LaunchID, status.LaunchID)

	// The manifest is private to the node's user.
	manifestPath := sup.launchFiles.agentDir(guild.ID, agentSpec.ID) + "/launch-" + launch.LaunchID + ".json"
	info, err := os.Stat(manifestPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	dirInfo, err := os.Stat(filepath.Dir(manifestPath))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())

	require.NoError(t, sup.Stop(context.Background(), guild.ID, agentSpec.ID))
	_, err = os.Stat(manifestPath)
	assert.True(t, os.IsNotExist(err), "stop removes the launch manifest")
}

// A legacy variable that fits is still set for a binary runtime.
func TestProcessSupervisorSetsLegacyVariablesThatFitForBinaryRuntime(t *testing.T) {
	dataDir := t.TempDir()
	reg := shellRegistry(t, `printf %s "${FORGE_GUILD_JSON:-absent}" > "$FORGE_AGENT_WORKDIR/guild-env"; sleep 30`)
	sup := NewProcessSupervisor(nil, WithWorkDirBase(dataDir), withProcessTerminationTimeouts(100*time.Millisecond, 2*time.Second))
	t.Cleanup(func() { _ = sup.StopAll(context.Background()) })

	agentSpec := protocol.AgentSpec{ID: "agent-small", Name: "Small", ClassName: "rustic_ai.core.test.Agent"}
	guild := largeGuild("guild-small", agentSpec, 10)
	launch := buildTestLaunch(t, guild, &agentSpec, protocol.NewCredentialRequirements(), staticSecrets{})
	require.NoError(t, sup.Launch(context.Background(), guild.ID, &agentSpec, reg, launch))

	path := filepath.Join(sup.resolveAgentWorkDir(guild.ID, agentSpec.ID), "guild-env")
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(path)
		return err == nil && len(data) > 0
	}, 5*time.Second, 20*time.Millisecond)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var decoded protocol.GuildSpec
	require.NoError(t, json.Unmarshal(data, &decoded))
	assert.Equal(t, guild.ID, decoded.ID)
}

// A 200 KB secret cannot be passed to any process: the launch fails as a terminal
// launch_config_too_large naming the variable, and nothing is executed.
func TestProcessSupervisorRefusesOversizedSecretWithoutExec(t *testing.T) {
	dataDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "executed")
	reg := shellRegistry(t, `touch "`+marker+`"; sleep 30`)
	sup := NewProcessSupervisor(nil, WithWorkDirBase(dataDir))
	t.Cleanup(func() { _ = sup.StopAll(context.Background()) })

	agentSpec := protocol.AgentSpec{ID: "agent-secret", Name: "Secret", ClassName: "rustic_ai.core.test.Agent"}
	guild := largeGuild("guild-secret", agentSpec, 10)
	requirements := protocol.CredentialRequirements{Secrets: []protocol.SecretNeed{{Key: "BIG_SECRET", Env: "BIG_SECRET"}}}
	provider := staticSecrets{secrets.SecretStoreKey("org-1", "BIG_SECRET"): strings.Repeat("s", 200*1024)}
	launch := buildTestLaunch(t, guild, &agentSpec, requirements, provider)

	err := sup.Launch(context.Background(), guild.ID, &agentSpec, reg, launch)
	require.Error(t, err)
	var launchErr *LaunchError
	require.True(t, errors.As(err, &launchErr))
	assert.Equal(t, launchevents.ReasonLaunchConfigTooLarge, launchErr.Reason)
	assert.True(t, launchErr.Terminal())
	assert.Contains(t, err.Error(), "BIG_SECRET")
	assert.Contains(t, err.Error(), "204811 bytes")

	time.Sleep(200 * time.Millisecond)
	_, statErr := os.Stat(marker)
	assert.True(t, os.IsNotExist(statErr), "the agent must not be executed")
	state, _ := sup.Status(context.Background(), guild.ID, agentSpec.ID)
	assert.Equal(t, string(StateFailed), state)
	entries, _ := os.ReadDir(sup.launchFiles.agentDir(guild.ID, agentSpec.ID))
	assert.Empty(t, entries, "a failed launch leaves no manifest")
}

func TestLaunchFileLifecycle(t *testing.T) {
	dataDir := t.TempDir()
	reg := shellRegistry(t, `sleep 30`)
	sup := NewProcessSupervisor(nil, WithWorkDirBase(dataDir), WithOrganizationID("org-1"))
	t.Cleanup(func() { _ = sup.StopAll(context.Background()) })

	agentSpec := protocol.AgentSpec{ID: "agent-life", Name: "Life", ClassName: "rustic_ai.core.test.Agent"}
	guild := largeGuild("guild-life", agentSpec, 10)
	requirements := protocol.CredentialRequirements{Secrets: []protocol.SecretNeed{{Key: "API_TOKEN", Env: "API_TOKEN"}}}
	provider := staticSecrets{secrets.SecretStoreKey("org-1", "API_TOKEN"): "very-secret-value"}
	agentWithToken := agentSpec
	agentWithToken.Properties = map[string]interface{}{"manager_api_token": "manager-secret-token"}

	first := buildTestLaunch(t, guild, &agentWithToken, requirements, provider)
	require.NoError(t, sup.Launch(context.Background(), guild.ID, &agentSpec, reg, first))
	dir := sup.launchFiles.agentDir(guild.ID, agentSpec.ID)
	firstPath := filepath.Join(dir, "launch-"+first.LaunchID+".json")

	t.Run("no credentials in the file", func(t *testing.T) {
		content, err := os.ReadFile(firstPath)
		require.NoError(t, err)
		assert.NotContains(t, string(content), "very-secret-value")
		assert.NotContains(t, string(content), "manager-secret-token")
		assert.NotContains(t, string(content), "manager_api_token")
	})

	t.Run("a duplicate spawn is refused and keeps the running launch's file", func(t *testing.T) {
		second := buildTestLaunch(t, guild, &agentSpec, requirements, provider)
		err := sup.Launch(context.Background(), guild.ID, &agentSpec, reg, second)
		var already *AlreadyManagedError
		require.True(t, errors.As(err, &already))
		assert.Equal(t, first.LaunchID, already.LaunchID)
		_, statErr := os.Stat(firstPath)
		assert.NoError(t, statErr)
		_, statErr = os.Stat(filepath.Join(dir, "launch-"+second.LaunchID+".json"))
		assert.True(t, os.IsNotExist(statErr))
	})

	require.NoError(t, sup.Stop(context.Background(), guild.ID, agentSpec.ID))
	_, err := os.Stat(firstPath)
	require.True(t, os.IsNotExist(err))

	t.Run("an old launch's cleanup never removes a new launch's file", func(t *testing.T) {
		files := newLaunchFiles(dataDir, "node-1", "org-1")
		a := buildTestLaunch(t, guild, &agentSpec, requirements, provider)
		b := buildTestLaunch(t, guild, &agentSpec, requirements, provider)
		pathA, err := files.write(guild.ID, agentSpec.ID, a)
		require.NoError(t, err)
		pathB, err := files.write(guild.ID, agentSpec.ID, b)
		require.NoError(t, err)
		_, err = os.Stat(pathA)
		assert.True(t, os.IsNotExist(err), "a new launch removes the agent's earlier manifests")
		removeLaunchFile(pathA)
		_, err = os.Stat(pathB)
		assert.NoError(t, err)
		removeLaunchFile(pathB)
	})

	t.Run("stopping a guild's last launch removes its directory, not another guild's", func(t *testing.T) {
		files := newLaunchFiles(dataDir, "node-1", "org-1")
		other := largeGuild("guild-neighbour", agentSpec, 10)
		path, err := files.write(guild.ID, agentSpec.ID, buildTestLaunch(t, guild, &agentSpec, requirements, provider))
		require.NoError(t, err)
		otherPath, err := files.write(other.ID, agentSpec.ID, buildTestLaunch(t, other, &agentSpec, requirements, provider))
		require.NoError(t, err)

		removeLaunchFile(path)
		_, err = os.Stat(filepath.Join(files.nodeDir(), "org-1", guild.ID))
		assert.True(t, os.IsNotExist(err), "the guild's directory goes with its last launch")
		_, err = os.Stat(otherPath)
		assert.NoError(t, err)

		removeLaunchFile(otherPath)
		_, err = os.Stat(filepath.Join(files.nodeDir(), "org-1"))
		assert.True(t, os.IsNotExist(err), "the organization's directory goes with its last guild")
		_, err = os.Stat(files.base)
		assert.NoError(t, err, "the launch directory itself stays")
	})

	t.Run("sweep", func(t *testing.T) {
		files := newLaunchFiles(dataDir, "node-1", "org-1")
		other := largeGuild("guild-other", agentSpec, 10)
		_, err := files.write(guild.ID, agentSpec.ID, buildTestLaunch(t, guild, &agentSpec, requirements, provider))
		require.NoError(t, err)
		otherPath, err := files.write(other.ID, agentSpec.ID, buildTestLaunch(t, other, &agentSpec, requirements, provider))
		require.NoError(t, err)

		require.NoError(t, RemoveGuildLaunchFiles(dataDir, "org-1", guild.ID))
		_, err = os.Stat(filepath.Join(files.nodeDir(), "org-1", guild.ID))
		assert.True(t, os.IsNotExist(err))
		_, err = os.Stat(otherPath)
		assert.NoError(t, err, "removing one guild's manifests leaves the others")

		require.NoError(t, SweepLaunchFiles(dataDir, "node-1"))
		_, err = os.Stat(files.nodeDir())
		assert.True(t, os.IsNotExist(err))
	})

	t.Run("nodes sharing a data directory keep their own files", func(t *testing.T) {
		mine := newLaunchFiles(dataDir, "node-a", "org-1")
		theirs := newLaunchFiles(dataDir, "node-b", "org-1")
		minePath, err := mine.write(guild.ID, agentSpec.ID, buildTestLaunch(t, guild, &agentSpec, requirements, provider))
		require.NoError(t, err)
		theirPath, err := theirs.write(guild.ID, agentSpec.ID, buildTestLaunch(t, guild, &agentSpec, requirements, provider))
		require.NoError(t, err)
		assert.NotEqual(t, filepath.Dir(minePath), filepath.Dir(theirPath))

		require.NoError(t, SweepLaunchFiles(dataDir, "node-a"))
		_, err = os.Stat(minePath)
		assert.True(t, os.IsNotExist(err), "a node's sweep removes its own files")
		_, err = os.Stat(theirPath)
		assert.NoError(t, err, "a node's sweep leaves another node's files")

		// The last launch's cleanup prunes up to the node's directory and keeps the launch root.
		removeLaunchFile(theirPath)
		_, err = os.Stat(theirs.nodeDir())
		assert.True(t, os.IsNotExist(err))
		_, err = os.Stat(theirs.base)
		assert.NoError(t, err, "the launch directory itself stays")

		// A deleted guild's files go on every node.
		a, err := mine.write(guild.ID, agentSpec.ID, buildTestLaunch(t, guild, &agentSpec, requirements, provider))
		require.NoError(t, err)
		b, err := theirs.write(guild.ID, agentSpec.ID, buildTestLaunch(t, guild, &agentSpec, requirements, provider))
		require.NoError(t, err)
		require.NoError(t, RemoveGuildLaunchFiles(dataDir, "org-1", guild.ID))
		for _, path := range []string{a, b} {
			_, err = os.Stat(path)
			assert.True(t, os.IsNotExist(err), path)
		}
	})
}

func TestCheckLaunchSize(t *testing.T) {
	small := []string{"A=b"}
	require.NoError(t, checkLaunchSizeFor("linux", []string{"/bin/true"}, small))

	err := checkLaunchSizeFor("linux", []string{"/bin/true"}, []string{"FORGE_GUILD_JSON=" + strings.Repeat("x", MaxLaunchStringBytes)})
	require.Error(t, err)
	assert.Equal(t, launchevents.ReasonLaunchConfigTooLarge, LaunchFailureReason(err, ""))
	assert.Contains(t, err.Error(), "FORGE_GUILD_JSON")

	// Exactly at the limit passes.
	atLimit := "K=" + strings.Repeat("x", MaxLaunchStringBytes-2)
	require.NoError(t, checkLaunchSizeFor("linux", nil, []string{atLimit}))

	// Many strings each under the limit can still exceed the total.
	many := make([]string, 0, 20)
	for i := 0; i < 20; i++ {
		many = append(many, "K="+strings.Repeat("x", 120*1024))
	}
	err = checkLaunchSizeFor("linux", nil, many)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the limit is 2097152 bytes")
	require.Error(t, checkLaunchSizeFor("darwin", nil, many[:10]))

	err = checkLaunchSizeFor("linux", []string{strings.Repeat("a", MaxLaunchStringBytes+1)}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "argument 0")

	require.Error(t, checkLaunchSizeFor("windows", []string{strings.Repeat("a", 40000)}, nil))
}

func errE2BIG() error { return syscall.E2BIG }

func TestReasonForStartErrorClassifiesErrno(t *testing.T) {
	err := classifyStartError(&os.PathError{Op: "fork/exec", Path: "/bin/sh", Err: errE2BIG()})
	assert.Equal(t, launchevents.ReasonLaunchConfigTooLarge, LaunchFailureReason(err, ""))
	err = classifyStartError(&os.PathError{Op: "fork/exec", Path: "/nope", Err: os.ErrNotExist})
	assert.Equal(t, launchevents.ReasonExecFailed, LaunchFailureReason(err, ""))
}

// startResultAgent starts an agent whose runner writes result and exits.
func startResultAgent(t *testing.T, sup *ProcessSupervisor, guildID, agentID, launchID, result string) *ManagedAgent {
	t.Helper()
	agent := NewManagedAgent(guildID, agentID)
	agent.LaunchID = launchID
	sup.mu.Lock()
	sup.agents[scopedAgentKey(guildID, agentID)] = agent
	sup.mu.Unlock()
	script := `mkdir -p .forge && printf '%s' '` + result + `' > ".forge/launch-result-$FORGE_LAUNCH_ID.json"; exit 1`
	env := []string{envvars.EnvLaunchID + "=" + launchID}
	require.NoError(t, sup.startProcess(context.Background(), guildID, agent, &protocol.AgentSpec{ID: agentID}, []string{"/bin/sh", "-c", script}, env))
	return agent
}

func TestProcessSupervisorStopsOnTerminalStartupFailure(t *testing.T) {
	for _, tc := range []struct {
		name      string
		reported  bool
		wantEvent bool
	}{
		{name: "unreported failure is published", reported: false, wantEvent: true},
		{name: "reported failure is not published twice", reported: true, wantEvent: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := newRecordingInfraBackend()
			pub, err := launchevents.NewPublisher(backend)
			require.NoError(t, err)
			store := newMemStatusStore()
			sup := NewProcessSupervisor(store, WithWorkDirBase(t.TempDir()), WithLaunchEventPublisher(pub))
			guildID, agentID, launchID := "guild-result", "agent-result", launchevents.NewLaunchID()
			result := `{"phase":"failed","reason":"invalid_spec","reported":false}`
			if tc.reported {
				result = `{"phase":"failed","reason":"invalid_spec","reported":true}`
			}
			agent := startResultAgent(t, sup, guildID, agentID, launchID, result)

			require.Eventually(t, func() bool { return agent.GetState() == StateFailed }, 5*time.Second, 20*time.Millisecond)
			// No restart follows a terminal startup failure.
			time.Sleep(1500 * time.Millisecond)
			assert.Equal(t, StateFailed, agent.GetState())
			assert.Equal(t, 0, agent.RestartCount)

			status, err := store.GetStatus(context.Background(), guildID, agentID)
			require.NoError(t, err)
			require.NotNil(t, status)
			assert.Equal(t, "failed", status.State)
			assert.Equal(t, launchID, status.LaunchID)
			assert.Equal(t, string(launchevents.ReasonInvalidSpec), status.Reason)
			assert.True(t, status.Terminal)

			events := launchEventsOf(t, backend, guildID)
			if !tc.wantEvent {
				assert.Empty(t, events)
				return
			}
			require.Len(t, events, 1)
			assert.Equal(t, launchevents.PhaseFailed, events[0].Phase)
			require.NotNil(t, events[0].Reason)
			assert.Equal(t, launchevents.ReasonInvalidSpec, *events[0].Reason)
			assert.True(t, events[0].Terminal)
			assert.Equal(t, launchID, events[0].LaunchID)
			_, statErr := os.Stat(launchResultPath(agent.WorkDir, launchID))
			assert.True(t, os.IsNotExist(statErr), "the result file is consumed")
		})
	}
}

func TestProcessSupervisorRetriesNonTerminalStartupFailure(t *testing.T) {
	backend := newRecordingInfraBackend()
	pub, err := launchevents.NewPublisher(backend)
	require.NoError(t, err)
	sup := NewProcessSupervisor(newMemStatusStore(), WithWorkDirBase(t.TempDir()), WithLaunchEventPublisher(pub))
	guildID, agentID, launchID := "guild-retry", "agent-retry", launchevents.NewLaunchID()
	startResultAgent(t, sup, guildID, agentID, launchID, `{"phase":"failed","reason":"agent_init_failed","reported":true}`)
	t.Cleanup(func() { _ = sup.Stop(context.Background(), guildID, agentID) })

	require.Eventually(t, func() bool { return len(launchEventsOf(t, backend, guildID)) > 0 }, 5*time.Second, 20*time.Millisecond)
	events := launchEventsOf(t, backend, guildID)
	assert.Equal(t, launchevents.PhaseRetrying, events[0].Phase)
	assert.False(t, events[0].Terminal)
	require.NotNil(t, events[0].Attempt)
	assert.Equal(t, 1, *events[0].Attempt)
}

// An agent that never became ready does not earn a fresh run of restarts however long it ran:
// it ends in crash_loop.
func TestProcessSupervisorCrashLoopCountsUntilReady(t *testing.T) {
	backend := newRecordingInfraBackend()
	pub, err := launchevents.NewPublisher(backend)
	require.NoError(t, err)
	store := newMemStatusStore()
	sup := NewProcessSupervisor(store, WithWorkDirBase(t.TempDir()), WithLaunchEventPublisher(pub), WithMessagingBackend(backend))
	guildID, agentID, launchID := "guild-loop", "agent-loop", launchevents.NewLaunchID()

	agent := NewManagedAgent(guildID, agentID)
	agent.LaunchID = launchID
	agent.RestartCount = MaxRetries
	sup.mu.Lock()
	sup.agents[scopedAgentKey(guildID, agentID)] = agent
	sup.mu.Unlock()
	require.NoError(t, sup.startProcess(context.Background(), guildID, agent, &protocol.AgentSpec{ID: agentID}, []string{"/bin/sh", "-c", "exit 3"}, nil))

	require.Eventually(t, func() bool { return agent.GetState() == StateFailed }, 5*time.Second, 20*time.Millisecond)
	status, err := store.GetStatus(context.Background(), guildID, agentID)
	require.NoError(t, err)
	require.NotNil(t, status)
	assert.Equal(t, string(launchevents.ReasonCrashLoop), status.Reason)
	assert.True(t, status.Terminal)
	events := launchEventsOf(t, backend, guildID)
	require.Len(t, events, 1)
	require.NotNil(t, events[0].Reason)
	assert.Equal(t, launchevents.ReasonCrashLoop, *events[0].Reason)
	assert.True(t, events[0].Terminal)
}

func TestShouldResetRestartsRequiresReadiness(t *testing.T) {
	ctx := context.Background()
	backend := newRecordingInfraBackend()
	pub, err := launchevents.NewPublisher(backend)
	require.NoError(t, err)
	longAgo := time.Now().Add(-2 * StableTime)

	// Ran long but never became ready: the count stands.
	assert.False(t, shouldResetRestarts(ctx, backend, "g", "a", "L1", longAgo))
	// Became ready, but did not stay up: the count stands.
	require.NoError(t, pub.Publish(ctx, launchevents.Progress("g", "a", "L1", launchevents.PhaseReady, "ready")))
	assert.False(t, shouldResetRestarts(ctx, backend, "g", "a", "L1", time.Now()))
	// Became ready and stayed up: a fresh run of restarts.
	assert.True(t, shouldResetRestarts(ctx, backend, "g", "a", "L1", longAgo))
	// Another launch's ready event does not count.
	assert.False(t, shouldResetRestarts(ctx, backend, "g", "a", "L2", longAgo))
	// Without a way to know readiness, the run time alone decides, as before.
	assert.True(t, shouldResetRestarts(ctx, nil, "g", "a", "L1", longAgo))
}

func TestDispatcherReportsSandboxUnavailable(t *testing.T) {
	reg := loadDispatcherTestRegistry(t, `
entries:
  - id: DockerAgent
    class_name: "rustic_ai.core.test.Docker"
    runtime: docker
    image: "busybox:latest"
  - id: PlainAgent
    class_name: "rustic_ai.core.test.Plain"
    runtime: binary
    executable: "/bin/true"
`)
	process := &stubSupervisor{}

	// A docker agent on a node without docker no longer falls back to a plain process.
	d := NewDispatchingSupervisor("", "direct", process, nil, nil)
	err := d.Launch(context.Background(), "g", &protocol.AgentSpec{ID: "a", ClassName: "rustic_ai.core.test.Docker"}, reg, envvars.AgentLaunch{LaunchID: "L"})
	require.Error(t, err)
	assert.Equal(t, launchevents.ReasonSandboxUnavailable, LaunchFailureReason(err, ""))
	assert.False(t, process.launched)

	// A node forced into bubblewrap runs nothing outside it.
	d = NewDispatchingSupervisor("bwrap", "direct", process, nil, nil)
	err = d.Launch(context.Background(), "g", &protocol.AgentSpec{ID: "b", ClassName: "rustic_ai.core.test.Plain"}, reg, envvars.AgentLaunch{LaunchID: "L"})
	require.Error(t, err)
	assert.Equal(t, launchevents.ReasonSandboxUnavailable, LaunchFailureReason(err, ""))
	assert.False(t, process.launched)

	// A plain agent still runs as a process.
	d = NewDispatchingSupervisor("", "direct", process, nil, nil)
	require.NoError(t, d.Launch(context.Background(), "g", &protocol.AgentSpec{ID: "c", ClassName: "rustic_ai.core.test.Plain"}, reg, envvars.AgentLaunch{LaunchID: "L"}))
	assert.True(t, process.launched)
}

func TestBubblewrapLaunchMounts(t *testing.T) {
	args := withLaunchMounts([]string{"--unshare-all", "--bind", "/home/u/.forge", "/home/u/.forge", "--", "python"}, "/work", "/home/u/.forge/data/launch/x.json")
	assert.Equal(t, []string{
		"--unshare-all", "--bind", "/home/u/.forge", "/home/u/.forge",
		"--bind", "/work", "/work", "--chdir", "/work",
		"--ro-bind", "/home/u/.forge/data/launch/x.json", "/home/u/.forge/data/launch/x.json",
		"--", "python",
	}, args)
}
