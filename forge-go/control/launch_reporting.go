package control

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/helper/envvars"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

// StatePreparing is the status of a launch whose dependencies or image are being prepared.
const StatePreparing = "preparing"

const (
	// preparingLeaseTTL and preparingRenewEvery keep a "preparing" status alive while a
	// launch prepares, without outliving a node that died preparing.
	preparingLeaseTTL   = 60 * time.Second
	preparingRenewEvery = 20 * time.Second
	// preparingEventEvery throttles the preparing events that keep the guild manager's
	// launch deadline alive.
	preparingEventEvery = 60 * time.Second
	// failedStatusTTL keeps a failed launch's status long enough for the scheduler to see it.
	failedStatusTTL = 300 * time.Second
	// startingStatusTTL covers the gap between a spawn's acknowledgement and its process start.
	startingStatusTTL = 120 * time.Second
)

// reportLaunchFailure ends a launch that failed in the handler: its status becomes failed with
// core's reason, the guild gets a typed AgentLaunchEvent(failed), the legacy InfraEvent stays as
// detail for Studio, and the caller gets an error response.
func (h *ControlQueueHandler) reportLaunchFailure(ctx context.Context, req *protocol.SpawnRequest, reason launchevents.Reason, cause error, infraMessage, legacyReason, responseError string) {
	h.reportLaunchFailureNeeding(ctx, req, reason, cause, nil, infraMessage, legacyReason, responseError)
}

// reportLaunchFailureNeeding is reportLaunchFailure for a failure that names the credentials
// the launch could not find.
func (h *ControlQueueHandler) reportLaunchFailureNeeding(ctx context.Context, req *protocol.SpawnRequest, reason launchevents.Reason, cause error, needs []launchevents.CredentialNeed, infraMessage, legacyReason, responseError string) {
	message := responseError
	if cause != nil {
		message = cause.Error()
	}
	terminal := failureIsTerminal(req, reason)
	if h.statusStore != nil {
		if err := h.statusStore.WriteStatus(ctx, req.GuildID, req.AgentSpec.ID, &supervisor.AgentStatusJSON{
			State:     "failed",
			NodeID:    h.nodeID,
			Timestamp: time.Now(),
			LaunchID:  req.LaunchID,
			Attempt:   req.Attempt,
			Reason:    string(reason),
			Terminal:  terminal,
			Message:   truncate(message, 500),

			MissingCredentials: needs,
		}, failedStatusTTL); err != nil {
			slog.Warn("handleSpawn: failed to write failed status", "agent_id", req.AgentSpec.ID, "error", err)
		}
	}
	event := launchevents.Failed(req.GuildID, req.AgentSpec.ID, req.LaunchID, reason, message)
	event.Terminal = terminal
	event.MissingCredentials = needs
	h.publishLaunchEvent(ctx, event)

	detail := map[string]any{
		"reason":        legacyReason,
		"launch_reason": string(reason),
		"launch_id":     req.LaunchID,
	}
	if cause != nil {
		detail["error"] = cause.Error()
	}
	_ = h.emitSpawnRejected(ctx, req, infraMessage, detail)
	if !shouldSuppressSpawnResponse(req) {
		h.sendError(ctx, req.RequestID, responseError)
	}
}

// failureIsTerminal reports whether a launch failure on this node ends the launch. A missing agent
// class is this node's fact only when the scheduler placed the launch (an attempt is set): another
// node may have the class, so the scheduler decides, and reports the launch terminal once no
// untried node is left.
func failureIsTerminal(req *protocol.SpawnRequest, reason launchevents.Reason) bool {
	if reason == launchevents.ReasonAgentClassNotFound && req.Attempt > 0 {
		return false
	}
	return launchevents.IsTerminal(reason)
}

// handleAlreadyManaged answers a spawn of an agent this node already runs. The same launch is
// an idempotent no-op; another launch is refused while the running one lives, and its status
// is left to the running launch.
//
// restore is set when this spawn already wrote its own status before the supervisor refused it;
// that status is then handed back to the running launch.
func (h *ControlQueueHandler) handleAlreadyManaged(ctx context.Context, req *protocol.SpawnRequest, orgID string, existing *supervisor.AlreadyManagedError, restore *statusRestore) {
	if restore != nil {
		h.restoreStatus(ctx, req, restore.previous)
	}
	if existing.LaunchID != "" && existing.LaunchID == req.LaunchID {
		slog.Info("handleSpawn: launch already running locally", "agent_id", req.AgentSpec.ID, "launch_id", req.LaunchID)
		if !shouldSuppressSpawnResponse(req) {
			_ = h.responder.SendResponse(ctx, req.RequestID, &protocol.SpawnResponse{
				RequestID: req.RequestID, Success: true, NodeID: h.nodeID,
				Message: "agent launch already running",
			})
		}
		return
	}
	slog.Warn("handleSpawn: agent already managed locally", "agent_id", req.AgentSpec.ID, "org", orgID,
		"launch_id", req.LaunchID, "running_launch_id", existing.LaunchID)
	message := existing.Error()
	event := launchevents.Failed(req.GuildID, req.AgentSpec.ID, req.LaunchID, launchevents.ReasonSpawnRejected,
		"another launch of this agent is running on this node")
	if existing.LaunchID != "" {
		event.Detail["running_launch_id"] = existing.LaunchID
	}
	h.publishLaunchEvent(ctx, event)
	_ = h.emitSpawnRejected(ctx, req, "spawn rejected by supervisor", map[string]any{
		"error":         message,
		"reason":        "already_managed",
		"launch_reason": string(launchevents.ReasonSpawnRejected),
		"launch_id":     req.LaunchID,
	})
	if !shouldSuppressSpawnResponse(req) {
		h.sendError(ctx, req.RequestID, "failed to launch process via supervisor: "+message)
	}
}

// statusRestore carries the status an agent had before a refused spawn overwrote it.
type statusRestore struct {
	previous *supervisor.AgentStatusJSON
}

// restoreStatus undoes a refused spawn's status write. It only touches a status that is still
// this spawn's: a status the running launch wrote since is newer and stays. The previous status
// is written back, or the entry removed when there was none, for the running launch to rewrite.
func (h *ControlQueueHandler) restoreStatus(ctx context.Context, req *protocol.SpawnRequest, previous *supervisor.AgentStatusJSON) {
	if h.statusStore == nil {
		return
	}
	current, err := h.statusStore.GetStatus(ctx, req.GuildID, req.AgentSpec.ID)
	if err != nil || current == nil || current.LaunchID != req.LaunchID {
		return
	}
	if previous == nil || previous.LaunchID == req.LaunchID {
		if err := h.statusStore.DeleteStatus(ctx, req.GuildID, req.AgentSpec.ID); err != nil {
			slog.Warn("handleSpawn: failed to clear refused launch status", "agent_id", req.AgentSpec.ID, "error", err)
		}
		return
	}
	ttl := startingStatusTTL
	if previous.ExpiresAt != nil {
		if remaining := time.Until(*previous.ExpiresAt); remaining > 0 {
			ttl = remaining
		}
	}
	restored := *previous
	if err := h.statusStore.WriteStatus(ctx, req.GuildID, req.AgentSpec.ID, &restored, ttl); err != nil {
		slog.Warn("handleSpawn: failed to restore running launch status", "agent_id", req.AgentSpec.ID, "error", err)
	}
}

// clearOwnStatus removes the agent's status while it is still this launch's.
func (h *ControlQueueHandler) clearOwnStatus(ctx context.Context, req *protocol.SpawnRequest) {
	if h.statusStore == nil {
		return
	}
	current, err := h.statusStore.GetStatus(ctx, req.GuildID, req.AgentSpec.ID)
	if err != nil || current == nil || current.LaunchID != req.LaunchID {
		return
	}
	_ = h.statusStore.DeleteStatus(ctx, req.GuildID, req.AgentSpec.ID)
}

func (h *ControlQueueHandler) publishLaunchEvent(ctx context.Context, event launchevents.Event) {
	if h.launchPublisher == nil {
		return
	}
	if err := h.launchPublisher.Publish(ctx, event); err != nil {
		slog.Warn("handleSpawn: failed to publish launch event", "guild_id", event.GuildID, "agent_id", event.AgentID,
			"launch_id", event.LaunchID, "phase", event.Phase, "error", err)
	}
}

// preparingLease renews a launch's "preparing" status and publishes throttled preparing
// events until the launch's process starts or the launch fails.
type preparingLease struct {
	once sync.Once
	quit chan struct{}
	done chan struct{}
}

func (p *preparingLease) stop() {
	if p == nil {
		return
	}
	p.once.Do(func() {
		close(p.quit)
		<-p.done
	})
}

func (h *ControlQueueHandler) startPreparing(ctx context.Context, req *protocol.SpawnRequest) *preparingLease {
	renewEvery, leaseTTL, eventEvery := h.preparingTimings()
	lease := &preparingLease{quit: make(chan struct{}), done: make(chan struct{})}
	guildID, agentID, launchID, attempt := req.GuildID, req.AgentSpec.ID, req.LaunchID, req.Attempt
	started := time.Now()
	go func() {
		defer close(lease.done)
		ticker := time.NewTicker(renewEvery)
		defer ticker.Stop()
		var lastEvent time.Time
		for {
			select {
			case <-lease.quit:
				return
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				// A preparation that outlasts one renewal is slow enough to report.
				if h.statusStore != nil {
					_ = h.statusStore.WriteStatus(ctx, guildID, agentID, &supervisor.AgentStatusJSON{
						State: StatePreparing, NodeID: h.nodeID, Timestamp: now, LaunchID: launchID, Attempt: attempt,
					}, leaseTTL)
				}
				if lastEvent.IsZero() || now.Sub(lastEvent) >= eventEvery {
					lastEvent = now
					event := launchevents.Progress(guildID, agentID, launchID, launchevents.PhasePreparing,
						"preparing the agent's dependencies")
					event.Detail["elapsed_seconds"] = int(now.Sub(started).Seconds())
					h.publishLaunchEvent(ctx, event)
				}
			}
		}
	}()
	return lease
}

func (h *ControlQueueHandler) preparingTimings() (renewEvery, leaseTTL, eventEvery time.Duration) {
	renewEvery, leaseTTL, eventEvery = preparingRenewEvery, preparingLeaseTTL, preparingEventEvery
	if h.preparingRenewEvery > 0 {
		renewEvery = h.preparingRenewEvery
	}
	if h.preparingLeaseTTL > 0 {
		leaseTTL = h.preparingLeaseTTL
	}
	if h.preparingEventEvery > 0 {
		eventEvery = h.preparingEventEvery
	}
	return
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// asAlreadyManaged recognizes a supervisor's refusal of a launch of an agent it already runs,
// typed or, from an older supervisor, by its message.
func asAlreadyManaged(err error, guildID, agentID string) (*supervisor.AlreadyManagedError, bool) {
	var typed *supervisor.AlreadyManagedError
	if errors.As(err, &typed) {
		return typed, true
	}
	if err != nil && strings.Contains(err.Error(), "already managed") {
		return &supervisor.AlreadyManagedError{GuildID: guildID, AgentID: agentID}, true
	}
	return nil, false
}

// credentialNeeds converts the credentials a launch build could not find.
func credentialNeeds(missing []envvars.MissingCredential) []launchevents.CredentialNeed {
	needs := make([]launchevents.CredentialNeed, 0, len(missing))
	for _, m := range missing {
		name := m.Name
		label := m.Label
		if label == "" {
			label = name
		}
		need := launchevents.CredentialNeed{Kind: m.Kind, Label: label}
		if m.Kind == "oauth" {
			need.Provider = &name
		} else {
			need.Key = &name
		}
		needs = append(needs, need)
	}
	return needs
}
