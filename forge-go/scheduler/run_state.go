package scheduler

import "github.com/rustic-ai/forge/forge-go/nodestate"

// AgentRunState is how far an agent is from running, as the leader's placements and the nodes'
// inventories say: Relaunch and Retry decide from it (agent-state-authority.md, "Endpoints that
// decide a placement go to the leader").
type AgentRunState int

const (
	// AgentDown: no launch of the agent is placed or listed, or its launch failed.
	AgentDown AgentRunState = iota
	// AgentStarting: a launch is under way (accepted, dispatched, acknowledged, waiting out a
	// backoff, or listed preparing or starting), not yet running.
	AgentStarting
	// AgentLive: an inventory lists the launch running, or a running placement's node has no
	// record read yet to say otherwise.
	AgentLive
)

// AgentRunState reports how far the agent is from running.
func (r *Reconciler) AgentRunState(guildID, agentID string) AgentRunState {
	p, placed := r.placementMap.Find(guildID, agentID)
	if placed {
		if e, _, listed := r.listedEntry(p); listed {
			return runStateOfEntry(e)
		}
		switch p.State {
		case SpawnAccepted, SpawnDispatched, SpawnAcknowledged, SpawnRetryWait:
			return AgentStarting
		case SpawnRunning:
			if _, read := r.latestRecord(p.NodeID); !read {
				return AgentLive
			}
		}
		return AgentDown
	}
	// A launch no placement holds yet, which the next reconcile adopts or stops.
	state := AgentDown
	r.inv.mu.Lock()
	defer r.inv.mu.Unlock()
	for _, rec := range r.inv.latest {
		for _, e := range rec.Running {
			if e.GuildID == guildID && e.AgentID == agentID {
				if s := runStateOfEntry(e); s > state {
					state = s
				}
			}
		}
	}
	return state
}

func runStateOfEntry(e nodestate.RunningLaunch) AgentRunState {
	switch e.State {
	case nodestate.StateRunning, nodestate.StateRestarting:
		return AgentLive
	case nodestate.StatePreparing, nodestate.StateStarting:
		return AgentStarting
	}
	return AgentDown
}

// Placed says whether the leader holds a placement for the agent, whatever its state: one the
// reconciler is still placing, retrying or placing again after a lost node.
func (r *Reconciler) Placed(guildID, agentID string) bool {
	_, placed := r.placementMap.Find(guildID, agentID)
	return placed
}
