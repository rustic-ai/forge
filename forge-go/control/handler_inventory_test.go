package control

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/helper/envvars"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/nodestate"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

// The node's inventory is the union of what its supervisors hold and the launches still preparing,
// plus the launches it refused (agent-state-authority.md, "Where the inventory comes from").

// gatedSupervisor holds each launch in Launch until released, and lists what it holds.
type gatedSupervisor struct {
	launchCtx context.Context
	mu        sync.Mutex
	release   chan struct{}
	entered   chan struct{}
	held      map[string]supervisor.ManagedLaunchInfo
	fenced    int
	canceled  bool
}

func newGatedSupervisor() *gatedSupervisor {
	return &gatedSupervisor{release: make(chan struct{}), entered: make(chan struct{}, 8), held: map[string]supervisor.ManagedLaunchInfo{}}
}

func (g *gatedSupervisor) Launch(ctx context.Context, guildID string, spec *protocol.AgentSpec, _ *registry.Registry, launch envvars.AgentLaunch) error {
	g.mu.Lock()
	g.launchCtx = ctx
	g.mu.Unlock()
	g.entered <- struct{}{}
	select {
	case <-g.release:
	case <-ctx.Done():
		g.mu.Lock()
		g.canceled = true
		g.mu.Unlock()
		return supervisor.ErrLaunchStopped
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.held[guildID+"::"+spec.ID] = supervisor.ManagedLaunchInfo{
		GuildID: guildID, AgentID: spec.ID, LaunchID: launch.LaunchID, Generation: launch.Generation,
		State: supervisor.StateRunning, PID: 7, Since: time.Now().UTC(),
	}
	return nil
}
func (g *gatedSupervisor) Stop(_ context.Context, guildID, agentID string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.held, guildID+"::"+agentID)
	return nil
}
func (g *gatedSupervisor) Status(context.Context, string, string) (string, error) {
	return "running", nil
}
func (g *gatedSupervisor) StopAll(context.Context) error { return nil }
func (g *gatedSupervisor) ListManaged() []supervisor.ManagedLaunchInfo {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := []supervisor.ManagedLaunchInfo{}
	for _, l := range g.held {
		out = append(out, l)
	}
	return out
}
func (g *gatedSupervisor) ManagedLaunch(guildID, agentID string) (supervisor.HeldLaunch, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	l, ok := g.held[guildID+"::"+agentID]
	return supervisor.HeldLaunch{LaunchID: l.LaunchID, Generation: l.Generation}, ok
}
func (g *gatedSupervisor) Fence(context.Context) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.fenced++
	for k, l := range g.held {
		l.State = supervisor.StateFenced
		g.held[k] = l
	}
}

func spawnAsync(h *ControlQueueHandler, req *protocol.SpawnRequest) chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.handleSpawn(context.Background(), req)
	}()
	return done
}

func TestInventory_ListsALaunchWhilePreparingThenAsTheSupervisorHoldsIt(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := newGatedSupervisor()
	h := f.handler(sup)
	done := spawnAsync(h, generationSpawn("r1", "L1", 3))
	<-sup.entered

	running, _ := h.Inventory()
	require.Len(t, running, 1)
	assert.Equal(t, "L1", running[0].LaunchID)
	assert.Equal(t, int64(3), running[0].Generation)
	assert.Contains(t, []string{nodestate.StateStarting, nodestate.StatePreparing}, running[0].State)

	close(sup.release)
	<-done
	running, _ = h.Inventory()
	require.Len(t, running, 1, "listed once, by the supervisor that holds it")
	assert.Equal(t, nodestate.StateRunning, running[0].State)
	assert.Equal(t, 7, running[0].PID)
}

// A different launch of an agent the node runs is listed as refused, for the leader to adopt the
// running one, instead of being reported as a spawn_rejected failure.
func TestInventory_ListsARefusedLaunchUntilItsStop(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := newGatedSupervisor()
	close(sup.release)
	h := f.handler(sup)
	first := generationSpawn("first", "L1", 1)
	first.ResponseMode = protocol.SpawnResponseModeNone
	h.handleSpawn(context.Background(), first)

	// The node holds L1 at generation 1; a spawn of L2 at generation 2 replaces it (a higher
	// generation). A different launch at a lower generation is the refusal case.
	refusedReq := generationSpawn("refused", "L0", 1)
	refusedReq.ResponseMode = protocol.SpawnResponseModeNone
	h.handleSpawn(context.Background(), refusedReq)

	_, refused := h.Inventory()
	require.Len(t, refused, 1)
	assert.Equal(t, nodestate.RefusedLaunch{GuildID: "g1", AgentID: "a1", LaunchID: "L0", Generation: 1, RunningLaunchID: "L1", RunningGeneration: 1}, refused[0])
	for _, e := range f.events(t, "g1") {
		assert.NotEqual(t, launchevents.PhaseFailed, e.Phase, "a refusal is not a failure")
	}

	h.handleStop(context.Background(), &protocol.StopRequest{RequestID: "stop", GuildID: "g1", AgentID: "a1"})
	_, refused = h.Inventory()
	assert.Empty(t, refused, "listed until the node receives a stop")
}

func TestInventory_FenceAbandonsPreparationsAndFencesSupervisors(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := newGatedSupervisor()
	h := f.handler(sup)
	done := spawnAsync(h, generationSpawn("r1", "L1", 3))
	<-sup.entered

	h.Fence(context.Background())
	<-done
	sup.mu.Lock()
	assert.True(t, sup.canceled, "the preparation in flight is abandoned")
	assert.Equal(t, 1, sup.fenced)
	sup.mu.Unlock()

	running, _ := h.Inventory()
	require.Len(t, running, 1)
	assert.Equal(t, nodestate.StateFenced, running[0].State, "listed as fenced until its stop")

	h.handleStop(context.Background(), &protocol.StopRequest{RequestID: "stop", GuildID: "g1", AgentID: "a1"})
	running, _ = h.Inventory()
	assert.Empty(t, running)
}

// What a supervisor starts for a launch (its messaging bridge among them) runs under the spawn's
// context, so that context outlives the spawn's handling and ends with the agent's stop.
func TestInventory_ALaunchsContextLivesUntilItsStop(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := newGatedSupervisor()
	close(sup.release)
	h := f.handler(sup)
	req := generationSpawn("r1", "L1", 1)
	req.ResponseMode = protocol.SpawnResponseModeNone
	h.handleSpawn(context.Background(), req)
	sup.mu.Lock()
	launchCtx := sup.launchCtx
	sup.mu.Unlock()
	require.NotNil(t, launchCtx)
	assert.NoError(t, launchCtx.Err(), "the launch's context outlives the spawn's handling")

	h.handleStop(context.Background(), &protocol.StopRequest{RequestID: "stop", GuildID: "g1", AgentID: "a1"})
	assert.Error(t, launchCtx.Err(), "the stop ends it")
}

// A stop names its launch: it stops a launch of its generation or lower, never a higher one.
func TestStop_AStopOfALowerGenerationLeavesAHigherOneRunning(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := newGatedSupervisor()
	close(sup.release)
	h := f.handler(sup)
	req := generationSpawn("r1", "L4", 4)
	req.ResponseMode = protocol.SpawnResponseModeNone
	h.handleSpawn(context.Background(), req)

	h.handleStop(context.Background(), &protocol.StopRequest{RequestID: "s3", GuildID: "g1", AgentID: "a1", LaunchID: "L3", Generation: 3})
	running, _ := h.Inventory()
	require.Len(t, running, 1, "a stop of generation 3 doesn't stop generation 4")
	assert.Equal(t, int64(4), running[0].Generation)

	h.handleStop(context.Background(), &protocol.StopRequest{RequestID: "s4", GuildID: "g1", AgentID: "a1", LaunchID: "L4", Generation: 4})
	running, _ = h.Inventory()
	assert.Empty(t, running)
}

// A refusal is listed until the node receives a stop of the refused launch; a stop of the running
// launch leaves it listed.
func TestStop_ARefusalEndsOnlyWithAStopOfTheRefusedLaunch(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := newGatedSupervisor()
	close(sup.release)
	h := f.handler(sup)
	first := generationSpawn("first", "L1", 2)
	first.ResponseMode = protocol.SpawnResponseModeNone
	h.handleSpawn(context.Background(), first)
	refusedReq := generationSpawn("refused", "L0", 2)
	refusedReq.ResponseMode = protocol.SpawnResponseModeNone
	h.handleSpawn(context.Background(), refusedReq)
	_, refused := h.Inventory()
	require.Len(t, refused, 1)

	h.handleStop(context.Background(), &protocol.StopRequest{RequestID: "s", GuildID: "g1", AgentID: "a1", LaunchID: "L0", Generation: 2})
	_, refused = h.Inventory()
	assert.Empty(t, refused, "a stop of the refused launch ends its listing")
	running, _ := h.Inventory()
	require.Len(t, running, 1, "and leaves the running launch, another launch at that generation, alone")
	assert.Equal(t, "L1", running[0].LaunchID)

	h.handleSpawn(context.Background(), refusedReq)
	h.handleStop(context.Background(), &protocol.StopRequest{RequestID: "s", GuildID: "g1", AgentID: "a1", LaunchID: "L1", Generation: 2})
	_, refused = h.Inventory()
	assert.Len(t, refused, 1, "a stop of the running launch keeps the refusal listed")
}

// One agent's commands are accepted in queue order: a stop taken after a spawn that is still
// preparing finds the preparation and cancels it.
func TestListener_AStopAfterAPreparingSpawnCancelsIt(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := newGatedSupervisor()
	h := f.handler(sup)
	l := &ControlQueueListener{}
	l.OnSpawn = h.handleSpawn
	l.OnStop = h.handleStop

	req := generationSpawn("r1", "L1", 1)
	req.ResponseMode = protocol.SpawnResponseModeNone
	l.inOrder("g1", "a1", func() {
		spawnInOrder(context.Background(), func(ctx context.Context) { l.OnSpawn(ctx, req) })
	})
	stopped := make(chan struct{})
	l.inOrder("g1", "a1", func() {
		l.OnStop(context.Background(), &protocol.StopRequest{RequestID: "s", GuildID: "g1", AgentID: "a1", LaunchID: "L1", Generation: 1})
		close(stopped)
	})
	<-stopped
	require.Eventually(t, func() bool {
		sup.mu.Lock()
		defer sup.mu.Unlock()
		return sup.canceled
	}, 5*time.Second, 10*time.Millisecond, "the preparation the spawn started is canceled")
	running, _ := h.Inventory()
	assert.Empty(t, running)
}
