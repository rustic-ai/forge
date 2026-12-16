package store

import (
	"fmt"

	"gorm.io/gorm"
)

// migrateBindingAgentKey adds agent_id to dependency_binding's primary key
// in a database from before agent defaults (agent-and-personal-defaults.md,
// "The table's key"). AutoMigrate would add the column but keep the old key,
// so an agent default and a key default for the same need would overwrite
// each other, and an upsert naming the new key would find no constraint to
// match. It reads the key itself, not the column: a database an earlier build
// gave the column through AutoMigrate still has the old key. A table already
// keyed by agent_id, or no table, is left to AutoMigrate. It runs in one
// transaction: DDL is transactional on both databases.
func migrateBindingAgentKey(db *gorm.DB) error {
	migrator := db.Migrator()
	if !migrator.HasTable(&DependencyBinding{}) {
		return nil
	}
	hasColumn, keyed, err := bindingAgentColumn(db)
	if err != nil || keyed {
		return err
	}
	agentID := "''"
	if hasColumn {
		agentID = "COALESCE(agent_id, '')"
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if tx.Name() == DriverPostgres {
			queries := []string{`ALTER TABLE dependency_binding ADD COLUMN agent_id text NOT NULL DEFAULT ''`}
			if hasColumn {
				queries = []string{
					`UPDATE dependency_binding SET agent_id = '' WHERE agent_id IS NULL`,
					`ALTER TABLE dependency_binding ALTER COLUMN agent_id SET DEFAULT ''`,
					`ALTER TABLE dependency_binding ALTER COLUMN agent_id SET NOT NULL`,
				}
			}
			for _, q := range append(queries,
				`ALTER TABLE dependency_binding DROP CONSTRAINT IF EXISTS dependency_binding_pkey`,
				`ALTER TABLE dependency_binding ADD CONSTRAINT dependency_binding_pkey PRIMARY KEY (org_id, level, app_id, agent_id, need_key, need_type)`,
			) {
				if err := tx.Exec(q).Error; err != nil {
					return err
				}
			}
			return nil
		}
		// SQLite can't change a table's key: rebuild the table. Its index
		// is dropped first, so the new table can take the same name.
		for _, q := range []string{
			`DROP INDEX IF EXISTS idx_dependency_binding_profile_id`,
			`ALTER TABLE dependency_binding RENAME TO dependency_binding_before_agents`,
		} {
			if err := tx.Exec(q).Error; err != nil {
				return err
			}
		}
		if err := tx.Migrator().CreateTable(&DependencyBinding{}); err != nil {
			return err
		}
		for _, q := range []string{
			`INSERT INTO dependency_binding (org_id, level, app_id, agent_id, need_key, need_type, profile_id, updated_at)
				SELECT org_id, level, app_id, ` + agentID + `, need_key, need_type, profile_id, updated_at FROM dependency_binding_before_agents`,
			`DROP TABLE dependency_binding_before_agents`,
		} {
			if err := tx.Exec(q).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// bindingAgentColumn reports whether dependency_binding has agent_id, and
// whether agent_id is part of its primary key. It asks each database's own
// catalog: the drivers' column types don't all say which columns are keyed.
func bindingAgentColumn(db *gorm.DB) (hasColumn, keyed bool, err error) {
	if !db.Migrator().HasColumn(&DependencyBinding{}, "AgentID") {
		return false, false, nil
	}
	var count int64
	if db.Name() == DriverPostgres {
		err = db.Raw(`SELECT COUNT(*) FROM information_schema.table_constraints c
			JOIN information_schema.key_column_usage k
			  ON k.constraint_name = c.constraint_name AND k.table_schema = c.table_schema AND k.table_name = c.table_name
			WHERE c.constraint_type = 'PRIMARY KEY' AND c.table_schema = current_schema()
			  AND c.table_name = 'dependency_binding' AND k.column_name = 'agent_id'`).Scan(&count).Error
	} else {
		err = db.Raw(`SELECT COUNT(*) FROM pragma_table_info('dependency_binding') WHERE name = 'agent_id' AND pk > 0`).Scan(&count).Error
	}
	if err != nil {
		return true, false, fmt.Errorf("read dependency_binding's key: %w", err)
	}
	return true, count > 0, nil
}

// recordDependencyDefaultsOf has every stored chat that doesn't say whose
// own defaults it reads read its owner's, as its effects do
// (agent-and-personal-defaults.md, "Whose defaults a resolution reads"). A
// chat from before Forge recorded it then reads them on every path: a
// relaunch, an app update, an effect check and an agent the manager adds.
// A launch records the property itself, empty for one with no person, so
// a chat that has it is left as it is; running again changes nothing.
func recordDependencyDefaultsOf(db *gorm.DB) error {
	var guilds []GuildModel
	return db.Model(&GuildModel{}).Select("id", "created_by", "properties").
		FindInBatches(&guilds, 200, func(tx *gorm.DB, _ int) error {
			for i := range guilds {
				if _, ok := guilds[i].Properties[DependencyDefaultsOfProperty]; ok {
					continue
				}
				properties := JSONB{}
				for key, value := range guilds[i].Properties {
					properties[key] = value
				}
				properties[DependencyDefaultsOfProperty] = guilds[i].CreatedBy
				if err := db.Model(&GuildModel{}).Where("id = ?", guilds[i].ID).
					Update("properties", properties).Error; err != nil {
					return err
				}
			}
			return nil
		}).Error
}
