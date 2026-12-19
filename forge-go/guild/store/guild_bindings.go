package store

import (
	"errors"
	"sort"
	"time"

	"gorm.io/gorm"
)

// GuildBinding is one of a guild's bindings: the service a launch field of it
// was given at its first launch (guild-dependencies.md, "Keeping the
// binding"). Only Forge writes these rows; nothing a caller sends (a guild
// spec, a blueprint's properties, a launch configuration) adds or changes one.
type GuildBinding struct {
	GuildID string `gorm:"primaryKey;column:guild_id" json:"guild_id"`
	Field   string `gorm:"primaryKey;column:field" json:"field"`
	// BoundGuildID is the service: indexed, so "which guilds require this
	// one" is one query.
	BoundGuildID string `gorm:"column:bound_guild_id;index:idx_guild_bindings_bound_guild_id;not null" json:"bound_guild_id"`
	AppID        string `gorm:"column:app_id;not null" json:"app_id"`
	// Version is the range of the app's versions the guild's app takes, ""
	// for any.
	Version  string `gorm:"column:version" json:"version,omitempty"`
	Required bool   `gorm:"column:required" json:"required,omitempty"`
	OrgID    string `gorm:"column:org_id;index" json:"org_id"`
}

func (GuildBinding) TableName() string { return "guild_bindings" }

// GuildDependent is a binding to a guild with the guild that holds it.
type GuildDependent struct {
	Binding GuildBinding
	// Guild is the dependent's row, without its agents and routes.
	Guild GuildModel
}

// BindingStore keeps guilds' bindings.
type BindingStore interface {
	// ReplaceGuildBindings replaces a guild's bindings in one transaction.
	ReplaceGuildBindings(guildID string, bindings []GuildBinding) error
	// ListGuildBindings lists a guild's bindings, by field.
	ListGuildBindings(guildID string) ([]GuildBinding, error)
	// ListGuildBindingsFor lists the bindings of the given guilds, by guild and field.
	ListGuildBindingsFor(guildIDs []string) ([]GuildBinding, error)
	// ListGuildDependents lists every binding to a guild, required or not, with the guild
	// holding it, in the dependents' id order. A binding whose guild is gone is left out.
	ListGuildDependents(boundGuildID string) ([]GuildDependent, error)
	// SetGuildStatusChecked writes a guild's status in one transaction that first locks the
	// guild's row and reads its dependents: check gets them, and the status is written only
	// when it returns nil (its error is returned as is). It is how a service's stop or delete
	// fails when a dependent that blocks it appears (guild-dependencies.md, "Hosted Forge").
	SetGuildStatusChecked(guildID string, status GuildStatus, check func(dependents []GuildDependent) error) error
	// CommitDependentStart runs a dependent's start in one transaction: it locks the rows of
	// the guilds it is bound to, in id order, and gives them to check (a bound guild that is
	// gone is left out); when check returns nil, it replaces the guild's bindings (when
	// bindings is non-nil) and writes its status (when status isn't "").
	CommitDependentStart(guildID string, boundIDs []string, bindings []GuildBinding, status GuildStatus, check func(bound []GuildModel) error) error
	// ListBoundGuildIDs lists every guild some binding names, in id order, whether or not
	// it still exists.
	ListBoundGuildIDs() ([]string, error)
	// MigrationDone reports whether a one-time data migration has run.
	MigrationDone(name string) (bool, error)
	// MarkMigrationDone records that a one-time data migration has run.
	MarkMigrationDone(name string) error
}

// DataMigration records a one-time data migration Forge has run.
type DataMigration struct {
	Name   string    `gorm:"primaryKey;column:name"`
	DoneAt time.Time `gorm:"column:done_at"`
}

func (DataMigration) TableName() string { return "forge_data_migrations" }

func (s *gormStore) ReplaceGuildBindings(guildID string, bindings []GuildBinding) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		return replaceGuildBindings(tx, guildID, bindings)
	})
}

func replaceGuildBindings(tx *gorm.DB, guildID string, bindings []GuildBinding) error {
	if err := tx.Where("guild_id = ?", guildID).Delete(&GuildBinding{}).Error; err != nil {
		return err
	}
	for i := range bindings {
		row := bindings[i]
		row.GuildID = guildID
		if err := tx.Create(&row).Error; err != nil {
			return err
		}
	}
	return nil
}

func (s *gormStore) ListGuildBindings(guildID string) ([]GuildBinding, error) {
	var rows []GuildBinding
	err := s.db.Where("guild_id = ?", guildID).Order("field").Find(&rows).Error
	return rows, err
}

func (s *gormStore) ListGuildBindingsFor(guildIDs []string) ([]GuildBinding, error) {
	if len(guildIDs) == 0 {
		return nil, nil
	}
	var rows []GuildBinding
	err := s.db.Where("guild_id IN ?", guildIDs).Order("guild_id, field").Find(&rows).Error
	return rows, err
}

func (s *gormStore) ListGuildDependents(boundGuildID string) ([]GuildDependent, error) {
	return listGuildDependents(s.db, boundGuildID)
}

func listGuildDependents(tx *gorm.DB, boundGuildID string) ([]GuildDependent, error) {
	var bindings []GuildBinding
	if err := tx.Where("bound_guild_id = ?", boundGuildID).Order("guild_id, field").Find(&bindings).Error; err != nil {
		return nil, err
	}
	if len(bindings) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(bindings))
	for _, b := range bindings {
		ids = append(ids, b.GuildID)
	}
	var guilds []GuildModel
	if err := tx.Omit("spec_data").Where("id IN ?", ids).Find(&guilds).Error; err != nil {
		return nil, err
	}
	byID := make(map[string]GuildModel, len(guilds))
	for _, g := range guilds {
		byID[g.ID] = g
	}
	out := make([]GuildDependent, 0, len(bindings))
	for _, b := range bindings {
		if g, ok := byID[b.GuildID]; ok {
			out = append(out, GuildDependent{Binding: b, Guild: g})
		}
	}
	return out, nil
}

func (s *gormStore) SetGuildStatusChecked(guildID string, status GuildStatus, check func(dependents []GuildDependent) error) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		var row GuildModel
		if err := lockForUpdate(tx).Select("id").Where("id = ?", guildID).First(&row).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		dependents, err := listGuildDependents(tx, guildID)
		if err != nil {
			return err
		}
		if check != nil {
			if err := check(dependents); err != nil {
				return err
			}
		}
		return tx.Model(&GuildModel{}).Where("id = ?", guildID).Update("status", status).Error
	})
}

func (s *gormStore) CommitDependentStart(guildID string, boundIDs []string, bindings []GuildBinding, status GuildStatus, check func(bound []GuildModel) error) error {
	ids := append([]string(nil), boundIDs...)
	sort.Strings(ids)
	return s.db.Transaction(func(tx *gorm.DB) error {
		var bound []GuildModel
		if len(ids) > 0 {
			if err := lockForUpdate(tx).Omit("spec_data").Where("id IN ?", ids).Order("id").Find(&bound).Error; err != nil {
				return err
			}
		}
		if check != nil {
			if err := check(bound); err != nil {
				return err
			}
		}
		if bindings != nil {
			if err := replaceGuildBindings(tx, guildID, bindings); err != nil {
				return err
			}
		}
		if status != "" {
			result := tx.Model(&GuildModel{}).Where("id = ?", guildID).Update("status", status)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 0 {
				return ErrNotFound
			}
		}
		return nil
	})
}

func (s *gormStore) MigrationDone(name string) (bool, error) {
	var count int64
	err := s.db.Model(&DataMigration{}).Where("name = ?", name).Count(&count).Error
	return count > 0, err
}

func (s *gormStore) MarkMigrationDone(name string) error {
	return s.db.Save(&DataMigration{Name: name, DoneAt: time.Now().UTC()}).Error
}

func (s *gormStore) ListBoundGuildIDs() ([]string, error) {
	var ids []string
	err := s.db.Model(&GuildBinding{}).Distinct("bound_guild_id").Order("bound_guild_id").Pluck("bound_guild_id", &ids).Error
	return ids, err
}
