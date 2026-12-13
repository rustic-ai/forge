package scheduler

import (
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

// SpawnState tracks the lifecycle of a dispatched agent spawn.
type SpawnState string

const (
	SpawnAccepted     SpawnState = "accepted"
	SpawnDispatched   SpawnState = "dispatched"
	SpawnAcknowledged SpawnState = "acknowledged"
	SpawnRunning      SpawnState = "running"
	SpawnFailed       SpawnState = "failed"
	// SpawnRetryWait holds a launch whose attempt failed until its backoff has passed.
	SpawnRetryWait SpawnState = "retry_wait"
	// SpawnStopping is a stopped launch's tombstone (agent-state-authority.md, "Stopping
	// tombstones"). Tombstones live beside the agent's placement, keyed by launch.
	SpawnStopping SpawnState = "stopping"
)

// ErrPlacementChanged is returned by a compare-and-swap whose placement no longer holds the
// launch, generation or state the caller read: a stop, a retry or another dispatch came first.
var ErrPlacementChanged = errors.New("scheduler: the placement changed since it was read")

type AgentPlacement struct {
	GuildID      string
	AgentID      string
	NodeID       string
	State        SpawnState
	AcceptedAt   time.Time
	DispatchedAt time.Time
	AckedAt      time.Time
	Attempts     int
	PlacedAt     time.Time // kept for backward compat
	Payload      []byte
	// LaunchID is the launch this placement serves (SpawnRequest.LaunchID in Payload).
	LaunchID string
	// Generation is the generation the placement runs (SpawnRequest.Generation in Payload).
	Generation int64
	// RetryAt is when the next attempt may start, for a placement waiting out its backoff.
	RetryAt time.Time
	// FailedAt is when the placement was marked failed.
	FailedAt time.Time
	// LastReason and LastMessage describe the last failed attempt (core's reason codes).
	LastReason  string
	LastMessage string
	// LastObservedReason is the last observed (not silence) failure among the launch's attempts:
	// a final failure names it, so a launch ever observed to fail stays failed.
	LastObservedReason string
	// LastCause is the cause of the last failed attempt; the leader's own events carry it.
	LastCause string
	// LastFailure is the fingerprint of the last observed failure (reason, cause, normalized
	// message). Only an observed failure sets it, so silence between two identical failures
	// doesn't hide that they repeat (the repeated-failure rule).
	LastFailure string
	// AttemptNodes are the nodes the launch's attempts were sent to, oldest first: an attempt's log
	// lines are on its node.
	AttemptNodes []string
	// NodeIncarnation and NodeEpoch are the node record's incarnation and epoch the launch was last
	// sent under, or that last listed it (agent-state-authority.md, "Every send is stamped").
	NodeIncarnation string
	NodeEpoch       int64
	// PreparingSince is when this leader first saw the launch preparing, on its own clock; it
	// bounds preparation by MaxPrepare. It is a timer, kept in the cache only.
	PreparingSince time.Time
	// TriedNodes are the nodes this launch was placed on that did not have its agent class;
	// another placement of the launch avoids them.
	TriedNodes []string
}

// spawnLaunch reads the launch id and attempt carried by a spawn payload.
func spawnLaunch(payload []byte) (launchID string, attempt int) {
	if len(payload) == 0 {
		return "", 0
	}
	var req struct {
		LaunchID string `json:"launch_id"`
		Attempt  int    `json:"attempt"`
	}
	if err := json.Unmarshal(payload, &req); err != nil {
		return "", 0
	}
	return req.LaunchID, req.Attempt
}

// withField returns the spawn payload with one field set (or removed, for a nil value); every
// other field is kept byte for byte. A payload that is not a JSON object is returned unchanged.
func withField(payload []byte, name string, value any) []byte {
	if len(payload) == 0 {
		return payload
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil || fields == nil {
		return payload
	}
	if value == nil {
		if _, ok := fields[name]; !ok {
			return payload
		}
		delete(fields, name)
	} else {
		raw, err := json.Marshal(value)
		if err != nil {
			return payload
		}
		fields[name] = raw
	}
	out, err := json.Marshal(fields)
	if err != nil {
		return payload
	}
	return out
}

// withAttempt returns the spawn payload with its attempt set; zero removes it.
func withAttempt(payload []byte, attempt int) []byte {
	if attempt <= 0 {
		return withField(payload, "attempt", nil)
	}
	return withField(payload, "attempt", attempt)
}

// spawnGeneration reads the generation carried by a spawn payload.
func spawnGeneration(payload []byte) int64 {
	if len(payload) == 0 {
		return 0
	}
	var req struct {
		Generation int64 `json:"generation"`
	}
	if err := json.Unmarshal(payload, &req); err != nil {
		return 0
	}
	return req.Generation
}

// withGeneration returns the spawn payload with its generation set.
func withGeneration(payload []byte, generation int64) []byte {
	return withField(payload, "generation", generation)
}

// withLaunch returns the spawn payload with its launch id set.
func withLaunch(payload []byte, launchID string) []byte {
	return withField(payload, "launch_id", launchID)
}

// sameLaunch reports whether two launch ids may name the same launch; an unknown id matches any.
func sameLaunch(a, b string) bool { return a == "" || b == "" || a == b }

type PlacementMap struct {
	mu         sync.RWMutex
	placements map[string]AgentPlacement // map[guildID:agentID]AgentPlacement
	// durable, when set, is the placements table this map caches: every change is written there,
	// fenced by token, before the map takes it, and a refused write changes nothing.
	durable DurablePlacements
	token   func() int64
	// generations mints in this process when no table is behind the map (tests).
	generations map[string]int64
	// tombstones are stopped launches, keyed by guild:agent:launch, kept until no inventory lists
	// them.
	tombstones map[string]AgentPlacement
}

func NewPlacementMap() *PlacementMap {
	return &PlacementMap{
		placements:  make(map[string]AgentPlacement),
		generations: map[string]int64{},
	}
}

func placementKey(guildID, agentID string) string { return guildID + ":" + agentID }

// Place adds or replaces a placement entry. Sets State=Dispatched and DispatchedAt for backward compat.
func (p *PlacementMap) Place(guildID, agentID, nodeID string, payload []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	launchID, _ := spawnLaunch(payload)
	return p.commitLocked(placementKey(guildID, agentID), &AgentPlacement{
		GuildID:      guildID,
		AgentID:      agentID,
		NodeID:       nodeID,
		State:        SpawnDispatched,
		AcceptedAt:   now,
		DispatchedAt: now,
		Attempts:     1,
		PlacedAt:     now,
		Payload:      payload,
		LaunchID:     launchID,
		Generation:   spawnGeneration(payload),
	})
}

// Accept places a new launch, accepted for dispatch, with a generation minted in the same fenced
// write as its row (agent-state-authority.md, "One generation per launch"). The launch replaces
// any placement of another launch of the agent; admission has already ruled out a live one.
// acceptsManagerLaunch clears the guild's launch error in the same write. It returns the entry.
func (p *PlacementMap) Accept(guildID, agentID string, payload []byte, acceptsManagerLaunch bool) (AgentPlacement, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	launchID, attempts := spawnLaunch(payload)
	now := time.Now()
	build := func(generation int64) AgentPlacement {
		return AgentPlacement{
			GuildID: guildID, AgentID: agentID, State: SpawnAccepted, AcceptedAt: now, Attempts: attempts,
			LaunchID: launchID, Generation: generation, Payload: withGeneration(payload, generation),
		}
	}
	return p.commitMintedLocked(guildID, agentID, acceptsManagerLaunch, build)
}

// commitMintedLocked mints the agent's next generation and writes the entry build makes with it,
// in one fenced transaction. The caller holds p.mu.
func (p *PlacementMap) commitMintedLocked(guildID, agentID string, acceptsManagerLaunch bool, build func(generation int64) AgentPlacement) (AgentPlacement, error) {
	key := placementKey(guildID, agentID)
	var entry AgentPlacement
	if p.durable != nil {
		if _, err := p.durable.SaveMintedPlacement(p.token(), guildID, agentID, acceptsManagerLaunch, func(generation int64) storeRow {
			entry = build(generation)
			return placementRow(entry)
		}); err != nil {
			return AgentPlacement{}, err
		}
	} else {
		generation := p.generations[key] + 1
		if current, ok := p.placements[key]; ok && current.Generation >= generation {
			generation = current.Generation + 1
		}
		p.generations[key] = generation
		entry = build(generation)
	}
	p.placements[key] = entry
	return entry, nil
}

// MarkDispatched records that the placement's launch and generation was sent to nodeID under
// stamp. It is a compare-and-swap: the placement must still hold that launch and generation in
// one of the from states, so a dispatch can't bring back a stopped launch or send one placement
// twice; otherwise nothing changes and ErrPlacementChanged is returned. countAttempt counts the
// send against the attempt budget, and the payload's attempt is set to the count. The node's
// incarnation and epoch the send was stamped with are recorded on the placement.
func (p *PlacementMap) MarkDispatched(guildID, agentID, launchID string, generation int64, nodeID string, stamp protocol.CommandStamp, countAttempt bool, from ...SpawnState) (AgentPlacement, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := placementKey(guildID, agentID)
	entry, ok := p.placements[key]
	if !ok || entry.LaunchID != launchID || entry.Generation != generation || !stateIn(entry.State, from) {
		return AgentPlacement{}, ErrPlacementChanged
	}
	now := time.Now()
	if countAttempt {
		entry.Attempts++
		entry.Payload = withAttempt(entry.Payload, entry.Attempts)
	}
	entry.State = SpawnDispatched
	entry.NodeID = nodeID
	entry.AttemptNodes = withAttemptNode(entry.AttemptNodes, nodeID)
	entry.NodeIncarnation, entry.NodeEpoch = stamp.NodeIncarnation, stamp.NodeEpoch
	entry.DispatchedAt, entry.PlacedAt = now, now
	entry.RetryAt = time.Time{}
	if err := p.commitLocked(key, &entry); err != nil {
		return AgentPlacement{}, err
	}
	return entry, nil
}

// maxAttemptNodes bounds the nodes a placement remembers for its attempts' logs.
const maxAttemptNodes = 8

// withAttemptNode records the node of an attempt, once per run of attempts on one node.
func withAttemptNode(nodes []string, nodeID string) []string {
	if nodeID == "" || (len(nodes) > 0 && nodes[len(nodes)-1] == nodeID) {
		return nodes
	}
	nodes = append(append([]string(nil), nodes...), nodeID)
	if len(nodes) > maxAttemptNodes {
		nodes = nodes[len(nodes)-maxAttemptNodes:]
	}
	return nodes
}

// launchFailure is one failed attempt: its reason, its cause when its node classified it, its
// message, and for an observed failure its fingerprint (launchevents.Fingerprint).
type launchFailure struct {
	Reason      launchevents.Reason
	Cause       launchevents.Cause
	Message     string
	Fingerprint string
}

// silenceFailure is a failure inferred from silence, or a placement no node could take: it has no
// cause and no fingerprint.
func silenceFailure(reason launchevents.Reason, message string) launchFailure {
	return launchFailure{Reason: reason, Message: message}
}

// recordFailureLocked writes an attempt's failure on the entry. Only an observed failure moves the
// fingerprint and the last observed reason.
func recordFailureLocked(entry *AgentPlacement, f launchFailure) {
	entry.LastReason = string(f.Reason)
	entry.LastMessage = f.Message
	entry.LastCause = string(f.Cause)
	if f.Fingerprint != "" {
		entry.LastFailure = f.Fingerprint
		// Kept in the spawn payload too, beside the attempt number.
		entry.Payload = withField(entry.Payload, "last_failure", f.Fingerprint)
	}
	if f.Reason != "" && !launchevents.IsSilence(f.Reason) {
		entry.LastObservedReason = string(f.Reason)
	}
}

func stateIn(state SpawnState, states []SpawnState) bool {
	for _, s := range states {
		if s == state {
			return true
		}
	}
	return false
}

// Requeue puts the placement of one launch and generation back to accepted, in its row, to be
// dispatched once retryAt has passed: no node could take it, or its dispatch could not be sent.
func (p *PlacementMap) Requeue(guildID, agentID, launchID string, generation int64, attempts int, retryAt time.Time, reason, message string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := placementKey(guildID, agentID)
	entry, ok := p.placements[key]
	if !ok || entry.LaunchID != launchID || entry.Generation != generation {
		return ErrPlacementChanged
	}
	entry.State = SpawnAccepted
	entry.Attempts = attempts
	entry.Payload = withAttempt(entry.Payload, attempts)
	entry.RetryAt = retryAt
	if reason != "" {
		entry.LastReason, entry.LastMessage = reason, message
	}
	return p.commitLocked(key, &entry)
}

// Replace puts the placement of one launch back to accepted, in its row, with a new generation
// minted in the same fenced write: the reconciler places it again once retryAt has passed, on any
// node but the tried ones. Attempts and the launch are kept. Like FailLaunch it only acts on the
// given launch, and returns the entry and whether it did.
func (p *PlacementMap) Replace(guildID, agentID, launchID string, tried []string, retryAt time.Time, f launchFailure) (AgentPlacement, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry, ok := p.placements[placementKey(guildID, agentID)]
	if !ok || entry.State == SpawnFailed || !sameLaunch(entry.LaunchID, launchID) {
		return AgentPlacement{}, false
	}
	entry.State = SpawnAccepted
	entry.NodeID, entry.NodeIncarnation, entry.NodeEpoch = "", "", 0
	if tried != nil {
		entry.TriedNodes = tried
	}
	entry.RetryAt = retryAt
	recordFailureLocked(&entry, f)
	entry.PreparingSince = time.Time{}
	replaced, err := p.commitMintedLocked(guildID, agentID, false, func(generation int64) AgentPlacement {
		e := entry
		e.Generation = generation
		e.Payload = withGeneration(entry.Payload, generation)
		return e
	})
	return replaced, err == nil
}

// FailLaunch marks the placement of one launch failed with its reason. It is a compare-and-swap
// on the launch: it does nothing, and returns false, when the placement is gone, already failed,
// or serves another launch. It returns the failed entry.
func (p *PlacementMap) FailLaunch(guildID, agentID, launchID string, f launchFailure) (AgentPlacement, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	key := placementKey(guildID, agentID)
	entry, ok := p.placements[key]
	if !ok || entry.State == SpawnFailed || !sameLaunch(entry.LaunchID, launchID) {
		return AgentPlacement{}, false
	}
	if entry.Attempts == 0 {
		entry.Attempts = 1
	}
	entry.State = SpawnFailed
	entry.FailedAt = time.Now()
	entry.RetryAt = time.Time{}
	recordFailureLocked(&entry, f)
	if err := p.commitLocked(key, &entry); err != nil {
		return AgentPlacement{}, false
	}
	return entry, true
}

// MarkRetryWait holds the placement of one launch until retryAt, recording why its attempt
// failed. Like FailLaunch it only acts on the given launch, and returns whether it did.
func (p *PlacementMap) MarkRetryWait(guildID, agentID, launchID string, retryAt time.Time, f launchFailure) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	key := placementKey(guildID, agentID)
	entry, ok := p.placements[key]
	if !ok || entry.State == SpawnFailed || !sameLaunch(entry.LaunchID, launchID) {
		return false
	}
	entry.State = SpawnRetryWait
	entry.RetryAt = retryAt
	recordFailureLocked(&entry, f)
	return p.commitLocked(key, &entry) == nil
}

// TouchAck renews an acknowledged placement of one launch, as a launch still preparing does, and
// returns when this leader first saw it preparing.
func (p *PlacementMap) TouchAck(guildID, agentID, launchID string) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()

	key := placementKey(guildID, agentID)
	entry, ok := p.placements[key]
	if !ok || entry.State != SpawnAcknowledged || !sameLaunch(entry.LaunchID, launchID) {
		return time.Time{}
	}
	// The ack and preparing times only drive timers, which a takeover restarts: they stay in the
	// cache.
	now := time.Now()
	entry.AckedAt = now
	if entry.PreparingSince.IsZero() {
		entry.PreparingSince = now
	}
	p.placements[key] = entry
	return entry.PreparingSince
}

// GetRetriesDue returns entries waiting out a backoff that has passed.
func (p *PlacementMap) GetRetriesDue(now time.Time) []AgentPlacement {
	return p.matching(func(e AgentPlacement) bool { return e.State == SpawnRetryWait && !e.RetryAt.After(now) })
}

// InFlight returns every placement a launch is still in progress or running for: Dispatched,
// Acknowledged and Running.
func (p *PlacementMap) InFlight() []AgentPlacement {
	return p.matching(func(e AgentPlacement) bool { return inFlight(e.State) })
}

func inFlight(state SpawnState) bool {
	return state == SpawnDispatched || state == SpawnAcknowledged || state == SpawnRunning
}

// GetAccepted returns entries waiting for background placement.
func (p *PlacementMap) GetAccepted() []AgentPlacement {
	return p.matching(func(e AgentPlacement) bool { return e.State == SpawnAccepted })
}

// GetStaleDispatches returns entries in Dispatched state where DispatchedAt is older than timeout.
func (p *PlacementMap) GetStaleDispatches(timeout time.Duration) []AgentPlacement {
	now := time.Now()
	return p.matching(func(e AgentPlacement) bool { return e.State == SpawnDispatched && now.Sub(e.DispatchedAt) > timeout })
}

// GetStaleAcks returns entries in Acknowledged state where AckedAt is older than timeout.
func (p *PlacementMap) GetStaleAcks(timeout time.Duration) []AgentPlacement {
	now := time.Now()
	return p.matching(func(e AgentPlacement) bool { return e.State == SpawnAcknowledged && now.Sub(e.AckedAt) > timeout })
}

// GetFailedOlderThan returns entries in Failed state that failed (or, when that time is unknown,
// were dispatched) longer than age ago.
func (p *PlacementMap) GetFailedOlderThan(age time.Duration) []AgentPlacement {
	now := time.Now()
	return p.matching(func(e AgentPlacement) bool {
		failedAt := e.FailedAt
		if failedAt.IsZero() {
			failedAt = e.DispatchedAt
		}
		return e.State == SpawnFailed && now.Sub(failedAt) > age
	})
}

func (p *PlacementMap) AgentsOnNode(nodeID string) []AgentPlacement {
	return p.matching(func(e AgentPlacement) bool { return e.NodeID == nodeID })
}

func (p *PlacementMap) matching(keep func(AgentPlacement) bool) []AgentPlacement {
	p.mu.RLock()
	defer p.mu.RUnlock()
	result := make([]AgentPlacement, 0)
	for _, entry := range p.placements {
		if keep(entry) {
			result = append(result, entry)
		}
	}
	return result
}

func (p *PlacementMap) Remove(guildID, agentID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	key := placementKey(guildID, agentID)
	if _, ok := p.placements[key]; !ok {
		return nil
	}
	return p.commitLocked(key, nil)
}

func (p *PlacementMap) Find(guildID, agentID string) (AgentPlacement, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	placement, ok := p.placements[placementKey(guildID, agentID)]
	return placement, ok
}

// Put replaces a placement entry.
func (p *PlacementMap) Put(entry AgentPlacement) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.commitLocked(placementKey(entry.GuildID, entry.AgentID), &entry)
}

// Global placement map for the server
var GlobalPlacementMap = NewPlacementMap()
var GlobalScheduler = NewScheduler(GlobalNodeRegistry)
