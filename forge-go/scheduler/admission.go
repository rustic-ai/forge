package scheduler

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/rustic-ai/forge/forge-go/nodestate"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/telemetry"
)

// SpawnAdmission is the scheduler's verdict on a spawn request for an agent it may already place.
type SpawnAdmission int

const (
	// SpawnAdmit accepts the spawn: the agent has no placement, or its placement serves a launch
	// that is no longer live, which the new launch replaces.
	SpawnAdmit SpawnAdmission = iota
	// SpawnDuplicate is a spawn of a launch already placed: an idempotent no-op.
	SpawnDuplicate
	// SpawnRefused is a new launch of an agent whose previous launch is still live. The new
	// launch is not placed; the caller is answered with the live launch's id.
	SpawnRefused
)

func (a SpawnAdmission) String() string {
	switch a {
	case SpawnAdmit:
		return "admit"
	case SpawnDuplicate:
		return "duplicate"
	case SpawnRefused:
		return "refused"
	}
	return fmt.Sprintf("SpawnAdmission(%d)", int(a))
}

// AdmitSpawn applies the duplicate spawn rule to a spawn request, before it is accepted:
//
//   - the same launch id as the agent's placement → SpawnDuplicate (idempotent no-op);
//   - a new launch id while a launch of the agent is live → SpawnRefused, with the live launch's
//     id, which the spawn's reply names (SpawnResponse.LaunchID). An adopted event naming the
//     refused launch as replaced_launch_id tells the manager the same, only for a launch an
//     inventory lists: one only dispatched or acknowledged is answered with its id alone;
//   - otherwise → SpawnAdmit; Accept then replaces the placement.
//
// Live means listed in a node's latest inventory (not failed, fenced or being stopped), whatever
// the placement's state; or dispatched or acknowledged; or running on a node no record of which
// has been read yet (agent-state-authority.md, "A newer launch never replaces a live older one by
// itself"). Launch ids are names, not order: admission compares a request's launch id with the
// agent's placement only. A request without a launch id (a legacy caller) is a duplicate of any
// live launch.
func (r *Reconciler) AdmitSpawn(ctx context.Context, req *protocol.SpawnRequest) (SpawnAdmission, string) {
	agentID := req.AgentSpec.ID
	existing, placed := r.placementMap.Find(req.GuildID, agentID)
	if placed && req.LaunchID != "" && existing.LaunchID == req.LaunchID {
		return SpawnDuplicate, existing.LaunchID
	}
	live, listed := r.liveLaunch(req.GuildID, agentID, existing, placed)
	if live == nil {
		if placed {
			slog.Default().Info("Spawn replaces a placement whose launch is no longer live",
				"guild", req.GuildID, "agent", agentID, "old_launch_id", existing.LaunchID,
				"launch_id", req.LaunchID, "old_state", existing.State)
		}
		return SpawnAdmit, ""
	}
	if req.LaunchID == "" || live.launchID == "" {
		return SpawnDuplicate, live.launchID
	}
	telemetry.AddDuplicateLaunch()
	slog.Default().Info("Answering a spawn with the agent's live launch",
		"guild", req.GuildID, "agent", agentID, "live_launch_id", live.launchID, "launch_id", req.LaunchID, "listed", listed)
	if listed {
		r.publish(ctx, adoptedEvent(req.GuildID, agentID, live.launchID, live.generation, req.LaunchID))
	}
	return SpawnRefused, live.launchID
}

type liveLaunchRef struct {
	launchID   string
	generation int64
}

// liveLaunch is the agent's live launch, if any, and whether an inventory lists it. The
// placement's own launch is preferred when several are listed.
func (r *Reconciler) liveLaunch(guildID, agentID string, p AgentPlacement, placed bool) (*liveLaunchRef, bool) {
	var found *liveLaunchRef
	r.inv.mu.Lock()
	for _, rec := range r.inv.latest {
		for _, e := range rec.Running {
			if e.GuildID != guildID || e.AgentID != agentID || e.State == nodestate.StateFailed || e.State == nodestate.StateFenced {
				continue
			}
			if found == nil || placed && e.LaunchID == p.LaunchID {
				found = &liveLaunchRef{e.LaunchID, e.Generation}
			}
		}
	}
	_, nodeRead := r.inv.latest[p.NodeID]
	r.inv.mu.Unlock()
	if found != nil {
		if _, stopping := r.placementMap.FindTombstone(guildID, agentID, found.launchID); !stopping {
			return found, true
		}
	}
	if !placed {
		return nil, false
	}
	switch {
	case p.State == SpawnDispatched, p.State == SpawnAcknowledged, p.State == SpawnRunning && !nodeRead:
		return &liveLaunchRef{p.LaunchID, p.Generation}, false
	}
	return nil, false
}
