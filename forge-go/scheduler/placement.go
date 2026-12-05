package scheduler

import (
	"encoding/json"
	"sync"
	"time"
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
)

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
	// RetryAt is when the next attempt may start, for a placement waiting out its backoff.
	RetryAt time.Time
	// FailedAt is when the placement was marked failed.
	FailedAt time.Time
	// LastReason and LastMessage describe the last failed attempt (core's reason codes).
	LastReason  string
	LastMessage string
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

// withAttempt returns the spawn payload with its attempt set; every other field is kept
// byte for byte. A payload that is not a JSON object is returned unchanged.
func withAttempt(payload []byte, attempt int) []byte {
	if len(payload) == 0 {
		return payload
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil || fields == nil {
		return payload
	}
	if attempt <= 0 {
		if _, ok := fields["attempt"]; !ok {
			return payload
		}
		delete(fields, "attempt")
	} else {
		fields["attempt"] = json.RawMessage(itoa(attempt))
	}
	out, err := json.Marshal(fields)
	if err != nil {
		return payload
	}
	return out
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// sameLaunch reports whether two launch ids may name the same launch; an unknown id matches any.
func sameLaunch(a, b string) bool { return a == "" || b == "" || a == b }

type PlacementMap struct {
	mu         sync.RWMutex
	placements map[string]AgentPlacement // map[guildID:agentID]AgentPlacement
}

func NewPlacementMap() *PlacementMap {
	return &PlacementMap{
		placements: make(map[string]AgentPlacement),
	}
}

// Place adds or replaces a placement entry. Sets State=Dispatched and DispatchedAt for backward compat.
func (p *PlacementMap) Place(guildID, agentID, nodeID string, payload []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	key := guildID + ":" + agentID
	launchID, _ := spawnLaunch(payload)
	p.placements[key] = AgentPlacement{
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
	}
}

// MarkAccepted upserts an entry as accepted for background placement.
//
// Attempts come from the payload's SpawnRequest.Attempt, so they survive a re-enqueue. Attempts
// reset for a new launch id and when the placement was Failed; otherwise the larger count wins.
func (p *PlacementMap) MarkAccepted(guildID, agentID string, payload []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	key := guildID + ":" + agentID
	existing, exists := p.placements[key]
	launchID, attempts := spawnLaunch(payload)

	acceptedAt := now
	if exists {
		switch {
		case existing.State == SpawnFailed:
			attempts = 0
		case sameLaunch(existing.LaunchID, launchID):
			if existing.Attempts > attempts {
				attempts = existing.Attempts
			}
			if !existing.AcceptedAt.IsZero() {
				acceptedAt = existing.AcceptedAt
			}
			if launchID == "" {
				launchID = existing.LaunchID
			}
		}
	}
	if _, carried := spawnLaunch(payload); carried != attempts {
		payload = withAttempt(payload, attempts)
	}

	p.placements[key] = AgentPlacement{
		GuildID:    guildID,
		AgentID:    agentID,
		State:      SpawnAccepted,
		AcceptedAt: acceptedAt,
		Attempts:   attempts,
		Payload:    payload,
		LaunchID:   launchID,
	}
}

// MarkDispatched upserts an entry with State=Dispatched, increments Attempts, and returns the new count.
// If the existing entry is in Failed state, or serves another launch, attempts reset to 1. The
// payload's SpawnRequest.Attempt is set to the new count.
func (p *PlacementMap) MarkDispatched(guildID, agentID, nodeID string, payload []byte) int {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	key := guildID + ":" + agentID
	existing, exists := p.placements[key]
	launchID, carried := spawnLaunch(payload)

	attempts := carried + 1
	switch {
	case exists && existing.State == SpawnFailed:
		attempts = 1
	case exists && sameLaunch(existing.LaunchID, launchID):
		attempts = existing.Attempts + 1
		if launchID == "" {
			launchID = existing.LaunchID
		}
	}

	p.placements[key] = AgentPlacement{
		GuildID:      guildID,
		AgentID:      agentID,
		NodeID:       nodeID,
		State:        SpawnDispatched,
		AcceptedAt:   existing.AcceptedAt,
		DispatchedAt: now,
		Attempts:     attempts,
		PlacedAt:     now,
		Payload:      withAttempt(payload, attempts),
		LaunchID:     launchID,
	}
	return attempts
}

// MarkAcknowledged transitions an entry to Acknowledged state.
func (p *PlacementMap) MarkAcknowledged(guildID, agentID string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	key := guildID + ":" + agentID
	if entry, ok := p.placements[key]; ok {
		if entry.Attempts == 0 {
			entry.Attempts = 1
		}
		entry.State = SpawnAcknowledged
		entry.AckedAt = time.Now()
		p.placements[key] = entry
	}
}

// MarkRunning transitions an entry to Running state. A launch that reached running starts a
// fresh attempt budget, so its attempts reset.
func (p *PlacementMap) MarkRunning(guildID, agentID string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	key := guildID + ":" + agentID
	if entry, ok := p.placements[key]; ok {
		entry.Attempts = 0
		entry.Payload = withAttempt(entry.Payload, 0)
		entry.State = SpawnRunning
		entry.RetryAt = time.Time{}
		entry.LastReason = ""
		entry.LastMessage = ""
		p.placements[key] = entry
	}
}

// MarkFailed transitions an entry to Failed state.
func (p *PlacementMap) MarkFailed(guildID, agentID string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	key := guildID + ":" + agentID
	if entry, ok := p.placements[key]; ok {
		if entry.Attempts == 0 {
			entry.Attempts = 1
		}
		entry.State = SpawnFailed
		entry.FailedAt = time.Now()
		p.placements[key] = entry
	}
}

// FailLaunch marks the placement of one launch failed with its reason. It is a compare-and-swap
// on the launch: it does nothing, and returns false, when the placement is gone, already failed,
// or serves another launch. It returns the failed entry.
func (p *PlacementMap) FailLaunch(guildID, agentID, launchID, reason, message string) (AgentPlacement, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	key := guildID + ":" + agentID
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
	entry.LastReason = reason
	entry.LastMessage = message
	p.placements[key] = entry
	return entry, true
}

// MarkRetryWait holds the placement of one launch until retryAt, recording why its attempt
// failed. Like FailLaunch it only acts on the given launch, and returns whether it did.
func (p *PlacementMap) MarkRetryWait(guildID, agentID, launchID string, retryAt time.Time, reason, message string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	key := guildID + ":" + agentID
	entry, ok := p.placements[key]
	if !ok || entry.State == SpawnFailed || !sameLaunch(entry.LaunchID, launchID) {
		return false
	}
	entry.State = SpawnRetryWait
	entry.RetryAt = retryAt
	entry.LastReason = reason
	entry.LastMessage = message
	p.placements[key] = entry
	return true
}

// TouchAck renews an acknowledged placement of one launch, as a live preparing lease does.
func (p *PlacementMap) TouchAck(guildID, agentID, launchID string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	key := guildID + ":" + agentID
	if entry, ok := p.placements[key]; ok && entry.State == SpawnAcknowledged && sameLaunch(entry.LaunchID, launchID) {
		entry.AckedAt = time.Now()
		p.placements[key] = entry
	}
}

// GetRetriesDue returns entries waiting out a backoff that has passed.
func (p *PlacementMap) GetRetriesDue(now time.Time) []AgentPlacement {
	p.mu.RLock()
	defer p.mu.RUnlock()

	var result []AgentPlacement
	for _, entry := range p.placements {
		if entry.State == SpawnRetryWait && !entry.RetryAt.After(now) {
			result = append(result, entry)
		}
	}
	return result
}

// InFlight returns every placement a launch is still in progress or running for: Dispatched,
// Acknowledged and Running.
func (p *PlacementMap) InFlight() []AgentPlacement {
	p.mu.RLock()
	defer p.mu.RUnlock()

	var result []AgentPlacement
	for _, entry := range p.placements {
		switch entry.State {
		case SpawnDispatched, SpawnAcknowledged, SpawnRunning:
			result = append(result, entry)
		}
	}
	return result
}

// RemoveLaunch removes the placement only when it still serves the given launch.
func (p *PlacementMap) RemoveLaunch(guildID, agentID, launchID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	key := guildID + ":" + agentID
	entry, ok := p.placements[key]
	if !ok || !sameLaunch(entry.LaunchID, launchID) {
		return false
	}
	delete(p.placements, key)
	return true
}

// IsActivelyTracked returns true if the entry exists and is in Accepted, Dispatched, Acknowledged,
// Running or RetryWait state.
func (p *PlacementMap) IsActivelyTracked(guildID, agentID string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()

	key := guildID + ":" + agentID
	entry, ok := p.placements[key]
	if !ok {
		return false
	}
	return entry.State == SpawnAccepted || entry.State == SpawnDispatched || entry.State == SpawnAcknowledged ||
		entry.State == SpawnRunning || entry.State == SpawnRetryWait
}

// GetAccepted returns entries waiting for background placement.
func (p *PlacementMap) GetAccepted() []AgentPlacement {
	p.mu.RLock()
	defer p.mu.RUnlock()

	result := make([]AgentPlacement, 0)
	for _, entry := range p.placements {
		if entry.State == SpawnAccepted {
			result = append(result, entry)
		}
	}
	return result
}

// GetStaleDispatches returns entries in Dispatched state where DispatchedAt is older than timeout.
func (p *PlacementMap) GetStaleDispatches(timeout time.Duration) []AgentPlacement {
	p.mu.RLock()
	defer p.mu.RUnlock()

	now := time.Now()
	var result []AgentPlacement
	for _, entry := range p.placements {
		if entry.State == SpawnDispatched && now.Sub(entry.DispatchedAt) > timeout {
			result = append(result, entry)
		}
	}
	return result
}

// GetStaleAcks returns entries in Acknowledged state where AckedAt is older than timeout.
func (p *PlacementMap) GetStaleAcks(timeout time.Duration) []AgentPlacement {
	p.mu.RLock()
	defer p.mu.RUnlock()

	now := time.Now()
	var result []AgentPlacement
	for _, entry := range p.placements {
		if entry.State == SpawnAcknowledged && now.Sub(entry.AckedAt) > timeout {
			result = append(result, entry)
		}
	}
	return result
}

// GetFailedOlderThan returns entries in Failed state that failed (or, when that time is unknown,
// were dispatched) longer than age ago.
func (p *PlacementMap) GetFailedOlderThan(age time.Duration) []AgentPlacement {
	p.mu.RLock()
	defer p.mu.RUnlock()

	now := time.Now()
	var result []AgentPlacement
	for _, entry := range p.placements {
		failedAt := entry.FailedAt
		if failedAt.IsZero() {
			failedAt = entry.DispatchedAt
		}
		if entry.State == SpawnFailed && now.Sub(failedAt) > age {
			result = append(result, entry)
		}
	}
	return result
}

func (p *PlacementMap) Remove(guildID, agentID string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	key := guildID + ":" + agentID
	delete(p.placements, key)
}

func (p *PlacementMap) Find(guildID, agentID string) (AgentPlacement, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	key := guildID + ":" + agentID
	placement, ok := p.placements[key]
	return placement, ok
}

// Put replaces a placement entry.
func (p *PlacementMap) Put(entry AgentPlacement) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.placements[entry.GuildID+":"+entry.AgentID] = entry
}

func (p *PlacementMap) AgentsOnNode(nodeID string) []AgentPlacement {
	p.mu.RLock()
	defer p.mu.RUnlock()

	var result []AgentPlacement
	for _, placement := range p.placements {
		if placement.NodeID == nodeID {
			result = append(result, placement)
		}
	}
	return result
}

// Global placement map for the server
var GlobalPlacementMap = NewPlacementMap()
var GlobalScheduler = NewScheduler(GlobalNodeRegistry)
