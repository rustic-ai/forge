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
	"github.com/rustic-ai/forge/forge-go/nodestate"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

// statusFailed is the status of a launch its node reports failed, the one status state the
// reconciler acts on: the lease and the inventory decide everything else.
const statusFailed = "failed"

// managerSuffix ends the guild manager's agent id: "<guildID>#manager_agent".
const managerSuffix = "#manager_agent"

func isGuildManager(guildID, agentID string) bool { return agentID == guildID+managerSuffix }

// launchTimeLayout is how core serializes datetimes (isoformat, UTC), as launchevents.Now does.
const launchTimeLayout = "2006-01-02T15:04:05.000000+00:00"

// statusOfPlacement reports whether a status belongs to the placement: of its launch, and of its
// generation when the placement knows one. A status of another generation, older or newer, says
// nothing about this placement (agent-state-authority.md, "One generation per launch"). A present
// status is live: the store removes it when its TTL passes, so no clock is read here.
func statusOfPlacement(p AgentPlacement, status *supervisor.AgentStatusJSON) bool {
	if status == nil || !sameLaunch(p.LaunchID, status.LaunchID) {
		return false
	}
	return p.Generation == 0 || status.Generation == p.Generation
}

// reconcileStatuses checks every placement whose launch is in flight against the status its node
// reports: a failure stops it or schedules its next attempt. A missing status decides nothing, and
// only an inventory moves a placement to acknowledged or running (agent-state-authority.md, "The
// leader reconciles against the inventory").
func (r *Reconciler) reconcileStatuses(ctx context.Context) {
	if r.statusStore == nil {
		return
	}
	for _, p := range r.placementMap.InFlight() {
		status, err := r.statusStore.GetStatus(ctx, p.GuildID, p.AgentID)
		if err != nil || status == nil || status.State != statusFailed {
			continue
		}
		r.applyFailedStatus(ctx, p, status)
	}
}

// applyFailedStatus acts on a node's "failed" status of the placement's launch: a terminal one
// ends the launch, another schedules the next attempt. A failure of another generation of the
// launch is ignored and false returned.
func (r *Reconciler) applyFailedStatus(ctx context.Context, p AgentPlacement, status *supervisor.AgentStatusJSON) bool {
	if !statusOfPlacement(p, status) {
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
	f := launchFailure{
		Reason: reason, Cause: launchevents.ReadCause(status.Cause), Message: message, Fingerprint: status.Fingerprint,
	}
	from := p.DispatchedAt
	if from.IsZero() {
		from = time.Now()
	}
	r.applyObservedFailure(ctx, p, f, status.Terminal, status.NodeID, from, status.MissingCredentials...)
	return true
}

// applyObservedFailure acts on a failure a node observed, from its status or its record, by one
// rule (launch-verdicts-and-agent-status.md, "Failure verdicts"): agent_class_not_found tries a node
// the launch hasn't been on; a failure whose verdict is final ends the launch; an unclassified
// failure that repeats the last observed one unchanged ends it too; any other is retried.
func (r *Reconciler) applyObservedFailure(ctx context.Context, p AgentPlacement, f launchFailure, nodeTerminal bool, nodeID string, from time.Time, needs ...launchevents.CredentialNeed) {
	if f.Reason == launchevents.ReasonAgentClassNotFound {
		// One node lacking the class says nothing of the others in a mixed cluster: try a node
		// this launch has not been on. Only when none is left is the failure terminal.
		if r.placeOnUntriedNode(ctx, p, nodeID, f.Message) {
			return
		}
		r.failLaunchWith(ctx, p, f, needs...)
		return
	}
	if failureVerdict(f, nodeTerminal) {
		r.failLaunchWith(ctx, p, f, needs...)
		return
	}
	if repeatsLastFailure(p, f) {
		slog.Default().Info("The launch failed the same way twice: ending it",
			"guild", p.GuildID, "agent", p.AgentID, "launch_id", p.LaunchID, "reason", f.Reason, "cause", f.Cause)
		r.failLaunchWith(ctx, p, f, needs...)
		return
	}
	r.retryOrFailWith(ctx, p, f, from)
}

// failureVerdict is whether an observed failure ends its launch: its cause decides when its node
// classified it; otherwise the node's verdict, or the reason's for a node that gave none.
func failureVerdict(f launchFailure, nodeTerminal bool) bool {
	if f.Cause != "" && f.Cause != launchevents.CauseUnknown {
		return launchevents.Verdict(f.Reason, f.Cause)
	}
	return nodeTerminal || launchevents.IsTerminal(f.Reason)
}

// repeatsLastFailure is the repeated-failure rule: an observed failure with no cause, or an unknown
// one, that has the same fingerprint as the launch's last observed failure. Classified temporary
// causes keep their retries (repeating is what an outage does), and a failure without a
// fingerprint (from a node that doesn't classify) is never judged by it.
func repeatsLastFailure(p AgentPlacement, f launchFailure) bool {
	if f.Fingerprint == "" || p.LastFailure == "" || launchevents.IsSilence(f.Reason) {
		return false
	}
	if f.Cause != "" && f.Cause != launchevents.CauseUnknown {
		return false
	}
	return p.LastFailure == f.Fingerprint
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

// retryOrFailFrom retries or ends a launch after a failure the leader inferred (silence, a node
// gone), which has no cause.
func (r *Reconciler) retryOrFailFrom(ctx context.Context, p AgentPlacement, reason launchevents.Reason, message string, from time.Time) {
	r.retryOrFailWith(ctx, p, silenceFailure(reason, message), from)
}

// retryOrFailFrom schedules the next attempt of a launch no earlier than the backoff after from,
// or, when the attempt budget is spent, ends the launch with the last reason as terminal.
//
// Silence (the node did not acknowledge the spawn, or the launch did not reach running) is
// answered with a resend: the same launch and generation, to the placement's node only, which
// answers it as already running if it holds it. Any other failure is observed and is answered
// with a re-placement: a new generation, on any node.
func (r *Reconciler) retryOrFailWith(ctx context.Context, p AgentPlacement, f launchFailure, from time.Time) {
	if r.endedByStop(ctx, p) {
		return
	}
	reason, message := f.Reason, f.Message
	if p.Attempts >= r.config.MaxAttempts {
		// The final failure names the last observed reason among the attempts, if there is one,
		// so a launch that was ever observed to fail stays failed.
		if isSilence(reason) && p.LastObservedReason != "" {
			f.Reason = launchevents.Reason(p.LastObservedReason)
			if f.Cause == "" {
				f.Cause = launchevents.ReadCause(p.LastCause)
			}
		}
		slog.Default().Error("Agent launch exceeded max attempts, marking failed",
			"guild", p.GuildID, "agent", p.AgentID, "launch_id", p.LaunchID, "attempts", p.Attempts, "reason", f.Reason)
		f.Message = fmt.Sprintf("%s (gave up after %d attempts)", message, p.Attempts)
		r.failLaunchWith(ctx, p, f)
		return
	}

	now := time.Now()
	retryAt := from.Add(r.backoff(p.Attempts))
	if retryAt.Before(now) {
		retryAt = now
	}

	// A lost node is silence, but the launch can't be resent to it: it is re-placed.
	if !isSilence(reason) || reason == launchevents.ReasonNodeLost {
		if r.replace(ctx, p, nil, retryAt, f) {
			r.publishRetrying(ctx, p, f, retryAt)
		}
		return
	}
	if !r.placementMap.MarkRetryWait(p.GuildID, p.AgentID, p.LaunchID, retryAt, f) {
		return
	}
	// Effects follow their write: the event goes out once the backoff is recorded.
	r.publishRetrying(ctx, p, f, retryAt)
	slog.Default().Info("Agent launch attempt went unanswered, resending after backoff",
		"guild", p.GuildID, "agent", p.AgentID, "launch_id", p.LaunchID, "generation", p.Generation,
		"attempt", p.Attempts, "reason", reason, "retry_at", retryAt)
	if !retryAt.After(now) {
		if entry, ok := r.placementMap.Find(p.GuildID, p.AgentID); ok && entry.State == SpawnRetryWait {
			r.resendOrReplace(ctx, entry)
		}
	}
}

// isSilence reports a failure that is the node's silence rather than an observed failure.
func isSilence(reason launchevents.Reason) bool { return launchevents.IsSilence(reason) }

// replace puts the placement back to accepted in its row with a new generation, minted in the
// same write; the reconciler places it once retryAt has passed, on a node not in tried (nil keeps
// the placement's). The acted-on failure of the old generation is cleared. It reports whether the
// placement was replaced.
func (r *Reconciler) replace(ctx context.Context, p AgentPlacement, tried []string, retryAt time.Time, f launchFailure) bool {
	entry, ok := r.placementMap.Replace(p.GuildID, p.AgentID, p.LaunchID, tried, retryAt, f)
	if !ok {
		return false
	}
	r.clearFailedStatus(ctx, p)
	slog.Default().Info("Placing the launch again with a new generation",
		"guild", p.GuildID, "agent", p.AgentID, "launch_id", p.LaunchID, "generation", entry.Generation,
		"previous_generation", p.Generation, "reason", f.Reason, "cause", f.Cause, "retry_at", retryAt)
	return true
}

// processDueRetries resends the launches whose backoff has passed.
func (r *Reconciler) processDueRetries(ctx context.Context) {
	for _, p := range r.placementMap.GetRetriesDue(time.Now()) {
		r.resendOrReplace(ctx, p)
	}
}

// resendOrReplace resends a placement waiting out a backoff to its node, with its generation; a
// placement whose node is gone, or that never had one, is placed again with a new generation. A
// launch waiting out a backoff after silence that an inventory lists is recovered instead: the
// evidence cancels the retry.
func (r *Reconciler) resendOrReplace(ctx context.Context, p AgentPlacement) {
	if r.endedByStop(ctx, p) {
		return
	}
	if isSilence(launchevents.Reason(p.LastReason)) {
		if e, nodeID, ok := r.listedEntry(p); ok && nodeID == p.NodeID && e.State != nodestate.StateFailed && e.State != nodestate.StateFenced {
			if rec, ok := r.latestRecord(nodeID); ok {
				r.recover(ctx, p, &rec)
				return
			}
		}
	}
	if _, known := r.latestRecord(p.NodeID); p.NodeID == "" || !known || !r.registry.IsRegistered(p.NodeID) {
		r.replace(ctx, p, nil, time.Now(), launchFailure{
			Reason: launchevents.Reason(p.LastReason), Cause: launchevents.ReadCause(p.LastCause), Message: p.LastMessage,
		})
		return
	}
	// A resend after silence keeps the launch and its generation, and counts an attempt; a push
	// that fails leaves it dispatched, for the dispatch timeout to decide.
	_, _ = r.dispatch(ctx, p, p.NodeID, true, SpawnRetryWait)
}

// clearFailedStatus removes the non-terminal failed status of the generation the scheduler has
// just acted on, guarded by its launch and generation: a status of any other generation stays.
func (r *Reconciler) clearFailedStatus(ctx context.Context, p AgentPlacement) {
	if r.statusStore == nil || p.LaunchID == "" {
		return
	}
	status, err := r.statusStore.GetStatus(ctx, p.GuildID, p.AgentID)
	if err != nil || status == nil || status.State != statusFailed || status.Terminal || !statusOfPlacement(p, status) {
		return
	}
	if _, err := r.statusStore.DeleteStatusGuarded(ctx, p.GuildID, p.AgentID, p.LaunchID, status.Generation); err != nil {
		slog.Default().Warn("Could not clear the failed status of a retried launch",
			"guild", p.GuildID, "agent", p.AgentID, "launch_id", p.LaunchID, "error", err)
	}
}

// failLaunch ends one launch: the placement is marked failed and, once per launch, a terminal
// AgentLaunchEvent(failed) is published. A failed guild manager also puts its guild in error.
func (r *Reconciler) failLaunch(ctx context.Context, p AgentPlacement, reason launchevents.Reason, message string, needs ...launchevents.CredentialNeed) {
	r.failLaunchWith(ctx, p, silenceFailure(reason, message), needs...)
}

// failLaunchWith ends one launch with a failure, keeping its cause on the placement and the event.
func (r *Reconciler) failLaunchWith(ctx context.Context, p AgentPlacement, f launchFailure, needs ...launchevents.CredentialNeed) {
	entry, changed := r.placementMap.FailLaunch(p.GuildID, p.AgentID, p.LaunchID, f)
	if !changed {
		return
	}
	event := launchevents.FailedWith(entry.GuildID, entry.AgentID, entry.LaunchID, f.Reason, f.Cause, f.Message)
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
// can report: the guild and the manager's row go to error with the failure as last_error (only
// when the manager's placement still holds the failed launch), and an AgentsHealthReport shows the
// manager in error.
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
			slog.Default().Info("The manager's placement holds another launch; the guild keeps its state",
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

// placeOnUntriedNode places a launch whose node lacks the agent's class again, in its row with a
// new generation, on a healthy node it has not been placed on yet, publishing a non-terminal
// retrying event once that write commits. It returns false, having done nothing, when no such node
// is left.
func (r *Reconciler) placeOnUntriedNode(ctx context.Context, p AgentPlacement, failedNodeID string, message string) bool {
	var req protocol.SpawnRequest
	if len(p.Payload) == 0 || json.Unmarshal(p.Payload, &req) != nil {
		return false
	}
	tried := append([]string(nil), p.TriedNodes...)
	for _, nodeID := range []string{p.NodeID, failedNodeID} {
		if nodeID != "" && !slices.Contains(tried, nodeID) {
			tried = append(tried, nodeID)
		}
	}
	nodeID, err := NewScheduler(r.registry).ScheduleExcluding(req.AgentSpec, req.DependencyProfiles, tried)
	if err != nil {
		return false
	}
	classMissing := launchFailure{Reason: launchevents.ReasonAgentClassNotFound, Message: message}
	if !r.replace(ctx, p, tried, time.Now(), classMissing) {
		return false
	}
	// The failure is acted on: it must not be read as the next node's.
	r.clearStatusOfLaunch(ctx, p)
	slog.Default().Info("Agent class missing on its node, placing the launch on another node",
		"guild", p.GuildID, "agent", p.AgentID, "launch_id", p.LaunchID, "tried", tried, "node", nodeID)
	classMissing.Message = fmt.Sprintf("%s; trying node %s", message, nodeID)
	r.publishRetrying(ctx, p, classMissing, time.Now())
	if err := r.DispatchAccepted(ctx, p.GuildID, p.AgentID); err != nil {
		slog.Default().Warn("Launch on another node deferred", "guild", p.GuildID, "agent", p.AgentID, "error", err)
	}
	return true
}

// clearStatusOfLaunch removes the agent's status while it is a failure of the placement's launch.
func (r *Reconciler) clearStatusOfLaunch(ctx context.Context, p AgentPlacement) {
	if r.statusStore == nil {
		return
	}
	status, err := r.statusStore.GetStatus(ctx, p.GuildID, p.AgentID)
	if err != nil || status == nil || status.State != statusFailed || p.LaunchID == "" || !statusOfPlacement(p, status) {
		return
	}
	_, _ = r.statusStore.DeleteStatusGuarded(ctx, p.GuildID, p.AgentID, p.LaunchID, status.Generation)
}

func (r *Reconciler) publishRetrying(ctx context.Context, p AgentPlacement, f launchFailure, retryAt time.Time) {
	if r.publisher == nil || p.LaunchID == "" {
		return
	}
	event := launchevents.Progress(p.GuildID, p.AgentID, p.LaunchID, launchevents.PhaseRetrying, f.Message)
	reasonCopy := f.Reason
	event.Reason = &reasonCopy
	event.Cause = launchevents.CausePtr(f.Cause)
	// The receiver times the retry by its own clock (launch-verdicts-and-agent-status.md, "Times
	// in the view").
	retryIn := time.Until(retryAt).Seconds()
	if retryIn < 0 {
		retryIn = 0
	}
	event.RetryInS = &retryIn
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
