package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

// Agent status states the reconciler acts on.
const (
	statusStarting   = "starting"
	statusPreparing  = "preparing"
	statusRestarting = "restarting"
	statusRunning    = "running"
	statusFailed     = "failed"
)

// managerSuffix ends the guild manager's agent id: "<guildID>#manager_agent".
const managerSuffix = "#manager_agent"

func isGuildManager(guildID, agentID string) bool { return agentID == guildID+managerSuffix }

// launchTimeLayout is how core serializes datetimes (isoformat, UTC), as launchevents.Now does.
const launchTimeLayout = "2006-01-02T15:04:05.000000+00:00"

// statusLive reports whether a status's lease has not expired. A store that expires entries
// itself returns no ExpiresAt, and an entry it returns is live.
func statusLive(status *supervisor.AgentStatusJSON, now time.Time) bool {
	return status != nil && (status.ExpiresAt == nil || now.Before(*status.ExpiresAt))
}

// statusOfOtherAttempt reports whether a status of the placement's launch was written for
// another placement attempt than the current one. Attempts, not clocks, tell them apart: a node's
// timestamp says nothing reliable against the server's dispatch time. A status or placement
// that does not know its attempt (0: an older node, or a launch that reached running, whose
// attempts reset) is taken as the current attempt's.
func statusOfOtherAttempt(p AgentPlacement, status *supervisor.AgentStatusJSON) bool {
	return status.Attempt > 0 && p.Attempts > 0 && status.Attempt != p.Attempts
}

// launchStatus returns the live status of the placement's launch. A status of another launch,
// an expired lease, a missing entry or a store error all read as no status (ok false).
func (r *Reconciler) launchStatus(ctx context.Context, p AgentPlacement) (*supervisor.AgentStatusJSON, bool) {
	if r.statusStore == nil {
		return nil, false
	}
	status, err := r.statusStore.GetStatus(ctx, p.GuildID, p.AgentID)
	if err != nil || !statusLive(status, time.Now()) || !sameLaunch(p.LaunchID, status.LaunchID) {
		return nil, false
	}
	return status, true
}

// reconcileStatuses checks every placement whose launch is in flight against the status its
// node reports: failures stop it or schedule its next attempt, progress advances it, and a
// Running placement whose status lease has expired is treated as dead.
func (r *Reconciler) reconcileStatuses(ctx context.Context) {
	if r.statusStore == nil {
		return
	}
	now := time.Now()
	for _, p := range r.placementMap.InFlight() {
		status, err := r.statusStore.GetStatus(ctx, p.GuildID, p.AgentID)
		if err != nil {
			continue
		}
		if status != nil && !sameLaunch(p.LaunchID, status.LaunchID) {
			// Another launch's status says nothing about this one.
			continue
		}
		if !statusLive(status, now) {
			if p.State == SpawnRunning {
				slog.Default().Warn("Running agent's status lease expired, treating it as dead",
					"guild", p.GuildID, "agent", p.AgentID, "launch_id", p.LaunchID)
				r.retryOrFailFrom(ctx, p, launchevents.ReasonNodeUnavailable,
					"the agent's status lease expired; its node stopped reporting it", now)
			}
			continue
		}
		switch status.State {
		case statusFailed:
			r.applyFailedStatus(ctx, p, status)
		case statusRunning:
			if p.State != SpawnRunning {
				r.placementMap.MarkRunning(p.GuildID, p.AgentID)
			}
		case statusStarting, statusPreparing, statusRestarting:
			if p.State == SpawnDispatched {
				r.placementMap.MarkAcknowledged(p.GuildID, p.AgentID)
			} else if p.State == SpawnAcknowledged && status.State == statusPreparing {
				r.placementMap.TouchAck(p.GuildID, p.AgentID, p.LaunchID)
			}
		}
	}
}

// applyFailedStatus acts on a node's "failed" status of the placement's launch: a terminal one
// ends the launch, another schedules the next attempt. A failure of another attempt of the
// launch is ignored and false returned.
func (r *Reconciler) applyFailedStatus(ctx context.Context, p AgentPlacement, status *supervisor.AgentStatusJSON) bool {
	if statusOfOtherAttempt(p, status) {
		return false
	}
	reason := launchevents.ReasonInternalError
	if status.Reason != "" {
		reason = launchevents.MapLegacyReason(status.Reason)
	} else if p.State == SpawnRunning {
		reason = launchevents.ReasonCrashed
	}
	message := status.Message
	if message == "" {
		message = fmt.Sprintf("agent launch failed on node %s (%s)", status.NodeID, reason)
	}
	if reason == launchevents.ReasonAgentClassNotFound {
		// One node lacking the class says nothing of the others in a mixed cluster: try a node
		// this launch has not been on. Only when none is left is the failure terminal.
		if r.placeOnUntriedNode(ctx, p, status, message) {
			return true
		}
		r.failLaunch(ctx, p, reason, message)
		return true
	}
	if status.Terminal {
		r.failLaunch(ctx, p, reason, message, status.MissingCredentials...)
		return true
	}
	from := p.DispatchedAt
	if from.IsZero() {
		from = time.Now()
	}
	r.retryOrFailFrom(ctx, p, reason, message, from)
	return true
}

// backoff is the least time between the start of attempt n and the start of attempt n+1.
func (r *Reconciler) backoff(attempts int) time.Duration {
	steps := r.config.RetryBackoff
	if len(steps) == 0 {
		steps = DefaultRetryBackoff
	}
	i := attempts - 1
	if i < 0 {
		i = 0
	}
	if i >= len(steps) {
		i = len(steps) - 1
	}
	return steps[i]
}

// retryOrFail handles a failed attempt whose start is the placement's dispatch.
func (r *Reconciler) retryOrFail(ctx context.Context, p AgentPlacement, reason launchevents.Reason, message string) {
	from := p.DispatchedAt
	if p.AckedAt.After(from) {
		from = p.AckedAt
	}
	r.retryOrFailFrom(ctx, p, reason, message, from)
}

// retryOrFailFrom schedules the next attempt of a launch no earlier than the backoff after from,
// or, when the attempt budget is spent, ends the launch with the last reason as terminal.
func (r *Reconciler) retryOrFailFrom(ctx context.Context, p AgentPlacement, reason launchevents.Reason, message string, from time.Time) {
	if p.Attempts >= r.config.MaxAttempts {
		slog.Default().Error("Agent launch exceeded max attempts, marking failed",
			"guild", p.GuildID, "agent", p.AgentID, "launch_id", p.LaunchID, "attempts", p.Attempts, "reason", reason)
		r.failLaunch(ctx, p, reason, fmt.Sprintf("%s (gave up after %d attempts)", message, p.Attempts))
		return
	}

	now := time.Now()
	retryAt := from.Add(r.backoff(p.Attempts))
	if retryAt.Before(now) {
		retryAt = now
	}
	r.publishRetrying(ctx, p, reason, message, retryAt)

	if !retryAt.After(now) {
		if r.placementMap.RemoveLaunch(p.GuildID, p.AgentID, p.LaunchID) {
			r.clearFailedStatus(ctx, p)
			r.reenqueue(ctx, p)
		}
		return
	}
	if r.placementMap.MarkRetryWait(p.GuildID, p.AgentID, p.LaunchID, retryAt, string(reason), message) {
		slog.Default().Info("Agent launch attempt failed, retrying after backoff",
			"guild", p.GuildID, "agent", p.AgentID, "launch_id", p.LaunchID, "attempt", p.Attempts,
			"reason", reason, "retry_at", retryAt)
	}
}

// processDueRetries re-enqueues the launches whose backoff has passed.
func (r *Reconciler) processDueRetries(ctx context.Context) {
	for _, p := range r.placementMap.GetRetriesDue(time.Now()) {
		if r.placementMap.RemoveLaunch(p.GuildID, p.AgentID, p.LaunchID) {
			r.clearFailedStatus(ctx, p)
			r.reenqueue(ctx, p)
		}
	}
}

// clearFailedStatus removes the failed status of the attempt the scheduler has just acted on,
// before the next attempt is sent: whatever status the launch has after that is the next
// attempt's. Only a non-terminal failure of the same launch goes; anything else stays.
func (r *Reconciler) clearFailedStatus(ctx context.Context, p AgentPlacement) {
	if r.statusStore == nil {
		return
	}
	status, err := r.statusStore.GetStatus(ctx, p.GuildID, p.AgentID)
	if err != nil || status == nil || status.State != statusFailed || status.Terminal {
		return
	}
	if p.LaunchID == "" || status.LaunchID != p.LaunchID {
		return
	}
	if err := r.statusStore.DeleteStatus(ctx, p.GuildID, p.AgentID); err != nil {
		slog.Default().Warn("Could not clear the failed status of a retried launch",
			"guild", p.GuildID, "agent", p.AgentID, "launch_id", p.LaunchID, "error", err)
	}
}

// failLaunch ends one launch: the placement is marked failed and, once per launch, a terminal
// AgentLaunchEvent(failed) is published. A failed guild manager also puts its guild in error.
func (r *Reconciler) failLaunch(ctx context.Context, p AgentPlacement, reason launchevents.Reason, message string, needs ...launchevents.CredentialNeed) {
	entry, changed := r.placementMap.FailLaunch(p.GuildID, p.AgentID, p.LaunchID, string(reason), message)
	if !changed {
		return
	}
	event := launchevents.Failed(entry.GuildID, entry.AgentID, entry.LaunchID, reason, message)
	event.Terminal = true
	event.MissingCredentials = needs
	attempt, maxAttempts := entry.Attempts, r.config.MaxAttempts
	event.Attempt = &attempt
	event.MaxAttempts = &maxAttempts
	if entry.NodeID != "" {
		event.Detail["node_id"] = entry.NodeID
	}
	r.publish(ctx, event)

	if isGuildManager(entry.GuildID, entry.AgentID) {
		r.reportManagerFailure(ctx, entry, event)
	}
}

// reportManagerFailure records a terminal failure of the guild manager itself, which no manager
// can report: the guild and the manager's row go to error with the failure as last_error (unless a newer launch of
// the manager has failed since), and an AgentsHealthReport shows the manager in error.
func (r *Reconciler) reportManagerFailure(ctx context.Context, p AgentPlacement, event launchevents.Event) {
	failure := launchevents.FailureFrom(event)
	if r.guildStore != nil && event.LaunchID != "" {
		body, err := json.Marshal(failure)
		if err != nil {
			slog.Default().Error("Failed to encode guild manager launch failure", "guild", p.GuildID, "error", err)
			return
		}
		applied, err := r.guildStore.SetGuildLaunchError(p.GuildID, p.AgentID, event.LaunchID, store.NullableJSON(body))
		if err != nil {
			slog.Default().Error("Failed to record guild manager launch failure",
				"guild", p.GuildID, "launch_id", event.LaunchID, "error", err)
		} else if !applied {
			slog.Default().Info("Guild already records a newer manager launch; keeping it",
				"guild", p.GuildID, "launch_id", event.LaunchID)
			return
		}
	}
	if r.publisher == nil {
		return
	}
	launchID := event.LaunchID
	now := launchevents.Now()
	report := launchevents.HealthReport{
		Agents: map[string]launchevents.Heartbeat{
			p.AgentID: {
				CheckTime:    now,
				CheckStatus:  launchevents.HeartbeatError,
				ResponseTime: now,
				CheckMeta:    map[string]any{},
				LaunchID:     &launchID,
				Failure:      &failure,
			},
		},
		UserAgents:  []string{},
		GuildHealth: launchevents.HeartbeatError,
	}
	if err := r.publisher.PublishHealthReport(ctx, p.GuildID, p.AgentID, report); err != nil {
		slog.Default().Warn("Failed to publish guild manager health report", "guild", p.GuildID, "error", err)
	}
}

// placeOnUntriedNode sends a launch whose node lacks the agent's class to a healthy node it has
// not been placed on yet, publishing a non-terminal retrying event. It returns false, having done
// nothing, when no such node is left.
func (r *Reconciler) placeOnUntriedNode(ctx context.Context, p AgentPlacement, status *supervisor.AgentStatusJSON, message string) bool {
	if r.registry == nil || r.transport == nil || len(p.Payload) == 0 {
		return false
	}
	var req protocol.SpawnRequest
	if err := json.Unmarshal(p.Payload, &req); err != nil {
		return false
	}
	tried := append([]string(nil), p.TriedNodes...)
	for _, nodeID := range []string{p.NodeID, status.NodeID} {
		if nodeID != "" && !slices.Contains(tried, nodeID) {
			tried = append(tried, nodeID)
		}
	}
	nodeID, err := NewScheduler(r.registry).ScheduleExcluding(req.AgentSpec, req.DependencyProfiles, tried)
	if err != nil {
		return false
	}
	// The failure is acted on: it must not be read as the next node's.
	r.clearStatusOfLaunch(ctx, p)
	attempts := r.placementMap.MarkDispatched(p.GuildID, p.AgentID, nodeID, p.Payload)
	entry, ok := r.placementMap.Find(p.GuildID, p.AgentID)
	if !ok {
		return false
	}
	entry.TriedNodes = tried
	entry.LastReason = string(launchevents.ReasonAgentClassNotFound)
	entry.LastMessage = message
	r.placementMap.Put(entry)

	wrapped, err := json.Marshal(map[string]json.RawMessage{
		"command": json.RawMessage(`"spawn"`),
		"payload": entry.Payload,
	})
	if err != nil {
		return false
	}
	slog.Default().Info("Agent class missing on its node, placing the launch on another node",
		"guild", p.GuildID, "agent", p.AgentID, "launch_id", p.LaunchID, "tried", tried, "node", nodeID, "attempt", attempts)
	retrying := entry
	r.publishRetrying(ctx, retrying, launchevents.ReasonAgentClassNotFound,
		fmt.Sprintf("%s; trying node %s", message, nodeID), time.Now())
	if err := r.transport.Push(ctx, "forge:control:node:"+nodeID, wrapped); err != nil {
		slog.Default().Warn("Failed to dispatch the launch to another node",
			"guild", p.GuildID, "agent", p.AgentID, "node", nodeID, "error", err)
		// The stale-dispatch check retries or fails it like any unacknowledged dispatch.
	}
	return true
}

// clearStatusOfLaunch removes the agent's status while it is a failure of the placement's launch.
func (r *Reconciler) clearStatusOfLaunch(ctx context.Context, p AgentPlacement) {
	if r.statusStore == nil {
		return
	}
	status, err := r.statusStore.GetStatus(ctx, p.GuildID, p.AgentID)
	if err != nil || status == nil || status.State != statusFailed || p.LaunchID == "" || status.LaunchID != p.LaunchID {
		return
	}
	_ = r.statusStore.DeleteStatus(ctx, p.GuildID, p.AgentID)
}

func (r *Reconciler) publishRetrying(ctx context.Context, p AgentPlacement, reason launchevents.Reason, message string, retryAt time.Time) {
	if r.publisher == nil || p.LaunchID == "" {
		return
	}
	event := launchevents.Progress(p.GuildID, p.AgentID, p.LaunchID, launchevents.PhaseRetrying, message)
	reasonCopy := reason
	event.Reason = &reasonCopy
	attempt, maxAttempts := p.Attempts, r.config.MaxAttempts
	next := retryAt.UTC().Format(launchTimeLayout)
	event.Attempt = &attempt
	event.MaxAttempts = &maxAttempts
	event.NextRetryAt = &next
	r.publish(ctx, event)
}

func (r *Reconciler) publish(ctx context.Context, event launchevents.Event) {
	if r.publisher == nil {
		return
	}
	if err := r.publisher.Publish(ctx, event); err != nil {
		slog.Default().Warn("Failed to publish agent launch event",
			"guild", event.GuildID, "agent", event.AgentID, "launch_id", event.LaunchID, "phase", event.Phase, "error", err)
	}
}
