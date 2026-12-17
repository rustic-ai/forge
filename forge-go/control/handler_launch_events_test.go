package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/helper/envvars"
	"github.com/rustic-ai/forge/forge-go/infraevents"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/secrets"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

// scriptedSupervisor fails, blocks or succeeds as a test needs.
type scriptedSupervisor struct {
	mu       sync.Mutex
	err      error
	delay    time.Duration
	launches []envvars.AgentLaunch
}

func (s *scriptedSupervisor) Launch(_ context.Context, _ string, _ *protocol.AgentSpec, _ *registry.Registry, launch envvars.AgentLaunch) error {
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.launches = append(s.launches, launch)
	return s.err
}
func (s *scriptedSupervisor) Stop(context.Context, string, string) error { return nil }
func (s *scriptedSupervisor) Status(context.Context, string, string) (string, error) {
	return "running", nil
}
func (s *scriptedSupervisor) StopAll(context.Context) error { return nil }

// historyStatusStore keeps every status written, in order.
type historyStatusStore struct {
	*fakeStatusStore
	mu      sync.Mutex
	history []supervisor.AgentStatusJSON
}

func (h *historyStatusStore) WriteStatus(ctx context.Context, guildID, agentID string, status *supervisor.AgentStatusJSON, ttl time.Duration) error {
	h.mu.Lock()
	h.history = append(h.history, *status)
	h.mu.Unlock()
	return h.fakeStatusStore.WriteStatus(ctx, guildID, agentID, status, ttl)
}

func (h *historyStatusStore) PutStatusGuarded(ctx context.Context, guildID, agentID string, status *supervisor.AgentStatusJSON, ttl time.Duration) (bool, error) {
	written, err := h.fakeStatusStore.PutStatusGuarded(ctx, guildID, agentID, status, ttl)
	if written {
		h.mu.Lock()
		h.history = append(h.history, *status)
		h.mu.Unlock()
	}
	return written, err
}

func (h *historyStatusStore) states() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, 0, len(h.history))
	for _, s := range h.history {
		out = append(out, s.State)
	}
	return out
}

type launchEventFixture struct {
	rdb     *redis.Client
	store   *historyStatusStore
	backend *recordingEventBackend
	reg     *registry.Registry
	infra   *infraevents.Publisher
	launch  *launchevents.Publisher
}

func newLaunchEventFixture(t *testing.T, registryYAML string) *launchEventFixture {
	t.Helper()
	mr, err := miniredis.Run()
	require.NoError(t, err)
	t.Cleanup(mr.Close)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	backend := newRecordingEventBackend()
	infra, err := infraevents.NewPublisher(backend)
	require.NoError(t, err)
	launch, err := launchevents.NewPublisher(backend)
	require.NoError(t, err)
	return &launchEventFixture{
		rdb: rdb, store: &historyStatusStore{fakeStatusStore: newFakeStatusStore()}, backend: backend,
		reg: loadTestRegistry(t, registryYAML), infra: infra, launch: launch,
	}
}

func (f *launchEventFixture) handler(sup supervisor.AgentSupervisor, opts ...HandlerOption) *ControlQueueHandler {
	base := []HandlerOption{
		WithStatusStore(f.store), WithNodeID("test-node"),
		WithInfraEventPublisher(f.infra), WithLaunchEventPublisher(f.launch),
	}
	return NewControlQueueHandlerWithFactory(NewRedisControlTransport(f.rdb), f.reg, secrets.NewEnvSecretProvider(),
		func(string) supervisor.AgentSupervisor { return sup }, nil, append(base, opts...)...)
}

func (f *launchEventFixture) events(t *testing.T, guildID string) []launchevents.Event {
	t.Helper()
	msgs, err := f.backend.GetMessagesForTopic(context.Background(), guildID, launchevents.Topic)
	require.NoError(t, err)
	out := make([]launchevents.Event, 0, len(msgs))
	for _, msg := range msgs {
		require.Equal(t, launchevents.EventFormat, msg.Format)
		require.NotNil(t, msg.Sender.ID)
		var event launchevents.Event
		require.NoError(t, json.Unmarshal(msg.Payload, &event))
		assert.Equal(t, *msg.Sender.ID, event.AgentID, "an event is sent as the agent it is about")
		out = append(out, event)
	}
	return out
}

func (f *launchEventFixture) errorResponse(t *testing.T, requestID string) string {
	t.Helper()
	res, err := f.rdb.BRPop(context.Background(), 2*time.Second, "forge:control:response:"+requestID).Result()
	require.NoError(t, err)
	var body protocol.ErrorResponse
	require.NoError(t, json.Unmarshal([]byte(res[1]), &body))
	require.False(t, body.Success)
	return body.Error
}

const binaryRegistry = `entries:
  - id: TestAgent
    class_name: "rustic_ai.core.test.Agent"
    runtime: binary
    executable: "/bin/echo"
`

// assertFailed checks that a failure branch wrote the failed status of its launch and published
// one typed failed event with the same reason.
func assertFailed(t *testing.T, f *launchEventFixture, guildID, agentID, launchID string, reason launchevents.Reason) {
	t.Helper()
	status, err := f.store.GetStatus(context.Background(), guildID, agentID)
	require.NoError(t, err)
	require.NotNil(t, status)
	assert.Equal(t, "failed", status.State)
	assert.Equal(t, launchID, status.LaunchID)
	assert.Equal(t, string(reason), status.Reason)
	assert.Equal(t, launchevents.IsTerminal(reason), status.Terminal)
	assert.Equal(t, "test-node", status.NodeID)

	// A stage under way when the launch failed published its preparing event first.
	var events []launchevents.Event
	for _, e := range f.events(t, guildID) {
		if e.Phase != launchevents.PhasePreparing {
			events = append(events, e)
		}
	}
	require.Len(t, events, 1)
	assert.Equal(t, launchevents.PhaseFailed, events[0].Phase)
	require.NotNil(t, events[0].Reason)
	assert.Equal(t, reason, *events[0].Reason)
	assert.Equal(t, launchevents.IsTerminal(reason), events[0].Terminal)
	assert.Equal(t, launchID, events[0].LaunchID)
	assert.Equal(t, agentID, events[0].AgentID)
	assert.Equal(t, launchevents.Source, events[0].Source)
}

func TestHandleSpawn_FailureBranchesReportTypedFailures(t *testing.T) {
	t.Run("registry lookup", func(t *testing.T) {
		f := newLaunchEventFixture(t, binaryRegistry)
		h := f.handler(&scriptedSupervisor{})
		h.handleSpawn(context.Background(), &protocol.SpawnRequest{
			RequestID: "r1", LaunchID: "L-registry", GuildID: "g1",
			AgentSpec: protocol.AgentSpec{ID: "a1", ClassName: "missing.Agent"},
		})
		assert.Contains(t, f.errorResponse(t, "r1"), "failed to lookup agent class")
		assertFailed(t, f, "g1", "a1", "L-registry", launchevents.ReasonAgentClassNotFound)
	})

	t.Run("no supervisor", func(t *testing.T) {
		f := newLaunchEventFixture(t, binaryRegistry)
		h := f.handler(nil)
		h.handleSpawn(context.Background(), &protocol.SpawnRequest{
			RequestID: "r2", LaunchID: "L-nosup", GuildID: "g1",
			AgentSpec: protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.core.test.Agent"},
		})
		assert.Contains(t, f.errorResponse(t, "r2"), "no supervisor available")
		assertFailed(t, f, "g1", "a1", "L-nosup", launchevents.ReasonSandboxUnavailable)
	})

	t.Run("dependency preparation", func(t *testing.T) {
		f := newLaunchEventFixture(t, `entries:
  - id: TestAgent
    class_name: "rustic_ai.core.test.Agent"
    runtime: uvx
    package: test-package
`)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		prewarmer, err := dependencies.NewCoordinator(dependencies.Config{
			Context: ctx, Registry: f.reg, Publisher: f.infra, NodeID: "test-node", Workers: 1,
			UVXPath: "uvx", UVPath: "uv", Python: "3.13.13", UVVersion: "uvx 1",
			Run: func(_ context.Context, executable string, _ []string, _ []string) error {
				if executable == "uv" {
					return nil
				}
				return errors.New("package index unavailable")
			},
		})
		require.NoError(t, err)
		sup := &scriptedSupervisor{}
		h := f.handler(sup, WithDependencyPrewarmer(prewarmer))
		h.handleSpawn(ctx, &protocol.SpawnRequest{
			RequestID: "r3", LaunchID: "L-deps", GuildID: "g1",
			AgentSpec: protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.core.test.Agent"},
		})
		assert.Contains(t, f.errorResponse(t, "r3"), "dependency_preparation_failed")
		assert.Empty(t, sup.launches)
		assertFailed(t, f, "g1", "a1", "L-deps", launchevents.ReasonDependencyInstall)
		events := f.events(t, "g1")
		require.Len(t, events, 2)
		assert.Equal(t, launchevents.PhasePreparing, events[0].Phase, "the packages stage published at its start")
		require.NotNil(t, events[0].PreparingStage)
		assert.Equal(t, launchevents.StagePackages, *events[0].PreparingStage)
	})

	t.Run("missing credential", func(t *testing.T) {
		f := newLaunchEventFixture(t, binaryRegistry)
		sup := &scriptedSupervisor{}
		h := f.handler(sup)
		h.handleSpawn(context.Background(), &protocol.SpawnRequest{
			RequestID: "r4", LaunchID: "L-cred", GuildID: "g1",
			AgentSpec:    protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.core.test.Agent"},
			Requirements: protocol.CredentialRequirements{Secrets: []protocol.SecretNeed{{Key: "FORGE_TEST_UNSET_SECRET_XYZ", Env: "FORGE_TEST_UNSET_SECRET_XYZ"}}},
		})
		assert.Contains(t, f.errorResponse(t, "r4"), "FORGE_TEST_UNSET_SECRET_XYZ")
		assert.Empty(t, sup.launches)
		assertFailed(t, f, "g1", "a1", "L-cred", launchevents.ReasonCredentialMissing)
	})

	t.Run("every missing credential is named", func(t *testing.T) {
		f := newLaunchEventFixture(t, binaryRegistry)
		sup := &scriptedSupervisor{}
		h := f.handler(sup)
		h.handleSpawn(context.Background(), &protocol.SpawnRequest{
			RequestID: "r4b", LaunchID: "L-creds", GuildID: "g1",
			AgentSpec: protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.core.test.Agent"},
			Requirements: protocol.CredentialRequirements{Secrets: []protocol.SecretNeed{
				{Key: "FORGE_TEST_UNSET_SECRET_B", Env: "FORGE_TEST_UNSET_SECRET_B", Label: "Second key"},
				{Key: "FORGE_TEST_UNSET_SECRET_A", Env: "FORGE_TEST_UNSET_SECRET_A", Label: "First key"},
			}},
		})
		assert.Empty(t, sup.launches)
		assertFailed(t, f, "g1", "a1", "L-creds", launchevents.ReasonCredentialMissing)
		events := f.events(t, "g1")
		labels := []string{}
		for _, need := range events[0].MissingCredentials {
			assert.Equal(t, "secret", need.Kind)
			require.NotNil(t, need.Key)
			labels = append(labels, need.Label+"="+*need.Key)
		}
		assert.Equal(t, []string{"First key=FORGE_TEST_UNSET_SECRET_A", "Second key=FORGE_TEST_UNSET_SECRET_B"}, labels)
		status, err := f.store.GetStatus(context.Background(), "g1", "a1")
		require.NoError(t, err)
		assert.Len(t, status.MissingCredentials, 2, "the status carries them to the scheduler")
	})

	t.Run("supervisor launch with a typed reason", func(t *testing.T) {
		f := newLaunchEventFixture(t, binaryRegistry)
		h := f.handler(&scriptedSupervisor{err: &supervisor.LaunchError{
			Reason: launchevents.ReasonLaunchConfigTooLarge, Err: errors.New("launch config too large: environment variable BIG is 204811 bytes"),
		}})
		h.handleSpawn(context.Background(), &protocol.SpawnRequest{
			RequestID: "r5", LaunchID: "L-big", GuildID: "g1",
			AgentSpec: protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.core.test.Agent"},
		})
		assert.Contains(t, f.errorResponse(t, "r5"), "BIG is 204811 bytes")
		assertFailed(t, f, "g1", "a1", "L-big", launchevents.ReasonLaunchConfigTooLarge)
		events := f.events(t, "g1")
		assert.Contains(t, events[0].Message, "BIG is 204811 bytes")
	})

	t.Run("supervisor launch with an untyped error", func(t *testing.T) {
		f := newLaunchEventFixture(t, binaryRegistry)
		h := f.handler(&scriptedSupervisor{err: errors.New("fork/exec /bin/echo: permission denied")})
		h.handleSpawn(context.Background(), &protocol.SpawnRequest{
			RequestID: "r6", LaunchID: "L-exec", GuildID: "g1",
			AgentSpec: protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.core.test.Agent"},
		})
		f.errorResponse(t, "r6")
		assertFailed(t, f, "g1", "a1", "L-exec", launchevents.ReasonExecFailed)
	})
}

func TestHandleSpawn_MintsLaunchIDAndReportsStarted(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := &scriptedSupervisor{}
	h := f.handler(sup)
	req := &protocol.SpawnRequest{
		RequestID: "r-ok", GuildID: "g1",
		AgentSpec: protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.core.test.Agent"},
	}
	h.handleSpawn(context.Background(), req)

	require.Len(t, sup.launches, 1)
	launchID := sup.launches[0].LaunchID
	require.Len(t, launchID, 26)
	assert.Equal(t, launchID, req.LaunchID)
	assert.Equal(t, launchID, sup.launches[0].Manifest.LaunchID)

	status, err := f.store.GetStatus(context.Background(), "g1", "a1")
	require.NoError(t, err)
	assert.Equal(t, launchID, status.LaunchID)

	events := f.events(t, "g1")
	require.Len(t, events, 1)
	assert.Equal(t, launchevents.PhaseStarted, events[0].Phase)
	assert.Equal(t, launchID, events[0].LaunchID)
}

// A spawn of an agent this node already runs is a no-op for the same launch and refused, as
// spawn_rejected, for another; the running launch's status is left alone.
func TestHandleSpawn_AlreadyManaged(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := newOrderTrackingSupervisor()
	h := f.handler(sup)
	ctx := context.Background()
	h.handleSpawn(ctx, &protocol.SpawnRequest{
		RequestID: "first", LaunchID: "L-first", GuildID: "g1",
		AgentSpec: protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.core.test.Agent"},
	})

	h.handleSpawn(ctx, &protocol.SpawnRequest{
		RequestID: "same", LaunchID: "L-first", GuildID: "g1",
		AgentSpec: protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.core.test.Agent"},
	})
	res, err := f.rdb.BRPop(ctx, 2*time.Second, "forge:control:response:same").Result()
	require.NoError(t, err)
	var ok protocol.SpawnResponse
	require.NoError(t, json.Unmarshal([]byte(res[1]), &ok))
	assert.True(t, ok.Success)

	h.handleSpawn(ctx, &protocol.SpawnRequest{
		RequestID: "other", LaunchID: "L-second", GuildID: "g1",
		AgentSpec: protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.core.test.Agent"},
	})
	assert.Contains(t, f.errorResponse(t, "other"), "already managed")

	events := f.events(t, "g1")
	var rejected []launchevents.Event
	for _, e := range events {
		if e.Phase == launchevents.PhaseFailed {
			rejected = append(rejected, e)
		}
	}
	require.Len(t, rejected, 1)
	assert.Equal(t, "L-second", rejected[0].LaunchID)
	require.NotNil(t, rejected[0].Reason)
	assert.Equal(t, launchevents.ReasonSpawnRejected, *rejected[0].Reason)
	assert.Equal(t, "L-first", rejected[0].Detail["running_launch_id"])
	for _, state := range f.store.states() {
		assert.NotEqual(t, "failed", state, "the running launch's status is not marked failed")
	}
}

// A slow preparation is listed as preparing, so the node's status keeper writes that status, and
// publishes throttled preparing events.
func TestHandleSpawn_PreparingDuringSlowLaunch(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := &scriptedSupervisor{delay: 250 * time.Millisecond}
	h := f.handler(sup)
	h.preparingAfter = 20 * time.Millisecond
	h.preparingEventEvery = time.Hour

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.handleSpawn(context.Background(), &protocol.SpawnRequest{
			RequestID: "r-slow", LaunchID: "L-slow", GuildID: "g1",
			AgentSpec: protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.core.test.Agent"},
		})
	}()
	listedPreparing := func() bool {
		running, _ := h.Inventory()
		for _, l := range running {
			if l.LaunchID == "L-slow" && l.State == StatePreparing {
				h.KeepStatuses(context.Background(), running)
				return true
			}
		}
		return false
	}
	require.Eventually(t, listedPreparing, 200*time.Millisecond, 5*time.Millisecond)
	<-done

	states := f.store.states()
	require.NotEmpty(t, states)
	assert.Equal(t, "starting", states[0])
	assert.Contains(t, states, StatePreparing, "the keeper writes the preparing status: %v", states)

	events := f.events(t, "g1")
	var phases []launchevents.Phase
	for _, e := range events {
		phases = append(phases, e.Phase)
	}
	// One preparing event (the next is throttled an hour away), then started.
	assert.Equal(t, []launchevents.Phase{launchevents.PhasePreparing, launchevents.PhaseStarted}, phases)
}

// launchTrackingSupervisor reports the launches it runs before a spawn reaches Launch.
type launchTrackingSupervisor struct {
	*orderTrackingSupervisor
}

func (l launchTrackingSupervisor) ManagedLaunch(guildID, agentID string) (supervisor.HeldLaunch, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := guildID + "::" + agentID
	launchID, ok := l.launched[key]
	return supervisor.HeldLaunch{LaunchID: launchID, Generation: l.generations[key]}, ok
}

// A resend of the launch this node runs writes its status before answering, so a re-dispatch
// after the status lapsed (a laptop's sleep) is acknowledged at once (agent-state-authority.md,
// "Already running" answers with the state; I-50). It keeps the running launch's PID.
func TestHandleSpawn_AlreadyRunningWritesItsStatus(t *testing.T) {
	for _, tc := range []struct {
		name     string
		previous *supervisor.AgentStatusJSON
		wantPID  int
	}{
		{name: "status lapsed", previous: nil},
		{name: "status live", previous: &supervisor.AgentStatusJSON{State: "running", NodeID: "test-node", PID: 42, LaunchID: "L-first"}, wantPID: 42},
		{name: "status written as local-node", previous: &supervisor.AgentStatusJSON{State: "running", NodeID: "local-node", PID: 42, LaunchID: "L-first"}, wantPID: 42},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLaunchEventFixture(t, binaryRegistry)
			sup := launchTrackingSupervisor{newOrderTrackingSupervisor()}
			h := f.handler(sup)
			ctx := context.Background()
			h.handleSpawn(ctx, &protocol.SpawnRequest{
				RequestID: "first", LaunchID: "L-first", GuildID: "g1", ResponseMode: protocol.SpawnResponseModeNone,
				AgentSpec: protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.core.test.Agent"},
			})
			require.NoError(t, f.store.DeleteStatus(ctx, "g1", "a1"))
			if tc.previous != nil {
				require.NoError(t, f.store.WriteStatus(ctx, "g1", "a1", tc.previous, time.Minute))
			}

			h.handleSpawn(ctx, &protocol.SpawnRequest{
				RequestID: "resend", LaunchID: "L-first", GuildID: "g1",
				AgentSpec: protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.core.test.Agent"},
			})

			status, err := f.store.GetStatus(ctx, "g1", "a1")
			require.NoError(t, err)
			require.NotNil(t, status, "the resend must write the running launch's status")
			assert.Equal(t, "running", status.State)
			assert.Equal(t, "test-node", status.NodeID)
			assert.Equal(t, "L-first", status.LaunchID)
			assert.Equal(t, tc.wantPID, status.PID)

			res, err := f.rdb.BRPop(ctx, 2*time.Second, "forge:control:response:resend").Result()
			require.NoError(t, err)
			var ok protocol.SpawnResponse
			require.NoError(t, json.Unmarshal([]byte(res[1]), &ok))
			assert.True(t, ok.Success)
		})
	}
}

// A spawn of another launch of an agent this node runs writes no status: the running launch's
// status stays exactly as it was.
func TestHandleSpawn_OtherLaunchLeavesLiveStatusUntouched(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := launchTrackingSupervisor{newOrderTrackingSupervisor()}
	h := f.handler(sup)
	ctx := context.Background()
	h.handleSpawn(ctx, &protocol.SpawnRequest{
		RequestID: "first", LaunchID: "L-first", GuildID: "g1", ResponseMode: protocol.SpawnResponseModeNone,
		AgentSpec: protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.core.test.Agent"},
	})
	running := &supervisor.AgentStatusJSON{State: "running", NodeID: "test-node", PID: 42, LaunchID: "L-first", Timestamp: time.Now()}
	require.NoError(t, f.store.WriteStatus(ctx, "g1", "a1", running, time.Minute))
	writes := len(f.store.states())

	h.handleSpawn(ctx, &protocol.SpawnRequest{
		RequestID: "dup-L-second", LaunchID: "L-second", GuildID: "g1", ResponseMode: protocol.SpawnResponseModeNone,
		AgentSpec: protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.core.test.Agent"},
	})

	assert.Len(t, f.store.states(), writes, "another launch's spawn writes no status")
	status, err := f.store.GetStatus(ctx, "g1", "a1")
	require.NoError(t, err)
	assert.Equal(t, running, status)
}

// When a concurrent spawn reaches the supervisor first, this spawn clears the status it wrote,
// guarded by its own launch and generation: the running launch writes its own on its next tick.
func TestHandleSpawn_AlreadyManagedRaceClearsItsOwnStatus(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := newOrderTrackingSupervisor()
	sup.launched["g1::a1"] = "L-first"
	h := f.handler(sup)
	ctx := context.Background()

	h.handleSpawn(ctx, &protocol.SpawnRequest{
		RequestID: "other", LaunchID: "L-second", GuildID: "g1", ResponseMode: protocol.SpawnResponseModeNone,
		AgentSpec: protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.core.test.Agent"},
	})

	assert.Contains(t, f.store.states(), "starting", "the spawn wrote its status before the supervisor refused it")
	status, err := f.store.GetStatus(ctx, "g1", "a1")
	require.NoError(t, err)
	assert.Nil(t, status, "the refused spawn's status is gone")
}

// A launch a stop overtook is not a failure: no failed status or event, and the status this
// launch wrote while it prepared is cleared.
func TestHandleSpawn_LaunchStoppedBeforeStartIsNotAFailure(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := &scriptedSupervisor{err: fmt.Errorf("agent a1 not started: %w", supervisor.ErrLaunchStopped)}
	h := f.handler(sup)
	h.handleSpawn(context.Background(), &protocol.SpawnRequest{
		RequestID: "r-stopped", LaunchID: "L-stopped", GuildID: "g1",
		AgentSpec: protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.core.test.Agent"},
	})

	assert.Contains(t, f.errorResponse(t, "r-stopped"), "stopped before it started")
	status, err := f.store.GetStatus(context.Background(), "g1", "a1")
	require.NoError(t, err)
	assert.Nil(t, status)
	assert.NotContains(t, f.store.states(), "failed")
	for _, event := range f.events(t, "g1") {
		assert.NotEqual(t, launchevents.PhaseFailed, event.Phase)
	}
}

// A status the handler writes names the placement attempt it was written for, so the scheduler
// tells attempts apart without comparing the node's clock with its own.
func TestHandleSpawn_StatusesCarryTheAttempt(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := &scriptedSupervisor{err: errors.New("exec format error")}
	h := f.handler(sup)
	h.handleSpawn(context.Background(), &protocol.SpawnRequest{
		RequestID: "r-attempt", LaunchID: "L-attempt", Attempt: 3, GuildID: "g1",
		AgentSpec: protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.core.test.Agent"},
	})
	f.errorResponse(t, "r-attempt")

	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	require.NotEmpty(t, f.store.history)
	for _, status := range f.store.history {
		assert.Equal(t, 3, status.Attempt, status.State)
	}
	require.Len(t, sup.launches, 1)
	assert.Equal(t, 3, sup.launches[0].Attempt)
}

// A node that lacks the agent's class reports it as non-terminal when the scheduler placed the
// launch (it may place it on another node), and as terminal when nothing will.
func TestHandleSpawn_AgentClassNotFoundIsTerminalOnlyWithoutAScheduler(t *testing.T) {
	for name, tc := range map[string]struct {
		attempt  int
		terminal bool
	}{
		"scheduler placed": {attempt: 1, terminal: false},
		"direct":           {attempt: 0, terminal: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLaunchEventFixture(t, binaryRegistry)
			h := f.handler(&scriptedSupervisor{})
			h.handleSpawn(context.Background(), &protocol.SpawnRequest{
				RequestID: "r-class", LaunchID: "L-class", Attempt: tc.attempt, GuildID: "g1",
				AgentSpec: protocol.AgentSpec{ID: "a1", ClassName: "missing.Agent"},
			})
			f.errorResponse(t, "r-class")

			status, err := f.store.GetStatus(context.Background(), "g1", "a1")
			require.NoError(t, err)
			require.NotNil(t, status)
			assert.Equal(t, string(launchevents.ReasonAgentClassNotFound), status.Reason)
			assert.Equal(t, tc.terminal, status.Terminal)
			events := f.events(t, "g1")
			require.Len(t, events, 1)
			assert.Equal(t, tc.terminal, events[0].Terminal)
		})
	}
}

// A preparing event goes out as soon as each stage starts, carrying the stage; entering the stage
// under way, or any stage after the watch stopped, publishes nothing.
func TestPreparing_EachStagePublishesAtOnce(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	h := f.handler(&scriptedSupervisor{})
	h.preparingAfter = time.Hour
	req := &protocol.SpawnRequest{RequestID: "r", LaunchID: "L-stage", GuildID: "g1",
		AgentSpec: protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.core.test.Agent"}}
	watch := h.watchPreparing(context.Background(), req)
	watch.enter(launchevents.StagePackages)
	watch.enter(launchevents.StagePackages)
	watch.enter(launchevents.StageImage)
	watch.stop()
	watch.enter(launchevents.StagePackages)

	var stages []string
	for _, e := range f.events(t, "g1") {
		require.Equal(t, launchevents.PhasePreparing, e.Phase)
		require.NotNil(t, e.PreparingStage)
		stages = append(stages, *e.PreparingStage)
	}
	assert.Equal(t, []string{launchevents.StagePackages, launchevents.StageImage}, stages)
}
