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
	"github.com/rustic-ai/forge/forge-go/nodestate"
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

// fakeGuildStore records a manager failure only for the launch the manager's placement holds, as
// the real store does.
type fakeGuildStore struct {
	mu         sync.Mutex
	errors     map[string]store.NullableJSON
	launch     map[string]string
	calls      int
	placements *PlacementMap
}

func newFakeGuildStore(placements *PlacementMap) *fakeGuildStore {
	return &fakeGuildStore{errors: map[string]store.NullableJSON{}, launch: map[string]string{}, placements: placements}
}

func (s *fakeGuildStore) SetGuildLaunchError(guildID, managerID, launchID string, lastError store.NullableJSON) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if p, ok := s.placements.Find(guildID, managerID); ok && p.LaunchID != launchID {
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
	pm      *PlacementMap
	ss      *mockStatusStore
	pusher  *mockControlPusher
	pub     *recordingPublisher
	gs      *fakeGuildStore
	records *fakeRecords
	r       *Reconciler
}

func newLaunchFixture(config ReconcilerConfig) *launchFixture {
	pm := NewPlacementMap()
	f := &launchFixture{
		pm: pm, ss: newMockStatusStore(), pusher: newMockControlPusher(),
		pub: &recordingPublisher{}, gs: newFakeGuildStore(pm), records: &fakeRecords{records: map[string]*nodestate.NodeRecord{}},
	}
	f.r = NewReconciler(NewNodeRegistry(), f.pm, f.pusher, &mockElector{isLeader: true}, f.ss, config,
		WithLaunchPublisher(f.pub), WithGuildStore(f.gs), WithNodeRecords(f.records),
		WithPreparedPlacements(NewPreparedPlacementMap()), WithLeaderToken(func() int64 { return 7 }))
	f.r.TermStarted(time.Now())
	return f
}

// node brings up a node: it is registered, and its record (incarnation "inc-<node>", epoch 1) is
// written and read as the latest, without the term acting on it yet.
func (f *launchFixture) node(nodeID string) {
	f.records.write(nodeID, "inc-"+nodeID, nil)
	f.r.registerRecords(mustList(f.records))
}

func mustList(records *fakeRecords) []nodestate.NodeRecord {
	list, _ := records.List(context.Background())
	return list
}

func (f *launchFixture) place(entry AgentPlacement) {
	f.pm.mu.Lock()
	defer f.pm.mu.Unlock()
	f.pm.placements[entry.GuildID+":"+entry.AgentID] = entry
}

func (f *launchFixture) status(guildID, agentID string, status supervisor.AgentStatusJSON) {
	_ = f.ss.WriteStatus(context.Background(), guildID, agentID, &status, time.Minute)
}

func TestAttempts_SurviveAResendAndResetOnNewLaunch(t *testing.T) {
	f := newLaunchFixture(DefaultReconcilerConfig())
	f.node("n1")

	// Two attempts of launch A, the second never acknowledged.
	accept(t, f.pm, "g1", "a1", launchA)
	assert.Equal(t, 1, dispatched(t, f.pm, "g1", "a1", "n1"))
	assert.Equal(t, 2, dispatched(t, f.pm, "g1", "a1", "n1"))
	entry, _ := f.pm.Find("g1", "a1")
	assert.Equal(t, launchA, entry.LaunchID)
	entry.DispatchedAt = time.Now().Add(-10 * time.Minute)
	require.NoError(t, f.pm.Put(entry))

	// Silence: the backoff has passed, so the spawn is resent to its node at once, as the third
	// attempt.
	f.r.reconcileStaleDispatches(context.Background())

	msgs := f.pusher.Messages()
	require.Len(t, msgs, 1)
	assert.Equal(t, "forge:control:node:n1", msgs[0].QueueKey)
	resent := pushedSpawn(t, msgs[0])
	assert.Equal(t, launchA, resent.LaunchID)
	assert.Equal(t, 3, resent.Attempt, "the resend carries its attempt number")
	assert.Equal(t, 3, mustFind(t, f.pm, "g1", "a1").Attempts)

	// A new launch id starts a fresh budget.
	accept(t, f.pm, "g1", "a1", launchB)
	entry = mustFind(t, f.pm, "g1", "a1")
	assert.Equal(t, launchB, entry.LaunchID)
	assert.Equal(t, 0, entry.Attempts)
	assert.Equal(t, 1, dispatched(t, f.pm, "g1", "a1", "n1"))
}

// Every spawn the leader sends carries the leader token and, beside the payload, the incarnation
// and epoch of the node's latest record (agent-state-authority.md, "Every send is stamped").
func TestDispatch_StampsTheSendFromTheNodesLatestRecord(t *testing.T) {
	f := newLaunchFixture(DefaultReconcilerConfig())
	f.node("n1")
	f.records.fence("n1")
	f.r.registerRecords(mustList(f.records))
	accept(t, f.pm, "g1", "a1", launchA)

	f.r.reconcileAccepted(context.Background())

	msgs := f.pusher.Messages()
	require.Len(t, msgs, 1)
	stamp := pushedStamp(t, msgs[0])
	require.NotNil(t, stamp)
	assert.Equal(t, protocol.CommandStamp{Token: 7, NodeIncarnation: "inc-n1", NodeEpoch: 2}, *stamp)
	p := mustFind(t, f.pm, "g1", "a1")
	assert.Equal(t, "inc-n1", p.NodeIncarnation, "the placement records what it was sent under")
	assert.Equal(t, int64(2), p.NodeEpoch)
}

// No record of the node read: nothing to stamp the spawn with, so it waits in accepted.
func TestDispatch_WaitsForARecordOfTheNode(t *testing.T) {
	f := newLaunchFixture(DefaultReconcilerConfig())
	f.r.registry.Register("n1", ResourceCapacity{CPUs: 4, Memory: 4096})
	accept(t, f.pm, "g1", "a1", launchA)

	// It waits for a record (DispatchAccepted_WaitsForTheNodesFirstRecord), and sends nothing when
	// none comes.
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, f.r.DispatchAccepted(ctx, "g1", "a1"), errNoRecord)
	assert.Empty(t, f.pusher.Messages())
	assert.Equal(t, SpawnAccepted, mustFind(t, f.pm, "g1", "a1").State)
}

// A deposed leader sends nothing: leadership is checked right before every push.
func TestDispatch_ADeposedLeaderSendsNothing(t *testing.T) {
	f := newLaunchFixture(DefaultReconcilerConfig())
	f.node("n1")
	accept(t, f.pm, "g1", "a1", launchA)
	f.r.elector = &mockElector{isLeader: false}

	require.Error(t, f.r.DispatchAccepted(context.Background(), "g1", "a1"))
	f.r.sendStop(context.Background(), "n1", "g1", "a1", launchA, 1, "test")
	assert.Empty(t, f.pusher.Messages())
}

// Stops carry the leader token, and no node stamp.
func TestStop_CarriesTheLeaderToken(t *testing.T) {
	f := newLaunchFixture(DefaultReconcilerConfig())
	f.node("n1")
	f.r.sendStop(context.Background(), "n1", "g1", "a1", launchA, 1, "test")
	msgs := f.pusher.Messages()
	require.Len(t, msgs, 1)
	stamp := pushedStamp(t, msgs[0])
	require.NotNil(t, stamp)
	assert.Equal(t, protocol.CommandStamp{Token: 7}, *stamp)
}

func pushedStamp(t *testing.T, msg pushedMessage) *protocol.CommandStamp {
	t.Helper()
	var wrapper struct {
		Stamp *protocol.CommandStamp `json:"stamp"`
	}
	require.NoError(t, json.Unmarshal(msg.Payload, &wrapper))
	return wrapper.Stamp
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

func TestBackoff_RetryWaitsThenPlacesAgainWithANewGeneration(t *testing.T) {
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
	assert.Equal(t, SpawnAccepted, entry.State, "an observed failure is placed again, in its row")
	assert.Equal(t, int64(1), entry.Generation, "with a new generation")
	assert.WithinDuration(t, dispatchedAt.Add(15*time.Second), entry.RetryAt, time.Millisecond,
		"the third attempt starts 15s after the second")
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
	f.node("n2")
	f.r.reconcileAccepted(context.Background())
	assert.Empty(t, f.pusher.Messages())

	// Due: dispatched from its row, with its attempts and its new generation.
	entry.RetryAt = time.Now().Add(-time.Millisecond)
	require.NoError(t, f.pm.Put(entry))
	f.r.reconcileAccepted(context.Background())
	msgs := f.pusher.Messages()
	require.Len(t, msgs, 1)
	assert.Equal(t, "forge:control:node:n2", msgs[0].QueueKey)
	spawn := pushedSpawn(t, msgs[0])
	assert.Equal(t, 3, spawn.Attempt)
	assert.Equal(t, int64(1), spawn.Generation)
	assert.Equal(t, SpawnDispatched, mustFind(t, f.pm, "g1", "a1").State)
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
func TestBackoff_FailureOfAnEarlierGenerationIsIgnored(t *testing.T) {
	f := newLaunchFixture(DefaultReconcilerConfig())
	f.place(AgentPlacement{
		GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnDispatched, LaunchID: launchA, Generation: 2,
		DispatchedAt: time.Now(), Attempts: 2, Payload: spawnPayload(t, "g1", "a1", launchA, 2),
	})
	f.status("g1", "a1", supervisor.AgentStatusJSON{
		State: "failed", Timestamp: time.Now().Add(time.Hour), LaunchID: launchA, Generation: 1,
		Reason: string(launchevents.ReasonExecFailed),
	})

	f.r.reconcile(context.Background())

	assert.Equal(t, SpawnDispatched, mustFind(t, f.pm, "g1", "a1").State)
	assert.Empty(t, f.pub.Events())
	admission, live := f.r.AdmitSpawn(context.Background(), &protocol.SpawnRequest{GuildID: "g1", AgentSpec: protocol.AgentSpec{ID: "a1"}, LaunchID: launchB})
	assert.Equal(t, SpawnRefused, admission, "another generation's failure does not end the current one")
	assert.Equal(t, launchA, live)
}

// A node whose clock runs behind the server still reports the current attempt's failure: the
// launch id and attempt decide, not the node's timestamp against the dispatch time.
func TestBackoff_FailureFromASkewedNodeClockIsApplied(t *testing.T) {
	f := newLaunchFixture(DefaultReconcilerConfig())
	f.place(AgentPlacement{
		GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnDispatched, LaunchID: launchA, Generation: 2,
		DispatchedAt: time.Now(), Attempts: 2, Payload: spawnPayload(t, "g1", "a1", launchA, 2),
	})
	f.status("g1", "a1", supervisor.AgentStatusJSON{
		State: "failed", Timestamp: time.Now().Add(-10 * time.Minute), LaunchID: launchA, Generation: 2,
		Reason: string(launchevents.ReasonDependencyInstall),
	})

	f.r.reconcile(context.Background())

	assert.Equal(t, SpawnAccepted, mustFind(t, f.pm, "g1", "a1").State)
	require.Len(t, f.pub.Events(), 1)
	assert.Equal(t, launchevents.PhaseRetrying, f.pub.Events()[0].Phase)
}

// The failure the scheduler retried is cleared before the next attempt is sent, so the next
// attempt never reads it as its own.
func TestBackoff_RetryClearsTheFailureItActedOn(t *testing.T) {
	f := newLaunchFixture(DefaultReconcilerConfig())
	f.place(AgentPlacement{
		GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnDispatched, LaunchID: launchA, Generation: 1,
		Attempts: 1, DispatchedAt: time.Now(), Payload: spawnPayload(t, "g1", "a1", launchA, 1),
	})
	f.status("g1", "a1", supervisor.AgentStatusJSON{
		State: "failed", Timestamp: time.Now(), LaunchID: launchA, Generation: 1, Reason: string(launchevents.ReasonExecFailed),
	})

	f.r.reconcileStatuses(context.Background())

	status, err := f.ss.GetStatus(context.Background(), "g1", "a1")
	require.NoError(t, err)
	assert.Nil(t, status)

	// Another launch's failure is left alone.
	f.place(AgentPlacement{
		GuildID: "g1", AgentID: "a2", NodeID: "n1", State: SpawnRetryWait, LaunchID: launchA, Generation: 1,
		Attempts: 1, RetryAt: time.Now().Add(-time.Millisecond), Payload: spawnPayload(t, "g1", "a2", launchA, 1),
	})
	f.status("g1", "a2", supervisor.AgentStatusJSON{State: "failed", Timestamp: time.Now(), LaunchID: launchB, Generation: 1})
	f.r.processDueRetries(context.Background())
	status, err = f.ss.GetStatus(context.Background(), "g1", "a2")
	require.NoError(t, err)
	assert.NotNil(t, status)
}

// Only an inventory listing the launch preparing renews its acknowledgement (row 12); once no
// inventory lists it, the launch times out as silence and is resent, with its generation, to its
// node.
func TestPreparing_RenewsTheAcknowledgementUntilTheInventoryOmitsIt(t *testing.T) {
	f := newLaunchFixture(DefaultReconcilerConfig())
	ackedAt := time.Now().Add(-10 * time.Minute)
	f.place(AgentPlacement{
		GuildID: "g1", AgentID: "a1", NodeID: "n1", NodeIncarnation: "inc-n1", NodeEpoch: 1, State: SpawnAcknowledged, LaunchID: launchA,
		Generation: 1, DispatchedAt: ackedAt, AckedAt: ackedAt, Attempts: 1, Payload: generationPayload(t, launchA, 1),
	})
	warmRecord(f, "n1", "inc-n1", entry(launchA, 1, nodestate.StatePreparing))

	f.r.reconcileStaleAcks(context.Background())

	p := mustFind(t, f.pm, "g1", "a1")
	assert.Equal(t, SpawnAcknowledged, p.State)
	assert.True(t, p.AckedAt.After(ackedAt), "a launch listed preparing renews its acknowledgement")
	assert.Empty(t, f.pusher.Messages())
	assert.Empty(t, f.pub.Events())

	warmRecord(f, "n1", "inc-n1")
	p.AckedAt = ackedAt
	require.NoError(t, f.pm.Put(p))
	f.r.reconcileStaleAcks(context.Background())
	msgs := f.pusher.Messages()
	require.Len(t, msgs, 1)
	assert.Equal(t, "forge:control:node:n1", msgs[0].QueueKey)
	assert.Equal(t, launchA, pushedSpawn(t, msgs[0]).LaunchID)
	assert.Equal(t, int64(1), pushedSpawn(t, msgs[0]).Generation)
}

// Preparation is bounded by MaxPrepare on this leader's clock, from when it first saw the launch
// preparing; the node's Since says nothing (row 12).
func TestPreparing_IsBoundedOnTheLeadersClock(t *testing.T) {
	f := newLaunchFixture(DefaultReconcilerConfig())
	ackedAt := time.Now().Add(-10 * time.Minute)
	f.place(AgentPlacement{
		GuildID: "g1", AgentID: "a1", NodeID: "n1", NodeIncarnation: "inc-n1", NodeEpoch: 1, State: SpawnAcknowledged, LaunchID: launchA,
		Generation: 1, DispatchedAt: ackedAt, AckedAt: ackedAt, PreparingSince: time.Now().Add(-MaxPrepare - time.Minute),
		Attempts: 1, Payload: spawnPayload(t, "g1", "a1", launchA, 1),
	})
	listed := entry(launchA, 1, nodestate.StatePreparing)
	listed.Since = time.Now().Add(time.Hour) // a node clock running ahead
	warmRecord(f, "n1", "inc-n1", listed)

	assert.Equal(t, ackedAt, mustFind(t, f.pm, "g1", "a1").AckedAt, "past MaxPrepare the acknowledgement isn't renewed")
}

// warmRecord writes the node's record and makes it fresh in the term, so the leader acts on it.
func warmRecord(f *launchFixture, nodeID, incarnation string, running ...nodestate.RunningLaunch) {
	f.records.write(nodeID, incarnation, running)
	f.r.pollRecords(context.Background(), true)
	f.records.write(nodeID, incarnation, running)
	f.r.pollRecords(context.Background(), true)
}

func TestAdmitSpawn_DuplicateRules(t *testing.T) {
	ctx := context.Background()
	req := func(launchID string) *protocol.SpawnRequest {
		return &protocol.SpawnRequest{GuildID: "g1", AgentSpec: protocol.AgentSpec{ID: "a1"}, LaunchID: launchID}
	}
	admit := func(f *launchFixture, launchID string) (SpawnAdmission, string) {
		return f.r.AdmitSpawn(ctx, req(launchID))
	}

	t.Run("no placement is admitted", func(t *testing.T) {
		f := newLaunchFixture(DefaultReconcilerConfig())
		got, _ := admit(f, launchA)
		assert.Equal(t, SpawnAdmit, got)
	})

	t.Run("same launch id is an idempotent no-op", func(t *testing.T) {
		f := newLaunchFixture(DefaultReconcilerConfig())
		accept(t, f.pm, "g1", "a1", launchA)
		got, _ := admit(f, launchA)
		assert.Equal(t, SpawnDuplicate, got)
		dispatched(t, f.pm, "g1", "a1", "n1")
		got, _ = admit(f, launchA)
		assert.Equal(t, SpawnDuplicate, got)
		assert.Empty(t, f.pub.Events())
	})

	t.Run("a listed duplicate is answered with the live launch and an adopted event", func(t *testing.T) {
		f := newLaunchFixture(DefaultReconcilerConfig())
		f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnRunning, LaunchID: launchA,
			Generation: 3, DispatchedAt: time.Now().Add(-time.Minute)})
		f.records.write("n1", "inc-n1", []nodestate.RunningLaunch{entry(launchA, 3, nodestate.StateRunning)})
		f.r.registerRecords(mustList(f.records))

		got, live := admit(f, launchB)
		assert.Equal(t, SpawnRefused, got)
		assert.Equal(t, launchA, live, "the reply names the live launch")
		assert.Equal(t, launchA, mustFind(t, f.pm, "g1", "a1").LaunchID, "the live launch keeps its placement")
		events := f.pub.Events()
		require.Len(t, events, 1, "a relaunch of a live agent is no failure")
		assert.Equal(t, launchA, events[0].LaunchID)
		assert.Equal(t, launchevents.PhaseAdopted, events[0].Phase)
		assert.Nil(t, events[0].Reason)
		assert.False(t, events[0].Terminal)
		assert.EqualValues(t, 3, events[0].Detail["generation"])
		assert.Equal(t, launchB, events[0].Detail["replaced_launch_id"])
	})

	t.Run("an in-flight duplicate is answered with its id, without an adopted event", func(t *testing.T) {
		f := newLaunchFixture(DefaultReconcilerConfig())
		f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnDispatched, LaunchID: launchA,
			DispatchedAt: time.Now()})
		got, live := admit(f, launchB)
		assert.Equal(t, SpawnRefused, got)
		assert.Equal(t, launchA, live)
		assert.Empty(t, f.pub.Events(), "adopted is published only for a launch an inventory lists")
	})

	t.Run("a launch listed while its placement backs off is live", func(t *testing.T) {
		f := newLaunchFixture(DefaultReconcilerConfig())
		f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnRetryWait, LaunchID: launchA,
			Generation: 2, LastReason: string(launchevents.ReasonNodeLost)})
		f.records.write("n1", "inc-n1", []nodestate.RunningLaunch{entry(launchA, 2, nodestate.StateRunning)})
		f.r.registerRecords(mustList(f.records))
		got, live := admit(f, launchB)
		assert.Equal(t, SpawnRefused, got, "a relaunch would place a second copy beside the running one")
		assert.Equal(t, launchA, live)
	})

	t.Run("a running placement its node no longer lists is replaced", func(t *testing.T) {
		f := newLaunchFixture(DefaultReconcilerConfig())
		f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnRunning, LaunchID: launchA,
			DispatchedAt: time.Now().Add(-time.Hour)})
		f.node("n1")
		got, _ := admit(f, launchB)
		assert.Equal(t, SpawnAdmit, got)
		accept(t, f.pm, "g1", "a1", launchB)
		p := mustFind(t, f.pm, "g1", "a1")
		assert.Equal(t, launchB, p.LaunchID)
		assert.Equal(t, SpawnAccepted, p.State)
		assert.Empty(t, f.pub.Events())
	})

	t.Run("a launch being stopped is not live", func(t *testing.T) {
		f := newLaunchFixture(DefaultReconcilerConfig())
		require.NoError(t, f.pm.AddTombstone(AgentPlacement{GuildID: "g1", AgentID: "a1", NodeID: "n1", LaunchID: launchA, Generation: 1}))
		f.records.write("n1", "inc-n1", []nodestate.RunningLaunch{entry(launchA, 1, nodestate.StateRunning)})
		f.r.registerRecords(mustList(f.records))
		got, _ := admit(f, launchB)
		assert.Equal(t, SpawnAdmit, got)
	})

	t.Run("a failed launch is replaced", func(t *testing.T) {
		f := newLaunchFixture(DefaultReconcilerConfig())
		f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", State: SpawnFailed, LaunchID: launchA,
			LastReason: string(launchevents.ReasonExecFailed)})
		got, _ := admit(f, launchB)
		assert.Equal(t, SpawnAdmit, got)
	})

	t.Run("launch ids are names, not order", func(t *testing.T) {
		// A host whose clock runs ahead mints later-sorting ids; an id that sorts earlier still
		// replaces a placement that is not live.
		f := newLaunchFixture(DefaultReconcilerConfig())
		accept(t, f.pm, "g1", "a1", launchB)
		got, _ := admit(f, launchA)
		assert.Equal(t, SpawnAdmit, got)
	})

	t.Run("a request without a launch id is a duplicate of a live placement", func(t *testing.T) {
		f := newLaunchFixture(DefaultReconcilerConfig())
		f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", State: SpawnDispatched, LaunchID: launchA, DispatchedAt: time.Now()})
		got, _ := admit(f, "")
		assert.Equal(t, SpawnDuplicate, got)
	})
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
	admission, _ := f.r.AdmitSpawn(context.Background(), relaunch)
	assert.Equal(t, SpawnAdmit, admission)
	accept(t, f.pm, "g1", managerID, launchB)
	entry := mustFind(t, f.pm, "g1", managerID)
	assert.Equal(t, SpawnAccepted, entry.State)
	assert.Equal(t, launchB, entry.LaunchID)
	assert.Equal(t, 0, entry.Attempts)
}

// Forge's report for a failed manager carries no activity key: Studio reads a missing key as
// "leave the activity map alone", and Forge knows nothing of what agents are doing
// (launch-verdicts-and-agent-status.md, "How the manager publishes it").
func TestManagerFailureHealthReport_OmitsActivity(t *testing.T) {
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

	reports := f.pub.Reports()
	require.Len(t, reports, 1)
	body, err := json.Marshal(reports[0].Report)
	require.NoError(t, err)
	var wire map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &wire))
	assert.Contains(t, wire, "agents")
	assert.NotContains(t, wire, "activity", "a report without activity leaves Studio's map alone")
}

// A status of an older launch of the manager never fails the placement of a newer one, nor puts
// the guild in error.
func TestManagerFailure_OfAnotherLaunchIsIgnored(t *testing.T) {
	managerID := "g1#manager_agent"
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
	accept(t, f.pm, "g1", "a1", launchA)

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
	require.NoError(t, f.pm.Put(entry))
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
		f.node(nodeID)
	}
	f.place(AgentPlacement{
		GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnDispatched, LaunchID: launchA,
		DispatchedAt: time.Now(), Attempts: 1, Payload: spawnPayload(t, "g1", "a1", launchA, 1),
	})
	failOn := func(nodeID string, attempt int, generation int64) {
		f.status("g1", "a1", supervisor.AgentStatusJSON{
			State: "failed", NodeID: nodeID, Timestamp: time.Now(), LaunchID: launchA, Attempt: attempt, Generation: generation,
			Reason: string(launchevents.ReasonAgentClassNotFound), Message: "no class on " + nodeID,
		})
		f.r.reconcileStatuses(context.Background())
	}

	visited := map[string]bool{"n1": true}
	for step := 1; step <= 2; step++ {
		current := mustFind(t, f.pm, "g1", "a1")
		failOn(current.NodeID, current.Attempts, current.Generation)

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
		assert.Greater(t, spawn.Generation, current.Generation, "each move to another node is a new generation")

		events := f.pub.Events()
		require.Len(t, events, step)
		assert.Equal(t, launchevents.PhaseRetrying, events[step-1].Phase)
		assert.False(t, events[step-1].Terminal)
		require.NotNil(t, events[step-1].Reason)
		assert.Equal(t, launchevents.ReasonAgentClassNotFound, *events[step-1].Reason)
	}

	// The last eligible node lacks it too: now the launch fails, terminally.
	last := mustFind(t, f.pm, "g1", "a1")
	failOn(last.NodeID, last.Attempts, last.Generation)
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
	f.node("n1")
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
