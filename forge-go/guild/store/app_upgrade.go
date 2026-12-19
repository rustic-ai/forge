package store

import (
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Update statuses. An update is active while it is preparing, waiting
// (pending_restart), switching or starting.
const (
	UpgradePreparing      = "preparing"
	UpgradePendingRestart = "pending_restart"
	UpgradeSwitching      = "switching"
	UpgradeStarting       = "starting"
	UpgradeDone           = "done"
	UpgradeFailed         = "failed"
	UpgradeRolledBack     = "rolled_back"
	UpgradeCancelled      = "cancelled"
	UpgradeNeedsAttention = "needs_attention"
)

// UpgradeActive reports whether an update in this status is still in flight.
func UpgradeActive(status string) bool {
	switch status {
	case UpgradePreparing, UpgradePendingRestart, UpgradeSwitching, UpgradeStarting:
		return true
	}
	return false
}

// AppGuildUpgrade is one update of a chat (guild) to another version of the
// app it runs.
type AppGuildUpgrade struct {
	ID          string `gorm:"primaryKey" json:"id"`
	GuildID     string `gorm:"index" json:"guild_id"`
	AppID       string `json:"app_id"`
	FromVersion string `json:"from_version"`
	ToVersion   string `json:"to_version"`
	Status      string `gorm:"index" json:"status"`
	// Apply is restart_now or next_restart.
	Apply string `json:"apply"`
	// Step names what a running update is doing, for progress.
	Step string `json:"step,omitempty"`
	// Plan holds the new version's rows and the fingerprint of the rows they
	// replace; Snapshot the rows just before the switch, for rollback.
	Plan     RawJSON `gorm:"type:jsonb" json:"-"`
	Snapshot RawJSON `gorm:"type:jsonb" json:"-"`
	// Owner and LeaseUntil: the server running steps that need a claim.
	Owner      string     `json:"-"`
	LeaseUntil *time.Time `json:"-"`
	Problem    string     `json:"problem,omitempty"`
	// PreparationID names the update's preparation run, which lives in the leader's memory.
	PreparationID string `json:"preparation_id,omitempty"`
	// Preparation is the final snapshot of a preparation run that failed with units, saved with
	// the change to failed, since the run itself is lost with the leader's memory. It lasts as
	// long as the row.
	Preparation RawJSON    `gorm:"type:jsonb" json:"-"`
	CreatedBy   string     `json:"created_by"`
	CreatedAt   time.Time  `gorm:"autoCreateTime" json:"created_at"`
	UpdatedAt   time.Time  `gorm:"autoUpdateTime" json:"updated_at"`
	FinishedAt  *time.Time `json:"finished_at,omitempty"`
	// ActiveGuildID is GuildID while the update is active and NULL after.
	// Its unique index allows one active update per guild, across servers.
	ActiveGuildID *string `gorm:"uniqueIndex" json:"-"`
}

func (AppGuildUpgrade) TableName() string {
	return "app_guild_upgrade"
}

// GuildAppRows are the rows of a guild that belong to its app, plus the
// guild-level fields an update changes. They are an update's plan and its
// rollback snapshot.
type GuildAppRows struct {
	Properties    JSONB         `json:"properties"`
	SpecData      RawJSON       `json:"spec_data"`
	DependencyMap JSONB         `json:"dependency_map"`
	Agents        []AgentModel  `json:"agents"`
	Routes        []GuildRoutes `json:"routes"`
	BlueprintID   string        `json:"blueprint_id"`
	// Bindings are the guild's bindings after the switch: a renamed field's
	// binding follows it, and the ranges are the new version's
	// (guild-dependencies.md, "Keeping the binding"). They replace the
	// guild's only when ReplaceBindings is set, so rows saved before
	// bindings were kept leave them as they are.
	Bindings        []GuildBinding `json:"bindings,omitempty"`
	ReplaceBindings bool           `json:"replace_bindings,omitempty"`
}

// AppUpgradeStore manages chat updates.
type AppUpgradeStore interface {
	// CreateAppGuildUpgrade inserts an active update; ErrConflict when the
	// guild already has one.
	CreateAppGuildUpgrade(upgrade *AppGuildUpgrade) error
	GetAppGuildUpgrade(id string) (*AppGuildUpgrade, error)
	// GetActiveAppGuildUpgrade returns the guild's update in flight, or
	// ErrNotFound.
	GetActiveAppGuildUpgrade(guildID string) (*AppGuildUpgrade, error)
	ListAppGuildUpgrades(guildID string) ([]AppGuildUpgrade, error)
	// ListActiveAppGuildUpgrades lists every update in flight.
	ListActiveAppGuildUpgrades() ([]AppGuildUpgrade, error)
	// SetAppGuildUpgradeStatus moves an update from one of the given
	// statuses to status; ErrConflict when it is in none of them. Leaving
	// the active statuses frees the guild for another update.
	SetAppGuildUpgradeStatus(id string, from []string, status, step, problem string) error
	// FailAppGuildUpgradePreparation moves an update from one of the given statuses to failed,
	// as SetAppGuildUpgradeStatus does, and saves its preparation run's final snapshot in the
	// same write.
	FailAppGuildUpgradePreparation(id string, from []string, problem string, preparation RawJSON) error
	// ClaimAppGuildUpgrade takes or renews an update's lease for owner. It
	// fails with ErrConflict while another owner's lease runs.
	ClaimAppGuildUpgrade(id, owner string, until time.Time) error
	SaveAppGuildUpgradeSnapshot(id string, snapshot RawJSON) error
	// SetAppGuildUpgradePreparation records the id of the update's preparation run.
	SetAppGuildUpgradePreparation(id, preparationID string) error

	// ReadGuildAppRows reads the guild's rows with the given agent and
	// route ids, for a snapshot.
	ReadGuildAppRows(guildID string, agentIDs, routeIDs []string) (*GuildAppRows, error)
	// ReplaceGuildAppRows replaces a guild's app rows in one transaction:
	// the guild's properties, spec and dependencies; agents in rows are
	// saved (updated or inserted); agents in removeAgents that aren't in
	// rows are marked deleted (or removed, with hardDelete); routes in
	// removeRoutes are marked deleted (or removed) and rows' routes are
	// inserted; the guild manager's row is removed; the guild is pointed at
	// rows' blueprint.
	ReplaceGuildAppRows(guildID string, rows *GuildAppRows, removeAgents, removeRoutes []string, hardDelete bool) error
	// UpdateGuildProperties replaces only a guild's properties.
	UpdateGuildProperties(guildID string, properties JSONB) error
	// ListGuildsForBlueprint lists the ids of guilds launched from a
	// blueprint.
	ListGuildsForBlueprint(blueprintID string) ([]string, error)
	// ReplaceCatalogAgent writes a catalog agent row, replacing the row for
	// its class if there is one.
	ReplaceCatalogAgent(agent *CatalogAgentEntry) error
}

var _ AppUpgradeStore = (*gormStore)(nil)

func (s *gormStore) CreateAppGuildUpgrade(upgrade *AppGuildUpgrade) error {
	if UpgradeActive(upgrade.Status) {
		guildID := upgrade.GuildID
		upgrade.ActiveGuildID = &guildID
	}
	err := s.db.Create(upgrade).Error
	if err != nil && isUniqueViolation(err) {
		return ErrConflict
	}
	return err
}

func isUniqueViolation(err error) bool {
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "unique") || strings.Contains(message, "duplicate key")
}

func (s *gormStore) GetAppGuildUpgrade(id string) (*AppGuildUpgrade, error) {
	var upgrade AppGuildUpgrade
	if err := s.db.Where("id = ?", id).First(&upgrade).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &upgrade, nil
}

func (s *gormStore) GetActiveAppGuildUpgrade(guildID string) (*AppGuildUpgrade, error) {
	var upgrade AppGuildUpgrade
	if err := s.db.Where("active_guild_id = ?", guildID).First(&upgrade).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &upgrade, nil
}

func (s *gormStore) ListAppGuildUpgrades(guildID string) ([]AppGuildUpgrade, error) {
	var upgrades []AppGuildUpgrade
	err := s.db.Where("guild_id = ?", guildID).Order("created_at DESC").Find(&upgrades).Error
	return upgrades, err
}

func (s *gormStore) ListActiveAppGuildUpgrades() ([]AppGuildUpgrade, error) {
	var upgrades []AppGuildUpgrade
	err := s.db.Where("active_guild_id IS NOT NULL").Order("created_at ASC").Find(&upgrades).Error
	return upgrades, err
}

func (s *gormStore) SetAppGuildUpgradeStatus(id string, from []string, status, step, problem string) error {
	return s.setAppGuildUpgradeStatus(id, from, status, step, problem, nil)
}

func (s *gormStore) FailAppGuildUpgradePreparation(id string, from []string, problem string, preparation RawJSON) error {
	return s.setAppGuildUpgradeStatus(id, from, UpgradeFailed, "", problem, preparation)
}

// setAppGuildUpgradeStatus is one guarded write of the status, and of the preparation snapshot
// when there is one.
func (s *gormStore) setAppGuildUpgradeStatus(id string, from []string, status, step, problem string, preparation RawJSON) error {
	updates := map[string]interface{}{"status": status, "step": step}
	if len(preparation) > 0 {
		updates["preparation"] = preparation
	}
	if problem != "" {
		updates["problem"] = problem
	}
	if !UpgradeActive(status) {
		now := time.Now().UTC()
		updates["active_guild_id"] = nil
		updates["finished_at"] = &now
		updates["owner"] = ""
		updates["lease_until"] = nil
	}
	query := s.db.Model(&AppGuildUpgrade{}).Where("id = ?", id)
	if len(from) > 0 {
		query = query.Where("status IN ?", from)
	}
	result := query.Updates(updates)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		if _, err := s.GetAppGuildUpgrade(id); err != nil {
			return err
		}
		return ErrConflict
	}
	return nil
}

func (s *gormStore) ClaimAppGuildUpgrade(id, owner string, until time.Time) error {
	now := time.Now().UTC()
	result := s.db.Model(&AppGuildUpgrade{}).
		Where("id = ? AND active_guild_id IS NOT NULL", id).
		Where("owner = ? OR owner = '' OR owner IS NULL OR lease_until IS NULL OR lease_until < ?", owner, now).
		Updates(map[string]interface{}{"owner": owner, "lease_until": until.UTC()})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrConflict
	}
	return nil
}

func (s *gormStore) SetAppGuildUpgradePreparation(id, preparationID string) error {
	result := s.db.Model(&AppGuildUpgrade{}).Where("id = ?", id).Update("preparation_id", preparationID)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *gormStore) SaveAppGuildUpgradeSnapshot(id string, snapshot RawJSON) error {
	var value interface{} = snapshot
	if len(snapshot) == 0 {
		value = gorm.Expr("NULL")
	}
	return s.db.Model(&AppGuildUpgrade{}).Where("id = ?", id).Update("snapshot", value).Error
}

func (s *gormStore) ReadGuildAppRows(guildID string, agentIDs, routeIDs []string) (*GuildAppRows, error) {
	guild, err := s.GetGuild(guildID)
	if err != nil {
		return nil, err
	}
	rows := &GuildAppRows{
		Properties:    guild.Properties,
		SpecData:      guild.SpecData,
		DependencyMap: guild.DependencyMap,
	}
	wantAgents := map[string]bool{}
	for _, id := range agentIDs {
		wantAgents[id] = true
	}
	for _, agent := range guild.Agents {
		if wantAgents[agent.ID] {
			agent.Guild = nil
			rows.Agents = append(rows.Agents, agent)
		}
	}
	wantRoutes := map[string]bool{}
	for _, id := range routeIDs {
		wantRoutes[id] = true
	}
	for _, route := range guild.Routes {
		if wantRoutes[route.ID] {
			route.Guild = nil
			rows.Routes = append(rows.Routes, route)
		}
	}
	var link BlueprintGuild
	if err := s.db.Where("guild_id = ?", guildID).First(&link).Error; err == nil {
		rows.BlueprintID = link.BlueprintID
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	bindings, err := s.ListGuildBindings(guildID)
	if err != nil {
		return nil, err
	}
	rows.Bindings, rows.ReplaceBindings = bindings, true
	return rows, nil
}

// guildManagerSuffix ends the id of a guild's manager agent row.
const guildManagerSuffix = "#manager_agent"

func (s *gormStore) ReplaceGuildAppRows(guildID string, rows *GuildAppRows, removeAgents, removeRoutes []string, hardDelete bool) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&GuildModel{}).Where("id = ?", guildID).Updates(map[string]interface{}{
			"properties":     rows.Properties,
			"spec_data":      rows.SpecData,
			"dependency_map": rows.DependencyMap,
		})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrNotFound
		}
		if rows.ReplaceBindings {
			if err := replaceGuildBindings(tx, guildID, rows.Bindings); err != nil {
				return err
			}
		}
		keep := map[string]bool{}
		for i := range rows.Agents {
			agent := rows.Agents[i]
			agent.GuildID = &guildID
			agent.Guild = nil
			keep[agent.ID] = true
			if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&agent).Error; err != nil {
				return err
			}
		}
		// The guild manager's row holds the spec it was started with, and
		// every agent spawned before the next manager registers itself again
		// reads the guild spec with that row in it. Left in place, the agents
		// would load the previous version's spec nested inside it, so the row
		// goes: the manager the switch starts writes it again.
		if err := tx.Where("guild_id = ? AND id = ?", guildID, guildID+guildManagerSuffix).Delete(&AgentModel{}).Error; err != nil {
			return err
		}
		var gone []string
		for _, id := range removeAgents {
			if !keep[id] {
				gone = append(gone, id)
			}
		}
		if len(gone) > 0 {
			query := tx.Where("guild_id = ? AND id IN ?", guildID, gone)
			var err error
			if hardDelete {
				err = query.Delete(&AgentModel{}).Error
			} else {
				err = query.Model(&AgentModel{}).Update("status", AgentStatusDeleted).Error
			}
			if err != nil {
				return err
			}
		}
		keepRoutes := map[string]bool{}
		for i := range rows.Routes {
			keepRoutes[rows.Routes[i].ID] = true
		}
		var goneRoutes []string
		for _, id := range removeRoutes {
			if !keepRoutes[id] {
				goneRoutes = append(goneRoutes, id)
			}
		}
		if len(goneRoutes) > 0 {
			query := tx.Where("guild_id = ? AND id IN ?", guildID, goneRoutes)
			var err error
			if hardDelete {
				err = query.Delete(&GuildRoutes{}).Error
			} else {
				err = query.Model(&GuildRoutes{}).Update("status", RouteStatusDeleted).Error
			}
			if err != nil {
				return err
			}
		}
		for i := range rows.Routes {
			route := rows.Routes[i]
			route.GuildID = &guildID
			route.Guild = nil
			if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&route).Error; err != nil {
				return err
			}
		}
		if rows.BlueprintID != "" {
			link := BlueprintGuild{GuildID: guildID, BlueprintID: rows.BlueprintID}
			if err := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "guild_id"}},
				DoUpdates: clause.AssignmentColumns([]string{"blueprint_id"}),
			}).Create(&link).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *gormStore) UpdateGuildProperties(guildID string, properties JSONB) error {
	result := s.db.Model(&GuildModel{}).Where("id = ?", guildID).Update("properties", properties)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *gormStore) ListGuildsForBlueprint(blueprintID string) ([]string, error) {
	var ids []string
	err := s.db.Model(&BlueprintGuild{}).Where("blueprint_id = ?", blueprintID).Order("guild_id ASC").Pluck("guild_id", &ids).Error
	return ids, err
}

// ReplaceCatalogAgent writes a catalog agent row, replacing the row for its
// class if there is one. Links from blueprints are kept.
func (s *gormStore) ReplaceCatalogAgent(agent *CatalogAgentEntry) error {
	row := *agent
	row.Blueprints = nil
	return s.db.Omit("Blueprints").Save(&row).Error
}
