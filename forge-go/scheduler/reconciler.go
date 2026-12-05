package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/scheduler/leader"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

// ReconcilerConfig holds tuning knobs for the reconciler.
type ReconcilerConfig struct {
	ReconcileInterval time.Duration // how often to run reconciliation (default 15s)
	AckTimeout        time.Duration // time to ack after dispatch (default 30s)
	LaunchTimeout     time.Duration // time to reach "running" after ack (default 120s)
	MaxAttempts       int           // max dispatch attempts before marking failed (default 5)
	DeadNodeTimeout   time.Duration // heartbeat staleness threshold (default 15s)
	FailedCleanupAge  time.Duration // remove failed entries older than this (default 5m)
	// RetryBackoff is the least time between the starts of consecutive attempts of one launch:
	// entry n-1 after attempt n; the last entry repeats (default 5s, 15s, 45s, 2m).
	RetryBackoff []time.Duration
	// RetryCheckInterval is how often launches waiting out a backoff are checked (default 1s).
	RetryCheckInterval time.Duration
}

// DefaultRetryBackoff is the backoff between attempts of one launch.
var DefaultRetryBackoff = []time.Duration{5 * time.Second, 15 * time.Second, 45 * time.Second, 2 * time.Minute}

// DefaultReconcilerConfig returns a ReconcilerConfig with sensible defaults.
func DefaultReconcilerConfig() ReconcilerConfig {
	return ReconcilerConfig{
		ReconcileInterval:  15 * time.Second,
		AckTimeout:         30 * time.Second,
		LaunchTimeout:      120 * time.Second,
		MaxAttempts:        5,
		DeadNodeTimeout:    15 * time.Second,
		FailedCleanupAge:   5 * time.Minute,
		RetryBackoff:       append([]time.Duration(nil), DefaultRetryBackoff...),
		RetryCheckInterval: time.Second,
	}
}

// LaunchPublisher publishes core's typed launch protocol; *launchevents.Publisher is one.
type LaunchPublisher interface {
	Publish(ctx context.Context, event launchevents.Event) error
	PublishHealthReport(ctx context.Context, guildID, senderID string, report launchevents.HealthReport) error
}

// GuildLaunchErrorStore records the failure of a guild manager's launch; store.Store is one.
type GuildLaunchErrorStore interface {
	SetGuildLaunchError(guildID, managerID, launchID string, lastError store.NullableJSON) (applied bool, err error)
}

var (
	_ LaunchPublisher       = (*launchevents.Publisher)(nil)
	_ GuildLaunchErrorStore = store.Store(nil)
)

// ReconcilerOption configures optional collaborators of a Reconciler.
type ReconcilerOption func(*Reconciler)

// WithLaunchPublisher makes the reconciler report launch failures, retries and refused spawns
// as AgentLaunchEvents, and a failed guild manager in an AgentsHealthReport.
func WithLaunchPublisher(publisher LaunchPublisher) ReconcilerOption {
	return func(r *Reconciler) { r.publisher = publisher }
}

// WithGuildStore lets the reconciler put a guild in error when its manager cannot launch.
func WithGuildStore(guildStore GuildLaunchErrorStore) ReconcilerOption {
	return func(r *Reconciler) { r.guildStore = guildStore }
}

type Reconciler struct {
	registry     *NodeRegistry
	placementMap *PlacementMap
	transport    protocol.ControlPusher
	elector      leader.LeaderElector
	statusStore  supervisor.AgentStatusStore
	config       ReconcilerConfig
	publisher    LaunchPublisher
	guildStore   GuildLaunchErrorStore
}

func NewReconciler(
	r *NodeRegistry,
	p *PlacementMap,
	transport protocol.ControlPusher,
	el leader.LeaderElector,
	statusStore supervisor.AgentStatusStore,
	config ReconcilerConfig,
	opts ...ReconcilerOption,
) *Reconciler {
	if len(config.RetryBackoff) == 0 {
		config.RetryBackoff = append([]time.Duration(nil), DefaultRetryBackoff...)
	}
	if config.RetryCheckInterval <= 0 {
		config.RetryCheckInterval = time.Second
	}
	rec := &Reconciler{
		registry:     r,
		placementMap: p,
		transport:    transport,
		elector:      el,
		statusStore:  statusStore,
		config:       config,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(rec)
		}
	}
	return rec
}

func (r *Reconciler) Start(ctx context.Context) {
	ticker := time.NewTicker(r.config.ReconcileInterval)
	defer ticker.Stop()
	retryTicker := time.NewTicker(r.config.RetryCheckInterval)
	defer retryTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if r.elector != nil && !r.elector.IsLeader() {
				continue
			}
			r.reconcile(ctx)
		case <-retryTicker.C:
			if r.elector != nil && !r.elector.IsLeader() {
				continue
			}
			r.processDueRetries(ctx)
		}
	}
}

func (r *Reconciler) reconcile(ctx context.Context) {
	r.reconcileDeadNodes(ctx)
	r.reconcileStatuses(ctx)
	r.reconcileAccepted(ctx)
	r.reconcileStaleDispatches(ctx)
	r.reconcileStaleAcks(ctx)
	r.processDueRetries(ctx)
	r.cleanupFailedPlacements()
}

func (r *Reconciler) reconcileAccepted(ctx context.Context) {
	accepted := r.placementMap.GetAccepted()
	now := time.Now()
	for _, p := range accepted {
		if p.RetryAt.After(now) {
			continue
		}
		if p.Attempts >= r.config.MaxAttempts {
			slog.Default().Error("Accepted agent spawn exceeded max placement attempts, marking failed",
				"guild", p.GuildID, "agent", p.AgentID, "attempts", p.Attempts)
			r.failLaunch(ctx, p, launchevents.ReasonNodeUnavailable,
				fmt.Sprintf("no node could take the agent after %d attempts", p.Attempts))
			continue
		}

		if err := r.dispatchAccepted(ctx, p); err != nil {
			slog.Default().Warn("Accepted agent spawn placement retry failed",
				"guild", p.GuildID, "agent", p.AgentID, "attempts", p.Attempts+1, "error", err)
		}
	}
}

// reconcileDeadNodes detects nodes with stale heartbeats and re-enqueues orphaned agents.
func (r *Reconciler) reconcileDeadNodes(ctx context.Context) {
	r.registry.mu.RLock()
	var deadNodes []string
	now := time.Now()
	for nodeID, state := range r.registry.nodes {
		if now.Sub(state.LastHeartbeat) > r.config.DeadNodeTimeout {
			deadNodes = append(deadNodes, nodeID)
		}
	}
	r.registry.mu.RUnlock()

	for _, nodeID := range deadNodes {
		slog.Default().Warn("Detected dead node, reconciling orphaned agents", "node_id", nodeID)

		orphans := r.placementMap.AgentsOnNode(nodeID)
		r.registry.Deregister(nodeID)

		for _, o := range orphans {
			// A failed launch stays failed, and one waiting out a backoff is re-enqueued
			// when its backoff has passed.
			if o.State == SpawnFailed || o.State == SpawnRetryWait {
				continue
			}
			r.placementMap.Remove(o.GuildID, o.AgentID)
			r.reenqueue(ctx, o)
		}
	}
}

// reconcileStaleDispatches checks for dispatches that haven't been acknowledged within AckTimeout.
func (r *Reconciler) reconcileStaleDispatches(ctx context.Context) {
	if r.statusStore == nil {
		return
	}

	stale := r.placementMap.GetStaleDispatches(r.config.AckTimeout)
	for _, p := range stale {
		// Cross-check distributed StatusStore
		if status, ok := r.launchStatus(ctx, p); ok {
			switch status.State {
			case statusStarting, statusPreparing, statusRestarting:
				r.placementMap.MarkAcknowledged(p.GuildID, p.AgentID)
				continue
			case statusRunning:
				r.placementMap.MarkRunning(p.GuildID, p.AgentID)
				continue
			case statusFailed:
				if r.applyFailedStatus(ctx, p, status) {
					continue
				}
			}
		}

		// Node didn't process it
		r.retryOrFail(ctx, p, launchevents.ReasonDispatchTimeout,
			fmt.Sprintf("node %s did not acknowledge the spawn within %s", p.NodeID, r.config.AckTimeout))
	}
}

// reconcileStaleAcks checks for acknowledged agents that haven't reached "running" within LaunchTimeout.
func (r *Reconciler) reconcileStaleAcks(ctx context.Context) {
	if r.statusStore == nil {
		return
	}

	stale := r.placementMap.GetStaleAcks(r.config.LaunchTimeout)
	for _, p := range stale {
		if status, ok := r.launchStatus(ctx, p); ok {
			switch status.State {
			case statusRunning:
				r.placementMap.MarkRunning(p.GuildID, p.AgentID)
				continue
			case statusPreparing:
				// A node still preparing the launch (dependencies, images) renews this lease.
				r.placementMap.TouchAck(p.GuildID, p.AgentID, p.LaunchID)
				continue
			case statusFailed:
				if r.applyFailedStatus(ctx, p, status) {
					continue
				}
			}
		}

		// Still "starting" or expired after LaunchTimeout → launch failed/stalled
		r.retryOrFail(ctx, p, launchevents.ReasonLaunchTimeout,
			fmt.Sprintf("agent did not reach running within %s of its acknowledgement", r.config.LaunchTimeout))
	}
}

// cleanupFailedPlacements removes old Failed entries from the placement map.
func (r *Reconciler) cleanupFailedPlacements() {
	old := r.placementMap.GetFailedOlderThan(r.config.FailedCleanupAge)
	for _, p := range old {
		r.placementMap.Remove(p.GuildID, p.AgentID)
		slog.Default().Info("Cleaned up old failed placement",
			"guild", p.GuildID, "agent", p.AgentID)
	}
}

// reenqueue wraps the agent's payload in a spawn command and pushes it back to the global control
// queue. The payload carries the placement's attempts, so they survive the trip through intake.
func (r *Reconciler) reenqueue(ctx context.Context, p AgentPlacement) {
	payload := withAttempt(p.Payload, p.Attempts)
	if !json.Valid(payload) {
		slog.Default().Error("Failed to deserialize orphaned payload buffer", "guild", p.GuildID, "agent", p.AgentID)
		return
	}
	wrappedBytes, err := json.Marshal(map[string]json.RawMessage{
		"command": json.RawMessage(`"spawn"`),
		"payload": payload,
	})
	if err != nil {
		slog.Default().Error("Failed to wrap re-enqueued spawn", "guild", p.GuildID, "agent", p.AgentID, "error", err)
		return
	}
	_ = r.transport.Push(ctx, "forge:control:requests", wrappedBytes)
	slog.Default().Info("Re-enqueued agent for redistribution",
		"guild", p.GuildID, "agent", p.AgentID, "launch_id", p.LaunchID, "attempt", p.Attempts)
}

func (r *Reconciler) dispatchAccepted(ctx context.Context, p AgentPlacement) error {
	var req protocol.SpawnRequest
	if err := json.Unmarshal(p.Payload, &req); err != nil {
		return err
	}

	nodeID, err := NewScheduler(r.registry).ScheduleWithDependencyProfiles(req.AgentSpec, req.DependencyProfiles)
	if err != nil {
		r.placementMap.MarkAccepted(p.GuildID, p.AgentID, p.Payload)
		if entry, ok := r.placementMap.Find(p.GuildID, p.AgentID); ok {
			entry.Attempts = p.Attempts + 1
			entry.Payload = withAttempt(entry.Payload, entry.Attempts)
			entry.RetryAt = time.Now().Add(r.backoff(entry.Attempts))
			entry.LastReason = string(launchevents.ReasonNodeUnavailable)
			entry.LastMessage = err.Error()
			r.placementMap.Put(entry)
		}
		return err
	}

	attempts := r.placementMap.MarkDispatched(req.GuildID, req.AgentSpec.ID, nodeID, p.Payload)
	payload := p.Payload
	if entry, ok := r.placementMap.Find(req.GuildID, req.AgentSpec.ID); ok {
		payload = entry.Payload
	}

	if !json.Valid(payload) {
		return fmt.Errorf("invalid spawn payload for agent %s", req.AgentSpec.ID)
	}
	wrappedBytes, _ := json.Marshal(map[string]json.RawMessage{
		"command": json.RawMessage(`"spawn"`),
		"payload": payload,
	})
	if err := r.transport.Push(ctx, "forge:control:node:"+nodeID, wrappedBytes); err != nil {
		r.placementMap.MarkAccepted(req.GuildID, req.AgentSpec.ID, payload)
		if entry, ok := r.placementMap.Find(req.GuildID, req.AgentSpec.ID); ok {
			entry.Attempts = attempts
			entry.RetryAt = time.Now().Add(r.backoff(attempts))
			r.placementMap.Put(entry)
		}
		return err
	}
	return nil
}
