package control

import (
	"context"
	"log/slog"
	"time"

	"github.com/rustic-ai/forge/forge-go/nodestate"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

// KeepStatuses writes, guarded, the status of every launch in the node's inventory except fenced
// ones (agent-state-authority.md, "The node keeps the status"). The node's lease calls it on each
// renewal with the inventory it just listed, so a status lives as long as its launch is listed and
// one that lapsed or was deleted comes back within a renewal.
//
// The stored status of the same launch, generation and state is written again as it is, keeping
// what the inventory doesn't carry (the attempt, a failure's message, terminal flag and missing
// credentials); otherwise the status is built from the listing.
func (h *ControlQueueHandler) KeepStatuses(ctx context.Context, launches []nodestate.RunningLaunch) {
	if h.statusStore == nil {
		return
	}
	now := time.Now()
	for _, l := range launches {
		if l.State == nodestate.StateFenced || l.LaunchID == "" {
			continue
		}
		h.keepStatus(ctx, l, now)
	}
}

// keepStatus writes, guarded, the status of one listed launch, under this node's id.
func (h *ControlQueueHandler) keepStatus(ctx context.Context, l nodestate.RunningLaunch, now time.Time) {
	status := &supervisor.AgentStatusJSON{
		State: l.State, PID: l.PID, LaunchID: l.LaunchID, Generation: l.Generation, Reason: l.Reason,
	}
	if stored, err := h.statusStore.GetStatus(ctx, l.GuildID, l.AgentID); err == nil &&
		supervisor.StatusOfLaunch(stored, l.LaunchID, l.Generation) && stored.State == l.State {
		kept := *stored
		if l.PID != 0 {
			kept.PID = l.PID
		}
		status = &kept
	}
	status.NodeID = h.nodeID
	status.Timestamp = now
	if _, err := h.statusStore.PutStatusGuarded(ctx, l.GuildID, l.AgentID, status, supervisor.StatusTTL); err != nil {
		slog.Warn("Could not write a listed launch's status",
			"guild_id", l.GuildID, "agent_id", l.AgentID, "launch_id", l.LaunchID, "error", err)
	}
}
