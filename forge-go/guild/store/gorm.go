package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gorm.io/driver/postgres"
	gormsqlite "gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
	_ "modernc.org/sqlite"
)

const (
	DriverSQLite   = "sqlite"
	DriverPostgres = "postgres"
)

// schemaMigrationLockKey is the Postgres advisory lock that serializes schema migration.
const schemaMigrationLockKey int64 = 0x666f726765 // "forge"

type gormStore struct {
	db     *gorm.DB
	driver string // DriverSQLite or DriverPostgres
}

// NewGormStore initializes a new GORM-backed Store instance.
// Supported drivers are "sqlite" and "postgres".
// DSN is the data source name (e.g., file path for sqlite, connection string for postgres).
func NewGormStore(driverName, dsn string) (Store, error) {
	var dialector gorm.Dialector

	switch strings.ToLower(driverName) {
	case DriverSQLite:
		cleanDSN := normalizeSQLiteDSN(dsn)
		if err := ensureSQLiteDir(cleanDSN); err != nil {
			return nil, fmt.Errorf("failed to prepare sqlite directory: %w", err)
		}
		// Use the pure-Go modernc driver so SQLite works when binaries are built with CGO disabled.
		dialector = gormsqlite.New(gormsqlite.Config{
			DriverName: "sqlite",
			DSN:        cleanDSN,
		})
	case DriverPostgres:
		dialector = postgres.Open(normalizePostgresDSN(dsn))
	default:
		return nil, fmt.Errorf("unsupported database driver: %s", driverName)
	}

	db, err := gorm.Open(dialector, &gorm.Config{
		Logger: newGormLogger(),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to connect to database: %w", err)
	}
	if strings.ToLower(driverName) == DriverSQLite {
		if err := configureSQLite(db, normalizeSQLiteDSN(dsn)); err != nil {
			return nil, fmt.Errorf("failed to configure sqlite connection: %w", err)
		}
	}

	// Replicas start together on Postgres, and AutoMigrate is not safe to run concurrently: the
	// migration runs under an advisory lock held on one pinned connection.
	migrate := func(db *gorm.DB) error {
		// AutoMigrate adds a column but never changes a primary key, so the
		// binding table's new key column is migrated first.
		if err := migrateBindingAgentKey(db); err != nil {
			return fmt.Errorf("failed to add agent_id to the dependency_binding key: %w", err)
		}
		// AutoMigrate the schema
		if err := db.AutoMigrate(
			&GuildModel{}, &GuildRelaunchModel{}, &AgentModel{}, &GuildRoutes{},
			&DependencyWriteLock{},
			&Blueprint{}, &BlueprintSharedWithOrganization{}, &BlueprintCommand{},
			&BlueprintStarterPrompt{}, &Tag{}, &BlueprintTag{}, &BlueprintCategory{},
			&BlueprintReview{}, &CatalogAgentEntry{}, &BlueprintAgentLink{},
			&BlueprintGuild{}, &UserGuild{}, &AgentIcon{}, &BlueprintAgentIcon{},
			&Board{}, &BoardMessage{},
			&SecretMetadataModel{},
			&AppInstall{},
			&AppOrgBlueprint{},
			&AppSignerPin{},
			&AppGuildUpgrade{},
			&AppStoreSource{},
			&DependencyImplementation{}, &DependencyProfile{}, &DependencyBinding{}, &DependencyPersonalDefault{},
			&AppAgentEntry{}, &AgentOverride{},
			&AgentGeneration{}, &PlacementRow{},
			&DependencyEffectAgreement{}, &DependencyVersionCheck{},
			&GuildBinding{}, &DataMigration{},
			&OAuthProvider{},
		); err != nil {
			return fmt.Errorf("failed to auto-migrate database schema: %w", err)
		}
		if err := ensureLeaderTable(db); err != nil {
			return err
		}
		if err := ensurePlacementIndexes(db); err != nil {
			return err
		}
		if err := ensureEffectAgreementIndexes(db); err != nil {
			return err
		}
		if err := runSchemaParityMigrations(db); err != nil {
			return fmt.Errorf("failed to run schema parity migrations: %w", err)
		}
		if err := deleteStaleCatalogAgents(db); err != nil {
			return fmt.Errorf("failed to remove app classes from the global agent catalog: %w", err)
		}
		if err := stripManagerGuildSpecCopies(db); err != nil {
			return fmt.Errorf("failed to strip guild spec copies from guild manager rows: %w", err)
		}
		if err := recordDependencyDefaultsOf(db); err != nil {
			return fmt.Errorf("failed to record whose defaults stored chats read: %w", err)
		}

		return nil
	}
	if strings.ToLower(driverName) == DriverPostgres {
		err = db.Connection(func(conn *gorm.DB) error {
			if err := conn.Exec("SELECT pg_advisory_lock(?)", schemaMigrationLockKey).Error; err != nil {
				return fmt.Errorf("lock schema migration: %w", err)
			}
			defer conn.Exec("SELECT pg_advisory_unlock(?)", schemaMigrationLockKey)
			return migrate(conn.Session(&gorm.Session{NewDB: true}))
		})
	} else {
		err = migrate(db)
	}
	if err != nil {
		return nil, err
	}

	return &gormStore{db: db, driver: strings.ToLower(driverName)}, nil
}

func (s *gormStore) Add(orgID, name string) error {
	return s.db.Where(SecretMetadataModel{OrganizationID: orgID, Name: name}).FirstOrCreate(&SecretMetadataModel{OrganizationID: orgID, Name: name}).Error
}

func (s *gormStore) Remove(orgID, name string) bool {
	result := s.db.Where("organization_id = ? AND name = ?", orgID, name).Delete(&SecretMetadataModel{})
	return result.Error == nil && result.RowsAffected > 0
}

func (s *gormStore) Exists(orgID, name string) bool {
	var count int64
	return s.db.Model(&SecretMetadataModel{}).Where("organization_id = ? AND name = ?", orgID, name).Count(&count).Error == nil && count > 0
}

func (s *gormStore) List(orgID string) ([]string, error) {
	var names []string
	err := s.db.Model(&SecretMetadataModel{}).Where("organization_id = ?", orgID).Order("name ASC").Pluck("name", &names).Error
	return names, err
}

func newGormLogger() gormlogger.Interface {
	return gormlogger.New(
		log.New(os.Stdout, "\r\n", log.LstdFlags),
		gormlogger.Config{
			SlowThreshold:             time.Second,
			LogLevel:                  gormlogger.Warn,
			IgnoreRecordNotFoundError: true,
			Colorful:                  false,
		},
	)
}

func configureSQLite(db *gorm.DB, dsn string) error {
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}

	// SQLite is used as an embedded local metastore in the desktop flow. Keeping
	// a single shared connection avoids parallel writers fighting each other.
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	sqlDB.SetConnMaxLifetime(0)

	if err := applySQLitePragmas(sqlDB, dsn); err != nil {
		return err
	}

	return nil
}

func applySQLitePragmas(db *sql.DB, dsn string) error {
	if _, err := db.Exec(`PRAGMA busy_timeout = 5000;`); err != nil {
		return err
	}
	if isSQLiteFileDSN(dsn) {
		if _, err := db.Exec(`PRAGMA journal_mode = WAL;`); err != nil {
			return err
		}
		if _, err := db.Exec(`PRAGMA synchronous = NORMAL;`); err != nil {
			return err
		}
	}
	return nil
}

func runSchemaParityMigrations(db *gorm.DB) error {
	if db.Name() != DriverPostgres {
		return nil
	}

	// Align historic Forge schemas with Python SQLModel table/column names.
	queries := []string{
		// Python table names
		`DO $$
		BEGIN
			IF to_regclass('public.blueprint_shared_with_organization') IS NOT NULL
			   AND to_regclass('public.blueprintsharedwithorganization') IS NULL THEN
				ALTER TABLE blueprint_shared_with_organization RENAME TO blueprintsharedwithorganization;
			END IF;
		END $$;`,
		`DO $$
		BEGIN
			IF to_regclass('public.blueprint_review') IS NOT NULL
			   AND to_regclass('public.blueprint_reviews') IS NULL THEN
				ALTER TABLE blueprint_review RENAME TO blueprint_reviews;
			END IF;
		END $$;`,

		// Python review columns
		`DO $$
		BEGIN
			IF EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_name = 'blueprint_reviews' AND column_name = 'author_id'
			) THEN
				ALTER TABLE blueprint_reviews RENAME COLUMN author_id TO user_id;
			END IF;
		END $$;`,
		`DO $$
		BEGIN
			IF EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_name = 'blueprint_reviews' AND column_name = 'review_text'
			) THEN
				ALTER TABLE blueprint_reviews RENAME COLUMN review_text TO review;
			END IF;
		END $$;`,

		// Agents PK must be composite (id, guild_id), matching SQLModel.
		`ALTER TABLE IF EXISTS agents DROP CONSTRAINT IF EXISTS agents_pkey;`,
		`ALTER TABLE IF EXISTS agents ALTER COLUMN id SET NOT NULL;`,
		`ALTER TABLE IF EXISTS agents ALTER COLUMN guild_id SET NOT NULL;`,
		`ALTER TABLE IF EXISTS agents ADD CONSTRAINT agents_pkey PRIMARY KEY (id, guild_id);`,

		// Drop Go-only legacy columns so schema matches Python SQLModel exactly.
		`ALTER TABLE IF EXISTS blueprint_command DROP COLUMN IF EXISTS created_at;`,
		`ALTER TABLE IF EXISTS blueprint_starter_prompt DROP COLUMN IF EXISTS created_at;`,
		`ALTER TABLE IF EXISTS agent_entry DROP COLUMN IF EXISTS schema;`,
		`ALTER TABLE IF EXISTS agent_entry DROP COLUMN IF EXISTS icon;`,
		`ALTER TABLE IF EXISTS agent_entry DROP COLUMN IF EXISTS is_official;`,
		`ALTER TABLE IF EXISTS agent_entry DROP COLUMN IF EXISTS created_at;`,
		`ALTER TABLE IF EXISTS agent_entry DROP COLUMN IF EXISTS updated_at;`,
		`ALTER TABLE IF EXISTS guilds DROP COLUMN IF EXISTS gateway;`,
		`ALTER TABLE IF EXISTS guilds DROP COLUMN IF EXISTS created_at;`,
		`ALTER TABLE IF EXISTS guilds DROP COLUMN IF EXISTS updated_at;`,
		`ALTER TABLE IF EXISTS guilds DROP COLUMN IF EXISTS deleted_at;`,
		// Columns of app installs that catalog agent rows replaced.
		`ALTER TABLE IF EXISTS app_install DROP COLUMN IF EXISTS created_agent_classes;`,
		`ALTER TABLE IF EXISTS app_install DROP COLUMN IF EXISTS replaced_agent_entries;`,
	}

	for _, q := range queries {
		if err := db.Exec(q).Error; err != nil {
			return err
		}
	}
	return nil
}

// stripManagerGuildSpecCopies removes the guild spec copy older releases kept in each guild
// manager's properties. The manager's row is part of its guild, so the copy was fed back into every
// agent's spec. Guild managers now read the spec from the store.
func stripManagerGuildSpecCopies(db *gorm.DB) error {
	var managers []AgentModel
	if err := db.Where("id LIKE ?", "%#manager_agent").Find(&managers).Error; err != nil {
		return err
	}
	for i := range managers {
		changes, changed, err := withoutManagerSpecCopy(&managers[i])
		if err != nil {
			return err
		}
		if !changed {
			continue
		}
		if err := db.Model(&AgentModel{}).
			Where("guild_id = ? AND id = ?", managers[i].GuildID, managers[i].ID).
			Updates(changes).Error; err != nil {
			return err
		}
	}
	return nil
}

// withoutManagerSpecCopy returns the column updates that drop a manager row's guild spec copy.
func withoutManagerSpecCopy(agent *AgentModel) (map[string]interface{}, bool, error) {
	changes := map[string]interface{}{}
	if _, ok := agent.Properties["guild_spec"]; ok {
		props := JSONB{}
		for k, v := range agent.Properties {
			if k != "guild_spec" {
				props[k] = v
			}
		}
		changes["properties"] = props
	}
	if len(agent.SpecData) > 0 {
		var spec map[string]interface{}
		if err := json.Unmarshal(agent.SpecData, &spec); err == nil {
			if props, ok := spec["properties"].(map[string]interface{}); ok {
				if _, has := props["guild_spec"]; has {
					delete(props, "guild_spec")
					raw, err := json.Marshal(spec)
					if err != nil {
						return nil, false, err
					}
					changes["spec_data"] = RawJSON(raw)
				}
			}
		}
	}
	return changes, len(changes) > 0, nil
}

func ResolveDriverAndDSN(rawDSN string) (driverName string, dsn string) {
	trimmed := strings.TrimSpace(rawDSN)
	if isPostgresDSN(trimmed) {
		return DriverPostgres, normalizePostgresDSN(trimmed)
	}
	return DriverSQLite, normalizeSQLiteDSN(trimmed)
}

func isPostgresDSN(dsn string) bool {
	lower := strings.ToLower(strings.TrimSpace(dsn))
	return strings.HasPrefix(lower, "postgres://") ||
		strings.HasPrefix(lower, "postgresql://") ||
		strings.HasPrefix(lower, "postgresql+psycopg://") ||
		strings.HasPrefix(lower, "postgresql+psycopg2://") ||
		strings.HasPrefix(lower, "postgres:")
}

func normalizePostgresDSN(dsn string) string {
	out := strings.TrimSpace(dsn)
	replacer := strings.NewReplacer(
		"postgresql+psycopg://", "postgres://",
		"postgresql+psycopg2://", "postgres://",
		"postgresql://", "postgres://",
	)
	return replacer.Replace(out)
}

func normalizeSQLiteDSN(dsn string) string {
	clean := strings.TrimSpace(strings.TrimPrefix(dsn, "sqlite://"))
	return expandLeadingTilde(clean)
}

func expandLeadingTilde(path string) string {
	if path == "~" {
		home, err := os.UserHomeDir()
		if err == nil && home != "" {
			return home
		}
		return path
	}
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err == nil && home != "" {
			return filepath.Join(home, strings.TrimPrefix(path, "~/"))
		}
	}
	return path
}

func ensureSQLiteDir(dsn string) error {
	if dsn == "" || dsn == ":memory:" || strings.HasPrefix(dsn, "file:") {
		return nil
	}
	parent := filepath.Dir(dsn)
	if parent == "." || parent == "/" {
		return nil
	}
	return os.MkdirAll(parent, 0o755)
}

func isSQLiteFileDSN(dsn string) bool {
	switch {
	case dsn == "", dsn == ":memory:", strings.HasPrefix(dsn, "file::memory:"):
		return false
	case strings.HasPrefix(dsn, "file:"):
		return !strings.Contains(dsn, "mode=memory")
	default:
		return true
	}
}

func (s *gormStore) CreateGuild(guild *GuildModel) error {
	return s.db.Create(guild).Error
}

func (s *gormStore) CreateGuildWithAgents(guild *GuildModel, agents []AgentModel) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(guild).Error; err != nil {
			return err
		}
		for i := range agents {
			if err := tx.Create(&agents[i]).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *gormStore) GetGuild(id string) (*GuildModel, error) {
	var guild GuildModel
	err := s.db.Preload("Agents", inPositionOrder).Preload("Routes", inPositionOrder).Where("id = ?", id).First(&guild).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &guild, nil
}

func (s *gormStore) GetGuildByName(name string) (*GuildModel, error) {
	var guild GuildModel
	err := s.db.Preload("Agents", inPositionOrder).Preload("Routes", inPositionOrder).Where("name = ?", name).First(&guild).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &guild, nil
}

func (s *gormStore) ListGuilds() ([]GuildModel, error) {
	var guilds []GuildModel
	err := s.db.Preload("Agents", inPositionOrder).Preload("Routes", inPositionOrder).Find(&guilds).Error
	return guilds, err
}

// ServiceProperty marks a guild launched as a service in its properties.
const ServiceProperty = "forge_service"

// ServiceSharedProperty marks a service its owner shared with the whole organization
// (service-at-install.md, "Sharing a service with the organization").
const ServiceSharedProperty = "forge_service_shared"

// appRecordKey is the guild property naming the app a guild was launched from (guild.AppRecordKey,
// which this package can't import): {"id": ..., "version": ...}.
const appRecordKey = "forge_app"

// ForgeOnlyServiceProperty returns the first guild property among those only Forge writes (a
// service's mark and its shared flag) that properties carries, or "". A caller's spec, a
// blueprint and an app package may not carry them: a forged shared flag would make someone's
// guild the organization's service.
func ForgeOnlyServiceProperty(properties map[string]interface{}) string {
	for _, key := range []string{ServiceProperty, ServiceSharedProperty} {
		if _, ok := properties[key]; ok {
			return key
		}
	}
	return ""
}

// StripForgeOnlyServiceProperties removes the properties only Forge writes.
func StripForgeOnlyServiceProperties(properties map[string]interface{}) {
	delete(properties, ServiceProperty)
	delete(properties, ServiceSharedProperty)
}

// ListSharedServiceGuilds lists an organization's shared services of an app, filtering in SQL.
func (s *gormStore) ListSharedServiceGuilds(orgID, appID string) ([]GuildModel, error) {
	marked := "json_extract(properties, '$." + ServiceProperty + "') = 1 AND json_extract(properties, '$." +
		ServiceSharedProperty + "') = 1 AND json_extract(properties, '$." + appRecordKey + ".id') = ?"
	if s.driver == DriverPostgres {
		marked = "(properties ->> '" + ServiceProperty + "') = 'true' AND (properties ->> '" + ServiceSharedProperty +
			"') = 'true' AND (properties -> '" + appRecordKey + "' ->> 'id') = ?"
	}
	var guilds []GuildModel
	err := s.db.Where("organization_id = ?", orgID).Where(marked, appID).Order("id").Find(&guilds).Error
	return guilds, err
}

// ListServiceGuilds lists the guilds marked a service, filtering in SQL so a pass over services
// doesn't read every chat.
func (s *gormStore) ListServiceGuilds() ([]GuildModel, error) {
	marked := "json_extract(properties, '$." + ServiceProperty + "') = 1"
	if s.driver == DriverPostgres {
		marked = "(properties ->> '" + ServiceProperty + "') = 'true'"
	}
	var guilds []GuildModel
	err := s.db.Preload("Agents", inPositionOrder).Preload("Routes", inPositionOrder).
		Where(marked).Order("id").Find(&guilds).Error
	return guilds, err
}

func (s *gormStore) UpdateGuildStatus(id string, status GuildStatus) error {
	result := s.db.Model(&GuildModel{}).Where("id = ?", id).Update("status", status)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *gormStore) UpdateGuild(guild *GuildModel) error {
	return s.db.Save(guild).Error
}

func (s *gormStore) DeleteGuild(id string) error {
	result := s.db.Where("id = ?", id).Delete(&GuildModel{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *gormStore) PurgeGuild(guild *GuildModel) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		var boards []Board
		if err := tx.Where("guild_id = ?", guild.ID).Find(&boards).Error; err != nil {
			return err
		}
		for _, board := range boards {
			if err := tx.Unscoped().Where("board_id = ?", board.ID).Delete(&BoardMessage{}).Error; err != nil {
				return err
			}
		}
		deletions := []struct {
			query any
			where string
		}{
			{&Board{}, "guild_id = ?"},
			{&UserGuild{}, "guild_id = ?"},
			{&BlueprintGuild{}, "guild_id = ?"},
			{&GuildRelaunchModel{}, "guild_id = ?"},
			{&AppGuildUpgrade{}, "guild_id = ?"},
			{&GuildRoutes{}, "guild_id = ?"},
			{&AgentModel{}, "guild_id = ?"},
			{&AgentGeneration{}, "guild_id = ?"},
			{&GuildBinding{}, "guild_id = ?"},
		}
		for _, deletion := range deletions {
			if err := tx.Unscoped().Where(deletion.where, guild.ID).Delete(deletion.query).Error; err != nil {
				return err
			}
		}
		return tx.Unscoped().Where("id = ?", guild.ID).Delete(&GuildModel{}).Error
	})
}

func (s *gormStore) CreateGuildRelaunch(entry *GuildRelaunchModel) error {
	return s.db.Create(entry).Error
}

func (s *gormStore) CreateAgent(agent *AgentModel) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		position, err := nextPosition(tx, &AgentModel{}, agent.GuildID)
		if err != nil {
			return err
		}
		agent.Position = position
		return tx.Create(agent).Error
	})
}

// nextPosition returns the position after the last agent or route of a guild,
// so rows added one at a time keep their order, as in rusticai-core.
func nextPosition(tx *gorm.DB, model interface{}, guildID *string) (int, error) {
	var last *int
	if err := tx.Model(model).Where("guild_id = ?", guildID).Select("MAX(position)").Scan(&last).Error; err != nil {
		return 0, err
	}
	if last == nil {
		return 0, nil
	}
	return *last + 1, nil
}

// inPositionOrder loads a guild's agents or routes in the order its spec
// listed them.
func inPositionOrder(db *gorm.DB) *gorm.DB {
	return db.Order("position ASC, id ASC")
}

func (s *gormStore) GetAgent(guildID, id string) (*AgentModel, error) {
	var agent AgentModel
	err := s.db.Where("guild_id = ? AND id = ?", guildID, id).First(&agent).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &agent, nil
}

func (s *gormStore) ListAgentsByGuild(guildID string) ([]AgentModel, error) {
	var agents []AgentModel
	err := s.db.Where("guild_id = ?", guildID).Scopes(inPositionOrder).Find(&agents).Error
	return agents, err
}

func (s *gormStore) UpdateAgentStatus(guildID, id string, status AgentStatus) error {
	result := s.db.Model(&AgentModel{}).Where("guild_id = ? AND id = ?", guildID, id).Update("status", status)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *gormStore) UpdateAgent(agent *AgentModel) error {
	return s.db.Save(agent).Error
}

func (s *gormStore) DeleteAgent(guildID, id string) error {
	result := s.db.Where("guild_id = ? AND id = ?", guildID, id).Delete(&AgentModel{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *gormStore) CreateGuildRoute(route *GuildRoutes) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		position, err := nextPosition(tx, &GuildRoutes{}, route.GuildID)
		if err != nil {
			return err
		}
		route.Position = position
		return tx.Create(route).Error
	})
}

func (s *gormStore) UpdateGuildRouteStatus(guildID, routeID string, status RouteStatus) error {
	result := s.db.Model(&GuildRoutes{}).
		Where("guild_id = ? AND id = ?", guildID, routeID).
		Update("status", status)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *gormStore) ProcessHeartbeatStatus(
	guildID, agentID string,
	agentStatus AgentStatus,
	guildStatus GuildStatus,
) (effectiveAgentStatus AgentStatus, agentFound bool, err error) {
	return s.RecordLaunchStatus(guildID, agentID, LaunchStatusUpdate{
		AgentStatus: &agentStatus,
		GuildStatus: &guildStatus,
	})
}

func (s *gormStore) RecordLaunchStatus(
	guildID, agentID string,
	update LaunchStatusUpdate,
) (effectiveAgentStatus AgentStatus, agentFound bool, err error) {
	if update.AgentStatus != nil {
		effectiveAgentStatus = *update.AgentStatus
	}

	err = s.db.Transaction(func(tx *gorm.DB) error {
		var guild GuildModel
		if err := tx.Where("id = ?", guildID).First(&guild).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}

		var agent AgentModel
		if err := tx.Where("guild_id = ? AND id = ?", guildID, agentID).First(&agent).Error; err == nil {
			agentFound = true
			effectiveAgentStatus = agent.Status
			if agent.Status != AgentStatusDeleted {
				changes := map[string]interface{}{}
				status := agent.Status
				if update.AgentStatus != nil {
					status = *update.AgentStatus
				}
				if update.SetLastError {
					changes["last_error"] = update.LastError
					if update.LastError.IsNull() && status == AgentStatusError {
						status = AgentStatusPendingLaunch
					}
				}
				if status != agent.Status {
					changes["status"] = status
				}
				effectiveAgentStatus = status
				if len(changes) > 0 {
					if err := tx.Model(&AgentModel{}).
						Where("guild_id = ? AND id = ?", guildID, agentID).
						Updates(changes).Error; err != nil {
						return err
					}
				}
			}
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		// A stopping or stopped guild keeps its status: health reports of agents being stopped
		// must not bring it back.
		if update.GuildStatus != nil && guild.Status != *update.GuildStatus &&
			guild.Status != GuildStatusStopping && guild.Status != GuildStatusStopped {
			if err := tx.Model(&GuildModel{}).Where("id = ?", guildID).
				Update("status", *update.GuildStatus).Error; err != nil {
				return err
			}
		}
		return nil
	})

	return effectiveAgentStatus, agentFound, err
}

func (s *gormStore) SetGuildError(guildID string, lastError NullableJSON) error {
	result := s.db.Model(&GuildModel{}).Where("id = ?", guildID).
		Updates(map[string]interface{}{"status": GuildStatusError, "last_error": lastError})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *gormStore) ClearLaunchFailures(guildID string, agentIDs []string) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		var guild GuildModel
		if err := tx.Where("id = ?", guildID).First(&guild).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		guildChanges := map[string]interface{}{"last_error": NullableJSON(nil)}
		if guild.Status == GuildStatusError {
			guildChanges["status"] = GuildStatusPendingLaunch
		}
		if err := tx.Model(&GuildModel{}).Where("id = ?", guildID).Updates(guildChanges).Error; err != nil {
			return err
		}
		return clearAgentFailures(tx, guildID, agentIDs, "")
	})
}

func (s *gormStore) ClearAgentLaunchFailures(guildID string, agentIDs []string) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("id = ?", guildID).First(&GuildModel{}).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		return clearAgentFailures(tx, guildID, agentIDs, guildID+"#manager_agent")
	})
}

// clearAgentFailures forgets the recorded launch failures of the guild's agents (nil: all of
// them, empty: none), leaving out the agent named by except.
func clearAgentFailures(tx *gorm.DB, guildID string, agentIDs []string, except string) error {
	if agentIDs != nil && len(agentIDs) == 0 {
		return nil
	}
	scope := func(q *gorm.DB) *gorm.DB {
		q = q.Where("guild_id = ?", guildID)
		if agentIDs != nil {
			q = q.Where("id IN ?", agentIDs)
		}
		if except != "" {
			q = q.Where("id <> ?", except)
		}
		return q
	}
	if err := scope(tx.Model(&AgentModel{})).Update("last_error", NullableJSON(nil)).Error; err != nil {
		return err
	}
	return scope(tx.Model(&AgentModel{})).Where("status = ?", AgentStatusError).Update("status", AgentStatusPendingLaunch).Error
}

func (s *gormStore) Close() error {
	db, err := s.db.DB()
	if err != nil {
		return err
	}
	return db.Close()
}

func (s *gormStore) CreateBoard(board *Board) error {
	return s.db.Create(board).Error
}

func (s *gormStore) GetBoard(id string) (*Board, error) {
	var board Board
	err := s.db.Where("id = ?", id).First(&board).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &board, nil
}

func (s *gormStore) GetBoardsByGuild(guildID string) ([]Board, error) {
	var boards []Board
	err := s.db.Where("guild_id = ?", guildID).Find(&boards).Error
	return boards, err
}

func (s *gormStore) AddMessageToBoard(boardID, messageID string) error {
	// Check board exists
	var board Board
	if err := s.db.Where("id = ?", boardID).First(&board).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}

	// Check for duplicate
	var existing BoardMessage
	err := s.db.Where("board_id = ? AND message_id = ?", boardID, messageID).First(&existing).Error
	if err == nil {
		return ErrConflict
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}

	return s.db.Create(&BoardMessage{BoardID: boardID, MessageID: messageID}).Error
}

func (s *gormStore) GetBoardMessageIDs(boardID string) ([]string, error) {
	// Check board exists
	var board Board
	if err := s.db.Where("id = ?", boardID).First(&board).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}

	var ids []string
	err := s.db.Model(&BoardMessage{}).Where("board_id = ?", boardID).Pluck("message_id", &ids).Error
	return ids, err
}

func (s *gormStore) RemoveMessageFromBoard(boardID, messageID string) error {
	// Check board exists
	var board Board
	if err := s.db.Where("id = ?", boardID).First(&board).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}

	// Check message exists on board
	var msg BoardMessage
	if err := s.db.Where("board_id = ? AND message_id = ?", boardID, messageID).First(&msg).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}

	return s.db.Where("board_id = ? AND message_id = ?", boardID, messageID).Delete(&BoardMessage{}).Error
}
