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
)

// The leader reconciles against the node records, by the rows of agent-state-authority.md's
// table, "The leader reconciles against the inventory".

type fakeRecords struct {
	mu      sync.Mutex
	records map[string]*nodestate.NodeRecord
	// capabilities are the capabilities each node's record advertises.
	capabilities map[string][]string
}

func (f *fakeRecords) List(context.Context) ([]nodestate.NodeRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []nodestate.NodeRecord{}
	for _, r := range f.records {
		out = append(out, *r)
	}
	return out, nil
}

// write is a node writing its record: the seq rises with every write.
func (f *fakeRecords) write(nodeID, incarnation string, running []nodestate.RunningLaunch, refused ...nodestate.RefusedLaunch) {
	f.mu.Lock()
	defer f.mu.Unlock()
	seq := int64(1)
	if prev := f.records[nodeID]; prev != nil && prev.Incarnation == incarnation {
		seq = prev.Seq + 1
	}
	epoch := int64(1)
	if prev := f.records[nodeID]; prev != nil && prev.Incarnation == incarnation {
		epoch = prev.Epoch
	}
	f.records[nodeID] = &nodestate.NodeRecord{
		NodeID: nodeID, Incarnation: incarnation, Seq: seq, Epoch: epoch,
		Capacity: nodestate.Capacity{CPUs: 4, Memory: 8192}, Running: running, Refused: refused,
		Capabilities: f.capabilities[nodeID],
	}
}

// fence is the node fencing itself and taking its lease back: its epoch rises.
func (f *fakeRecords) fence(nodeID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if rec := f.records[nodeID]; rec != nil {
		rec.Epoch++
		rec.Seq++
	}
}

func (f *fakeRecords) expire(nodeID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.records, nodeID)
}

type raisingMinter struct {
	raised map[string]int64
}

func (m *raisingMinter) RaiseAgentGeneration(guildID, agentID string, generation int64) error {
	m.raised[guildID+"/"+agentID] = generation
	return nil
}

type adoptionGuildStore struct {
	*fakeGuildStore
	guilds  map[string]*store.GuildModel
	agents  map[string]bool
	cleared []string
}

func (s *adoptionGuildStore) GetGuild(id string) (*store.GuildModel, error) {
	if g, ok := s.guilds[id]; ok {
		return g, nil
	}
	return nil, store.ErrNotFound
}

func (s *adoptionGuildStore) GetAgent(guildID, id string) (*store.AgentModel, error) {
	if s.agents[guildID+"/"+id] {
		return &store.AgentModel{ID: id, Status: store.AgentStatusRunning}, nil
	}
	return nil, store.ErrNotFound
}

func (s *adoptionGuildStore) ListStoppingGuildIDs() ([]string, error) {
	var ids []string
	for id, g := range s.guilds {
		if g.Status == store.GuildStatusStopping {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (s *adoptionGuildStore) MarkGuildStopped(guildID string) (bool, error) {
	g, ok := s.guilds[guildID]
	if !ok || g.Status != store.GuildStatusStopping {
		return false, nil
	}
	g.Status = store.GuildStatusStopped
	return true, nil
}

func (s *adoptionGuildStore) ClearGuildLaunchError(guildID, managerID, launchID string) (bool, error) {
	s.cleared = append(s.cleared, guildID+"/"+launchID)
	return true, nil
}

type inventoryFixture struct {
	*launchFixture
	records *fakeRecords
	minter  *raisingMinter
	guilds  *adoptionGuildStore
}

func newInventoryFixture(t *testing.T) *inventoryFixture {
	t.Helper()
	config := DefaultReconcilerConfig()
	config.RetryBackoff = []time.Duration{0}
	f := newLaunchFixture(config)
	records := f.records
	minter := &raisingMinter{raised: map[string]int64{}}
	guilds := &adoptionGuildStore{
		fakeGuildStore: f.gs,
		guilds:         map[string]*store.GuildModel{"g1": {ID: "g1", OrganizationID: "org1", Status: store.GuildStatusRunning}},
		agents:         map[string]bool{"g1/a1": true},
	}
	f.r = NewReconciler(NewNodeRegistry(), f.pm, f.pusher, &mockElector{isLeader: true}, f.ss, config,
		WithLaunchPublisher(f.pub), WithGuildStore(guilds), WithNodeRecords(records), WithGenerations(minter),
		WithPreparedPlacements(NewPreparedPlacementMap()), WithLeaderToken(func() int64 { return 7 }))
	f.r.TermStarted(time.Now())
	return &inventoryFixture{launchFixture: f, records: records, minter: minter, guilds: guilds}
}

// poll reads the records, as every replica does every few seconds.
func (f *inventoryFixture) poll() {
	f.r.pollRecords(context.Background(), true)
}

// warm makes every node's record fresh in the term: it is read, then written again and read.
func (f *inventoryFixture) warm(nodeID, incarnation string, running []nodestate.RunningLaunch, refused ...nodestate.RefusedLaunch) {
	f.records.write(nodeID, incarnation, running, refused...)
	f.poll()
	f.records.write(nodeID, incarnation, running, refused...)
	f.poll()
}

func entry(launchID string, generation int64, state string) nodestate.RunningLaunch {
	return nodestate.RunningLaunch{GuildID: "g1", AgentID: "a1", LaunchID: launchID, Generation: generation, State: state, Since: time.Now()}
}

func stopsTo(t *testing.T, f *inventoryFixture, nodeID string) []protocol.StopRequest {
	t.Helper()
	var out []protocol.StopRequest
	for _, msg := range f.pusher.Messages() {
		if msg.QueueKey != "forge:control:node:"+nodeID {
			continue
		}
		var w struct {
			Command string          `json:"command"`
			Payload json.RawMessage `json:"payload"`
		}
		require.NoError(t, json.Unmarshal(msg.Payload, &w))
		if w.Command == "stop" {
			var req protocol.StopRequest
			require.NoError(t, json.Unmarshal(w.Payload, &req))
			out = append(out, req)
		}
	}
	return out
}

func (f *inventoryFixture) placeOn(t *testing.T, nodeID, incarnation string, state SpawnState) {
	f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", NodeID: nodeID, NodeIncarnation: incarnation, State: state,
		LaunchID: launchA, Generation: 1, Attempts: 1, DispatchedAt: time.Now(), AckedAt: time.Now(),
		Payload: generationPayload(t, launchA, 1)})
}

func TestInventory_EveryReplicaReadsTheRecordsIntoItsRegistry(t *testing.T) {
	f := newInventoryFixture(t)
	f.r.elector = &mockElector{isLeader: false}
	f.records.write("n1", "i1", nil)
	f.poll()
	assert.True(t, f.r.registry.IsRegistered("n1"), "a follower knows the node from its record")
	f.records.expire("n1")
	f.poll()
	assert.False(t, f.r.registry.IsRegistered("n1"), "and forgets it when the lease expires")
}

// Rows 11 and 12: only an inventory listing moves a placement on.
func TestInventory_ListedRunningMarksRunningAndRecordsTheIncarnation(t *testing.T) {
	f := newInventoryFixture(t)
	f.placeOn(t, "n1", "", SpawnDispatched)
	f.warm("n1", "i1", []nodestate.RunningLaunch{entry(launchA, 1, nodestate.StateStarting)})
	assert.Equal(t, SpawnAcknowledged, mustFind(t, f.pm, "g1", "a1").State)
	f.records.write("n1", "i1", []nodestate.RunningLaunch{entry(launchA, 1, nodestate.StateRunning)})
	f.poll()
	p := mustFind(t, f.pm, "g1", "a1")
	assert.Equal(t, SpawnRunning, p.State)
	assert.Equal(t, "i1", p.NodeIncarnation)
}

// Row 18: a running launch the node no longer lists crashed, an observed failure.
func TestInventory_RunningNotListedIsACrash(t *testing.T) {
	f := newInventoryFixture(t)
	f.placeOn(t, "n1", "i1", SpawnRunning)
	f.warm("n1", "i1", nil)
	p := mustFind(t, f.pm, "g1", "a1")
	assert.Equal(t, SpawnFailed, p.State)
	assert.Equal(t, string(launchevents.ReasonCrashed), p.LastReason)
}

// Row 1: the node restarted; its new incarnation doesn't list the launch: node_lost, re-placed.
func TestInventory_ANewIncarnationWithoutTheLaunchReplacesItAsNodeLost(t *testing.T) {
	f := newInventoryFixture(t)
	f.placeOn(t, "n1", "i1", SpawnRunning)
	f.warm("n1", "i2", nil)
	p := mustFind(t, f.pm, "g1", "a1")
	assert.Equal(t, SpawnAccepted, p.State)
	assert.Equal(t, int64(2), p.Generation, "re-placed as a new generation")
	assert.Equal(t, string(launchevents.ReasonNodeLost), p.LastReason)
}

// Row 2: a fenced launch is silence: re-placed, and the node told to stop it.
func TestInventory_AFencedLaunchIsReplacedAndStopped(t *testing.T) {
	f := newInventoryFixture(t)
	f.placeOn(t, "n1", "i1", SpawnRunning)
	f.warm("n1", "i1", []nodestate.RunningLaunch{entry(launchA, 1, nodestate.StateFenced)})
	p := mustFind(t, f.pm, "g1", "a1")
	assert.Equal(t, int64(2), p.Generation)
	assert.Equal(t, string(launchevents.ReasonNodeLost), p.LastReason)
	stops := stopsTo(t, f, "n1")
	require.NotEmpty(t, stops)
	assert.Equal(t, launchA, stops[0].LaunchID)
	assert.Equal(t, int64(1), stops[0].Generation)
}

// A node whose lease expired: its launches are re-placed as node_lost.
func TestInventory_AnExpiredLeaseReplacesTheNodesLaunches(t *testing.T) {
	f := newInventoryFixture(t)
	f.placeOn(t, "n1", "i1", SpawnRunning)
	f.warm("n1", "i1", []nodestate.RunningLaunch{entry(launchA, 1, nodestate.StateRunning)})
	f.records.expire("n1")
	f.poll()
	p := mustFind(t, f.pm, "g1", "a1")
	assert.Equal(t, SpawnAccepted, p.State)
	assert.Equal(t, string(launchevents.ReasonNodeLost), p.LastReason)
}

func TestInventory_TheBuiltInNodeIsNeverEvicted(t *testing.T) {
	f := newInventoryFixture(t)
	f.r.builtInNode = "desktop"
	f.placeOn(t, "desktop", "i1", SpawnRunning)
	f.warm("desktop", "i1", []nodestate.RunningLaunch{entry(launchA, 1, nodestate.StateRunning)})
	f.records.expire("desktop")
	f.poll()
	assert.Equal(t, SpawnRunning, mustFind(t, f.pm, "g1", "a1").State)
	assert.True(t, f.r.registry.IsRegistered("desktop"))
}

// A new leader acts on a node only once it has written a record since the takeover.
func TestInventory_ANewLeaderWaitsForAFreshRecord(t *testing.T) {
	f := newInventoryFixture(t)
	f.placeOn(t, "n1", "i1", SpawnRunning)
	f.records.write("n1", "i1", nil) // written before the takeover
	f.poll()
	assert.Equal(t, SpawnRunning, mustFind(t, f.pm, "g1", "a1").State, "a record from before the takeover decides nothing")
	f.records.write("n1", "i1", nil)
	f.poll()
	assert.Equal(t, SpawnFailed, mustFind(t, f.pm, "g1", "a1").State, "a fresh one does")
}

// Row 5: a lower generation, on any node, is stopped.
func TestInventory_ALowerGenerationIsStopped(t *testing.T) {
	f := newInventoryFixture(t)
	f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", NodeID: "n2", State: SpawnRunning, LaunchID: launchA,
		Generation: 3, NodeIncarnation: "j1", Payload: generationPayload(t, launchA, 3)})
	f.warm("n1", "i1", []nodestate.RunningLaunch{entry(launchA, 2, nodestate.StateRunning)})
	stops := stopsTo(t, f, "n1")
	require.Len(t, stops, 1)
	assert.Equal(t, int64(2), stops[0].Generation)
}

// Row 6: the same launch and generation on another node is stopped there.
func TestInventory_TheSameLaunchOnAnotherNodeIsStopped(t *testing.T) {
	f := newInventoryFixture(t)
	f.placeOn(t, "n2", "j1", SpawnRunning)
	f.warm("n1", "i1", []nodestate.RunningLaunch{entry(launchA, 1, nodestate.StateRunning)})
	require.Len(t, stopsTo(t, f, "n1"), 1)
	assert.Equal(t, SpawnRunning, mustFind(t, f.pm, "g1", "a1").State)
}

// Row 10: a failure the node lists is an observed one: retried with a new generation.
func TestInventory_AListedFailureIsObserved(t *testing.T) {
	f := newInventoryFixture(t)
	f.placeOn(t, "n1", "i1", SpawnAcknowledged)
	failed := entry(launchA, 1, nodestate.StateFailed)
	failed.Reason = string(launchevents.ReasonAgentInitFailed)
	f.warm("n1", "i1", []nodestate.RunningLaunch{failed})
	p := mustFind(t, f.pm, "g1", "a1")
	assert.Equal(t, int64(2), p.Generation)
	assert.Equal(t, string(launchevents.ReasonAgentInitFailed), p.LastReason)
	assert.NotEmpty(t, stopsTo(t, f, "n1"), "the node is told to stop the failed launch")
}

// Row 14: a launch failed from silence that an inventory lists is recovered, and the failure is
// withdrawn with an event; the guild error of a recovered manager is cleared.
func TestInventory_EvidenceWithdrawsAFailureFromSilence(t *testing.T) {
	f := newInventoryFixture(t)
	manager := "g1" + managerSuffix
	f.place(AgentPlacement{GuildID: "g1", AgentID: manager, NodeID: "n1", NodeIncarnation: "i1", State: SpawnFailed,
		LaunchID: launchA, Generation: 1, LastReason: string(launchevents.ReasonDispatchTimeout),
		Payload: generationPayload(t, launchA, 1)})
	running := entry(launchA, 1, nodestate.StateRunning)
	running.AgentID = manager
	f.warm("n1", "i1", []nodestate.RunningLaunch{running})
	p := mustFind(t, f.pm, "g1", manager)
	assert.Equal(t, SpawnRunning, p.State)
	assert.Empty(t, p.LastReason)
	var recovered bool
	for _, e := range f.pub.Events() {
		recovered = recovered || e.Phase == launchevents.PhaseRecovered
	}
	assert.True(t, recovered, "a recovered event tells the manager")
	assert.Equal(t, []string{"g1/" + launchA}, f.guilds.cleared)
}

// Row 9: a launch failed from an observation stays failed; the node is told to stop it.
func TestInventory_AnObservedFailureStands(t *testing.T) {
	f := newInventoryFixture(t)
	f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", NodeID: "n1", NodeIncarnation: "i1", State: SpawnFailed,
		LaunchID: launchA, Generation: 1, LastReason: string(launchevents.ReasonAgentInitFailed),
		Payload: generationPayload(t, launchA, 1)})
	f.warm("n1", "i1", []nodestate.RunningLaunch{entry(launchA, 1, nodestate.StateRunning)})
	assert.Equal(t, SpawnFailed, mustFind(t, f.pm, "g1", "a1").State)
	assert.NotEmpty(t, stopsTo(t, f, "n1"))
}

// Row 3: the node refused the dispatched launch because it runs another one: that one is adopted.
// The refused launch's generation is the newer one, as intake mints it: the refusal is settled
// before row 5 could stop the launch it adopts (B1).
func TestInventory_ARefusedLaunchAdoptsTheRunningOne(t *testing.T) {
	f := newInventoryFixture(t)
	manager := "g1" + managerSuffix
	f.place(AgentPlacement{GuildID: "g1", AgentID: manager, NodeID: "n1", NodeIncarnation: "i1", State: SpawnDispatched, LaunchID: launchB,
		Generation: 2, Attempts: 1, DispatchedAt: time.Now(), Payload: generationPayload(t, launchB, 2)})
	running := entry(launchA, 1, nodestate.StateRunning)
	running.AgentID = manager
	f.warm("n1", "i1", []nodestate.RunningLaunch{running},
		nodestate.RefusedLaunch{GuildID: "g1", AgentID: manager, LaunchID: launchB, Generation: 2, RunningLaunchID: launchA, RunningGeneration: 1})
	p := mustFind(t, f.pm, "g1", manager)
	assert.Equal(t, launchA, p.LaunchID)
	assert.Equal(t, int64(1), p.Generation)
	assert.Equal(t, SpawnRunning, p.State)
	assert.Equal(t, int64(1), f.minter.raised["g1/"+manager], "the counter is raised to it")
	var adopted *launchevents.Event
	for _, e := range f.pub.Events() {
		if e.Phase == launchevents.PhaseAdopted {
			e := e
			adopted = &e
		}
	}
	require.NotNil(t, adopted)
	assert.Equal(t, launchA, adopted.LaunchID)
	assert.Equal(t, launchB, adopted.Detail["replaced_launch_id"])
	assert.Empty(t, stopsTo(t, f, "n1"), "the adopted launch is not stopped")
	assert.ElementsMatch(t, []string{"g1/" + launchA, "g1/" + launchB}, f.guilds.cleared,
		"adopting the manager clears a guild error recorded for either launch")
}

// Row 4: with a stop of the running launch pending, the refused launch is not adopted; it stays
// dispatched, and is resent with its generation once the inventory omits the old launch (B9).
func TestInventory_ARefusalWaitsForAPendingStop(t *testing.T) {
	f := newInventoryFixture(t)
	require.NoError(t, f.pm.AddTombstone(AgentPlacement{GuildID: "g1", AgentID: "a1", NodeID: "n1", LaunchID: launchA, Generation: 1}))
	f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", NodeID: "n1", NodeIncarnation: "i1", NodeEpoch: 1, State: SpawnDispatched, LaunchID: launchB,
		Generation: 2, Attempts: 1, DispatchedAt: time.Now(), Payload: generationPayload(t, launchB, 2)})
	refusal := nodestate.RefusedLaunch{GuildID: "g1", AgentID: "a1", LaunchID: launchB, Generation: 2, RunningLaunchID: launchA, RunningGeneration: 1}
	f.warm("n1", "i1", []nodestate.RunningLaunch{entry(launchA, 1, nodestate.StateRunning)}, refusal)

	p := mustFind(t, f.pm, "g1", "a1")
	assert.Equal(t, launchB, p.LaunchID, "not adopted")
	assert.Equal(t, SpawnDispatched, p.State)
	assert.Empty(t, spawnsTo(t, f.launchFixture, "forge:control:node:n1"))

	f.records.write("n1", "i1", nil, refusal)
	f.poll()
	spawns := spawnsTo(t, f.launchFixture, "forge:control:node:n1")
	require.Len(t, spawns, 1, "resent once the old launch is gone")
	assert.Equal(t, launchB, spawns[0].LaunchID)
	assert.Equal(t, int64(2), spawns[0].Generation, "with the same generation")
	assert.Equal(t, 1, mustFind(t, f.pm, "g1", "a1").Attempts, "no attempt counted")
}

// Row 16a: a dispatch sent under an older epoch of the incarnation the node's record names is
// dropped by the node; it is resent at once, stamped from the record, with its generation and no
// attempt counted.
func TestInventory_ADispatchSentBeforeAFenceIsResentAtOnce(t *testing.T) {
	f := newInventoryFixture(t)
	f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", NodeID: "n1", NodeIncarnation: "i1", NodeEpoch: 1, State: SpawnDispatched,
		LaunchID: launchA, Generation: 1, Attempts: 1, DispatchedAt: time.Now(), Payload: generationPayload(t, launchA, 1)})
	f.records.write("n1", "i1", nil)
	f.records.fence("n1")
	f.poll()
	f.records.write("n1", "i1", nil)
	f.poll()

	msgs := f.pusher.Messages()
	require.Len(t, msgs, 1)
	assert.Equal(t, int64(1), pushedSpawn(t, msgs[0]).Generation)
	assert.Equal(t, protocol.CommandStamp{Token: 7, NodeIncarnation: "i1", NodeEpoch: 2}, *pushedStamp(t, msgs[0]))
	p := mustFind(t, f.pm, "g1", "a1")
	assert.Equal(t, SpawnDispatched, p.State)
	assert.Equal(t, 1, p.Attempts, "no attempt counted")
	assert.Equal(t, int64(2), p.NodeEpoch)
}

// Row 1 covers a dispatched placement: it records the incarnation it was sent under.
func TestInventory_ADispatchToAnIncarnationThatRestartedIsNodeLost(t *testing.T) {
	f := newInventoryFixture(t)
	f.records.write("n1", "i1", nil)
	f.poll()
	accept(t, f.pm, "g1", "a1", launchA)
	require.NoError(t, f.r.DispatchAccepted(context.Background(), "g1", "a1"))
	assert.Equal(t, "i1", mustFind(t, f.pm, "g1", "a1").NodeIncarnation)

	f.warm("n1", "i2", nil)
	p := mustFind(t, f.pm, "g1", "a1")
	assert.Equal(t, string(launchevents.ReasonNodeLost), p.LastReason)
	assert.Equal(t, int64(2), p.Generation)
}

// A new term rebuilds used capacity from the placements it loads, before admission reads it.
func TestTermStart_RebuildsUsedCapacity(t *testing.T) {
	f := newInventoryFixture(t)
	f.node("n1")
	payload, _ := json.Marshal(protocol.SpawnRequest{GuildID: "g1", AgentSpec: protocol.AgentSpec{ID: "a1",
		Resources: protocol.ResourceSpec{NumCPUs: func(v float64) *float64 { return &v }(2)}}, LaunchID: launchA, Generation: 1})
	f.r.StartTerm([]store.PlacementRow{{GuildID: "g1", AgentID: "a1", LaunchID: launchA, Generation: 1, State: "running",
		NodeID: "n1", Payload: payload}}, time.Now())
	f.r.registry.mu.RLock()
	used := f.r.registry.nodes["n1"].UsedCapacity
	f.r.registry.mu.RUnlock()
	assert.Equal(t, 2, used.CPUs)
}

// Re-placements after a lost node are dispatched managers first, at most 20 a second (B7).
func TestReconcileAccepted_PacesReplacementsManagersFirst(t *testing.T) {
	f := newInventoryFixture(t)
	f.node("n1")
	f.guilds.agents["g1/a2"] = true
	manager := "g1" + managerSuffix
	for _, agent := range []string{"a1", "a2", manager} {
		f.place(AgentPlacement{GuildID: "g1", AgentID: agent, State: SpawnAccepted, LaunchID: launchA, Generation: 2,
			LastReason: string(launchevents.ReasonNodeLost), Payload: spawnPayload(t, "g1", agent, launchA, 1)})
	}
	start := time.Now()
	f.r.reconcileAccepted(context.Background())
	msgs := f.pusher.Messages()
	require.Len(t, msgs, 3)
	assert.Equal(t, manager, pushedSpawn(t, msgs[0]).AgentSpec.ID, "the manager goes first")
	assert.GreaterOrEqual(t, time.Since(start), 2*replacePace, "the dispatches are paced")
}

// Effects follow their write: a retry whose write the token refuses publishes nothing (B6).
func TestRetry_ARefusedWritePublishesNothing(t *testing.T) {
	f := newInventoryFixture(t)
	d := &fakeDurable{rows: map[string]store.PlacementRow{}, refuse: store.ErrNotLeader}
	f.placeOn(t, "n1", "i1", SpawnAcknowledged)
	f.pm.SetDurable(d, func() int64 { return 7 })
	f.r.retryOrFail(context.Background(), mustFind(t, f.pm, "g1", "a1"), launchevents.ReasonAgentInitFailed, "init failed")
	f.r.retryOrFail(context.Background(), mustFind(t, f.pm, "g1", "a1"), launchevents.ReasonLaunchTimeout, "timed out")
	assert.Empty(t, f.pub.Events())
}

// Rows 19 and 20: a launch no placement holds is adopted when its guild lists the agent, and
// stopped otherwise.
func TestInventory_AnUnplacedLaunchIsAdoptedOrStopped(t *testing.T) {
	f := newInventoryFixture(t)
	stray := entry(launchB, 1, nodestate.StateRunning)
	stray.GuildID = "gone"
	f.warm("n1", "i1", []nodestate.RunningLaunch{entry(launchA, 4, nodestate.StateRunning), stray})
	p := mustFind(t, f.pm, "g1", "a1")
	assert.Equal(t, SpawnRunning, p.State)
	assert.Equal(t, int64(4), p.Generation)
	assert.Equal(t, "n1", p.NodeID)
	var spawn protocol.SpawnRequest
	require.NoError(t, json.Unmarshal(p.Payload, &spawn))
	assert.Equal(t, "org1", spawn.OrganizationID, "a minimal spawn from its row")
	stops := stopsTo(t, f, "n1")
	require.Len(t, stops, 1)
	assert.Equal(t, "gone", stops[0].GuildID)
}

// Timers yield to evidence: a failed placement an inventory lists is not cleaned up.
func TestInventory_AListedFailedPlacementIsKept(t *testing.T) {
	f := newInventoryFixture(t)
	f.r.config.FailedCleanupAge = 0
	f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnFailed, LaunchID: launchA,
		Generation: 1, FailedAt: time.Now().Add(-time.Hour), LastReason: string(launchevents.ReasonAgentInitFailed),
		Payload: generationPayload(t, launchA, 1)})
	f.warm("n1", "i1", []nodestate.RunningLaunch{entry(launchA, 1, nodestate.StateFailed)})
	f.r.cleanupFailedPlacements()
	_, kept := f.pm.Find("g1", "a1")
	assert.True(t, kept)
}

// A final failure names the last observed reason among its attempts.
func TestInventory_AFinalFailureNamesTheLastObservedReason(t *testing.T) {
	f := newInventoryFixture(t)
	f.r.config.MaxAttempts = 1
	f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", NodeID: "n1", NodeIncarnation: "i1", State: SpawnRunning,
		LaunchID: launchA, Generation: 1, Attempts: 1, LastObservedReason: string(launchevents.ReasonAgentInitFailed),
		Payload: generationPayload(t, launchA, 1)})
	f.warm("n1", "i2", nil) // node_lost on the last attempt
	p := mustFind(t, f.pm, "g1", "a1")
	assert.Equal(t, SpawnFailed, p.State)
	assert.Equal(t, string(launchevents.ReasonAgentInitFailed), p.LastReason)
}

// Rows 7 and 8: a stop turns the placement into a tombstone; the stop is sent again while an
// inventory lists the launch, and the tombstone goes once one omits it. A stopped chat is never
// adopted from an inventory taken before the stop.
func TestStop_ATombstoneIsStoppedWhileListedAndNeverAdopted(t *testing.T) {
	f := newInventoryFixture(t)
	f.placeOn(t, "n1", "i1", SpawnRunning)
	f.warm("n1", "i1", []nodestate.RunningLaunch{entry(launchA, 1, nodestate.StateRunning)})

	require.NoError(t, f.r.ApplyStop(context.Background(), &protocol.StopRequest{RequestID: "s", GuildID: "g1", AgentID: "a1"}))
	_, live := f.pm.Find("g1", "a1")
	assert.False(t, live)
	stops := stopsTo(t, f, "n1")
	require.Len(t, stops, 1)
	assert.Equal(t, "s", stops[0].RequestID, "the caller's stop, answered by the node")
	assert.Equal(t, launchA, stops[0].LaunchID)
	assert.Equal(t, int64(1), stops[0].Generation, "the generation filled from the placement")

	f.records.write("n1", "i1", []nodestate.RunningLaunch{entry(launchA, 1, nodestate.StateRunning)})
	f.poll()
	_, live = f.pm.Find("g1", "a1")
	assert.False(t, live, "not adopted")
	assert.Len(t, stopsTo(t, f, "n1"), 2, "stopped again while listed")
	_, kept := f.pm.FindTombstone("g1", "a1", launchA)
	assert.True(t, kept)

	f.records.write("n1", "i1", nil)
	f.poll()
	_, kept = f.pm.FindTombstone("g1", "a1", launchA)
	assert.False(t, kept, "removed once an inventory omits it")
}

// A stop that finds no placement tombstones every listing of its agent, and stops it.
func TestStop_WithNoPlacementTombstonesTheListings(t *testing.T) {
	f := newInventoryFixture(t)
	f.r.elector = &mockElector{isLeader: false} // a follower's view: nothing adopted yet
	f.warm("n1", "i1", []nodestate.RunningLaunch{entry(launchA, 4, nodestate.StateRunning)})
	f.r.elector = &mockElector{isLeader: true}

	require.NoError(t, f.r.ApplyStop(context.Background(), &protocol.StopRequest{RequestID: "s", GuildID: "g1", AgentID: "a1"}))
	stops := stopsTo(t, f, "n1")
	require.Len(t, stops, 1)
	assert.Equal(t, int64(4), stops[0].Generation)

	f.records.write("n1", "i1", []nodestate.RunningLaunch{entry(launchA, 4, nodestate.StateRunning)})
	f.poll()
	_, live := f.pm.Find("g1", "a1")
	assert.False(t, live, "the listed launch isn't adopted")
}

// A stop naming a launch tombstones that launch only: a new launch of the agent accepted after
// it keeps running, and the two coexist.
func TestStop_AStopAndANewLaunchEndWithOnlyTheNewLaunch(t *testing.T) {
	f := newInventoryFixture(t)
	f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", NodeID: "n1", NodeIncarnation: "i1", State: SpawnRunning,
		LaunchID: launchB, Generation: 2, Payload: generationPayload(t, launchB, 2)})
	f.warm("n1", "i1", []nodestate.RunningLaunch{entry(launchA, 1, nodestate.StateRunning), entry(launchB, 2, nodestate.StateRunning)})

	require.NoError(t, f.r.ApplyStop(context.Background(), &protocol.StopRequest{RequestID: "s", GuildID: "g1", AgentID: "a1", LaunchID: launchA}))
	p := mustFind(t, f.pm, "g1", "a1")
	assert.Equal(t, launchB, p.LaunchID, "the new launch's placement stays")
	_, stopped := f.pm.FindTombstone("g1", "a1", launchA)
	assert.True(t, stopped)
	var launches []string
	for _, s := range stopsTo(t, f, "n1") {
		launches = append(launches, s.LaunchID)
	}
	assert.NotContains(t, launches, launchB)
}

// A placement accepted and never dispatched is removed by its stop: no node runs it.
func TestStop_AnUndispatchedPlacementLeavesNoTombstone(t *testing.T) {
	f := newInventoryFixture(t)
	f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", State: SpawnAccepted, LaunchID: launchA, Generation: 1,
		Payload: generationPayload(t, launchA, 1)})
	require.NoError(t, f.r.ApplyStop(context.Background(), &protocol.StopRequest{RequestID: "s", GuildID: "g1", AgentID: "a1"}))
	assert.Empty(t, f.pm.Tombstones())
	assert.Empty(t, f.pusher.Messages())
}

// A running agent of a stopped guild is stopped, not adopted.
func TestStop_ALaunchOfAStoppedGuildIsStopped(t *testing.T) {
	f := newInventoryFixture(t)
	f.guilds.guilds["g1"].Status = store.GuildStatusStopped
	f.warm("n1", "i1", []nodestate.RunningLaunch{entry(launchA, 1, nodestate.StateRunning)})
	_, live := f.pm.Find("g1", "a1")
	assert.False(t, live)
	assert.NotEmpty(t, stopsTo(t, f, "n1"))
}

// A fenced launch of a guild stopped while its node was cut off is tombstoned and stopped, never
// placed again (agent-state-authority.md, "A stopped guild's launches are ended, never placed
// again").
func TestInventory_AFencedLaunchOfAStoppedGuildIsEndedNotReplaced(t *testing.T) {
	for _, status := range []store.GuildStatus{store.GuildStatusStopping, store.GuildStatusStopped} {
		t.Run(string(status), func(t *testing.T) {
			f := newInventoryFixture(t)
			f.placeOn(t, "n1", "i1", SpawnRunning)
			f.guilds.guilds["g1"].Status = status
			f.warm("n1", "i1", []nodestate.RunningLaunch{entry(launchA, 1, nodestate.StateFenced)})
			_, live := f.pm.Find("g1", "a1")
			assert.False(t, live, "no live placement")
			for _, tomb := range f.pm.Tombstones() {
				assert.Equal(t, launchA, tomb.LaunchID)
			}
			stops := stopsTo(t, f, "n1")
			require.NotEmpty(t, stops)
			assert.Equal(t, launchA, stops[0].LaunchID)
			assert.Zero(t, commandsTo(t, f, "spawn"), "nothing is placed again")
		})
	}
}

// A lost node's launch of a deleted agent is ended too.
func TestInventory_AnExpiredLeaseEndsADeletedAgentsLaunch(t *testing.T) {
	f := newInventoryFixture(t)
	f.placeOn(t, "n1", "i1", SpawnRunning)
	f.warm("n1", "i1", []nodestate.RunningLaunch{entry(launchA, 1, nodestate.StateRunning)})
	delete(f.guilds.agents, "g1/a1")
	f.records.expire("n1")
	f.poll()
	_, live := f.pm.Find("g1", "a1")
	assert.False(t, live)
	assert.Zero(t, commandsTo(t, f, "spawn"), "nothing is placed again")
}

// commandsTo counts the commands of one kind pushed to any node.
func commandsTo(t *testing.T, f *inventoryFixture, command string) int {
	t.Helper()
	n := 0
	for _, msg := range f.pusher.Messages() {
		var w struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(msg.Payload, &w) == nil && w.Command == command {
			n++
		}
	}
	return n
}

// The leader records a stopping guild stopped once nothing of it remains: no live placement, no
// tombstone, no listing, judged only once the term has settled (agent-state-authority.md, "The
// leader records a stopping guild stopped once nothing of it remains").
func TestStoppingGuild_IsStoppedOnceNothingRemains(t *testing.T) {
	settle := func(f *inventoryFixture) { f.r.TermStarted(time.Now().Add(-2 * nodestate.LeaseTTL)) }
	t.Run("nothing remains", func(t *testing.T) {
		f := newInventoryFixture(t)
		settle(f)
		f.guilds.guilds["g1"].Status = store.GuildStatusStopping
		f.warm("n1", "i1", nil)
		assert.Equal(t, store.GuildStatusStopped, f.guilds.guilds["g1"].Status)
	})
	t.Run("a live placement", func(t *testing.T) {
		f := newInventoryFixture(t)
		settle(f)
		f.placeOn(t, "n1", "i1", SpawnRunning)
		f.guilds.guilds["g1"].Status = store.GuildStatusStopping
		f.warm("n1", "i1", []nodestate.RunningLaunch{entry(launchA, 1, nodestate.StateRunning)})
		assert.Equal(t, store.GuildStatusStopping, f.guilds.guilds["g1"].Status)
	})
	t.Run("a listed launch", func(t *testing.T) {
		f := newInventoryFixture(t)
		settle(f)
		f.guilds.guilds["g1"].Status = store.GuildStatusStopping
		f.warm("n1", "i1", []nodestate.RunningLaunch{entry(launchA, 1, nodestate.StateRunning)})
		assert.Equal(t, store.GuildStatusStopping, f.guilds.guilds["g1"].Status)
	})
	t.Run("before the term settles", func(t *testing.T) {
		f := newInventoryFixture(t)
		f.guilds.guilds["g1"].Status = store.GuildStatusStopping
		f.poll()
		assert.Equal(t, store.GuildStatusStopping, f.guilds.guilds["g1"].Status)
	})
}

// A spawn accepted before the leader has read the node's first record waits for it, instead of
// waiting for the next reconcile pass: a node registers over HTTP before its first record is read.
func TestDispatchAccepted_WaitsForTheNodesFirstRecord(t *testing.T) {
	f := newInventoryFixture(t)
	f.r.registry.Register("n1", ResourceCapacity{CPUs: 4, Memory: 4096})
	f.records.write("n1", "i1", nil)
	accept(t, f.pm, "g1", "a1", launchA)
	go func() {
		time.Sleep(300 * time.Millisecond)
		f.poll()
	}()
	require.NoError(t, f.r.DispatchAccepted(context.Background(), "g1", "a1"))
	assert.Equal(t, SpawnDispatched, mustFind(t, f.pm, "g1", "a1").State)
}

// The dispatch has the reconciler read the records at once, rather than at its next poll.
func TestDispatchAccepted_HasTheRecordsReadAtOnce(t *testing.T) {
	f := newInventoryFixture(t)
	f.r.registry.Register("n1", ResourceCapacity{CPUs: 4, Memory: 4096})
	f.records.write("n1", "i1", nil)
	accept(t, f.pm, "g1", "a1", launchA)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go f.r.Start(ctx)
	start := time.Now()
	require.NoError(t, f.r.DispatchAccepted(ctx, "g1", "a1"))
	assert.Less(t, time.Since(start), RecordPollInterval/2)
	assert.Equal(t, SpawnDispatched, mustFind(t, f.pm, "g1", "a1").State)
}

// A stop the manager doesn't carry out is carried out by the leader once the guild has been
// stopping for StopBackstop: its live launches are ended, on a healthy node too
// (agent-state-authority.md, "A stop the manager doesn't carry out is carried out by the leader").
func TestStoppingGuild_TheLeaderEndsWhatTheManagerLeft(t *testing.T) {
	run := func(t *testing.T, backstop time.Duration, listedOnly bool) *inventoryFixture {
		f := newInventoryFixture(t)
		f.r.config.StopBackstop = backstop
		if !listedOnly {
			f.placeOn(t, "n1", "i1", SpawnRunning)
		}
		f.guilds.guilds["g1"].Status = store.GuildStatusStopping
		f.warm("n1", "i1", []nodestate.RunningLaunch{entry(launchA, 1, nodestate.StateRunning)})
		return f
	}
	t.Run("within the backstop the manager stops it", func(t *testing.T) {
		f := run(t, time.Hour, false)
		assert.Empty(t, stopsTo(t, f, "n1"))
		assert.Equal(t, SpawnRunning, mustFind(t, f.pm, "g1", "a1").State)
	})
	t.Run("past the backstop the leader ends a placement", func(t *testing.T) {
		f := run(t, 0, false)
		// Stopped, and stopped again while its node lists the tombstoned launch (row 7).
		require.NotEmpty(t, stopsTo(t, f, "n1"))
		_, live := f.pm.Find("g1", "a1")
		assert.False(t, live, "the placement is tombstoned")
	})
	t.Run("past the backstop the leader ends a listed launch no placement holds", func(t *testing.T) {
		f := run(t, 0, true)
		assert.NotEmpty(t, stopsTo(t, f, "n1"))
	})
}
