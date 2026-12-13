package store

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// PlacementRow is one launch's placement (agent-state-authority.md, "Placements are durable"). The
// leader's in-memory map is a cache of this table, and every write to it is fenced by the leader
// token.
type PlacementRow struct {
	GuildID         string `gorm:"primaryKey;size:255"`
	AgentID         string `gorm:"primaryKey;size:255"`
	LaunchID        string `gorm:"primaryKey;size:255"`
	OrganizationID  string `gorm:"size:255"`
	Generation      int64
	Attempts        int
	NodeID          string `gorm:"size:255"`
	NodeIncarnation string `gorm:"size:255"`
	// NodeEpoch is the node's record epoch the launch was last sent under, with NodeIncarnation.
	NodeEpoch   int64
	State       string `gorm:"size:32;not null"`
	LastReason  string `gorm:"size:64"`
	LastMessage string `gorm:"type:text"`
	// LastObserved is the last observed (not silence) failure reason among the attempts, which a
	// final failure names.
	LastObserved string `gorm:"size:64"`
	// LastCause is the last failed attempt's cause; LastFailure the fingerprint of the last observed
	// failure, which the repeated-failure rule compares.
	LastCause   string `gorm:"size:64"`
	LastFailure string `gorm:"type:text"`
	TriedNodes  string `gorm:"type:text"` // comma-separated
	// AttemptNodes are the nodes the launch's attempts were sent to, oldest first, comma-separated.
	AttemptNodes string `gorm:"type:text"`
	Payload      []byte
	AcceptedAt   time.Time
	DispatchedAt time.Time
	AckedAt      time.Time
	RetryAt      time.Time
	FailedAt     time.Time
	// PreparationID and ExpiresAt belong to a reserved row: a launch preparation's hold on its
	// node, kept until the expiry, on the database's clock. A reserved row has no launch yet.
	PreparationID string `gorm:"size:255;index"`
	ExpiresAt     time.Time
	// UpdatedAt is the database's time of the last write.
	UpdatedAt time.Time
}

func (PlacementRow) TableName() string { return "placements" }

// livePlacementStates are the states the partial unique index allows once per agent.
const livePlacementStates = `'accepted', 'dispatched', 'acknowledged', 'running', 'retry_wait'`

// PlacementStore keeps placements.
type PlacementStore interface {
	// SavePlacement writes a launch's placement, replacing the rows of the agent's other launches;
	// stopping tombstones stay. A row in state stopping is a tombstone and replaces nothing.
	SavePlacement(token int64, row PlacementRow) error
	// SaveMintedPlacement mints the agent's next generation and writes the row build makes with it,
	// in one fenced transaction, as SavePlacement does. acceptsManagerLaunch clears the guild's
	// launch error in the same transaction: a new launch of its manager is accepted.
	SaveMintedPlacement(token int64, guildID, agentID string, acceptsManagerLaunch bool, build func(generation int64) PlacementRow) (PlacementRow, error)
	// DeletePlacement removes an agent's placement rows other than its tombstones.
	DeletePlacement(token int64, guildID, agentID string) error
	// DeleteTombstone removes one launch's stopping tombstone.
	DeleteTombstone(token int64, guildID, agentID, launchID string) error
	// DeleteAllPlacements removes every placement row: desktop's start ends an earlier run's.
	DeleteAllPlacements(token int64) error
	// ListPlacements reads every placement row.
	ListPlacements() ([]PlacementRow, error)
	// GetPlacement reads one agent's placement row: of the launch named, or without one the live
	// row, else the newest. Reserved rows aren't placements of a launch and are never returned.
	GetPlacement(guildID, agentID, launchID string) (PlacementRow, bool, error)
	// SaveReservation writes a reserved row (no launch) expiring ttl from the database's now, and
	// returns that expiry.
	SaveReservation(token int64, row PlacementRow, ttl time.Duration) (time.Time, error)
	// DeleteReservation removes an agent's reserved row; DeleteReservations a preparation's.
	DeleteReservation(token int64, guildID, agentID string) error
	DeleteReservations(token int64, preparationID string) error
}

// PlacementReserved is the state of a launch preparation's hold on a node.
const PlacementReserved = "reserved"

// PlacementStopping is the state of a stopped launch's tombstone: the leader re-sends its stop
// while an inventory lists it, and removes it once one omits it.
const PlacementStopping = "stopping"

// ensurePlacementIndexes creates the partial unique index over live states.
func ensurePlacementIndexes(db *gorm.DB) error {
	if err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS placements_one_live_per_agent ON placements (guild_id, agent_id)
		WHERE state IN (` + livePlacementStates + `)`).Error; err != nil {
		return fmt.Errorf("create placements index: %w", err)
	}
	return nil
}

func (s *gormStore) dbNow() clause.Expr {
	if s.isPostgres() {
		return gorm.Expr("now()")
	}
	return gorm.Expr("CURRENT_TIMESTAMP")
}

func (s *gormStore) SavePlacement(token int64, row PlacementRow) error {
	return s.fenced(token, func(tx *gorm.DB) error { return s.savePlacement(tx, row) })
}

func (s *gormStore) SaveMintedPlacement(token int64, guildID, agentID string, acceptsManagerLaunch bool, build func(generation int64) PlacementRow) (PlacementRow, error) {
	var row PlacementRow
	err := s.fenced(token, func(tx *gorm.DB) error {
		generation, err := nextAgentGeneration(tx, guildID, agentID)
		if err != nil {
			return err
		}
		row = build(generation)
		if err := s.savePlacement(tx, row); err != nil {
			return err
		}
		if acceptsManagerLaunch {
			return clearGuildErrorForNewManagerLaunch(tx, guildID, agentID)
		}
		return nil
	})
	return row, err
}

func (s *gormStore) savePlacement(tx *gorm.DB, row PlacementRow) error {
	if row.State != PlacementStopping {
		if err := tx.Where("guild_id = ? AND agent_id = ? AND launch_id <> ? AND state <> ?",
			row.GuildID, row.AgentID, row.LaunchID, PlacementStopping).Delete(&PlacementRow{}).Error; err != nil {
			return err
		}
	}
	if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error; err != nil {
		return err
	}
	return tx.Model(&PlacementRow{}).
		Where("guild_id = ? AND agent_id = ? AND launch_id = ?", row.GuildID, row.AgentID, row.LaunchID).
		UpdateColumn("updated_at", s.dbNow()).Error
}

func (s *gormStore) SaveReservation(token int64, row PlacementRow, ttl time.Duration) (time.Time, error) {
	row.LaunchID, row.State = "", PlacementReserved
	var expires time.Time
	err := s.fenced(token, func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error; err != nil {
			return err
		}
		where := tx.Model(&PlacementRow{}).Where("guild_id = ? AND agent_id = ? AND launch_id = ''", row.GuildID, row.AgentID)
		if err := where.UpdateColumns(map[string]any{
			"expires_at": gorm.Expr(s.dbIn(ttl)), "updated_at": s.dbNow(),
		}).Error; err != nil {
			return err
		}
		return tx.Model(&PlacementRow{}).Select("expires_at").
			Where("guild_id = ? AND agent_id = ? AND launch_id = ''", row.GuildID, row.AgentID).
			Row().Scan(&expires)
	})
	return expires, err
}

func (s *gormStore) DeleteReservation(token int64, guildID, agentID string) error {
	return s.fenced(token, func(tx *gorm.DB) error {
		return tx.Where("guild_id = ? AND agent_id = ? AND state = ?", guildID, agentID, PlacementReserved).
			Delete(&PlacementRow{}).Error
	})
}

func (s *gormStore) DeleteReservations(token int64, preparationID string) error {
	return s.fenced(token, func(tx *gorm.DB) error {
		return tx.Where("preparation_id = ? AND state = ?", preparationID, PlacementReserved).
			Delete(&PlacementRow{}).Error
	})
}

func (s *gormStore) DeletePlacement(token int64, guildID, agentID string) error {
	return s.fenced(token, func(tx *gorm.DB) error {
		return tx.Where("guild_id = ? AND agent_id = ? AND state <> ?", guildID, agentID, PlacementStopping).
			Delete(&PlacementRow{}).Error
	})
}

func (s *gormStore) DeleteTombstone(token int64, guildID, agentID, launchID string) error {
	return s.fenced(token, func(tx *gorm.DB) error {
		return tx.Where("guild_id = ? AND agent_id = ? AND launch_id = ? AND state = ?",
			guildID, agentID, launchID, PlacementStopping).Delete(&PlacementRow{}).Error
	})
}

func (s *gormStore) DeleteAllPlacements(token int64) error {
	return s.fenced(token, func(tx *gorm.DB) error {
		return tx.Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(&PlacementRow{}).Error
	})
}

func (s *gormStore) GetPlacement(guildID, agentID, launchID string) (PlacementRow, bool, error) {
	q := s.db.Where("guild_id = ? AND agent_id = ? AND state <> ?", guildID, agentID, PlacementReserved)
	if launchID != "" {
		q = q.Where("launch_id = ?", launchID)
	}
	var rows []PlacementRow
	if err := q.Order("updated_at DESC").Find(&rows).Error; err != nil {
		return PlacementRow{}, false, err
	}
	if len(rows) == 0 {
		return PlacementRow{}, false, nil
	}
	for _, row := range rows {
		if strings.Contains(livePlacementStates, "'"+row.State+"'") {
			return row, true, nil
		}
	}
	return rows[0], true, nil
}

func (s *gormStore) ListPlacements() ([]PlacementRow, error) {
	var rows []PlacementRow
	err := s.db.Order("guild_id, agent_id").Find(&rows).Error
	return rows, err
}

// DeleteAllPlacementsForTest empties the placements table. It is for tests only.
func DeleteAllPlacementsForTest(s Store) error {
	g, ok := s.(*gormStore)
	if !ok {
		return errors.New("store: not a gorm store")
	}
	return g.db.Exec(`DELETE FROM placements`).Error
}

// InsertPlacementRowForTest inserts a row with no replacement and no fence, to show the index. It
// is for tests only.
func InsertPlacementRowForTest(s Store, row PlacementRow) error {
	g, ok := s.(*gormStore)
	if !ok {
		return errors.New("store: not a gorm store")
	}
	return g.db.Create(&row).Error
}
