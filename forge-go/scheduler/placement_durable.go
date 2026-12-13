package scheduler

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/rustic-ai/forge/forge-go/guild/store"
)

// storeRow is a row of the placements table.
type storeRow = store.PlacementRow

// DurablePlacements is the placements table (guild/store.PlacementStore) a PlacementMap caches.
type DurablePlacements interface {
	SavePlacement(token int64, row store.PlacementRow) error
	SaveMintedPlacement(token int64, guildID, agentID string, acceptsManagerLaunch bool, build func(generation int64) store.PlacementRow) (store.PlacementRow, error)
	DeletePlacement(token int64, guildID, agentID string) error
	DeleteTombstone(token int64, guildID, agentID, launchID string) error
}

// SetDurable makes the map a cache of the placements table: every change is written there under
// the leader token before the map takes it (agent-state-authority.md, "Placements are durable").
func (p *PlacementMap) SetDurable(durable DurablePlacements, token func() int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.durable, p.token = durable, token
}

// commitLocked writes the agent's placement (nil removes it) to the table, then to the map. A
// refused write leaves the map as it was, and is logged here with its ids. The caller holds p.mu.
func (p *PlacementMap) commitLocked(key string, entry *AgentPlacement) error {
	if p.durable != nil {
		guildID, agentID, _ := strings.Cut(key, ":")
		var err error
		if entry == nil {
			err = p.durable.DeletePlacement(p.token(), guildID, agentID)
		} else {
			err = p.durable.SavePlacement(p.token(), placementRow(*entry))
		}
		if err != nil {
			slog.Warn("placement write refused", "guild_id", guildID, "agent_id", agentID, "error", err)
			return err
		}
	}
	if entry == nil {
		delete(p.placements, key)
	} else {
		p.placements[key] = *entry
	}
	return nil
}

// Load replaces the cache with the table's rows, as a new leader does at the start of its term.
// Every placement timer restarts from now, the takeover: a dispatch or acknowledgement is timed
// from now, a backoff waits its full length (backoff of the placement's attempts) from now, and a
// failure is kept for its full time from now, so a skewed or sleeping replica neither fires a
// timer early nor holds it late.
func (p *PlacementMap) Load(rows []store.PlacementRow, now time.Time, backoff func(attempts int) time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.placements = make(map[string]AgentPlacement, len(rows))
	p.tombstones = map[string]AgentPlacement{}
	for _, row := range rows {
		if row.State == store.PlacementReserved {
			continue // a preparation's hold, kept by the PreparedPlacementMap
		}
		entry := placementFromRow(row)
		if entry.State == SpawnStopping {
			p.tombstones[tombstoneKey(entry.GuildID, entry.AgentID, entry.LaunchID)] = entry
			continue
		}
		entry.AcceptedAt, entry.PlacedAt = now, now
		if !entry.DispatchedAt.IsZero() {
			entry.DispatchedAt = now
		}
		if !entry.AckedAt.IsZero() {
			entry.AckedAt = now
		}
		if !entry.RetryAt.IsZero() {
			entry.RetryAt = now.Add(backoff(entry.Attempts))
		}
		if !entry.FailedAt.IsZero() {
			entry.FailedAt = now
		}
		p.placements[placementKey(entry.GuildID, entry.AgentID)] = entry
	}
}

func placementRow(e AgentPlacement) store.PlacementRow {
	return store.PlacementRow{
		GuildID: e.GuildID, AgentID: e.AgentID, LaunchID: e.LaunchID,
		OrganizationID:  spawnOrganization(e.Payload),
		Generation:      e.Generation,
		Attempts:        e.Attempts,
		NodeID:          e.NodeID,
		NodeIncarnation: e.NodeIncarnation,
		NodeEpoch:       e.NodeEpoch,
		State:           string(e.State),
		LastReason:      e.LastReason,
		LastMessage:     e.LastMessage,
		LastObserved:    e.LastObservedReason,
		LastCause:       e.LastCause,
		LastFailure:     e.LastFailure,
		TriedNodes:      strings.Join(e.TriedNodes, ","),
		AttemptNodes:    strings.Join(e.AttemptNodes, ","),
		Payload:         e.Payload,
		AcceptedAt:      e.AcceptedAt.UTC(),
		DispatchedAt:    e.DispatchedAt.UTC(),
		AckedAt:         e.AckedAt.UTC(),
		RetryAt:         e.RetryAt.UTC(),
		FailedAt:        e.FailedAt.UTC(),
	}
}

func placementFromRow(r store.PlacementRow) AgentPlacement {
	var tried, attemptNodes []string
	if r.TriedNodes != "" {
		tried = strings.Split(r.TriedNodes, ",")
	}
	if r.AttemptNodes != "" {
		attemptNodes = strings.Split(r.AttemptNodes, ",")
	}
	return AgentPlacement{
		GuildID: r.GuildID, AgentID: r.AgentID, LaunchID: r.LaunchID,
		NodeID:             r.NodeID,
		NodeIncarnation:    r.NodeIncarnation,
		NodeEpoch:          r.NodeEpoch,
		State:              SpawnState(r.State),
		Attempts:           r.Attempts,
		Payload:            r.Payload,
		Generation:         r.Generation,
		LastReason:         r.LastReason,
		LastMessage:        r.LastMessage,
		LastObservedReason: r.LastObserved,
		LastCause:          r.LastCause,
		LastFailure:        r.LastFailure,
		TriedNodes:         tried,
		AttemptNodes:       attemptNodes,
		AcceptedAt:         nonZero(r.AcceptedAt),
		DispatchedAt:       nonZero(r.DispatchedAt),
		AckedAt:            nonZero(r.AckedAt),
		RetryAt:            nonZero(r.RetryAt),
		FailedAt:           nonZero(r.FailedAt),
	}
}

// nonZero maps a stored zero time, which some databases read back with a zone, to time.Time{}.
func nonZero(t time.Time) time.Time {
	if t.Year() <= 1 {
		return time.Time{}
	}
	return t
}

func spawnOrganization(payload []byte) string {
	var req struct {
		OrganizationID string `json:"organization_id"`
	}
	_ = json.Unmarshal(payload, &req)
	return req.OrganizationID
}

// MarkRunningOn marks the placement of one launch running, as its node's inventory lists it, and
// records the node's incarnation and epoch. A launch that reached running starts a fresh attempt
// budget.
func (p *PlacementMap) MarkRunningOn(guildID, agentID, launchID, incarnation string, epoch int64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := placementKey(guildID, agentID)
	entry, ok := p.placements[key]
	if !ok || !sameLaunch(entry.LaunchID, launchID) {
		return nil
	}
	resetToRunningLocked(&entry, incarnation, epoch)
	return p.commitLocked(key, &entry)
}

// MarkAcknowledgedOn marks the placement of one launch acknowledged, as its node lists it starting
// or preparing, and records the node's incarnation and epoch.
func (p *PlacementMap) MarkAcknowledgedOn(guildID, agentID, launchID, incarnation string, epoch int64, preparing bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := placementKey(guildID, agentID)
	entry, ok := p.placements[key]
	if !ok || !sameLaunch(entry.LaunchID, launchID) {
		return nil
	}
	if entry.Attempts == 0 {
		entry.Attempts = 1
	}
	now := time.Now()
	entry.State = SpawnAcknowledged
	entry.AckedAt = now
	if preparing {
		entry.PreparingSince = now
	}
	entry.NodeIncarnation, entry.NodeEpoch = incarnation, epoch
	return p.commitLocked(key, &entry)
}

// Recover puts a launch failed from silence, or waiting out a backoff after silence, back to
// running: its node lists it. It acts only on that launch and generation.
func (p *PlacementMap) Recover(guildID, agentID, launchID string, generation int64, incarnation string, epoch int64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := placementKey(guildID, agentID)
	entry, ok := p.placements[key]
	if !ok || entry.LaunchID != launchID || entry.Generation != generation {
		return fmt.Errorf("placement of %s/%s no longer holds launch %s generation %d", guildID, agentID, launchID, generation)
	}
	resetToRunningLocked(&entry, incarnation, epoch)
	return p.commitLocked(key, &entry)
}

// resetToRunningLocked makes an entry running, as its node lists it: a fresh attempt budget, and no
// failure, backoff or acted-on reason left.
func resetToRunningLocked(entry *AgentPlacement, incarnation string, epoch int64) {
	entry.State = SpawnRunning
	entry.Attempts = 0
	entry.Payload = withAttempt(entry.Payload, 0)
	entry.RetryAt, entry.FailedAt, entry.PreparingSince = time.Time{}, time.Time{}, time.Time{}
	entry.LastReason, entry.LastMessage, entry.LastObservedReason = "", "", ""
	entry.LastCause, entry.LastFailure = "", ""
	entry.Payload = withField(entry.Payload, "last_failure", nil)
	entry.NodeIncarnation, entry.NodeEpoch = incarnation, epoch
}

func tombstoneKey(guildID, agentID, launchID string) string {
	return guildID + ":" + agentID + ":" + launchID
}

// Tombstone turns the agent's placement into a stopping tombstone, written under the token, and
// returns it. A launch id names the launch the stop is for: a placement of another launch is left
// alone. With no launch id, the placement accepted before the stop is the one stopped.
func (p *PlacementMap) Tombstone(guildID, agentID, launchID string) (AgentPlacement, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := placementKey(guildID, agentID)
	entry, ok := p.placements[key]
	if !ok || launchID != "" && entry.LaunchID != launchID {
		return AgentPlacement{}, false, nil
	}
	entry.State = SpawnStopping
	if err := p.saveTombstoneLocked(entry); err != nil {
		return AgentPlacement{}, false, err
	}
	delete(p.placements, key)
	return entry, true, nil
}

// AddTombstone records a tombstone for a launch no placement holds, as a stop that finds no
// placement does for every inventory listing of its agent.
func (p *PlacementMap) AddTombstone(entry AgentPlacement) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry.State = SpawnStopping
	return p.saveTombstoneLocked(entry)
}

func (p *PlacementMap) saveTombstoneLocked(entry AgentPlacement) error {
	if p.durable != nil {
		if err := p.durable.SavePlacement(p.token(), placementRow(entry)); err != nil {
			slog.Warn("tombstone write refused", "guild_id", entry.GuildID, "agent_id", entry.AgentID,
				"launch_id", entry.LaunchID, "error", err)
			return err
		}
	}
	if p.tombstones == nil {
		p.tombstones = map[string]AgentPlacement{}
	}
	p.tombstones[tombstoneKey(entry.GuildID, entry.AgentID, entry.LaunchID)] = entry
	return nil
}

// FindTombstone returns the tombstone of one launch.
func (p *PlacementMap) FindTombstone(guildID, agentID, launchID string) (AgentPlacement, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	entry, ok := p.tombstones[tombstoneKey(guildID, agentID, launchID)]
	return entry, ok
}

// Tombstones lists every tombstone.
func (p *PlacementMap) Tombstones() []AgentPlacement {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]AgentPlacement, 0, len(p.tombstones))
	for _, entry := range p.tombstones {
		out = append(out, entry)
	}
	return out
}

// RemoveTombstone removes one launch's tombstone, as an inventory that omits the launch does.
func (p *PlacementMap) RemoveTombstone(guildID, agentID, launchID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := tombstoneKey(guildID, agentID, launchID)
	if _, ok := p.tombstones[key]; !ok {
		return nil
	}
	if p.durable != nil {
		if err := p.durable.DeleteTombstone(p.token(), guildID, agentID, launchID); err != nil {
			return err
		}
	}
	delete(p.tombstones, key)
	return nil
}
