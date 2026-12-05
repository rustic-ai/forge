package scheduler

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

const (
	launchA = "01JAAAAAAAAAAAAAAAAAAAAAA1"
	launchB = "01JAAAAAAAAAAAAAAAAAAAAAA2"
)

type recordingPublisher struct {
	mu      sync.Mutex
	events  []launchevents.Event
	reports []publishedReport
}

type publishedReport struct {
	GuildID, SenderID string
	Report            launchevents.HealthReport
}

func (p *recordingPublisher) Publish(_ context.Context, event launchevents.Event) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, event)
	return nil
}

func (p *recordingPublisher) PublishHealthReport(_ context.Context, guildID, senderID string, report launchevents.HealthReport) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reports = append(p.reports, publishedReport{GuildID: guildID, SenderID: senderID, Report: report})
	return nil
}

func (p *recordingPublisher) Events() []launchevents.Event {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]launchevents.Event(nil), p.events...)
}

func (p *recordingPublisher) Reports() []publishedReport {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]publishedReport(nil), p.reports...)
}

// fakeGuildStore keeps the newest manager failure per guild, as the real store's CAS does.
type fakeGuildStore struct {
	mu     sync.Mutex
	errors map[string]store.NullableJSON
	launch map[string]string
	calls  int
}

func newFakeGuildStore() *fakeGuildStore {
	return &fakeGuildStore{errors: map[string]store.NullableJSON{}, launch: map[string]string{}}
}

func (s *fakeGuildStore) SetGuildLaunchError(guildID, managerID, launchID string, lastError store.NullableJSON) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if store.LaunchIsNewer(s.launch[guildID], launchID) {
		return false, nil
	}
	s.errors[guildID] = lastError
	s.launch[guildID] = launchID
	return true, nil
}

func spawnPayload(t *testing.T, guildID, agentID, launchID string, attempt int) []byte {
	t.Helper()
	b, err := json.Marshal(protocol.SpawnRequest{
		RequestID: "r", GuildID: guildID, AgentSpec: protocol.AgentSpec{ID: agentID},
		LaunchID: launchID, Attempt: attempt,
	})
	require.NoError(t, err)
	return b
}

func pushedSpawn(t *testing.T, msg pushedMessage) protocol.SpawnRequest {
	t.Helper()
	var wrapper struct {
		Command string                `json:"command"`
		Payload protocol.SpawnRequest `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(msg.Payload, &wrapper))
	assert.Equal(t, "spawn", wrapper.Command)
	return wrapper.Payload
}

type launchFixture struct {
	pm     *PlacementMap
	ss     *mockStatusStore
	pusher *mockControlPusher
	pub    *recordingPublisher
	gs     *fakeGuildStore
	r      *Reconciler
}

func newLaunchFixture(config ReconcilerConfig) *launchFixture {
	f := &launchFixture{
		pm: NewPlacementMap(), ss: newMockStatusStore(), pusher: newMockControlPusher(),
		pub: &recordingPublisher{}, gs: newFakeGuildStore(),
	}
	f.r = NewReconciler(NewNodeRegistry(), f.pm, f.pusher, &mockElector{isLeader: true}, f.ss, config,
		WithLaunchPublisher(f.pub), WithGuildStore(f.gs))
	return f
}

func (f *launchFixture) place(entry AgentPlacement) {
	f.pm.mu.Lock()
	defer f.pm.mu.Unlock()
	f.pm.placements[entry.GuildID+":"+entry.AgentID] = entry
}

func (f *launchFixture) status(guildID, agentID string, status supervisor.AgentStatusJSON) {
	_ = f.ss.WriteStatus(context.Background(), guildID, agentID, &status, time.Minute)
}

func future(d time.Duration) *time.Time { t := time.Now().Add(d); return &t }

func TestAttempts_SurviveReenqueueAndResetOnNewLaunch(t *testing.T) {
	f := newLaunchFixture(DefaultReconcilerConfig())

	// Two attempts of launch A, the second never acknowledged.
	f.pm.MarkAccepted("g1", "a1", spawnPayload(t, "g1", "a1", launchA, 0))
	assert.Equal(t, 1, f.pm.MarkDispatched("g1", "a1", "n1", spawnPayload(t, "g1", "a1", launchA, 0)))
	assert.Equal(t, 2, f.pm.MarkDispatched("g1", "a1", "n1", spawnPayload(t, "g1", "a1", launchA, 0)))
	entry, _ := f.pm.Find("g1", "a1")
	assert.Equal(t, launchA, entry.LaunchID)
	entry.DispatchedAt = time.Now().Add(-10 * time.Minute)
	f.pm.Put(entry)

	f.r.reconcileStaleDispatches(context.Background())

	msgs := f.pusher.Messages()
	require.Len(t, msgs, 1)
	requeued := pushedSpawn(t, msgs[0])
	assert.Equal(t, launchA, requeued.LaunchID)
	assert.Equal(t, 2, requeued.Attempt, "the re-enqueued spawn carries its attempts")

	// Intake accepts the re-enqueued spawn: attempts survive, and the next dispatch is the third.
	requeuedPayload, _ := json.Marshal(requeued)
	f.pm.MarkAccepted("g1", "a1", requeuedPayload)
	entry, _ = f.pm.Find("g1", "a1")
	assert.Equal(t, 2, entry.Attempts)
	assert.Equal(t, 3, f.pm.MarkDispatched("g1", "a1", "n2", entry.Payload))
	_, carried := spawnLaunch(mustFind(t, f.pm, "g1", "a1").Payload)
	assert.Equal(t, 3, carried, "the dispatched payload carries its attempt number")

	// A new launch id starts a fresh budget.
	f.pm.MarkAccepted("g1", "a1", spawnPayload(t, "g1", "a1", launchB, 0))
	entry = mustFind(t, f.pm, "g1", "a1")
	assert.Equal(t, launchB, entry.LaunchID)
	assert.Equal(t, 0, entry.Attempts)
	assert.Equal(t, 1, f.pm.MarkDispatched("g1", "a1", "n1", entry.Payload))
}

func TestAttempts_ResetOnRunningAndAfterFailed(t *testing.T) {
	pm := NewPlacementMap()
	pm.MarkDispatched("g1", "a1", "n1", spawnPayload(t, "g1", "a1", launchA, 0))
	pm.MarkDispatched("g1", "a1", "n1", spawnPayload(t, "g1", "a1", launchA, 0))
	pm.MarkRunning("g1", "a1")
	entry := mustFind(t, pm, "g1", "a1")
	assert.Equal(t, 0, entry.Attempts, "a launch that ran gets a fresh budget")
	_, carried := spawnLaunch(entry.Payload)
	assert.Equal(t, 0, carried)

	pm.MarkDispatched("g1", "a1", "n1", spawnPayload(t, "g1", "a1", launchA, 3))
	pm.MarkFailed("g1", "a1")
	pm.MarkAccepted("g1", "a1", spawnPayload(t, "g1", "a1", launchA, 3))
	entry = mustFind(t, pm, "g1", "a1")
	assert.Equal(t, SpawnAccepted, entry.State)
	assert.Equal(t, 0, entry.Attempts, "accepting a failed placement resets its attempts")
	_, carried = spawnLaunch(entry.Payload)
	assert.Equal(t, 0, carried)
}

func mustFind(t *testing.T, pm *PlacementMap, guildID, agentID string) AgentPlacement {
	t.Helper()
	entry, ok := pm.Find(guildID, agentID)
	require.True(t, ok)
	return entry
}

func TestTerminalStatus_StopsLaunchAtNextTick(t *testing.T) {
	f := newLaunchFixture(DefaultReconcilerConfig())
	f.place(AgentPlacement{
		GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnDispatched, LaunchID: launchA,
		DispatchedAt: time.Now().Add(-time.Second), Attempts: 1,
		Payload: spawnPayload(t, "g1", "a1", launchA, 1),
	})
	f.status("g1", "a1", supervisor.AgentStatusJSON{
		State: "failed", NodeID: "n1", Timestamp: time.Now(), LaunchID: launchA,
		Reason: string(launchevents.ReasonCredentialMissing), Terminal: true, Message: "OPENAI_API_KEY is not set",
	})

	f.r.reconcile(context.Background())

	entry := mustFind(t, f.pm, "g1", "a1")
	assert.Equal(t, SpawnFailed, entry.State)
	assert.Equal(t, string(launchevents.ReasonCredentialMissing), entry.LastReason)
	assert.Empty(t, f.pusher.Messages(), "a terminal failure is not retried")
	events := f.pub.Events()
	require.Len(t, events, 1)
	assert.Equal(t, launchevents.PhaseFailed, events[0].Phase)
	assert.Equal(t, launchA, events[0].LaunchID)
	assert.True(t, events[0].Terminal)
	require.NotNil(t, events[0].Reason)
	assert.Equal(t, launchevents.ReasonCredentialMissing, *events[0].Reason)
	assert.Equal(t, "OPENAI_API_KEY is not set", events[0].Message)

	// The next tick publishes nothing more for the same launch.
	f.r.reconcile(context.Background())
	assert.Len(t, f.pub.Events(), 1)
	assert.Zero(t, f.gs.calls, "an ordinary agent's failure is the manager's to record")
}

func TestTerminalStatus_OfAnotherLaunchIsIgnored(t *testing.T) {
	f := newLaunchFixture(DefaultReconcilerConfig())
	f.place(AgentPlacement{
		GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnAcknowledged, LaunchID: launchB,
		DispatchedAt: time.Now(), AckedAt: time.Now(), Attempts: 1,
		Payload: spawnPayload(t, "g1", "a1", launchB, 1),
	})
	f.status("g1", "a1", supervisor.AgentStatusJSON{
		State: "failed", Timestamp: time.Now(), LaunchID: launchA,
		Reason: string(launchevents.ReasonCrashLoop), Terminal: true,
	})

	f.r.reconcile(context.Background())

	assert.Equal(t, SpawnAcknowledged, mustFind(t, f.pm, "g1", "a1").State)
	assert.Empty(t, f.pub.Events())
	assert.Empty(t, f.pusher.Messages())
}

func TestBackoff_Schedule(t *testing.T) {
	r := NewReconciler(NewNodeRegistry(), NewPlacementMap(), newMockControlPusher(), nil, nil, DefaultReconcilerConfig())
	want := []time.Duration{5 * time.Second, 5 * time.Second, 15 * time.Second, 45 * time.Second, 2 * time.Minute, 2 * time.Minute}
	for attempts, d := range want {
		assert.Equal(t, d, r.backoff(attempts), "after attempt %d", attempts)
	}
}

func TestBackoff_RetryWaitsThenReenqueues(t *testing.T) {
	f := newLaunchFixture(DefaultReconcilerConfig())
	dispatchedAt := time.Now().Add(-time.Second)
	f.place(AgentPlacement{
		GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnDispatched, LaunchID: launchA,
		DispatchedAt: dispatchedAt, Attempts: 2, Payload: spawnPayload(t, "g1", "a1", launchA, 2),
	})
	f.status("g1", "a1", supervisor.AgentStatusJSON{
		State: "failed", Timestamp: time.Now(), LaunchID: launchA,
		Reason: string(launchevents.ReasonDependencyInstall), Message: "uv sync failed",
	})

	f.r.reconcile(context.Background())

	entry := mustFind(t, f.pm, "g1", "a1")
	assert.Equal(t, SpawnRetryWait, entry.State)
	assert.WithinDuration(t, dispatchedAt.Add(15*time.Second), entry.RetryAt, time.Millisecond,
		"the third attempt starts 15s after the second")
	assert.True(t, f.pm.IsActivelyTracked("g1", "a1"), "a launch in backoff is still tracked")
	assert.Empty(t, f.pusher.Messages())

	events := f.pub.Events()
	require.Len(t, events, 1)
	assert.Equal(t, launchevents.PhaseRetrying, events[0].Phase)
	assert.False(t, events[0].Terminal)
	require.NotNil(t, events[0].Attempt)
	assert.Equal(t, 2, *events[0].Attempt)
	require.NotNil(t, events[0].MaxAttempts)
	assert.Equal(t, 5, *events[0].MaxAttempts)
	require.NotNil(t, events[0].NextRetryAt)

	// Not due yet: nothing happens.
	f.r.processDueRetries(context.Background())
	assert.Empty(t, f.pusher.Messages())

	// Due: re-enqueued with its attempts.
	entry.RetryAt = time.Now().Add(-time.Millisecond)
	f.pm.Put(entry)
	f.r.processDueRetries(context.Background())
	msgs := f.pusher.Messages()
	require.Len(t, msgs, 1)
	assert.Equal(t, "forge:control:requests", msgs[0].QueueKey)
	assert.Equal(t, 2, pushedSpawn(t, msgs[0]).Attempt)
	_, found := f.pm.Find("g1", "a1")
	assert.False(t, found)
}

func TestBackoff_BudgetSpentReportsLastReasonAsTerminal(t *testing.T) {
	f := newLaunchFixture(DefaultReconcilerConfig())
	f.place(AgentPlacement{
		GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnDispatched, LaunchID: launchA,
		DispatchedAt: time.Now().Add(-time.Second), Attempts: 5, Payload: spawnPayload(t, "g1", "a1", launchA, 5),
	})
	f.status("g1", "a1", supervisor.AgentStatusJSON{
		State: "failed", Timestamp: time.Now(), LaunchID: launchA, Reason: string(launchevents.ReasonExecFailed),
	})

	f.r.reconcile(context.Background())

	assert.Equal(t, SpawnFailed, mustFind(t, f.pm, "g1", "a1").State)
	assert.Empty(t, f.pusher.Messages())
	events := f.pub.Events()
	require.Len(t, events, 1)
	assert.Equal(t, launchevents.PhaseFailed, events[0].Phase)
	assert.True(t, events[0].Terminal, "the last reason is reported as terminal once the budget is spent")
	assert.Equal(t, launchevents.ReasonExecFailed, *events[0].Reason)
}

// A failure of an earlier attempt of the same launch is told apart by its attempt, whatever its
// node's clock says: here it even claims a time after the current dispatch.
func TestBackoff_FailureOfEarlierAttemptIsIgnored(t *testing.T) {
	f := newLaunchFixture(DefaultReconcilerConfig())
	f.place(AgentPlacement{
		GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnDispatched, LaunchID: launchA,
		DispatchedAt: time.Now(), Attempts: 2, Payload: spawnPayload(t, "g1", "a1", launchA, 2),
	})
	f.status("g1", "a1", supervisor.AgentStatusJSON{
		State: "failed", Timestamp: time.Now().Add(time.Hour), LaunchID: launchA, Attempt: 1,
		Reason: string(launchevents.ReasonExecFailed),
	})

	f.r.reconcile(context.Background())

	assert.Equal(t, SpawnDispatched, mustFind(t, f.pm, "g1", "a1").State)
	assert.Empty(t, f.pub.Events())
	assert.True(t, placementLive(context.Background(), mustFind(t, f.pm, "g1", "a1"), f.ss),
		"another attempt's failure does not end the current attempt")
}

// A node whose clock runs behind the server still reports the current attempt's failure: the
// launch id and attempt decide, not the node's timestamp against the dispatch time.
func TestBackoff_FailureFromASkewedNodeClockIsApplied(t *testing.T) {
	f := newLaunchFixture(DefaultReconcilerConfig())
	f.place(AgentPlacement{
		GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnDispatched, LaunchID: launchA,
		DispatchedAt: time.Now(), Attempts: 2, Payload: spawnPayload(t, "g1", "a1", launchA, 2),
	})
	f.status("g1", "a1", supervisor.AgentStatusJSON{
		State: "failed", Timestamp: time.Now().Add(-10 * time.Minute), LaunchID: launchA, Attempt: 2,
		Reason: string(launchevents.ReasonDependencyInstall),
	})
	assert.False(t, placementLive(context.Background(), mustFind(t, f.pm, "g1", "a1"), f.ss))

	f.r.reconcile(context.Background())

	assert.Equal(t, SpawnRetryWait, mustFind(t, f.pm, "g1", "a1").State)
	require.Len(t, f.pub.Events(), 1)
	assert.Equal(t, launchevents.PhaseRetrying, f.pub.Events()[0].Phase)
}

// The failure the scheduler retried is cleared before the next attempt is sent, so the next
// attempt never reads it as its own.
func TestBackoff_RetryClearsTheFailureItActedOn(t *testing.T) {
	f := newLaunchFixture(DefaultReconcilerConfig())
	f.place(AgentPlacement{
		GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnRetryWait, LaunchID: launchA,
		Attempts: 1, RetryAt: time.Now().Add(-time.Millisecond), Payload: spawnPayload(t, "g1", "a1", launchA, 1),
	})
	f.status("g1", "a1", supervisor.AgentStatusJSON{
		State: "failed", Timestamp: time.Now(), LaunchID: launchA, Reason: string(launchevents.ReasonExecFailed),
	})

	f.r.processDueRetries(context.Background())

	require.Len(t, f.pusher.Messages(), 1)
	status, err := f.ss.GetStatus(context.Background(), "g1", "a1")
	require.NoError(t, err)
	assert.Nil(t, status)

	// Another launch's failure, or a terminal one, is left alone.
	f.place(AgentPlacement{
		GuildID: "g1", AgentID: "a2", NodeID: "n1", State: SpawnRetryWait, LaunchID: launchA,
		Attempts: 1, RetryAt: time.Now().Add(-time.Millisecond), Payload: spawnPayload(t, "g1", "a2", launchA, 1),
	})
	f.status("g1", "a2", supervisor.AgentStatusJSON{State: "failed", Timestamp: time.Now(), LaunchID: launchB})
	f.r.processDueRetries(context.Background())
	status, err = f.ss.GetStatus(context.Background(), "g1", "a2")
	require.NoError(t, err)
	assert.NotNil(t, status)
}

func TestPreparingLease_KeepsPlacementAlive(t *testing.T) {
	f := newLaunchFixture(DefaultReconcilerConfig())
	ackedAt := time.Now().Add(-10 * time.Minute)
	f.place(AgentPlacement{
		GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnAcknowledged, LaunchID: launchA,
		DispatchedAt: ackedAt, AckedAt: ackedAt, Attempts: 1, Payload: spawnPayload(t, "g1", "a1", launchA, 1),
	})
	f.status("g1", "a1", supervisor.AgentStatusJSON{
		State: "preparing", NodeID: "n1", Timestamp: time.Now(), LaunchID: launchA, ExpiresAt: future(60 * time.Second),
	})

	f.r.reconcileStaleAcks(context.Background())

	entry := mustFind(t, f.pm, "g1", "a1")
	assert.Equal(t, SpawnAcknowledged, entry.State)
	assert.True(t, entry.AckedAt.After(ackedAt), "a live preparing lease renews the acknowledgement")
	assert.Empty(t, f.pusher.Messages())
	assert.Empty(t, f.pub.Events())

	// Once the lease lapses, the launch times out as before.
	entry.AckedAt = ackedAt
	f.pm.Put(entry)
	f.status("g1", "a1", supervisor.AgentStatusJSON{
		State: "preparing", NodeID: "n1", Timestamp: ackedAt, LaunchID: launchA, ExpiresAt: future(-time.Second),
	})
	f.r.reconcileStaleAcks(context.Background())
	msgs := f.pusher.Messages()
	require.Len(t, msgs, 1)
	assert.Equal(t, "forge:control:requests", msgs[0].QueueKey)
}

func TestAdmitSpawn_DuplicateRules(t *testing.T) {
	ctx := context.Background()
	req := func(launchID string) *protocol.SpawnRequest {
		return &protocol.SpawnRequest{GuildID: "g1", AgentSpec: protocol.AgentSpec{ID: "a1"}, LaunchID: launchID}
	}

	t.Run("no placement is admitted", func(t *testing.T) {
		f := newLaunchFixture(DefaultReconcilerConfig())
		assert.Equal(t, SpawnAdmit, f.r.AdmitSpawn(ctx, req(launchA)))
	})

	t.Run("same launch id is an idempotent no-op", func(t *testing.T) {
		f := newLaunchFixture(DefaultReconcilerConfig())
		f.pm.MarkAccepted("g1", "a1", spawnPayload(t, "g1", "a1", launchA, 0))
		assert.Equal(t, SpawnDuplicate, f.r.AdmitSpawn(ctx, req(launchA)))
		f.pm.MarkDispatched("g1", "a1", "n1", spawnPayload(t, "g1", "a1", launchA, 0))
		assert.Equal(t, SpawnDuplicate, f.r.AdmitSpawn(ctx, req(launchA)))
		assert.Empty(t, f.pub.Events())
	})

	t.Run("live duplicate is refused", func(t *testing.T) {
		f := newLaunchFixture(DefaultReconcilerConfig())
		f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnRunning, LaunchID: launchA,
			DispatchedAt: time.Now().Add(-time.Minute)})
		f.status("g1", "a1", supervisor.AgentStatusJSON{State: "running", Timestamp: time.Now(), LaunchID: launchA,
			ExpiresAt: future(30 * time.Second)})

		assert.Equal(t, SpawnRefused, f.r.AdmitSpawn(ctx, req(launchB)))
		assert.Equal(t, launchA, mustFind(t, f.pm, "g1", "a1").LaunchID, "the live launch keeps its placement")
		events := f.pub.Events()
		require.Len(t, events, 1)
		assert.Equal(t, launchB, events[0].LaunchID)
		assert.Equal(t, launchevents.PhaseFailed, events[0].Phase)
		assert.Equal(t, launchevents.ReasonSpawnRejected, *events[0].Reason)
		assert.True(t, events[0].Terminal)
	})

	t.Run("in-flight duplicate is refused", func(t *testing.T) {
		f := newLaunchFixture(DefaultReconcilerConfig())
		f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnDispatched, LaunchID: launchA,
			DispatchedAt: time.Now()})
		assert.Equal(t, SpawnRefused, f.r.AdmitSpawn(ctx, req(launchB)))
	})

	t.Run("dead duplicate is replaced", func(t *testing.T) {
		f := newLaunchFixture(DefaultReconcilerConfig())
		// Running, but its status lease is gone.
		f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnRunning, LaunchID: launchA,
			DispatchedAt: time.Now().Add(-time.Hour)})
		assert.Equal(t, SpawnAdmit, f.r.AdmitSpawn(ctx, req(launchB)))
		f.pm.MarkAccepted("g1", "a1", spawnPayload(t, "g1", "a1", launchB, 0))
		entry := mustFind(t, f.pm, "g1", "a1")
		assert.Equal(t, launchB, entry.LaunchID)
		assert.Equal(t, SpawnAccepted, entry.State)
		assert.Empty(t, f.pub.Events())
	})

	t.Run("failed duplicate is replaced", func(t *testing.T) {
		f := newLaunchFixture(DefaultReconcilerConfig())
		f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", State: SpawnDispatched, LaunchID: launchA,
			DispatchedAt: time.Now().Add(-time.Second)})
		f.status("g1", "a1", supervisor.AgentStatusJSON{State: "failed", Timestamp: time.Now(), LaunchID: launchA,
			Reason: string(launchevents.ReasonExecFailed)})
		assert.Equal(t, SpawnAdmit, f.r.AdmitSpawn(ctx, req(launchB)))
	})

	t.Run("an older launch never replaces a newer one", func(t *testing.T) {
		f := newLaunchFixture(DefaultReconcilerConfig())
		f.pm.MarkAccepted("g1", "a1", spawnPayload(t, "g1", "a1", launchB, 0))
		assert.Equal(t, SpawnRefused, f.r.AdmitSpawn(ctx, req(launchA)))
		assert.Equal(t, launchB, mustFind(t, f.pm, "g1", "a1").LaunchID)
	})

	t.Run("a request without a launch id is a duplicate of a live placement", func(t *testing.T) {
		f := newLaunchFixture(DefaultReconcilerConfig())
		f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", State: SpawnDispatched, LaunchID: launchA, DispatchedAt: time.Now()})
		assert.Equal(t, SpawnDuplicate, f.r.AdmitSpawn(ctx, req("")))
	})
}

func TestExpiredRunningPlacement_TreatedAsDead(t *testing.T) {
	f := newLaunchFixture(DefaultReconcilerConfig())
	f.place(AgentPlacement{
		GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnRunning, LaunchID: launchA,
		DispatchedAt: time.Now().Add(-time.Hour), Payload: spawnPayload(t, "g1", "a1", launchA, 0),
	})
	f.status("g1", "a1", supervisor.AgentStatusJSON{
		State: "running", NodeID: "n1", Timestamp: time.Now().Add(-time.Minute), LaunchID: launchA,
		ExpiresAt: future(-time.Second),
	})

	f.r.reconcile(context.Background())

	entry := mustFind(t, f.pm, "g1", "a1")
	assert.Equal(t, SpawnRetryWait, entry.State, "a Running placement with an expired lease is relaunched")
	assert.Equal(t, string(launchevents.ReasonNodeUnavailable), entry.LastReason)
	events := f.pub.Events()
	require.Len(t, events, 1)
	assert.Equal(t, launchevents.PhaseRetrying, events[0].Phase)

	// A live lease keeps a Running placement as it is.
	g := newLaunchFixture(DefaultReconcilerConfig())
	g.place(AgentPlacement{GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnRunning, LaunchID: launchA})
	g.status("g1", "a1", supervisor.AgentStatusJSON{State: "running", LaunchID: launchA, ExpiresAt: future(time.Minute)})
	g.r.reconcile(context.Background())
	assert.Equal(t, SpawnRunning, mustFind(t, g.pm, "g1", "a1").State)
	assert.Empty(t, g.pub.Events())
}

func TestCrashedManager_GuildErrorHealthReportAndRelaunch(t *testing.T) {
	f := newLaunchFixture(DefaultReconcilerConfig())
	managerID := "g1#manager_agent"
	f.place(AgentPlacement{
		GuildID: "g1", AgentID: managerID, NodeID: "n1", State: SpawnRunning, LaunchID: launchA,
		DispatchedAt: time.Now().Add(-time.Minute), Payload: spawnPayload(t, "g1", managerID, launchA, 0),
	})
	f.status("g1", managerID, supervisor.AgentStatusJSON{
		State: "failed", NodeID: "n1", Timestamp: time.Now(), LaunchID: launchA,
		Reason: string(launchevents.ReasonCrashLoop), Terminal: true, Message: "restarted 5 times",
	})

	f.r.reconcile(context.Background())

	assert.Equal(t, SpawnFailed, mustFind(t, f.pm, "g1", managerID).State)

	// The guild records the failure.
	require.Contains(t, f.gs.errors, "g1")
	var failure launchevents.Failure
	require.NoError(t, json.Unmarshal(f.gs.errors["g1"], &failure))
	assert.Equal(t, launchA, failure.LaunchID)
	assert.Equal(t, launchevents.ReasonCrashLoop, failure.Reason)
	assert.True(t, failure.Terminal)

	// Studio sees the manager in error.
	reports := f.pub.Reports()
	require.Len(t, reports, 1)
	assert.Equal(t, "g1", reports[0].GuildID)
	assert.Equal(t, launchevents.HeartbeatError, reports[0].Report.GuildHealth)
	hb, ok := reports[0].Report.Agents[managerID]
	require.True(t, ok)
	assert.Equal(t, launchevents.HeartbeatError, hb.CheckStatus)
	require.NotNil(t, hb.Failure)
	assert.Equal(t, launchevents.ReasonCrashLoop, hb.Failure.Reason)
	require.NotNil(t, hb.LaunchID)
	assert.Equal(t, launchA, *hb.LaunchID)

	// The crashed manager can be relaunched.
	relaunch := &protocol.SpawnRequest{GuildID: "g1", AgentSpec: protocol.AgentSpec{ID: managerID}, LaunchID: launchB}
	assert.Equal(t, SpawnAdmit, f.r.AdmitSpawn(context.Background(), relaunch))
	f.pm.MarkAccepted("g1", managerID, spawnPayload(t, "g1", managerID, launchB, 0))
	entry := mustFind(t, f.pm, "g1", managerID)
	assert.Equal(t, SpawnAccepted, entry.State)
	assert.Equal(t, launchB, entry.LaunchID)
	assert.Equal(t, 0, entry.Attempts)
	assert.True(t, f.pm.IsActivelyTracked("g1", managerID))
}

func TestManagerFailure_StaleLaunchDoesNotOverwrite(t *testing.T) {
	f := newLaunchFixture(DefaultReconcilerConfig())
	managerID := "g1#manager_agent"
	// The newer launch B already failed and is recorded.
	_, _ = f.gs.SetGuildLaunchError("g1", managerID, launchB, store.NullableJSON(`{"launch_id":"`+launchB+`"}`))

	// A late terminal failure of the older launch A, still placed on another scheduler state.
	f.place(AgentPlacement{
		GuildID: "g1", AgentID: managerID, NodeID: "n1", State: SpawnAcknowledged, LaunchID: launchA,
		DispatchedAt: time.Now().Add(-time.Minute), AckedAt: time.Now(), Payload: spawnPayload(t, "g1", managerID, launchA, 1),
	})
	f.status("g1", managerID, supervisor.AgentStatusJSON{
		State: "failed", Timestamp: time.Now(), LaunchID: launchA,
		Reason: string(launchevents.ReasonAgentImportFailed), Terminal: true,
	})

	f.r.reconcile(context.Background())

	assert.JSONEq(t, `{"launch_id":"`+launchB+`"}`, string(f.gs.errors["g1"]), "the newer failure is kept")
	assert.Empty(t, f.pub.Reports(), "no health report for a stale launch")

	// A status of the old launch never fails the placement of a newer one.
	g := newLaunchFixture(DefaultReconcilerConfig())
	g.place(AgentPlacement{GuildID: "g1", AgentID: managerID, State: SpawnAcknowledged, LaunchID: launchB,
		DispatchedAt: time.Now(), AckedAt: time.Now()})
	g.status("g1", managerID, supervisor.AgentStatusJSON{State: "failed", Timestamp: time.Now(), LaunchID: launchA,
		Reason: string(launchevents.ReasonAgentImportFailed), Terminal: true})
	g.r.reconcile(context.Background())
	assert.Equal(t, SpawnAcknowledged, mustFind(t, g.pm, "g1", managerID).State)
	assert.Zero(t, g.gs.calls)
	assert.Empty(t, g.pub.Reports())
}

func TestReconcileAccepted_NoNodeBacksOffThenFails(t *testing.T) {
	f := newLaunchFixture(DefaultReconcilerConfig())
	f.pm.MarkAccepted("g1", "a1", spawnPayload(t, "g1", "a1", launchA, 0))

	f.r.reconcileAccepted(context.Background())

	entry := mustFind(t, f.pm, "g1", "a1")
	assert.Equal(t, SpawnAccepted, entry.State)
	assert.Equal(t, 1, entry.Attempts)
	assert.True(t, entry.RetryAt.After(time.Now()), "no node: the next placement attempt waits out the backoff")

	// While backing off, ticks do not spend attempts.
	f.r.reconcileAccepted(context.Background())
	assert.Equal(t, 1, mustFind(t, f.pm, "g1", "a1").Attempts)

	entry.Attempts = 5
	entry.RetryAt = time.Time{}
	f.pm.Put(entry)
	f.r.reconcileAccepted(context.Background())
	assert.Equal(t, SpawnFailed, mustFind(t, f.pm, "g1", "a1").State)
	events := f.pub.Events()
	require.Len(t, events, 1)
	assert.Equal(t, launchevents.ReasonNodeUnavailable, *events[0].Reason)
	assert.True(t, events[0].Terminal)
}

// A node without the agent's class is one node's fact: the launch moves to a healthy node it
// has not tried, with a non-terminal retrying event, and fails terminally only once every
// eligible node has been tried.
func TestAgentClassNotFound_TriesEveryEligibleNodeBeforeFailing(t *testing.T) {
	f := newLaunchFixture(DefaultReconcilerConfig())
	for _, nodeID := range []string{"n1", "n2", "n3"} {
		f.r.registry.Register(nodeID, ResourceCapacity{CPUs: 4, Memory: 4096})
	}
	f.place(AgentPlacement{
		GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnDispatched, LaunchID: launchA,
		DispatchedAt: time.Now(), Attempts: 1, Payload: spawnPayload(t, "g1", "a1", launchA, 1),
	})
	failOn := func(nodeID string, attempt int) {
		f.status("g1", "a1", supervisor.AgentStatusJSON{
			State: "failed", NodeID: nodeID, Timestamp: time.Now(), LaunchID: launchA, Attempt: attempt,
			Reason: string(launchevents.ReasonAgentClassNotFound), Message: "no class on " + nodeID,
		})
		f.r.reconcileStatuses(context.Background())
	}

	visited := map[string]bool{"n1": true}
	for step := 1; step <= 2; step++ {
		current := mustFind(t, f.pm, "g1", "a1")
		failOn(current.NodeID, current.Attempts)

		next := mustFind(t, f.pm, "g1", "a1")
		assert.Equal(t, SpawnDispatched, next.State)
		assert.False(t, visited[next.NodeID], "step %d placed the launch on node %s again", step, next.NodeID)
		visited[next.NodeID] = true
		assert.Equal(t, launchA, next.LaunchID, "the launch keeps its id")

		msgs := f.pusher.Messages()
		require.Len(t, msgs, step)
		assert.Equal(t, "forge:control:node:"+next.NodeID, msgs[step-1].QueueKey)
		spawn := pushedSpawn(t, msgs[step-1])
		assert.Equal(t, launchA, spawn.LaunchID)
		assert.Equal(t, next.Attempts, spawn.Attempt)

		events := f.pub.Events()
		require.Len(t, events, step)
		assert.Equal(t, launchevents.PhaseRetrying, events[step-1].Phase)
		assert.False(t, events[step-1].Terminal)
		require.NotNil(t, events[step-1].Reason)
		assert.Equal(t, launchevents.ReasonAgentClassNotFound, *events[step-1].Reason)
	}

	// The last eligible node lacks it too: now the launch fails, terminally.
	last := mustFind(t, f.pm, "g1", "a1")
	failOn(last.NodeID, last.Attempts)
	assert.Equal(t, SpawnFailed, mustFind(t, f.pm, "g1", "a1").State)
	events := f.pub.Events()
	require.Len(t, events, 3)
	assert.Equal(t, launchevents.PhaseFailed, events[2].Phase)
	assert.True(t, events[2].Terminal)
	assert.Len(t, f.pusher.Messages(), 2)
}

// With no other node to try, a missing class fails the launch at once.
func TestAgentClassNotFound_SingleNodeFailsTerminally(t *testing.T) {
	f := newLaunchFixture(DefaultReconcilerConfig())
	f.r.registry.Register("n1", ResourceCapacity{CPUs: 4, Memory: 4096})
	f.place(AgentPlacement{
		GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnDispatched, LaunchID: launchA,
		DispatchedAt: time.Now(), Attempts: 1, Payload: spawnPayload(t, "g1", "a1", launchA, 1),
	})
	f.status("g1", "a1", supervisor.AgentStatusJSON{
		State: "failed", NodeID: "n1", Timestamp: time.Now(), LaunchID: launchA, Attempt: 1,
		Reason: string(launchevents.ReasonAgentClassNotFound),
	})

	f.r.reconcileStatuses(context.Background())

	assert.Equal(t, SpawnFailed, mustFind(t, f.pm, "g1", "a1").State)
	assert.Empty(t, f.pusher.Messages())
	events := f.pub.Events()
	require.Len(t, events, 1)
	assert.True(t, events[0].Terminal)
}
