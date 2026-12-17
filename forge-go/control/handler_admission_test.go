package control

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/helper/envvars"
	"github.com/rustic-ai/forge/forge-go/infraevents"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/nodestate"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

// A node takes a spawn only while it holds its lease, and only when the spawn's stamp names its
// incarnation and epoch (agent-state-authority.md, "A spawn sent before a fence or restart never
// starts"); it keeps the highest leader token it has seen and refuses a command with a lower one
// ("The token fences every write and command").

type fakeLease struct {
	mu          sync.Mutex
	incarnation string
	epoch       int64
	held        bool
	atCap       bool
}

func newFakeLease() *fakeLease { return &fakeLease{incarnation: "inc-1", epoch: 2, held: true} }

func (f *fakeLease) Incarnation() string { return f.incarnation }
func (f *fakeLease) Holding() (int64, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.epoch, f.held
}
func (f *fakeLease) AtCap() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.atCap
}

func stamped(token int64, incarnation string, epoch int64) context.Context {
	return withStamp(context.Background(), &protocol.CommandStamp{Token: token, NodeIncarnation: incarnation, NodeEpoch: epoch})
}

func infraDetailReasons(t *testing.T, f *launchEventFixture, guildID string) []string {
	t.Helper()
	msgs, err := f.backend.GetMessagesForTopic(context.Background(), guildID, infraevents.Topic)
	require.NoError(t, err)
	var reasons []string
	for _, msg := range msgs {
		var event infraevents.Event
		require.NoError(t, json.Unmarshal(msg.Payload, &event))
		if r, ok := event.Detail["reason"].(string); ok {
			reasons = append(reasons, r)
		}
	}
	return reasons
}

func TestAdmission_TakesASpawnStampedWithItsIncarnationAndEpoch(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := launchTrackingSupervisor{newOrderTrackingSupervisor()}
	h := f.handler(sup, WithNodeLease(newFakeLease()))
	req := generationSpawn("r", "L1", 1)
	req.ResponseMode = protocol.SpawnResponseModeNone

	h.handleSpawn(stamped(7, "inc-1", 2), req)

	assert.Contains(t, sup.launched, "g1::a1")
}

func TestAdmission_DropsASpawnOfAnotherIncarnationOrEpoch(t *testing.T) {
	for name, ctx := range map[string]context.Context{
		"older epoch":         stamped(7, "inc-1", 1),
		"earlier incarnation": stamped(7, "inc-0", 2),
		"token, no stamp":     stamped(7, "", 0),
	} {
		t.Run(name, func(t *testing.T) {
			f := newLaunchEventFixture(t, binaryRegistry)
			sup := launchTrackingSupervisor{newOrderTrackingSupervisor()}
			h := f.handler(sup, WithNodeLease(newFakeLease()))

			h.handleSpawn(ctx, generationSpawn("r", "L1", 1))

			assert.Empty(t, sup.launched, "a stale spawn never starts")
			running, _ := h.Inventory()
			assert.Empty(t, running, "and is never listed")
			assert.Contains(t, infraDetailReasons(t, f, "g1"), "stale_epoch")
			assert.Contains(t, f.errorResponse(t, "r"), "stale_epoch")
		})
	}
}

// A node paused past its lease, or fenced, takes no spawn: the check runs when the handler runs,
// against the lease as it is then.
func TestAdmission_DropsASpawnWhileTheNodeDoesNotHoldItsLease(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := launchTrackingSupervisor{newOrderTrackingSupervisor()}
	lease := newFakeLease()
	lease.held = false
	h := f.handler(sup, WithNodeLease(lease))

	h.handleSpawn(stamped(7, "inc-1", 2), generationSpawn("r", "L1", 1))

	assert.Empty(t, sup.launched)
	assert.Contains(t, infraDetailReasons(t, f, "g1"), "stale_epoch")
}

// A command from an older leader carries no stamp, and is taken as before.
func TestAdmission_TakesAnUnstampedSpawn(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := launchTrackingSupervisor{newOrderTrackingSupervisor()}
	lease := newFakeLease()
	lease.held = false
	h := f.handler(sup, WithNodeLease(lease))
	req := generationSpawn("r", "L1", 1)
	req.ResponseMode = protocol.SpawnResponseModeNone

	h.handleSpawn(context.Background(), req)

	assert.Contains(t, sup.launched, "g1::a1")
}

// The node keeps the highest token it has seen and refuses a stamped command with a lower one: a
// deposed leader's spawn or stop does nothing.
func TestAdmission_RefusesACommandFromADeposedLeader(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := launchTrackingSupervisor{newOrderTrackingSupervisor()}
	h := f.handler(sup, WithNodeLease(newFakeLease()))
	first := generationSpawn("first", "L1", 1)
	first.ResponseMode = protocol.SpawnResponseModeNone
	h.handleSpawn(stamped(9, "inc-1", 2), first)
	require.Contains(t, sup.launched, "g1::a1")

	h.handleStop(withStamp(context.Background(), &protocol.CommandStamp{Token: 8}),
		&protocol.StopRequest{RequestID: "s", GuildID: "g1", AgentID: "a1", LaunchID: "L1", Generation: 1})
	assert.NotContains(t, sup.stopped, "g1::a1", "a deposed leader's stop does nothing")

	other := generationSpawn("other", "L2", 3)
	other.AgentSpec.ID = "a2"
	other.ResponseMode = protocol.SpawnResponseModeNone
	h.handleSpawn(stamped(8, "inc-1", 2), other)
	assert.NotContains(t, sup.launched, "g1::a2", "nor does its spawn")

	h.handleStop(withStamp(context.Background(), &protocol.CommandStamp{Token: 9}),
		&protocol.StopRequest{RequestID: "s2", GuildID: "g1", AgentID: "a1", LaunchID: "L1", Generation: 1})
	assert.Contains(t, sup.stopped, "g1::a1", "the current leader's stop applies, with no epoch check")
}

// A node whose record reached the inventory cap takes no new launches.
func TestAdmission_ANodeAtTheInventoryCapTakesNoNewLaunch(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := launchTrackingSupervisor{newOrderTrackingSupervisor()}
	lease := newFakeLease()
	lease.atCap = true
	h := f.handler(sup, WithNodeLease(lease))
	req := generationSpawn("r", "L1", 1)
	req.ResponseMode = protocol.SpawnResponseModeNone

	h.handleSpawn(stamped(7, "inc-1", 2), req)

	assert.Empty(t, sup.launched)
	running, _ := h.Inventory()
	assert.Empty(t, running)
}

// A prepare command is checked the same way, so a stale one doesn't restart a preparation the
// fence abandoned.
func TestAdmission_DropsAStalePrepareCommand(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	h := f.handler(launchTrackingSupervisor{newOrderTrackingSupervisor()}, WithNodeLease(newFakeLease()))

	h.handlePrepareRuntime(stamped(7, "inc-1", 1), &protocol.PrepareRuntimeRequest{RequestID: "p", Kind: protocol.PrepareRuntimePython})

	assert.Contains(t, f.errorResponse(t, "p"), "stale_epoch")
}

// A duplicate of a launch still preparing is the same launch: it doesn't prepare again, and its
// end doesn't touch the running preparation (B13).
func TestAdmission_ADuplicateOfAPreparingLaunchPreparesOnce(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := newGatedSupervisor()
	h := f.handler(sup)
	done := spawnAsync(h, generationSpawn("r1", "L1", 3))
	<-sup.entered

	dup := generationSpawn("r2", "L1", 3)
	dup.ResponseMode = protocol.SpawnResponseModeNone
	h.handleSpawn(context.Background(), dup)

	select {
	case <-sup.entered:
		t.Fatal("the duplicate prepared a second time")
	default:
	}
	running, _ := h.Inventory()
	require.Len(t, running, 1, "the preparing launch is still listed")
	close(sup.release)
	<-done
	sup.mu.Lock()
	assert.False(t, sup.canceled)
	launchCtx := sup.launchCtx
	sup.mu.Unlock()
	assert.NoError(t, launchCtx.Err(), "the running launch's context lives")
}

// refusingSupervisor runs one launch per agent and refuses another; it can't say what it holds
// before Launch, as an older supervisor.
type refusingSupervisor struct {
	mu       sync.Mutex
	ctxs     map[string]context.Context
	launches map[string]envvars.AgentLaunch
}

func (r *refusingSupervisor) Launch(ctx context.Context, guildID string, spec *protocol.AgentSpec, _ *registry.Registry, launch envvars.AgentLaunch) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := guildID + "::" + spec.ID
	if held, ok := r.launches[key]; ok {
		return &supervisor.AlreadyManagedError{GuildID: guildID, AgentID: spec.ID, LaunchID: held.LaunchID, Generation: held.Generation}
	}
	r.launches[key] = launch
	r.ctxs[key] = ctx
	return nil
}
func (r *refusingSupervisor) Stop(context.Context, string, string) error { return nil }
func (r *refusingSupervisor) Status(context.Context, string, string) (string, error) {
	return "running", nil
}
func (r *refusingSupervisor) StopAll(context.Context) error { return nil }

// A spawn the supervisor refuses ends without touching the running launch's context (B13).
func TestAdmission_ARefusedSpawnLeavesTheRunningLaunchsContext(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := &refusingSupervisor{ctxs: map[string]context.Context{}, launches: map[string]envvars.AgentLaunch{}}
	h := f.handler(sup)
	first := generationSpawn("first", "L1", 1)
	first.ResponseMode = protocol.SpawnResponseModeNone
	h.handleSpawn(context.Background(), first)
	second := generationSpawn("second", "L2", 1)
	second.ResponseMode = protocol.SpawnResponseModeNone
	h.handleSpawn(context.Background(), second)

	sup.mu.Lock()
	defer sup.mu.Unlock()
	assert.NoError(t, sup.ctxs["g1::a1"].Err(), "the running launch's context lives")
}

// A launch that failed in the handler is listed failed, with its reason, until the node receives
// a stop of it, so the leader reports it as it failed rather than as a timeout (B14).
func TestInventory_ListsALaunchThatFailedInTheHandlerUntilItsStop(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	h := f.handler(launchTrackingSupervisor{newOrderTrackingSupervisor()})
	req := generationSpawn("r", "L1", 2)
	req.AgentSpec.ClassName = "rustic_ai.missing.Agent"
	req.ResponseMode = protocol.SpawnResponseModeNone

	h.handleSpawn(context.Background(), req)

	running, _ := h.Inventory()
	require.Len(t, running, 1)
	assert.Equal(t, nodestate.StateFailed, running[0].State)
	assert.Equal(t, string(launchevents.ReasonAgentClassNotFound), running[0].Reason)
	assert.Equal(t, "L1", running[0].LaunchID)

	h.handleStop(context.Background(), &protocol.StopRequest{RequestID: "s", GuildID: "g1", AgentID: "a1", LaunchID: "L1", Generation: 2})
	running, _ = h.Inventory()
	assert.Empty(t, running, "its stop ends the listing")
}

// A different launch at a lower generation than the spawn's, held by the node, is refused and
// adopted by the leader, not stopped (B15).
func TestHandleSpawn_RefusesASpawnOfAnotherLaunchOverARunningLowerGeneration(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := launchTrackingSupervisor{newOrderTrackingSupervisor()}
	h := f.handler(sup)
	first := generationSpawn("first", "L1", 1)
	first.ResponseMode = protocol.SpawnResponseModeNone
	h.handleSpawn(context.Background(), first)

	other := generationSpawn("other", "L2", 2)
	other.ResponseMode = protocol.SpawnResponseModeNone
	h.handleSpawn(context.Background(), other)

	assert.NotContains(t, sup.stopped, "g1::a1", "the running launch is not stopped")
	assert.Equal(t, "L1", sup.launched["g1::a1"])
	_, refused := h.Inventory()
	require.Len(t, refused, 1)
	assert.Equal(t, nodestate.RefusedLaunch{GuildID: "g1", AgentID: "a1", LaunchID: "L2", Generation: 2, RunningLaunchID: "L1", RunningGeneration: 1}, refused[0])
}

// notHeldSupervisor errors on a stop of an agent it doesn't hold, as the real supervisors do.
type notHeldSupervisor struct{ *gatedSupervisor }

func (n *notHeldSupervisor) Stop(_ context.Context, guildID, agentID string) error {
	return fmt.Errorf("agent %s not managed in guild %s", agentID, guildID)
}

// A stop of an agent the node holds nothing of is done (B20).
func TestStop_AStopWithNothingHeldIsDone(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := &notHeldSupervisor{newGatedSupervisor()}
	h := f.handler(sup)

	h.handleStop(context.Background(), &protocol.StopRequest{RequestID: "s", GuildID: "g1", AgentID: "a1", LaunchID: "L1", Generation: 1})

	res, err := f.rdb.BRPop(context.Background(), 2*time.Second, "forge:control:response:s").Result()
	require.NoError(t, err)
	var reply protocol.StopResponse
	require.NoError(t, json.Unmarshal([]byte(res[1]), &reply))
	assert.True(t, reply.Success, "nothing held: the stop is done")
}

// A fence abandons a prepare command in flight, as it abandons preparations.
func TestAdmission_AFenceAbandonsAPrepareInFlight(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	h := f.handler(launchTrackingSupervisor{newOrderTrackingSupervisor()}, WithNodeLease(newFakeLease()))
	prepareCtx, done, v := h.admitPrepare(stamped(7, "inc-1", 2), &protocol.PrepareRuntimeRequest{RequestID: "p"})
	require.Equal(t, verdictTake, v)
	defer done()

	h.Fence(context.Background())

	assert.Error(t, prepareCtx.Err())
}

// Row 4: once the launch the node ran instead is gone, the leader resends the refused launch with
// the same generation. The node takes it, and the refusal leaves its record, so the leader never
// reads one launch as both refused and held.
func TestAdmission_TakingARefusedLaunchEndsItsRefusal(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := launchTrackingSupervisor{newOrderTrackingSupervisor()}
	h := f.handler(sup, WithNodeLease(newFakeLease()))
	req := generationSpawn("r", "L2", 5)
	req.ResponseMode = protocol.SpawnResponseModeNone
	h.recordRefused(req, &supervisor.AlreadyManagedError{GuildID: "g1", AgentID: "a1", LaunchID: "L1", Generation: 4})
	_, refused := h.Inventory()
	require.Len(t, refused, 1)

	h.handleSpawn(stamped(7, "inc-1", 2), req)

	assert.Contains(t, sup.launched, "g1::a1")
	_, refused = h.Inventory()
	assert.Empty(t, refused, "the launch the node took is no longer refused")
}
