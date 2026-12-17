package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/nodestate"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/telemetry"
)

// The leader reconciles against the nodes' records (agent-state-authority.md, "The leader
// reconciles against the inventory"). Each node writes its lease and inventory to the store; every
// replica polls the records into its node registry, and the leader compares each inventory with
// its placements, by the ordered rows of the design's table.

const (
	// RecordPollInterval is how often every replica reads the node records.
	RecordPollInterval = 5 * time.Second
	// MaxPrepare bounds how long a launch may stay preparing before its launch timeout decides.
	MaxPrepare = 30 * time.Minute
	// replacePace spaces node_lost re-placements: at most 20 a second.
	replacePace = 50 * time.Millisecond
)

// NodeRecordSource lists the node records in the store (nodestate.LeaseStore).
type NodeRecordSource interface {
	List(ctx context.Context) ([]nodestate.NodeRecord, error)
}

// GenerationRaiser raises an agent's generation counter, as adopting a launch does.
type GenerationRaiser interface {
	RaiseAgentGeneration(guildID, agentID string, generation int64) error
}

// AdoptionGuilds answers whether a launch no placement knows belongs to a live guild's agent.
type AdoptionGuilds interface {
	GetGuild(id string) (*store.GuildModel, error)
	GetAgent(guildID, id string) (*store.AgentModel, error)
}

// GuildErrorClearer clears a guild's launch error recorded for one launch.
type GuildErrorClearer interface {
	ClearGuildLaunchError(guildID, managerID, launchID string) (bool, error)
}

// WithNodeRecords makes the reconciler read the node records and reconcile against them.
func WithNodeRecords(source NodeRecordSource) ReconcilerOption {
	return func(r *Reconciler) { r.records = source }
}

// nodeView is what the leader knows of one node's record in its current term.
type nodeView struct {
	record  *nodestate.NodeRecord
	content string
	termSeq int64 // the record's seq when the term first saw it
	fresh   bool  // the node has written a record since the term started
}

type inventoryState struct {
	mu        sync.Mutex
	termStart time.Time
	// views are the records the current term has read, by node.
	views map[string]*nodeView
	// latest is each node's latest record read, by any term: commands are stamped from it.
	latest map[string]nodestate.NodeRecord
	// stoppingSeen is when this term first saw each stopping guild.
	stoppingSeen map[string]time.Time
}

// TermStarted starts a leader term: the leader acts on a node's record only once that node has
// written one since now, or once a node lease's TTL has passed with no record of it.
func (r *Reconciler) TermStarted(now time.Time) {
	r.inv.mu.Lock()
	defer r.inv.mu.Unlock()
	r.inv.termStart = now
	r.inv.views = map[string]*nodeView{}
	r.inv.stoppingSeen = map[string]time.Time{}
}

// LiveRecords returns the latest record read of every node registered now: every replica reads
// the records, so any replica can answer from them.
func (r *Reconciler) LiveRecords() []nodestate.NodeRecord {
	r.inv.mu.Lock()
	defer r.inv.mu.Unlock()
	out := make([]nodestate.NodeRecord, 0, len(r.inv.latest))
	for id, rec := range r.inv.latest {
		if r.registry.IsRegistered(id) {
			out = append(out, rec)
		}
	}
	return out
}

// latestRecord is the node's latest record read.
func (r *Reconciler) latestRecord(nodeID string) (nodestate.NodeRecord, bool) {
	r.inv.mu.Lock()
	defer r.inv.mu.Unlock()
	rec, ok := r.inv.latest[nodeID]
	return rec, ok
}

func recordContent(rec *nodestate.NodeRecord) string {
	c := *rec
	c.Seq, c.WrittenAt = 0, time.Time{}
	b, _ := json.Marshal(c)
	return string(b)
}

// pollRecords reads every node record into the registry, and on the leader reconciles the nodes
// whose record changed (all of them when full) and the nodes whose lease expired.
func (r *Reconciler) pollRecords(ctx context.Context, full bool) {
	if r.records == nil {
		return
	}
	records, err := r.records.List(ctx)
	if err != nil {
		slog.Default().Warn("Could not read the node records", "error", err)
		return
	}
	present := r.registerRecords(records)
	act, lost, settled := r.termViews(present, full)
	if !r.leading() {
		return
	}
	acted := map[string]*nodestate.NodeRecord{}
	for i := range act {
		acted[act[i].NodeID] = &act[i]
		r.reconcileNode(ctx, &act[i])
	}
	r.sweepTombstones(present, acted, settled)
	r.replaceExpired(ctx, present, lost, settled)
	r.settleStoppingGuilds(ctx, settled)
	r.rebuildUsedCapacity()
}

// registerRecords puts every record read in the registry and keeps it as the node's latest; a node
// with no record leaves the registry, unless it is this server's built-in node.
func (r *Reconciler) registerRecords(records []nodestate.NodeRecord) map[string]*nodestate.NodeRecord {
	present := map[string]*nodestate.NodeRecord{}
	latest := map[string]nodestate.NodeRecord{}
	for i := range records {
		rec := &records[i]
		present[rec.NodeID] = rec
		latest[rec.NodeID] = *rec
		telemetry.SetNodeInventorySize(rec.NodeID, len(rec.Running))
		if r.registry != nil {
			r.registry.RegisterWithCapabilities(rec.NodeID, ResourceCapacity{
				CPUs: rec.Capacity.CPUs, Memory: rec.Capacity.Memory, GPUs: rec.Capacity.GPUs,
			}, rec.ReadyDependencyProfiles, rec.Capabilities)
		}
	}
	if r.registry != nil {
		for _, nodeID := range r.registry.NodeIDs() {
			if present[nodeID] == nil && !r.isBuiltInNode(nodeID) {
				r.registry.Deregister(nodeID)
			}
		}
	}
	r.inv.mu.Lock()
	r.inv.latest = latest
	r.inv.mu.Unlock()
	return present
}

// termViews updates the term's views with the records read. It returns the records to act on
// (changed, or all when full, and fresh in this term or read after a lease's TTL from its start),
// the nodes whose record is gone, and whether a lease's TTL has passed since the term started.
func (r *Reconciler) termViews(present map[string]*nodestate.NodeRecord, full bool) ([]nodestate.NodeRecord, []string, bool) {
	now := time.Now()
	r.inv.mu.Lock()
	defer r.inv.mu.Unlock()
	if r.inv.views == nil {
		r.inv.views = map[string]*nodeView{}
		r.inv.termStart = now
	}
	var changed []*nodeView
	for nodeID, rec := range present {
		view := r.inv.views[nodeID]
		content := recordContent(rec)
		if view == nil {
			view = &nodeView{record: rec, content: content, termSeq: rec.Seq}
			r.inv.views[nodeID] = view
			changed = append(changed, view)
			continue
		}
		if rec.Incarnation != view.record.Incarnation || rec.Seq > view.termSeq {
			view.fresh = true
		}
		if content != view.content || full {
			changed = append(changed, view)
		}
		view.record, view.content = rec, content
	}
	settled := now.Sub(r.inv.termStart) >= nodestate.LeaseTTL
	var lost []string
	for nodeID := range r.inv.views {
		if present[nodeID] == nil {
			lost = append(lost, nodeID)
			delete(r.inv.views, nodeID)
		}
	}
	act := make([]nodestate.NodeRecord, 0, len(changed))
	for _, view := range changed {
		if view.fresh || settled {
			act = append(act, *view.record)
		}
	}
	return act, lost, settled
}

// replaceExpired re-places the launches in flight on nodes whose lease expired: a node with
// placements and no record. Without a record seen this term, the leader waits a lease's TTL from
// its takeover before judging.
func (r *Reconciler) replaceExpired(ctx context.Context, present map[string]*nodestate.NodeRecord, lost []string, settled bool) {
	expired := map[string]bool{}
	for _, nodeID := range lost {
		expired[nodeID] = true
	}
	if settled {
		for _, p := range r.placementMap.InFlight() {
			if p.NodeID != "" && present[p.NodeID] == nil {
				expired[p.NodeID] = true
			}
		}
	}
	var gone []AgentPlacement
	for nodeID := range expired {
		if r.isBuiltInNode(nodeID) {
			continue // its liveness is this server's
		}
		telemetry.AddNodeLeaseExpired(nodeID)
		for _, p := range r.placementMap.AgentsOnNode(nodeID) {
			if inFlight(p.State) {
				gone = append(gone, p)
			}
		}
	}
	r.replaceLost(ctx, gone, "the node's lease expired")
}

// listedEntry finds the placement's launch and generation in the latest records.
func (r *Reconciler) listedEntry(p AgentPlacement) (nodestate.RunningLaunch, string, bool) {
	r.inv.mu.Lock()
	defer r.inv.mu.Unlock()
	for nodeID, rec := range r.inv.latest {
		for _, e := range rec.Running {
			if e.GuildID == p.GuildID && e.AgentID == p.AgentID && e.LaunchID == p.LaunchID && e.Generation == p.Generation {
				return e, nodeID, true
			}
		}
	}
	return nodestate.RunningLaunch{}, "", false
}

// rebuildUsedCapacity sets each node's used capacity from the live placements and reservations,
// so admission never reads an empty or drifting count after a takeover.
func (r *Reconciler) rebuildUsedCapacity() {
	if r.registry == nil {
		return
	}
	used := map[string]ResourceCapacity{}
	add := func(nodeID string, c ResourceCapacity) {
		u := used[nodeID]
		u.CPUs, u.Memory, u.GPUs = u.CPUs+c.CPUs, u.Memory+c.Memory, u.GPUs+c.GPUs
		used[nodeID] = u
	}
	for _, p := range r.placementMap.InFlight() {
		var req protocol.SpawnRequest
		if json.Unmarshal(p.Payload, &req) == nil {
			add(p.NodeID, RequestedCapacity(req.AgentSpec))
		}
	}
	for _, reserved := range r.preparedMap.all() {
		add(reserved.NodeID, reserved.Capacity)
	}
	r.registry.SetUsedCapacity(used)
}

type launchRef struct {
	guildID, agentID, launchID string
	generation                 int64
}

// reconcileNode applies the table's rows to one node's record. Refusals are settled first, so an
// adopted launch is never judged against the refused generation it replaces (row 5).
func (r *Reconciler) reconcileNode(ctx context.Context, rec *nodestate.NodeRecord) {
	for _, f := range rec.Refused {
		p, ok := r.placementMap.Find(f.GuildID, f.AgentID)
		if ok && p.NodeID == rec.NodeID && p.State == SpawnDispatched && p.LaunchID == f.LaunchID && p.Generation == f.Generation {
			r.settleRefusal(ctx, rec, p, f)
		}
	}
	listed := map[launchRef]bool{}
	var lost []AgentPlacement
	for _, e := range rec.Running {
		listed[launchRef{e.GuildID, e.AgentID, e.LaunchID, e.Generation}] = true
		if l, ok := r.reconcileEntry(ctx, rec, e); ok {
			lost = append(lost, l)
		}
	}
	refused := map[launchRef]bool{}
	for _, f := range rec.Refused {
		refused[launchRef{f.GuildID, f.AgentID, f.LaunchID, f.Generation}] = true
	}
	for _, p := range r.placementMap.AgentsOnNode(rec.NodeID) {
		ref := launchRef{p.GuildID, p.AgentID, p.LaunchID, p.Generation}
		if listed[ref] || refused[ref] || !inFlight(p.State) {
			continue
		}
		switch {
		case p.NodeIncarnation != "" && p.NodeIncarnation != rec.Incarnation:
			// Row 1: the node restarted and its new incarnation doesn't list the launch.
			lost = append(lost, p)
		case p.State == SpawnDispatched && p.NodeIncarnation == rec.Incarnation && p.NodeEpoch < rec.Epoch:
			// Row 16a: sent under an older epoch, which the node drops; resent at once with the
			// record's stamp, the same generation, and no attempt counted.
			_, _ = r.dispatch(ctx, p, rec.NodeID, false, SpawnDispatched)
		case p.State == SpawnRunning:
			// Row 18: a running launch the node no longer lists crashed.
			r.failLaunch(ctx, p, launchevents.ReasonCrashed, fmt.Sprintf("node %s no longer runs the agent", rec.NodeID))
		}
		// Rows 16 and 17: the dispatch and launch timeouts decide.
	}
	r.replaceLost(ctx, lost, fmt.Sprintf("node %s lost the launch", rec.NodeID))
}

// settleRefusal settles a dispatched launch the node refused because it runs another launch of
// the agent. With no stop of the running launch pending, it is adopted (row 3); with one pending,
// the placement stays dispatched (row 4) and is resent with the same generation once the node's
// inventory omits the old launch.
func (r *Reconciler) settleRefusal(ctx context.Context, rec *nodestate.NodeRecord, p AgentPlacement, f nodestate.RefusedLaunch) {
	var running *nodestate.RunningLaunch
	for i := range rec.Running {
		e := rec.Running[i]
		if e.GuildID == f.GuildID && e.AgentID == f.AgentID && e.LaunchID == f.RunningLaunchID && e.Generation == f.RunningGeneration {
			running = &e
			break
		}
	}
	if running == nil {
		// Row 4, settled: the old launch is gone.
		_, _ = r.dispatch(ctx, p, rec.NodeID, false, SpawnDispatched)
		return
	}
	if _, stopping := r.placementMap.FindTombstone(running.GuildID, running.AgentID, running.LaunchID); stopping {
		return // row 4
	}
	if running.State == nodestate.StateFenced || running.State == nodestate.StateFailed {
		return // the old launch is stopped by rows 5 and 10; the refused one waits for it to go
	}
	r.adoptRefused(ctx, rec, p, *running)
}

// reconcileEntry applies the rows for one inventory entry. It returns a placement to re-place as
// node_lost (row 2).
func (r *Reconciler) reconcileEntry(ctx context.Context, rec *nodestate.NodeRecord, e nodestate.RunningLaunch) (AgentPlacement, bool) {
	stop := func(why string) { r.sendStop(ctx, rec.NodeID, e.GuildID, e.AgentID, e.LaunchID, e.Generation, why) }
	// Row 7: a stopped launch still listed is stopped again, on every reconcile while it is listed.
	if _, stopped := r.placementMap.FindTombstone(e.GuildID, e.AgentID, e.LaunchID); stopped {
		stop("the launch was stopped")
		return AgentPlacement{}, false
	}
	p, ok := r.placementMap.Find(e.GuildID, e.AgentID)
	if !ok {
		// Rows 19 and 20.
		if e.State != nodestate.StateFenced && e.State != nodestate.StateFailed && r.adoptable(e) {
			r.adoptUnplaced(ctx, rec, e)
		} else {
			stop("no placement holds the launch")
		}
		return AgentPlacement{}, false
	}
	// Row 5: a higher generation exists for the agent.
	if p.Generation > e.Generation {
		stop(fmt.Sprintf("generation %d replaced it", p.Generation))
		return AgentPlacement{}, false
	}
	if p.LaunchID != e.LaunchID || p.Generation != e.Generation {
		return AgentPlacement{}, false
	}
	// Row 6: the same launch on a node other than the placement's.
	if p.NodeID != rec.NodeID {
		stop(fmt.Sprintf("the launch is placed on node %s", p.NodeID))
		return AgentPlacement{}, false
	}
	return r.reconcilePlacedEntry(ctx, rec, e, p, stop)
}

// reconcilePlacedEntry applies rows 2 and 9 to 15 to an entry of the placement's own launch and
// generation, on the placement's node.
func (r *Reconciler) reconcilePlacedEntry(ctx context.Context, rec *nodestate.NodeRecord, e nodestate.RunningLaunch, p AgentPlacement, stop func(string)) (AgentPlacement, bool) {
	silent := launchevents.IsSilence(launchevents.Reason(p.LastReason))
	switch {
	case e.State == nodestate.StateFenced:
		stop("the node fenced the launch")
		// Row 2.
		if inFlight(p.State) {
			return p, true
		}
	case p.State == SpawnFailed && !silent:
		// Row 9: a launch failed from an observation stays failed.
		stop("the launch failed")
	case e.State == nodestate.StateFailed:
		// Row 10: an observed failure with the listed reason.
		stop("the launch failed on its node")
		r.applyListedFailure(ctx, rec, e, p, silent)
	case p.State == SpawnRetryWait && silent, p.State == SpawnFailed && silent:
		// Row 14: a failure from silence withdrawn by evidence.
		r.recover(ctx, p, rec)
	case p.State == SpawnRetryWait:
		// Row 15: the retry decides.
	case p.State == SpawnAccepted || p.State == SpawnDispatched || p.State == SpawnAcknowledged:
		r.markListed(rec, e, p)
	case p.State == SpawnRunning:
		// Row 13: stays running; the record's incarnation and epoch are kept.
		if p.NodeIncarnation != rec.Incarnation || p.NodeEpoch != rec.Epoch {
			_ = r.placementMap.MarkRunningOn(p.GuildID, p.AgentID, p.LaunchID, rec.Incarnation, rec.Epoch)
		}
	}
	return AgentPlacement{}, false
}

// applyListedFailure retries or fails a launch its node lists failed (row 10). A node that
// classifies failures lists the cause, its verdict, the message and the fingerprint, and the
// failure is judged by the same rule as a failed status; an older node's listing has only the
// reason, which decides as before.
func (r *Reconciler) applyListedFailure(ctx context.Context, rec *nodestate.NodeRecord, e nodestate.RunningLaunch, p AgentPlacement, silent bool) {
	reason := launchevents.ReasonInternalError
	if e.Reason != "" {
		reason = launchevents.MapLegacyReason(e.Reason)
	}
	if p.State == SpawnFailed || p.State == SpawnRetryWait && !silent {
		return
	}
	message := e.Message
	if message == "" {
		message = fmt.Sprintf("agent launch failed on node %s (%s)", rec.NodeID, reason)
	}
	f := launchFailure{Reason: reason, Message: message}
	if slices.Contains(rec.Capabilities, protocol.LaunchCausesCapability) {
		f.Cause, f.Fingerprint = launchevents.ReadCause(e.Cause), e.Fingerprint
	}
	r.applyObservedFailure(ctx, p, f, e.Terminal, rec.NodeID, time.Now())
}

// markListed moves a placement not yet running as its node lists it: running (row 11), or
// acknowledged (row 12), where only preparing renews the acknowledgement, for at most MaxPrepare
// from when this leader first saw it preparing, on its own clock.
func (r *Reconciler) markListed(rec *nodestate.NodeRecord, e nodestate.RunningLaunch, p AgentPlacement) {
	switch e.State {
	case nodestate.StateRunning, nodestate.StateRestarting:
		_ = r.placementMap.MarkRunningOn(p.GuildID, p.AgentID, p.LaunchID, rec.Incarnation, rec.Epoch)
	case nodestate.StatePreparing, nodestate.StateStarting:
		preparing := e.State == nodestate.StatePreparing
		switch {
		case p.State != SpawnAcknowledged:
			_ = r.placementMap.MarkAcknowledgedOn(p.GuildID, p.AgentID, p.LaunchID, rec.Incarnation, rec.Epoch, preparing)
		case preparing && (p.PreparingSince.IsZero() || time.Since(p.PreparingSince) < MaxPrepare):
			r.placementMap.TouchAck(p.GuildID, p.AgentID, p.LaunchID)
		}
	}
}

// adoptable reports whether a launch no placement knows belongs to a live guild's agent (row 19).
func (r *Reconciler) adoptable(e nodestate.RunningLaunch) bool {
	guilds, ok := r.guildStore.(AdoptionGuilds)
	return ok && agentWanted(guilds, e.GuildID, e.AgentID)
}

// agentWanted reports whether the agent belongs to a guild that is neither stopping nor stopped,
// and is not deleted.
func agentWanted(guilds AdoptionGuilds, guildID, agentID string) bool {
	wanted, known := agentWantedKnown(guilds, guildID, agentID)
	return known && wanted
}

// agentWantedKnown is agentWanted, with known false when the store could not be read: a guild or
// agent it reports missing is known unwanted.
func agentWantedKnown(guilds AdoptionGuilds, guildID, agentID string) (wanted, known bool) {
	g, err := guilds.GetGuild(guildID)
	switch {
	case errors.Is(err, store.ErrNotFound) || (err == nil && g == nil):
		return false, true
	case err != nil:
		return false, false
	case g.Status == store.GuildStatusStopping || g.Status == store.GuildStatusStopped:
		return false, true
	case isGuildManager(guildID, agentID):
		return true, true
	}
	agent, err := guilds.GetAgent(guildID, agentID)
	switch {
	case errors.Is(err, store.ErrNotFound) || (err == nil && agent == nil):
		return false, true
	case err != nil:
		return false, false
	}
	return agent.Status != store.AgentStatusDeleted, true
}

// endedByStop ends a placement whose guild is stopping or stopped, or whose agent is deleted,
// instead of retrying, resending, re-placing or dispatching it: the launch is tombstoned and its
// node told to stop, as a stop from intake does (agent-state-authority.md, "A stopped guild's
// launches are ended, never placed again"). It reports whether the placement was ended. A store
// that can't be read leaves the placement as it is.
func (r *Reconciler) endedByStop(ctx context.Context, p AgentPlacement) bool {
	guilds, ok := r.guildStore.(AdoptionGuilds)
	if !ok {
		return false
	}
	if wanted, known := agentWantedKnown(guilds, p.GuildID, p.AgentID); wanted || !known {
		return false
	}
	slog.Default().Info("A launch of a stopped guild or deleted agent is ended, not placed again",
		"guild", p.GuildID, "agent", p.AgentID, "launch_id", p.LaunchID, "generation", p.Generation)
	if err := r.ApplyStop(ctx, &protocol.StopRequest{
		RequestID: launchevents.NewLaunchID(), GuildID: p.GuildID, AgentID: p.AgentID, LaunchID: p.LaunchID,
	}); err != nil {
		slog.Default().Warn("Could not end a launch of a stopped guild", "guild", p.GuildID, "agent", p.AgentID, "error", err)
	}
	return true
}

// minimalSpawn is the payload an adopted launch is re-placed with: intake rebuilds the rest from
// the database (agent-state-authority.md, "Adoption needs no stored payload").
func minimalSpawn(orgID, guildID, agentID, launchID string, generation int64) []byte {
	b, _ := json.Marshal(map[string]any{
		"organization_id": orgID, "guild_id": guildID, "agent_spec": map[string]any{"id": agentID},
		"launch_id": launchID, "generation": generation,
	})
	return b
}

func placementStateOf(e nodestate.RunningLaunch) SpawnState {
	if e.State == nodestate.StateRunning || e.State == nodestate.StateRestarting {
		return SpawnRunning
	}
	return SpawnAcknowledged
}

// adoptUnplaced adopts a launch of a live guild's agent that no placement holds (row 19).
func (r *Reconciler) adoptUnplaced(ctx context.Context, rec *nodestate.NodeRecord, e nodestate.RunningLaunch) {
	orgID := ""
	if guilds, ok := r.guildStore.(AdoptionGuilds); ok {
		if g, err := guilds.GetGuild(e.GuildID); err == nil && g != nil {
			orgID = g.OrganizationID
		}
	}
	if !r.raiseGeneration(e.GuildID, e.AgentID, e.Generation) {
		return
	}
	now := time.Now()
	if err := r.placementMap.Put(AgentPlacement{
		GuildID: e.GuildID, AgentID: e.AgentID, NodeID: rec.NodeID, NodeIncarnation: rec.Incarnation, NodeEpoch: rec.Epoch,
		State: placementStateOf(e), AcceptedAt: now, DispatchedAt: now, AckedAt: now, PlacedAt: now,
		LaunchID: e.LaunchID, Generation: e.Generation,
		Payload: minimalSpawn(orgID, e.GuildID, e.AgentID, e.LaunchID, e.Generation),
	}); err != nil {
		return
	}
	slog.Default().Info("Adopted a launch no placement held", "guild", e.GuildID, "agent", e.AgentID,
		"launch_id", e.LaunchID, "generation", e.Generation, "node", rec.NodeID)
	r.adopted(ctx, e.GuildID, e.AgentID, e.LaunchID, e.Generation, "")
}

// adoptRefused adopts the launch a node runs instead of the dispatched one (row 3). The refused
// generation is retired: the placement no longer holds it, so it is never dispatched again and
// never counts as higher.
func (r *Reconciler) adoptRefused(ctx context.Context, rec *nodestate.NodeRecord, p AgentPlacement, running nodestate.RunningLaunch) {
	if !r.raiseGeneration(p.GuildID, p.AgentID, running.Generation) {
		return
	}
	entry := p
	entry.LaunchID, entry.Generation = running.LaunchID, running.Generation
	entry.Payload = withLaunch(withGeneration(p.Payload, running.Generation), running.LaunchID)
	entry.State, entry.AckedAt = placementStateOf(running), time.Now()
	entry.NodeIncarnation, entry.NodeEpoch = rec.Incarnation, rec.Epoch
	if err := r.placementMap.Put(entry); err != nil {
		return
	}
	slog.Default().Info("Adopted the launch the node runs", "guild", p.GuildID, "agent", p.AgentID,
		"launch_id", running.LaunchID, "generation", running.Generation, "replaced_launch_id", p.LaunchID)
	r.adopted(ctx, p.GuildID, p.AgentID, running.LaunchID, running.Generation, p.LaunchID)
}

func (r *Reconciler) raiseGeneration(guildID, agentID string, generation int64) bool {
	if r.generations == nil {
		return true
	}
	if err := r.generations.RaiseAgentGeneration(guildID, agentID, generation); err != nil {
		slog.Default().Warn("Could not raise the agent's generation counter", "guild", guildID, "agent", agentID, "error", err)
		return false
	}
	return true
}

// adopted follows an adoption's write: the adopted event, and, for a guild manager, the guild
// error recorded for the adopted or the replaced launch is cleared.
func (r *Reconciler) adopted(ctx context.Context, guildID, agentID, launchID string, generation int64, replaced string) {
	telemetry.AddLaunchAdoption()
	r.publish(ctx, adoptedEvent(guildID, agentID, launchID, generation, replaced))
	if isGuildManager(guildID, agentID) {
		r.clearGuildError(guildID, agentID, launchID)
		if replaced != "" {
			r.clearGuildError(guildID, agentID, replaced)
		}
	}
}

// adoptedEvent tells the manager the agent runs under launchID, replacing the launch it names.
func adoptedEvent(guildID, agentID, launchID string, generation int64, replaced string) launchevents.Event {
	event := launchevents.Progress(guildID, agentID, launchID, launchevents.PhaseAdopted, "the agent runs under this launch")
	event.Detail["generation"] = generation
	if replaced != "" {
		event.Detail["replaced_launch_id"] = replaced
	}
	return event
}

func (r *Reconciler) clearGuildError(guildID, managerID, launchID string) {
	clearer, ok := r.guildStore.(GuildErrorClearer)
	if !ok {
		return
	}
	if _, err := clearer.ClearGuildLaunchError(guildID, managerID, launchID); err != nil {
		slog.Default().Warn("Could not clear the guild's launch error", "guild", guildID, "launch_id", launchID, "error", err)
	}
}

// recover puts a launch failed from silence back to running, as its node lists it (row 14).
func (r *Reconciler) recover(ctx context.Context, p AgentPlacement, rec *nodestate.NodeRecord) {
	if err := r.placementMap.Recover(p.GuildID, p.AgentID, p.LaunchID, p.Generation, rec.Incarnation, rec.Epoch); err != nil {
		return
	}
	slog.Default().Info("A launch failed from silence is running; the failure is withdrawn",
		"guild", p.GuildID, "agent", p.AgentID, "launch_id", p.LaunchID, "reason", p.LastReason)
	telemetry.AddLaunchWithdrawal(p.LastReason)
	event := launchevents.Progress(p.GuildID, p.AgentID, p.LaunchID, launchevents.PhaseRecovered,
		fmt.Sprintf("the launch is running on node %s; the %s failure is withdrawn", rec.NodeID, p.LastReason))
	event.Detail["withdrawn_reason"] = p.LastReason
	r.publish(ctx, event)
	if isGuildManager(p.GuildID, p.AgentID) {
		r.clearGuildError(p.GuildID, p.AgentID, p.LaunchID)
	}
}

// replaceLost puts launches whose node lost them back to accepted as failures from silence
// (node_lost), each with a new generation; reconcileAccepted paces their dispatches.
func (r *Reconciler) replaceLost(ctx context.Context, lost []AgentPlacement, message string) {
	for _, p := range lost {
		from := p.DispatchedAt
		if from.IsZero() {
			from = time.Now()
		}
		r.retryOrFailFrom(ctx, p, launchevents.ReasonNodeLost, message, from)
	}
}

// sendStop tells a node to stop one launch, of that generation or lower.
func (r *Reconciler) sendStop(ctx context.Context, nodeID, guildID, agentID, launchID string, generation int64, why string) {
	r.pushStop(ctx, nodeID, protocol.StopRequest{
		RequestID: launchevents.NewLaunchID(), GuildID: guildID, AgentID: agentID,
		LaunchID: launchID, Generation: generation,
	}, why, true)
}

// pushStop sends a stop carrying the leader token, while this replica still decides. resent says
// whether the stop repeats one sent before (row 7) or is the first.
func (r *Reconciler) pushStop(ctx context.Context, nodeID string, req protocol.StopRequest, why string, resent bool) {
	payload, _ := json.Marshal(req)
	if err := r.push(ctx, nodeID, "stop", payload, protocol.CommandStamp{}); err != nil {
		slog.Default().Warn("Could not send a stop", "node", nodeID, "guild", req.GuildID, "agent", req.AgentID, "error", err)
		return
	}
	telemetry.AddLaunchStop(resent)
	slog.Default().Info("Told the node to stop a launch", "node", nodeID, "guild", req.GuildID, "agent", req.AgentID,
		"launch_id", req.LaunchID, "generation", req.Generation, "why", why)
}

// ApplyStop applies a stop taken from intake (agent-state-authority.md, "Stopping tombstones"):
// the agent's placement becomes a stopping tombstone, or, with no placement, every inventory
// listing of the agent does, so no later reconcile adopts it. The stop is sent to each node once
// its tombstone is written, naming the launch and generation; a refused write returns an error,
// and intake redelivers the stop. A stop naming a launch tombstones only that launch; one naming
// none tombstones the placement accepted before it, never one accepted after it.
func (r *Reconciler) ApplyStop(ctx context.Context, req *protocol.StopRequest) error {
	tomb, ok, err := r.placementMap.Tombstone(req.GuildID, req.AgentID, req.LaunchID)
	if err != nil {
		return fmt.Errorf("tombstone the placement: %w", err)
	}
	if ok {
		if tomb.NodeID == "" {
			// Never dispatched: no node runs it.
			return r.placementMap.RemoveTombstone(tomb.GuildID, tomb.AgentID, tomb.LaunchID)
		}
		stop := *req
		stop.LaunchID, stop.Generation = tomb.LaunchID, tomb.Generation
		r.pushStop(ctx, tomb.NodeID, stop, "stopped", false)
		return nil
	}
	listings := r.listingsOf(req.GuildID, req.AgentID, req.LaunchID)
	if len(listings) == 0 {
		slog.Default().Info("A stop found no placement and no listing", "guild", req.GuildID, "agent", req.AgentID,
			"launch_id", req.LaunchID)
		return nil
	}
	for _, l := range listings {
		if err := r.placementMap.AddTombstone(AgentPlacement{
			GuildID: req.GuildID, AgentID: req.AgentID, NodeID: l.nodeID, LaunchID: l.launchID, Generation: l.generation,
		}); err != nil {
			return fmt.Errorf("tombstone a listed launch: %w", err)
		}
	}
	for _, l := range listings {
		stop := *req
		stop.LaunchID, stop.Generation = l.launchID, l.generation
		r.pushStop(ctx, l.nodeID, stop, "stopped with no placement", false)
	}
	return nil
}

type listing struct {
	nodeID, launchID string
	generation       int64
}

// listingsOf lists the agent's launches in the latest node records, of one launch when named.
func (r *Reconciler) listingsOf(guildID, agentID, launchID string) []listing {
	r.inv.mu.Lock()
	defer r.inv.mu.Unlock()
	var out []listing
	for nodeID, rec := range r.inv.latest {
		for _, e := range rec.Running {
			if e.GuildID == guildID && e.AgentID == agentID && (launchID == "" || e.LaunchID == launchID) {
				out = append(out, listing{nodeID, e.LaunchID, e.Generation})
			}
		}
	}
	return out
}

// sweepTombstones removes the tombstones no inventory lists (row 8): the node's record, read in
// this term, omits the launch, or the node's lease expired.
func (r *Reconciler) sweepTombstones(present, acted map[string]*nodestate.NodeRecord, settled bool) {
	for _, t := range r.placementMap.Tombstones() {
		remove := false
		switch rec := present[t.NodeID]; {
		case t.NodeID == "":
			remove = true
		case rec == nil:
			remove = settled
		case acted[t.NodeID] != nil:
			remove = true
			for _, e := range rec.Running {
				if e.GuildID == t.GuildID && e.AgentID == t.AgentID && e.LaunchID == t.LaunchID {
					remove = false
					break
				}
			}
		}
		if remove {
			if err := r.placementMap.RemoveTombstone(t.GuildID, t.AgentID, t.LaunchID); err != nil {
				slog.Default().Warn("Could not remove a tombstone", "guild", t.GuildID, "agent", t.AgentID, "error", err)
			}
		}
	}
}

// StoppingGuilds lists the guilds being stopped and records one stopped, under the leader's token.
type StoppingGuilds interface {
	ListStoppingGuildIDs() ([]string, error)
	MarkGuildStopped(guildID string) (applied bool, err error)
}

// settleStoppingGuilds ends what a stopping guild's manager left once the guild has been stopping
// for StopBackstop (agent-state-authority.md, "A stop the manager doesn't carry out is carried out
// by the leader"), and, once the term has settled, as tombstone removal waits for, records stopped
// each stopping guild of which nothing remains: no live placement, no tombstone, no launch any
// record lists ("The leader records a stopping guild stopped once nothing of it remains").
func (r *Reconciler) settleStoppingGuilds(ctx context.Context, settled bool) {
	guilds, ok := r.guildStore.(StoppingGuilds)
	if !ok {
		return
	}
	ids, err := guilds.ListStoppingGuildIDs()
	if err != nil {
		slog.Default().Warn("Could not list the guilds being stopped", "error", err)
		return
	}
	r.forgetStoppedGuilds(ids)
	for _, guildID := range ids {
		r.endWhatTheManagerLeft(ctx, guildID)
		if !settled || r.guildRemains(guildID) {
			continue
		}
		applied, err := guilds.MarkGuildStopped(guildID)
		if err != nil {
			slog.Default().Warn("Could not record a guild stopped", "guild", guildID, "error", err)
			continue
		}
		if applied {
			slog.Default().Info("Recorded the guild stopped: nothing of it remains", "guild", guildID)
		}
	}
}

// guildRemains reports whether a live placement, a tombstone or a listed launch of the guild is left.
func (r *Reconciler) guildRemains(guildID string) bool {
	if len(r.placementMap.matching(func(e AgentPlacement) bool {
		return e.GuildID == guildID && e.State != SpawnFailed
	})) > 0 {
		return true
	}
	for _, t := range r.placementMap.Tombstones() {
		if t.GuildID == guildID {
			return true
		}
	}
	r.inv.mu.Lock()
	defer r.inv.mu.Unlock()
	for _, rec := range r.inv.latest {
		for _, e := range rec.Running {
			if e.GuildID == guildID {
				return true
			}
		}
	}
	return false
}

// forgetStoppedGuilds keeps the first sight of the guilds still stopping only.
func (r *Reconciler) forgetStoppedGuilds(stopping []string) {
	still := make(map[string]bool, len(stopping))
	for _, id := range stopping {
		still[id] = true
	}
	r.inv.mu.Lock()
	defer r.inv.mu.Unlock()
	for id := range r.inv.stoppingSeen {
		if !still[id] {
			delete(r.inv.stoppingSeen, id)
		}
	}
}

// endWhatTheManagerLeft ends every live launch of a guild stopping for StopBackstop or longer: each
// placement is tombstoned and stopped, and each listed launch no placement holds is tombstoned and
// stopped, as ApplyStop does for a stop from intake.
func (r *Reconciler) endWhatTheManagerLeft(ctx context.Context, guildID string) {
	now := time.Now()
	r.inv.mu.Lock()
	if r.inv.stoppingSeen == nil {
		r.inv.stoppingSeen = map[string]time.Time{}
	}
	seen, ok := r.inv.stoppingSeen[guildID]
	if !ok {
		seen = now
		r.inv.stoppingSeen[guildID] = now
	}
	listed := map[string]map[string]bool{} // agent -> launch ids listed
	for _, rec := range r.inv.latest {
		for _, e := range rec.Running {
			if e.GuildID == guildID {
				if listed[e.AgentID] == nil {
					listed[e.AgentID] = map[string]bool{}
				}
				listed[e.AgentID][e.LaunchID] = true
			}
		}
	}
	r.inv.mu.Unlock()
	if now.Sub(seen) < r.config.StopBackstop {
		return
	}
	stops := map[string]map[string]bool{}
	for _, p := range r.placementMap.matching(func(e AgentPlacement) bool {
		return e.GuildID == guildID && e.State != SpawnFailed
	}) {
		if stops[p.AgentID] == nil {
			stops[p.AgentID] = map[string]bool{}
		}
		stops[p.AgentID][p.LaunchID] = true
	}
	for agentID, launches := range listed {
		for launchID := range launches {
			if _, held := r.placementMap.FindTombstone(guildID, agentID, launchID); held {
				continue // already being stopped
			}
			if stops[agentID] == nil {
				stops[agentID] = map[string]bool{}
			}
			stops[agentID][launchID] = true
		}
	}
	for agentID, launches := range stops {
		for launchID := range launches {
			slog.Default().Info("The guild's stop was not carried out by its manager; ending the launch",
				"guild", guildID, "agent", agentID, "launch_id", launchID, "stopping_for", now.Sub(seen).Round(time.Second))
			if err := r.ApplyStop(ctx, &protocol.StopRequest{
				RequestID: launchevents.NewLaunchID(), GuildID: guildID, AgentID: agentID, LaunchID: launchID,
			}); err != nil {
				slog.Default().Warn("Could not end a launch of a stopping guild", "guild", guildID, "agent", agentID, "error", err)
			}
		}
	}
}
