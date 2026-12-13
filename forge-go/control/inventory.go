package control

import (
	"context"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/nodestate"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

// NodeLease is the node's lease as the handler checks it before it takes a spawn or a prepare
// command (agent-state-authority.md, "A spawn sent before a fence or restart never starts").
// nodestate.Lease implements it.
type NodeLease interface {
	// Incarnation is fresh at every node start.
	Incarnation() string
	// Holding reports the node's epoch and whether it holds its lease now.
	Holding() (epoch int64, held bool)
	// AtCap reports whether the node's record reached the inventory cap.
	AtCap() bool
}

// launchKey names one launch of an agent.
type launchKey struct {
	guildID, agentID, launchID string
	generation                 int64
}

func keyOf(req *protocol.SpawnRequest) launchKey {
	return launchKey{req.GuildID, req.AgentSpec.ID, req.LaunchID, req.Generation}
}

// preparingLaunch is a launch the handler accepted that no supervisor holds yet.
type preparingLaunch struct {
	orgID  string // its supervisors are the organization's, so are its duplicates
	state  string
	since  time.Time
	cancel context.CancelFunc
}

// failedLaunch is a launch that failed in the handler, before any supervisor held it.
type failedLaunch struct {
	reason string
	since  time.Time
	// cause, terminal, message and fingerprint are listed with the failure, for the leader's
	// verdict (launch-verdicts-and-agent-status.md, "Failure verdicts").
	cause       launchevents.Cause
	terminal    bool
	message     string
	fingerprint string
}

// nodeInventory is the handler's own part of the node's inventory: launches still preparing,
// launches that failed in the handler, and launches it refused (agent-state-authority.md, "Where
// the inventory comes from"). Its lock is the one Fence takes, under which a spawn is checked
// against the lease and enters the preparing set.
type nodeInventory struct {
	mu        sync.Mutex
	preparing map[launchKey]*preparingLaunch
	failed    map[launchKey]failedLaunch
	refused   map[launchKey]nodestate.RefusedLaunch
	// launched holds the context each launched agent runs under (its supervisor's bridges among
	// what uses it), by organization and agent, ended once the agent is stopped or fenced.
	launched map[string]context.CancelFunc
	// prepares holds the prepare commands in flight, by request, abandoned by a fence.
	prepares map[string]context.CancelFunc
	// token is the highest leader token the node has seen.
	token int64
}

func (n *nodeInventory) init() {
	if n.preparing == nil {
		n.preparing = map[launchKey]*preparingLaunch{}
		n.failed = map[launchKey]failedLaunch{}
		n.refused = map[launchKey]nodestate.RefusedLaunch{}
		n.launched = map[string]context.CancelFunc{}
		n.prepares = map[string]context.CancelFunc{}
	}
}

func agentKey(guildID, agentID string) string { return guildID + ":" + agentID }

// tokenCurrentLocked reports whether a command's leader token is not below the highest the node
// has seen, and raises that one. A command with no token (an older leader, or a log request) is
// current.
func (n *nodeInventory) tokenCurrentLocked(stamp *protocol.CommandStamp) bool {
	if stamp == nil || stamp.Token == 0 {
		return true
	}
	if stamp.Token < n.token {
		return false
	}
	n.token = stamp.Token
	return true
}

// commandCurrent reports whether a command comes from the current leader, as far as the node has
// seen; stops are checked by token only.
func (h *ControlQueueHandler) commandCurrent(stamp *protocol.CommandStamp) bool {
	h.inventory.mu.Lock()
	defer h.inventory.mu.Unlock()
	return h.inventory.tokenCurrentLocked(stamp)
}

// leaseVouches reports whether the node may take a stamped spawn or prepare command now: it holds
// its lease, and the stamp names its incarnation and epoch. An unstamped command, from an older
// leader, is taken as before; one with the leader's token and no incarnation is refused. It runs
// under the inventory lock, so a fence can't run between this check and the preparing set.
func (h *ControlQueueHandler) leaseVouches(stamp *protocol.CommandStamp) bool {
	if stamp == nil {
		return true
	}
	if stamp.NodeIncarnation == "" {
		return stamp.Token == 0
	}
	if h.lease == nil {
		return false
	}
	epoch, held := h.lease.Holding()
	return held && stamp.NodeIncarnation == h.lease.Incarnation() && stamp.NodeEpoch == epoch
}

// verdict is what admission decided for a spawn.
type verdict int

const (
	verdictTake              verdict = iota
	verdictDeposed                   // a lower leader token than the node has seen
	verdictStaleEpoch                // sent before the node's fence or restart, or while it holds no lease
	verdictAtCap                     // the node's inventory is at its cap
	verdictPreparing                 // the same launch and generation is preparing here
	verdictRunning                   // a supervisor here holds the same launch and generation
	verdictOvertaken                 // a higher generation of the agent is held or preparing here
	verdictAnotherLaunchRuns         // another launch of the agent is held or preparing here
)

// admission is admission's verdict, with the launch the node already holds for the agent.
type admission struct {
	verdict verdict
	held    supervisor.HeldLaunch
	// stopHeld: a supervisor holds a lower generation of this launch, stopped before this one
	// starts.
	stopHeld bool
	prep     *preparation
}

// admit decides whether the node takes a spawn and, when it does, lists the spawn's launch as
// starting in the same step: the lease check, the dedupe against what the node holds, and the
// listing all happen under the inventory lock that Fence also takes.
func (h *ControlQueueHandler) admit(ctx context.Context, req *protocol.SpawnRequest, orgID string, sup supervisor.AgentSupervisor) admission {
	stamp := stampOf(ctx)
	h.inventory.mu.Lock()
	defer h.inventory.mu.Unlock()
	h.inventory.init()
	if !h.inventory.tokenCurrentLocked(stamp) {
		return admission{verdict: verdictDeposed}
	}
	if !h.leaseVouches(stamp) {
		return admission{verdict: verdictStaleEpoch}
	}
	if h.lease != nil && h.lease.AtCap() {
		return admission{verdict: verdictAtCap}
	}
	key := keyOf(req)
	var stopHeld bool
	for k, p := range h.inventory.preparing {
		if k.guildID != key.guildID || k.agentID != key.agentID || p.orgID != orgID || p.state == nodestate.StateFenced {
			continue
		}
		other := supervisor.HeldLaunch{LaunchID: k.launchID, Generation: k.generation}
		switch {
		case k == key:
			return admission{verdict: verdictPreparing, held: other}
		case k.generation > key.generation:
			return admission{verdict: verdictOvertaken, held: other}
		case k.launchID == key.launchID:
			// A lower generation of this launch, still preparing: it is abandoned.
			p.cancel()
			delete(h.inventory.preparing, k)
		default:
			return admission{verdict: verdictAnotherLaunchRuns, held: other}
		}
	}
	if sup != nil {
		if held, ok := supervisor.ManagedLaunch(sup, req.GuildID, req.AgentSpec.ID); ok {
			switch {
			case held.Generation > req.Generation:
				return admission{verdict: verdictOvertaken, held: held}
			case held.LaunchID == req.LaunchID && held.Generation == req.Generation:
				return admission{verdict: verdictRunning, held: held}
			case held.LaunchID == req.LaunchID:
				stopHeld = true
			default:
				return admission{verdict: verdictAnotherLaunchRuns, held: held}
			}
		}
	}
	launchCtx, cancel := context.WithCancel(ctx)
	p := &preparingLaunch{orgID: orgID, state: nodestate.StateStarting, since: time.Now().UTC(), cancel: cancel}
	h.inventory.preparing[key] = p
	// A refused launch the node now takes (the leader's resend once the launch it ran instead is
	// gone, row 4) is no longer refused: the record never lists one launch as refused and held.
	delete(h.inventory.refused, key)
	return admission{
		verdict: verdictTake, held: supervisor.HeldLaunch{}, stopHeld: stopHeld,
		prep: &preparation{h: h, key: key, listing: p, ctx: launchCtx, cancel: cancel},
	}
}

// preparation is a taken spawn's listing and the context its launch runs under. A stop or fence
// during preparation cancels the context; once a supervisor holds the launch, the context lives
// until the agent's stop or a fence, since what the supervisor started for it runs under it.
type preparation struct {
	h          *ControlQueueHandler
	key        launchKey
	listing    *preparingLaunch
	ctx        context.Context
	cancel     context.CancelFunc
	handedOver bool
}

// handOver ends the listing once a supervisor holds the launch: the launch's context becomes its
// agent's. A launch stopped while it prepared is ended; a fenced one stays listed until its stop.
func (p *preparation) handOver() {
	inv := &p.h.inventory
	inv.mu.Lock()
	defer inv.mu.Unlock()
	p.handedOver = true
	if inv.preparing[p.key] != p.listing || p.listing.state == nodestate.StateFenced {
		p.cancel()
		return
	}
	delete(inv.preparing, p.key)
	agent := p.listing.orgID + "/" + agentKey(p.key.guildID, p.key.agentID)
	if previous, held := inv.launched[agent]; held {
		previous()
	}
	inv.launched[agent] = p.cancel
}

// end ends a launch no supervisor took: its listing goes, unless it failed (listed as failed) or
// was fenced (listed as fenced until its stop), and its context ends. It touches nothing of
// another launch.
func (p *preparation) end() {
	if p.handedOver {
		return
	}
	inv := &p.h.inventory
	inv.mu.Lock()
	if inv.preparing[p.key] == p.listing && p.listing.state != nodestate.StateFenced {
		delete(inv.preparing, p.key)
	}
	inv.mu.Unlock()
	p.cancel()
}

// markPreparing moves the spawn's listing from starting to preparing.
func (h *ControlQueueHandler) markPreparing(req *protocol.SpawnRequest) {
	h.inventory.mu.Lock()
	defer h.inventory.mu.Unlock()
	if p, ok := h.inventory.preparing[keyOf(req)]; ok && p.state == nodestate.StateStarting {
		p.state = nodestate.StatePreparing
	}
}

// markFailed lists a launch that failed in the handler as failed, with its reason, in place of
// its preparing listing, until the node receives a stop of it. A launch a stop already ended, or a
// fence abandoned, keeps that.
func (h *ControlQueueHandler) markFailed(req *protocol.SpawnRequest, failure failedLaunch) {
	key := keyOf(req)
	h.inventory.mu.Lock()
	defer h.inventory.mu.Unlock()
	p, ok := h.inventory.preparing[key]
	if !ok || p.state == nodestate.StateFenced {
		return
	}
	delete(h.inventory.preparing, key)
	failure.since = time.Now().UTC()
	h.inventory.failed[key] = failure
}

// recordRefused lists a launch refused because the node runs the agent under another launch.
func (h *ControlQueueHandler) recordRefused(req *protocol.SpawnRequest, running *supervisor.AlreadyManagedError) {
	h.inventory.mu.Lock()
	defer h.inventory.mu.Unlock()
	h.inventory.init()
	h.inventory.refused[keyOf(req)] = nodestate.RefusedLaunch{
		GuildID: req.GuildID, AgentID: req.AgentSpec.ID, LaunchID: req.LaunchID, Generation: req.Generation,
		RunningLaunchID: running.LaunchID, RunningGeneration: running.Generation,
	}
}

// admitPrepare checks a prepare command as a spawn is checked, and registers it so a fence
// abandons it. It returns the context the preparation runs under and the function that ends it.
func (h *ControlQueueHandler) admitPrepare(ctx context.Context, req *protocol.PrepareRuntimeRequest) (context.Context, func(), verdict) {
	stamp := stampOf(ctx)
	h.inventory.mu.Lock()
	defer h.inventory.mu.Unlock()
	h.inventory.init()
	if !h.inventory.tokenCurrentLocked(stamp) {
		return nil, nil, verdictDeposed
	}
	if !h.leaseVouches(stamp) {
		return nil, nil, verdictStaleEpoch
	}
	prepareCtx, cancel := context.WithCancel(ctx)
	h.inventory.prepares[req.RequestID] = cancel
	return prepareCtx, func() {
		h.inventory.mu.Lock()
		delete(h.inventory.prepares, req.RequestID)
		h.inventory.mu.Unlock()
		cancel()
	}, verdictTake
}

// stopCovers reports whether a stop applies to one launch: an unscoped stop applies to every
// launch of its agent; one naming a generation, to lower generations and to its own launch at
// that generation. Another launch at the same generation is not its to stop.
func stopCovers(req *protocol.StopRequest, launchID string, generation int64) bool {
	if req.Generation <= 0 {
		return true
	}
	if generation != req.Generation {
		return generation < req.Generation
	}
	return req.LaunchID == "" || req.LaunchID == launchID
}

// forgetAgentLaunches ends the handler's listings a stop covers: preparations are canceled and
// dropped, and failures dropped. A refusal is dropped only by a stop of the refused launch (or an
// unscoped stop of its agent). It runs before the supervisor's stop; endAgentContext runs after it.
func (h *ControlQueueHandler) forgetAgentLaunches(req *protocol.StopRequest) {
	h.inventory.mu.Lock()
	defer h.inventory.mu.Unlock()
	for key, p := range h.inventory.preparing {
		if key.guildID == req.GuildID && key.agentID == req.AgentID && stopCovers(req, key.launchID, key.generation) {
			p.cancel()
			delete(h.inventory.preparing, key)
		}
	}
	for key := range h.inventory.failed {
		if key.guildID == req.GuildID && key.agentID == req.AgentID && stopCovers(req, key.launchID, key.generation) {
			delete(h.inventory.failed, key)
		}
	}
	for key := range h.inventory.refused {
		if key.guildID != req.GuildID || key.agentID != req.AgentID {
			continue
		}
		if req.Generation <= 0 && req.LaunchID == "" ||
			key.launchID == req.LaunchID && stopCovers(req, key.launchID, key.generation) {
			delete(h.inventory.refused, key)
		}
	}
}

// stopReaches reports whether a stop covers a launch sup holds for its agent, in any state. A
// supervisor that holds nothing of the agent has nothing to stop; one that can't list its
// launches is stopped, as before generations.
func stopReaches(sup supervisor.AgentSupervisor, req *protocol.StopRequest) bool {
	lister, ok := sup.(supervisor.LaunchLister)
	if !ok {
		return true
	}
	for _, l := range lister.ListManaged() {
		if l.GuildID == req.GuildID && l.AgentID == req.AgentID {
			return stopCovers(req, l.LaunchID, l.Generation)
		}
	}
	return false
}

// endAgentContext ends the context a stopped agent ran under in an organization.
func (h *ControlQueueHandler) endAgentContext(orgID, guildID, agentID string) {
	h.inventory.mu.Lock()
	defer h.inventory.mu.Unlock()
	agent := orgID + "/" + agentKey(guildID, agentID)
	if cancel, ok := h.inventory.launched[agent]; ok {
		cancel()
		delete(h.inventory.launched, agent)
	}
}

// supervisors is every supervisor the node runs launches under.
func (h *ControlQueueHandler) supervisors() []supervisor.AgentSupervisor {
	if h.supFactory == nil {
		if h.sup == nil {
			return nil
		}
		return []supervisor.AgentSupervisor{h.sup}
	}
	h.supMu.RLock()
	defer h.supMu.RUnlock()
	out := make([]supervisor.AgentSupervisor, 0, len(h.supByOrg))
	for _, sup := range h.supByOrg {
		out = append(out, sup)
	}
	return out
}

// Inventory lists every launch the node holds and every launch it refused. The preparing set is
// read before the supervisors, so a launch handed over between the two reads is listed twice and
// merged by launch, never missing; the supervisor's listing wins.
func (h *ControlQueueHandler) Inventory() ([]nodestate.RunningLaunch, []nodestate.RefusedLaunch) {
	h.inventory.mu.Lock()
	merged := map[launchKey]nodestate.RunningLaunch{}
	order := []launchKey{}
	for key, p := range h.inventory.preparing {
		merged[key] = nodestate.RunningLaunch{
			GuildID: key.guildID, AgentID: key.agentID, LaunchID: key.launchID, Generation: key.generation,
			State: p.state, Since: p.since,
		}
		order = append(order, key)
	}
	for key, f := range h.inventory.failed {
		if _, seen := merged[key]; !seen {
			order = append(order, key)
		}
		merged[key] = nodestate.RunningLaunch{
			GuildID: key.guildID, AgentID: key.agentID, LaunchID: key.launchID, Generation: key.generation,
			State: nodestate.StateFailed, Reason: f.reason, Since: f.since,
			Cause: string(f.cause), Terminal: f.terminal, Message: f.message, Fingerprint: f.fingerprint,
		}
	}
	refused := make([]nodestate.RefusedLaunch, 0, len(h.inventory.refused))
	for _, r := range h.inventory.refused {
		refused = append(refused, r)
	}
	h.inventory.mu.Unlock()

	for _, sup := range h.supervisors() {
		for _, l := range supervisor.ListManaged(sup) {
			key := launchKey{l.GuildID, l.AgentID, l.LaunchID, l.Generation}
			if _, seen := merged[key]; !seen {
				order = append(order, key)
			}
			merged[key] = nodestate.RunningLaunch{
				GuildID: l.GuildID, AgentID: l.AgentID, LaunchID: l.LaunchID, Generation: l.Generation,
				State: string(l.State), Reason: l.Reason, PID: l.PID, Since: l.Since,
				Cause: string(l.Cause), Terminal: l.Terminal, Message: l.Message, Fingerprint: l.Fingerprint,
			}
		}
	}
	running := make([]nodestate.RunningLaunch, 0, len(order))
	for _, key := range order {
		running = append(running, merged[key])
	}
	return running, refused
}

// Fence kills every launch on the node at once and abandons every preparation and prepare
// command; each launch stays listed as fenced until the node receives a stop of it. It takes the
// inventory lock admission takes, so a spawn admitted before the fence is fenced with the rest.
func (h *ControlQueueHandler) Fence(ctx context.Context) {
	h.inventory.mu.Lock()
	for _, p := range h.inventory.preparing {
		p.state = nodestate.StateFenced
		p.cancel()
	}
	for _, cancel := range h.inventory.prepares {
		cancel()
	}
	h.inventory.mu.Unlock()
	var wg sync.WaitGroup
	for _, sup := range h.supervisors() {
		wg.Add(1)
		go func(sup supervisor.AgentSupervisor) {
			defer wg.Done()
			supervisor.Fence(ctx, sup)
		}(sup)
	}
	wg.Wait()
	h.inventory.mu.Lock()
	for agent, cancel := range h.inventory.launched {
		cancel()
		delete(h.inventory.launched, agent)
	}
	h.inventory.mu.Unlock()
}
