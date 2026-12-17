package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/nodestate"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/scheduler/leader"
	"github.com/rustic-ai/forge/forge-go/supervisor"
	"github.com/rustic-ai/forge/forge-go/telemetry"
)

// ReconcilerConfig holds tuning knobs for the reconciler.
type ReconcilerConfig struct {
	ReconcileInterval time.Duration // how often to run reconciliation (default 15s)
	AckTimeout        time.Duration // time to ack after dispatch (default 30s)
	LaunchTimeout     time.Duration // time to reach "running" after ack (default 120s)
	MaxAttempts       int           // max dispatch attempts before marking failed (default 5)
	FailedCleanupAge  time.Duration // remove failed entries older than this (default 5m)
	// RetryBackoff is the least time between the starts of consecutive attempts of one launch:
	// entry n-1 after attempt n; the last entry repeats (default 5s, 15s, 45s, 2m).
	RetryBackoff []time.Duration
	// RetryCheckInterval is how often launches waiting out a backoff are checked (default 1s).
	RetryCheckInterval time.Duration
	// StopBackstop is how long a guild stays stopping, from the leader's first sight of it, before
	// the leader ends the launches its manager left (default 60s).
	StopBackstop time.Duration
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
		FailedCleanupAge:   5 * time.Minute,
		RetryBackoff:       append([]time.Duration(nil), DefaultRetryBackoff...),
		RetryCheckInterval: time.Second,
		StopBackstop:       60 * time.Second,
	}
}

// LaunchPublisher publishes core's typed launch protocol; *launchevents.Publisher is one.
type LaunchPublisher interface {
	Publish(ctx context.Context, event launchevents.Event) error
	PublishHealthReport(ctx context.Context, guildID, senderID string, report launchevents.HealthReport) error
}

// GuildLaunchErrorStore records the failure of a guild manager's launch. The server gives it one
// that writes under the leader's token.
type GuildLaunchErrorStore interface {
	SetGuildLaunchError(guildID, managerID, launchID string, lastError store.NullableJSON) (applied bool, err error)
}

var _ LaunchPublisher = (*launchevents.Publisher)(nil)

// ReconcilerOption configures optional collaborators of a Reconciler.
type ReconcilerOption func(*Reconciler)

// WithLaunchPublisher makes the reconciler report launch failures, retries and refused spawns
// as AgentLaunchEvents, and a failed guild manager in an AgentsHealthReport.
func WithLaunchPublisher(publisher LaunchPublisher) ReconcilerOption {
	return func(r *Reconciler) { r.publisher = publisher }
}

// WithBuiltInNode names this server's built-in node (its embedded client's node id). Silence never
// evicts it or re-places its agents: it lives as long as the server process, which runs it with
// its process tree attached, so a stale heartbeat or a lapsed status after a sleep says nothing
// about whether its agents run (agent-state-authority.md, "The built-in node"). Only this
// server's own built-in node is spared; another server's is a node like any other.
func WithBuiltInNode(nodeID string) ReconcilerOption {
	return func(r *Reconciler) { r.builtInNode = nodeID }
}

// isBuiltInNode reports whether nodeID is this server's built-in node.
func (r *Reconciler) isBuiltInNode(nodeID string) bool {
	return r.builtInNode != "" && nodeID == r.builtInNode
}

// WithGuildStore lets the reconciler put a guild in error when its manager cannot launch.
func WithGuildStore(guildStore GuildLaunchErrorStore) ReconcilerOption {
	return func(r *Reconciler) { r.guildStore = guildStore }
}

// WithGenerations makes the reconciler raise agents' generation counters, under the leader's
// token, as adopting a launch does. Minting happens with each placement write.
func WithGenerations(raiser GenerationRaiser) ReconcilerOption {
	return func(r *Reconciler) { r.generations = raiser }
}

// WithLeaderToken gives the reconciler the leader lease's token, which every command it sends a
// node carries (agent-state-authority.md, "The token fences every write and command").
func WithLeaderToken(token func() int64) ReconcilerOption {
	return func(r *Reconciler) { r.token = token }
}

// WithPreparedPlacements gives the reconciler the launch preparations' reservations.
func WithPreparedPlacements(prepared *PreparedPlacementMap) ReconcilerOption {
	return func(r *Reconciler) { r.preparedMap = prepared }
}

type Reconciler struct {
	readRecords  chan struct{} // asks the loop to read the node records now
	registry     *NodeRegistry
	placementMap *PlacementMap
	transport    protocol.ControlPusher
	elector      leader.LeaderElector
	statusStore  supervisor.AgentStatusStore
	config       ReconcilerConfig
	publisher    LaunchPublisher
	guildStore   GuildLaunchErrorStore
	builtInNode  string
	generations  GenerationRaiser
	token        func() int64
	// records are the node records the reconciler reads (agent-state-authority.md, "The node's
	// lease and inventory, in the store").
	records     NodeRecordSource
	inv         inventoryState
	preparedMap *PreparedPlacementMap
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
		readRecords:  make(chan struct{}, 1),
		registry:     r,
		placementMap: p,
		transport:    transport,
		elector:      el,
		statusStore:  statusStore,
		config:       config,
		token:        func() int64 { return 0 },
		preparedMap:  GlobalPreparedPlacementMap,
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
	recordTicker := time.NewTicker(RecordPollInterval)
	defer recordTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-recordTicker.C:
			// Every replica reads the records into its registry; only the leader acts on them.
			r.pollRecords(ctx, false)
		case <-r.readRecords:
			r.pollRecords(ctx, false)
		case <-ticker.C:
			if !r.leading() {
				continue
			}
			r.reconcile(ctx)
		case <-retryTicker.C:
			if !r.leading() {
				continue
			}
			r.processDueRetries(ctx)
		}
	}
}

// leading reports whether this replica decides now.
func (r *Reconciler) leading() bool { return r.elector == nil || r.elector.IsLeader() }

func (r *Reconciler) reconcile(ctx context.Context) {
	r.pollRecords(ctx, true)
	r.reconcileStatuses(ctx)
	r.reconcileAccepted(ctx)
	r.reconcileStaleDispatches(ctx)
	r.reconcileStaleAcks(ctx)
	r.processDueRetries(ctx)
	r.cleanupFailedPlacements()
}

// StartTerm starts a leader term from the placements table: the cache is loaded with every timer
// restarted from now, reservations are kept, used capacity is rebuilt from them, and the leader
// acts on a node's record only once it is fresh (agent-state-authority.md, "Failover").
func (r *Reconciler) StartTerm(rows []store.PlacementRow, now time.Time) {
	r.placementMap.Load(rows, now, r.backoff)
	r.preparedMap.Load(rows)
	r.TermStarted(now)
	r.rebuildUsedCapacity()
}

// reconcileAccepted dispatches the accepted placements whose backoff has passed, guild managers
// first. Re-placements after a lost node go out at most 20 a second (agent-state-authority.md,
// "Re-placement is paced").
func (r *Reconciler) reconcileAccepted(ctx context.Context) {
	accepted := r.placementMap.GetAccepted()
	sort.Slice(accepted, func(i, j int) bool {
		mi, mj := isGuildManager(accepted[i].GuildID, accepted[i].AgentID), isGuildManager(accepted[j].GuildID, accepted[j].AgentID)
		if mi != mj {
			return mi
		}
		if accepted[i].GuildID != accepted[j].GuildID {
			return accepted[i].GuildID < accepted[j].GuildID
		}
		return accepted[i].AgentID < accepted[j].AgentID
	})
	paced := false
	for _, p := range accepted {
		if p.RetryAt.After(time.Now()) {
			continue
		}
		if r.endedByStop(ctx, p) {
			continue
		}
		if p.Attempts >= r.config.MaxAttempts {
			slog.Default().Error("Accepted agent spawn exceeded max placement attempts, marking failed",
				"guild", p.GuildID, "agent", p.AgentID, "attempts", p.Attempts)
			r.failLaunch(ctx, p, launchevents.ReasonNodeUnavailable,
				fmt.Sprintf("no node could take the agent after %d attempts", p.Attempts))
			continue
		}
		if p.LastReason == string(launchevents.ReasonNodeLost) {
			if paced {
				select {
				case <-ctx.Done():
					return
				case <-time.After(replacePace):
				}
			}
			paced = true
			telemetry.AddPacedReplacement()
		}
		if err := r.dispatchAccepted(ctx, p); err != nil {
			slog.Default().Warn("Accepted agent spawn placement deferred",
				"guild", p.GuildID, "agent", p.AgentID, "attempts", p.Attempts+1, "error", err)
		}
	}
}

// reconcileStaleDispatches checks for dispatches that haven't been acknowledged within AckTimeout.
// The inventory decides: a listed launch was acknowledged, an unlisted one was not.
func (r *Reconciler) reconcileStaleDispatches(ctx context.Context) {
	for _, p := range r.placementMap.GetStaleDispatches(r.config.AckTimeout) {
		if _, _, listed := r.listedEntry(p); listed {
			continue
		}
		r.retryOrFail(ctx, p, launchevents.ReasonDispatchTimeout,
			fmt.Sprintf("node %s did not acknowledge the spawn within %s", p.NodeID, r.config.AckTimeout))
	}
}

// reconcileStaleAcks checks for acknowledged agents that haven't reached "running" within
// LaunchTimeout. A launch still preparing within MaxPrepare renewed its acknowledgement through the
// inventory (row 12); one still listed past it, or not listed, timed out.
func (r *Reconciler) reconcileStaleAcks(ctx context.Context) {
	for _, p := range r.placementMap.GetStaleAcks(r.config.LaunchTimeout) {
		r.retryOrFail(ctx, p, launchevents.ReasonLaunchTimeout,
			fmt.Sprintf("agent did not reach running within %s of its acknowledgement", r.config.LaunchTimeout))
	}
}

// cleanupFailedPlacements removes old Failed entries from the placement map. A failed launch some
// inventory still lists stays, so it is never adopted later.
func (r *Reconciler) cleanupFailedPlacements() {
	for _, p := range r.placementMap.GetFailedOlderThan(r.config.FailedCleanupAge) {
		if _, _, listed := r.listedEntry(p); listed {
			continue
		}
		if err := r.placementMap.Remove(p.GuildID, p.AgentID); err != nil {
			continue
		}
		slog.Default().Info("Cleaned up old failed placement", "guild", p.GuildID, "agent", p.AgentID)
	}
}

// DispatchAccepted dispatches the agent's accepted placement, as intake does right after its
// placement write commits; the reconciler dispatches it later when this can't.
//
// A node registers over HTTP before the leader reads its first record, and a spawn can't be
// stamped without one: the dispatch has the loop read the records at once and waits for that
// record, up to a lease's TTL, rather than for the next poll or reconcile pass.
func (r *Reconciler) DispatchAccepted(ctx context.Context, guildID, agentID string) error {
	deadline := time.Now().Add(nodestate.LeaseTTL)
	for {
		p, ok := r.placementMap.Find(guildID, agentID)
		if !ok || p.State != SpawnAccepted || p.RetryAt.After(time.Now()) {
			return nil
		}
		err := r.dispatchAccepted(ctx, p)
		if !errors.Is(err, errNoRecord) || !time.Now().Before(deadline) {
			return err
		}
		select {
		case r.readRecords <- struct{}{}:
		default:
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// dispatchAccepted sends an accepted placement to a node: the one a launch preparation reserved
// for it while that reservation holds, else the best node it has not been tried on. No node
// counts an attempt and waits out a backoff.
func (r *Reconciler) dispatchAccepted(ctx context.Context, p AgentPlacement) error {
	var req protocol.SpawnRequest
	if err := json.Unmarshal(p.Payload, &req); err != nil {
		return err
	}
	nodeID := ""
	prepared, usingPrepared := r.preparedMap.Find(p.GuildID, p.AgentID)
	if usingPrepared && prepared.ExpiresAt.After(time.Now()) && r.registry.IsHealthy(prepared.NodeID) {
		nodeID = prepared.NodeID
	} else {
		usingPrepared = false
		var err error
		nodeID, err = NewScheduler(r.registry).ScheduleExcluding(req.AgentSpec, req.DependencyProfiles, p.TriedNodes)
		if err != nil {
			attempts := p.Attempts + 1
			_ = r.placementMap.Requeue(p.GuildID, p.AgentID, p.LaunchID, p.Generation, attempts,
				time.Now().Add(r.backoff(attempts)), string(launchevents.ReasonNodeUnavailable), err.Error())
			return err
		}
	}
	entry, err := r.dispatch(ctx, p, nodeID, true, SpawnAccepted)
	if err != nil {
		if entry.LaunchID != "" {
			// Written dispatched, but not sent: back to accepted, the attempt kept.
			_ = r.placementMap.Requeue(p.GuildID, p.AgentID, p.LaunchID, p.Generation, entry.Attempts,
				time.Now().Add(r.backoff(entry.Attempts)), "", "")
		}
		return err
	}
	if usingPrepared {
		r.preparedMap.Consume(p.GuildID, p.AgentID)
	}
	slog.Default().Info("Scheduled accepted agent to node", "guild", p.GuildID, "agent", p.AgentID,
		"launch_id", p.LaunchID, "generation", p.Generation, "node_id", nodeID, "attempt", entry.Attempts)
	return nil
}

var (
	errNoRecord   = errors.New("scheduler: no record of the node has been read to stamp the command with")
	errNotLeading = errors.New("scheduler: this replica no longer decides")
)

// dispatch sends the placement's launch and generation to nodeID, stamped from the node's latest
// record, once the placement write that records it has committed. The write is a compare-and-swap
// from the given states. It returns the written entry; on an error after the write, the entry is
// returned with the error, so the caller can put it back.
func (r *Reconciler) dispatch(ctx context.Context, p AgentPlacement, nodeID string, countAttempt bool, from ...SpawnState) (AgentPlacement, error) {
	stamp, ok := r.stamp(nodeID)
	if !ok {
		return AgentPlacement{}, errNoRecord
	}
	if !r.leading() {
		return AgentPlacement{}, errNotLeading
	}
	entry, err := r.placementMap.MarkDispatched(p.GuildID, p.AgentID, p.LaunchID, p.Generation, nodeID, stamp, countAttempt, from...)
	if err != nil {
		return AgentPlacement{}, err
	}
	if err := r.push(ctx, nodeID, "spawn", entry.Payload, stamp); err != nil {
		slog.Default().Warn("Could not send the launch to its node", "guild", p.GuildID, "agent", p.AgentID,
			"launch_id", p.LaunchID, "node", nodeID, "error", err)
		return entry, err
	}
	return entry, nil
}

// commandWrapper is control.ControlMessageWrapper: the command, its payload and, beside it, the
// stamp it was sent under.
type commandWrapper struct {
	Command string                 `json:"command"`
	Payload json.RawMessage        `json:"payload"`
	Stamp   *protocol.CommandStamp `json:"stamp,omitempty"`
}

// NodeControlTopic is a node's command list.
func NodeControlTopic(nodeID string) string { return "forge:control:node:" + nodeID }

// stamp is what a command to nodeID carries: the leader token, and the incarnation and epoch of the
// node's latest record. A node no record of which has been read can't be sent a spawn.
func (r *Reconciler) stamp(nodeID string) (protocol.CommandStamp, bool) {
	r.inv.mu.Lock()
	rec, ok := r.inv.latest[nodeID]
	r.inv.mu.Unlock()
	if !ok {
		return protocol.CommandStamp{}, false
	}
	return protocol.CommandStamp{Token: r.token(), NodeIncarnation: rec.Incarnation, NodeEpoch: rec.Epoch}, true
}

// Stamp is the stamp a command the leader sends nodeID carries now: launch preparations stamp
// their prepare commands with it.
func (r *Reconciler) Stamp(nodeID string) (protocol.CommandStamp, bool) { return r.stamp(nodeID) }

// push sends a command to a node, carrying the leader token: only while this replica still decides,
// checked right before the push, so a leader deposed during a long pass sends nothing more.
func (r *Reconciler) push(ctx context.Context, nodeID, command string, payload []byte, stamp protocol.CommandStamp) error {
	if !r.leading() {
		return errNotLeading
	}
	stamp.Token = r.token()
	wrapped, err := json.Marshal(commandWrapper{Command: command, Payload: payload, Stamp: &stamp})
	if err != nil {
		return err
	}
	return r.transport.Push(ctx, NodeControlTopic(nodeID), wrapped)
}
