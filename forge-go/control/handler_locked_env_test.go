package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/forgepath"
	"github.com/rustic-ai/forge/forge-go/infraevents"
	"github.com/rustic-ai/forge/forge-go/lockedenv"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/secrets"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

// recordingStatusStore is a status store that also keeps environment records.
type recordingStatusStore struct {
	*fakeStatusStore
	mu      sync.Mutex
	records map[string]*lockedenv.Record
}

func (r *recordingStatusStore) WriteEnvironment(_ context.Context, guildID, agentID string, record *lockedenv.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.records[guildID+":"+agentID] = record
	return nil
}

func (r *recordingStatusStore) GetEnvironment(_ context.Context, guildID, agentID string) (*lockedenv.Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.records[guildID+":"+agentID], nil
}

// lockedTestSetup installs a lock in a scratch Forge home and fakes uv for
// lockedenv. checkFails makes `uv pip check` fail, so the build re-resolves.
func lockedTestSetup(t *testing.T, checkFails bool) (*protocol.AgentLock, *[]string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("FORGE_HOME", home)
	t.Setenv("FORGE_APPS_DIR", filepath.Join(home, "apps"))
	t.Setenv("FORGE_EXTRA_DEPS", "")
	t.Setenv("FORGE_UV_PYTHON", "3.13")
	t.Setenv("FORGE_APP_TRUST_MODE", "")
	forgepath.SetHome(home)
	t.Cleanup(func() { forgepath.SetHome("") })
	content := "httpx==0.28.1 \\\n    --hash=sha256:aaaa\n"
	sum := sha256.Sum256([]byte(content))
	lock := &protocol.AgentLock{App: "ai.example.chat", Version: "1.0.0", File: "locks/agent.txt", SHA256: hex.EncodeToString(sum[:])}
	path, err := lockedenv.LockPath(lock)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))

	var mu sync.Mutex
	calls := &[]string{}
	checks := 0
	previous := lockedenv.Run
	lockedenv.Run = func(_ context.Context, _ string, args, _ []string) ([]byte, error) {
		mu.Lock()
		*calls = append(*calls, strings.Join(args, " "))
		mu.Unlock()
		switch {
		case args[0] == "venv":
			return nil, os.MkdirAll(args[len(args)-1], 0o755)
		case args[0] == "pip" && args[1] == "check":
			// The lock doesn't fit; re-resolving fixes it.
			mu.Lock()
			checks++
			first := checks == 1
			mu.Unlock()
			if checkFails && first {
				return []byte("httpx needs h11"), assert.AnError
			}
		case args[0] == "pip" && args[1] == "freeze":
			return []byte("httpx==0.28.1\n"), nil
		}
		return nil, nil
	}
	t.Cleanup(func() { lockedenv.Run = previous })
	return lock, calls
}

func newLockedTestHandler(t *testing.T, ctx context.Context, sup supervisor.AgentSupervisor, store supervisor.AgentStatusStore) (*ControlQueueHandler, *recordingEventBackend) {
	t.Helper()
	mr, err := miniredis.Run()
	require.NoError(t, err)
	t.Cleanup(mr.Close)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	reg := loadTestRegistry(t, `entries:
  - id: TestAgent
    class_name: "rustic_ai.core.test.Agent"
    runtime: uvx
    package: test-package
`)
	backend := newRecordingEventBackend()
	publisher, err := infraevents.NewPublisher(backend)
	require.NoError(t, err)
	prewarmer, err := dependencies.NewCoordinator(dependencies.Config{
		Context: ctx, Registry: reg, Publisher: publisher, NodeID: "node-a", Workers: 1,
		UVXPath: "uvx", UVPath: "uv", Python: "3.13", UVVersion: "uvx 1",
		Run: func(context.Context, string, []string, []string) error { return nil },
	})
	require.NoError(t, err)
	handler := NewControlQueueHandler(
		NewRedisControlTransport(rdb), reg, secrets.NewEnvSecretProvider(), sup, nil,
		WithStatusStore(store), WithNodeID("node-a"),
		WithInfraEventPublisher(publisher), WithDependencyPrewarmer(prewarmer),
	)
	return handler, backend
}

func TestHandleSpawnRecordsReResolvedLockedEnvironment(t *testing.T) {
	lock, calls := lockedTestSetup(t, true)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	store := &recordingStatusStore{fakeStatusStore: newFakeStatusStore(), records: map[string]*lockedenv.Record{}}
	sup := newOrderTrackingSupervisor()
	handler, backend := newLockedTestHandler(t, ctx, sup, store)

	handler.handleSpawn(ctx, &protocol.SpawnRequest{
		RequestID: "req-locked", GuildID: "g1",
		AgentSpec: protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.core.test.Agent", ForgeLock: lock},
	})

	sup.mu.Lock()
	assert.Contains(t, sup.launched, "g1::a1")
	sup.mu.Unlock()
	assert.NotEmpty(t, *calls, "the host environment wasn't built")

	record, err := store.GetEnvironment(ctx, "g1", "a1")
	require.NoError(t, err)
	require.NotNil(t, record)
	assert.Equal(t, "node-a", record.Node)
	assert.Equal(t, lockedenv.StatusReResolved, record.Status)
	assert.Equal(t, []string{"httpx==0.28.1"}, record.Packages)

	// The completed event says the environment was re-resolved.
	msgs, err := backend.GetMessagesForTopic(ctx, "g1", infraevents.Topic)
	require.NoError(t, err)
	var completed *infraevents.Event
	for _, msg := range msgs {
		var event infraevents.Event
		require.NoError(t, json.Unmarshal(msg.Payload, &event))
		if event.Kind == "dependency.prepare.completed" {
			completed = &event
		}
	}
	require.NotNil(t, completed)
	assert.Equal(t, lockedenv.StatusReResolved, completed.Detail["status"])
	assert.Equal(t, infraevents.SeverityWarn, completed.Severity)
	assert.Contains(t, completed.Detail["problem"], "h11")
}

func TestHandleSpawnSkipsHostEnvironmentForContainerAgents(t *testing.T) {
	lock, calls := lockedTestSetup(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	store := &recordingStatusStore{fakeStatusStore: newFakeStatusStore(), records: map[string]*lockedenv.Record{}}
	process, docker := newOrderTrackingSupervisor(), newOrderTrackingSupervisor()
	sup := supervisor.NewDispatchingSupervisor("docker", "", process, docker, nil)
	handler, _ := newLockedTestHandler(t, ctx, sup, store)

	handler.handleSpawn(ctx, &protocol.SpawnRequest{
		RequestID: "req-docker", GuildID: "g1",
		AgentSpec: protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.core.test.Agent", ForgeLock: lock},
	})

	docker.mu.Lock()
	assert.Contains(t, docker.launched, "g1::a1")
	docker.mu.Unlock()
	assert.Empty(t, *calls, "a host environment was built for a container agent")
	record, err := store.GetEnvironment(ctx, "g1", "a1")
	require.NoError(t, err)
	assert.Nil(t, record)
}
