package scheduler

import (
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/guild/store"
)

type PreparedPlacement struct {
	PreparationID string
	GuildID       string
	AgentID       string
	NodeID        string
	Capacity      ResourceCapacity
	ExpiresAt     time.Time
}

type PreparedPlacementMap struct {
	mu         sync.Mutex
	placements map[string]PreparedPlacement
	// durable, when set, holds each reservation as a reserved placement row, written under the
	// leader token before the map takes it, so a new leader keeps it.
	durable DurableReservations
	token   func() int64
}

// DurableReservations is the placements table's reserved rows.
type DurableReservations interface {
	SaveReservation(token int64, row store.PlacementRow, ttl time.Duration) (time.Time, error)
	DeleteReservation(token int64, guildID, agentID string) error
	DeleteReservations(token int64, preparationID string) error
}

// SetDurable makes the map a cache of the reserved rows.
func (m *PreparedPlacementMap) SetDurable(durable DurableReservations, token func() int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.durable, m.token = durable, token
}

// Load replaces the cache with the reserved rows, as a new leader does at the start of its term.
func (m *PreparedPlacementMap) Load(rows []store.PlacementRow) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.placements = map[string]PreparedPlacement{}
	for _, row := range rows {
		if row.State != store.PlacementReserved {
			continue
		}
		var capacity ResourceCapacity
		_ = json.Unmarshal(row.Payload, &capacity)
		m.placements[preparedPlacementKey(row.GuildID, row.AgentID)] = PreparedPlacement{
			PreparationID: row.PreparationID, GuildID: row.GuildID, AgentID: row.AgentID,
			NodeID: row.NodeID, Capacity: capacity, ExpiresAt: row.ExpiresAt,
		}
	}
}

func NewPreparedPlacementMap() *PreparedPlacementMap {
	return &PreparedPlacementMap{placements: map[string]PreparedPlacement{}}
}

func preparedPlacementKey(guildID, agentID string) string { return guildID + ":" + agentID }

// Reserve holds a node for an agent until value.ExpiresAt; with a table behind the map the expiry
// is the database's, the same length from its now, and the stored reservation is returned.
func (m *PreparedPlacementMap) Reserve(value PreparedPlacement) (PreparedPlacement, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.durable != nil {
		capacity, _ := json.Marshal(value.Capacity)
		expires, err := m.durable.SaveReservation(m.token(), store.PlacementRow{
			GuildID: value.GuildID, AgentID: value.AgentID, NodeID: value.NodeID,
			PreparationID: value.PreparationID, Payload: capacity,
		}, time.Until(value.ExpiresAt))
		if err != nil {
			slog.Warn("reservation write refused", "guild_id", value.GuildID, "agent_id", value.AgentID, "error", err)
			return PreparedPlacement{}, err
		}
		value.ExpiresAt = expires
	}
	m.placements[preparedPlacementKey(value.GuildID, value.AgentID)] = value
	return value, nil
}

func (m *PreparedPlacementMap) Find(guildID, agentID string) (PreparedPlacement, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	value, ok := m.placements[preparedPlacementKey(guildID, agentID)]
	return value, ok
}

func (m *PreparedPlacementMap) Consume(guildID, agentID string) (PreparedPlacement, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := preparedPlacementKey(guildID, agentID)
	value, ok := m.placements[key]
	if ok {
		// The launch's placement write already replaced the reserved row; this only tidies a
		// row a refused or failed dispatch left.
		if m.durable != nil {
			if err := m.durable.DeleteReservation(m.token(), guildID, agentID); err != nil {
				slog.Warn("reservation delete refused", "guild_id", guildID, "agent_id", agentID, "error", err)
			}
		}
		delete(m.placements, key)
	}
	return value, ok
}

func (m *PreparedPlacementMap) RemovePreparation(preparationID string) []PreparedPlacement {
	m.mu.Lock()
	defer m.mu.Unlock()
	removed := []PreparedPlacement{}
	if m.durable != nil {
		if err := m.durable.DeleteReservations(m.token(), preparationID); err != nil {
			slog.Warn("releasing a preparation's reservations refused", "preparation_id", preparationID, "error", err)
			return removed
		}
	}
	for key, value := range m.placements {
		if value.PreparationID == preparationID {
			removed = append(removed, value)
			delete(m.placements, key)
		}
	}
	return removed
}

// all lists every reservation.
func (m *PreparedPlacementMap) all() []PreparedPlacement {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]PreparedPlacement, 0, len(m.placements))
	for _, value := range m.placements {
		out = append(out, value)
	}
	return out
}

var GlobalPreparedPlacementMap = NewPreparedPlacementMap()
