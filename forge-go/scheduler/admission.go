package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/supervisor"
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
	// launch is refused with a terminal AgentLaunchEvent(spawn_rejected).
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

// AdmitSpawn applies the duplicate spawn rule to a spawn request; see AdmitSpawn.
func (r *Reconciler) AdmitSpawn(ctx context.Context, req *protocol.SpawnRequest) SpawnAdmission {
	return AdmitSpawn(ctx, r.placementMap, r.statusStore, r.publisher, req)
}

// AdmitSpawn applies the duplicate spawn rule to a spawn request, before it is accepted:
//
//   - the same launch id as the agent's placement → SpawnDuplicate (idempotent no-op);
//   - a new launch id while the placed launch is live, or a launch older than the placed one →
//     SpawnRefused, and the refused launch is reported as a terminal spawn_rejected failure;
//   - otherwise → SpawnAdmit; MarkAccepted then replaces the placement.
//
// A request without a launch id (a legacy caller) is a duplicate of any live placement.
// statusStore and publisher may be nil.
func AdmitSpawn(
	ctx context.Context,
	placements *PlacementMap,
	statusStore supervisor.AgentStatusStore,
	publisher LaunchPublisher,
	req *protocol.SpawnRequest,
) SpawnAdmission {
	agentID := req.AgentSpec.ID
	existing, ok := placements.Find(req.GuildID, agentID)
	if !ok {
		return SpawnAdmit
	}
	if req.LaunchID != "" && existing.LaunchID == req.LaunchID {
		return SpawnDuplicate
	}
	// A launch older than the placed one (a re-enqueued attempt of a replaced launch) never
	// replaces it, live or not.
	stale := store.LaunchIsNewer(existing.LaunchID, req.LaunchID)
	if !stale && !placementLive(ctx, existing, statusStore) {
		slog.Default().Info("Spawn replaces a placement whose launch is no longer live",
			"guild", req.GuildID, "agent", agentID, "old_launch_id", existing.LaunchID,
			"launch_id", req.LaunchID, "old_state", existing.State)
		return SpawnAdmit
	}
	if req.LaunchID == "" || existing.LaunchID == "" {
		return SpawnDuplicate
	}

	message := fmt.Sprintf("agent %s already has a live launch %s", agentID, existing.LaunchID)
	if stale {
		message = fmt.Sprintf("agent %s has a newer launch %s", agentID, existing.LaunchID)
	}
	slog.Default().Warn("Refusing spawn: "+message,
		"guild", req.GuildID, "agent", agentID, "placed_launch_id", existing.LaunchID, "launch_id", req.LaunchID)
	if publisher != nil {
		event := launchevents.Failed(req.GuildID, agentID, req.LaunchID, launchevents.ReasonSpawnRejected, message)
		event.Terminal = true
		event.Detail["placed_launch_id"] = existing.LaunchID
		if err := publisher.Publish(ctx, event); err != nil {
			slog.Default().Warn("Failed to publish spawn_rejected launch event",
				"guild", req.GuildID, "agent", agentID, "launch_id", req.LaunchID, "error", err)
		}
	}
	return SpawnRefused
}

// placementLive reports whether the launch a placement serves may still be running or about to:
//
//   - Failed, RetryWait and Accepted launches are not live: nothing of them runs on a node;
//   - a Running launch is live while its status lease is (a status of another launch, or a
//     failed one, means it is not);
//   - a Dispatched or Acknowledged launch is live unless its node reports it failed: the
//     reconciler's timeouts settle one that is stuck.
//
// Without a status store, every in-flight placement is live.
func placementLive(ctx context.Context, p AgentPlacement, statusStore supervisor.AgentStatusStore) bool {
	switch p.State {
	case SpawnFailed, SpawnRetryWait, SpawnAccepted:
		return false
	case SpawnDispatched, SpawnAcknowledged, SpawnRunning:
	default:
		return false
	}
	if statusStore == nil {
		return true
	}
	status, err := statusStore.GetStatus(ctx, p.GuildID, p.AgentID)
	if err != nil {
		return true
	}
	ours := statusLive(status, time.Now()) && sameLaunch(p.LaunchID, status.LaunchID)
	if ours && status.State == statusFailed && !statusOfOtherAttempt(p, status) {
		return false
	}
	if p.State == SpawnRunning {
		return ours
	}
	return true
}
