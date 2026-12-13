package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/rustic-ai/forge/forge-go/supervisor"
)

// The built-in node of this server lives as long as the server process, which runs it with its
// process tree attached. Silence, a stale heartbeat or a lapsed status after a laptop's sleep,
// never evicts it or re-places its agents (agent-state-authority.md, "The built-in node"; I-50).
// The node records decide every other node's liveness (inventory_test.go).

func TestReconcileStatuses_SparesThisServersBuiltInNode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status *supervisor.AgentStatusJSON
	}{
		{name: "status gone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLaunchFixture(DefaultReconcilerConfig())
			f.r = NewReconciler(NewNodeRegistry(), f.pm, f.pusher, &mockElector{isLeader: true}, f.ss, DefaultReconcilerConfig(),
				WithLaunchPublisher(f.pub), WithGuildStore(f.gs), WithBuiltInNode("desktop-node"))
			f.place(AgentPlacement{
				GuildID: "g1", AgentID: "a1", NodeID: "desktop-node", State: SpawnRunning, LaunchID: launchA,
				DispatchedAt: time.Now().Add(-time.Hour), Payload: spawnPayload(t, "g1", "a1", launchA, 0),
			})
			if tc.status != nil {
				f.status("g1", "a1", *tc.status)
			}

			f.r.reconcile(context.Background())

			entry := mustFind(t, f.pm, "g1", "a1")
			assert.Equal(t, SpawnRunning, entry.State, "a lapsed status on the built-in node re-places nothing")
			assert.Empty(t, f.pub.Events(), "and reports nothing")
			assert.Empty(t, f.pusher.Messages())
		})
	}
}
