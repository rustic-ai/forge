package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"gorm.io/gorm"
)

// DependencyImplementation is something that satisfies needs of one type:
// a resolver class, its pinned package, the schema of its properties, the
// credentials every profile of it needs, its own needs and ready-made
// presets. Implementations built into Studio (Source "builtin") are shared
// by every organization and have no OrgID; one added from an app store
// (Source is the store's id) belongs to the organization that added it.
// Every version is kept.
type DependencyImplementation struct {
	OrgID        string          `gorm:"primaryKey" json:"org_id,omitempty"`
	ID           string          `gorm:"primaryKey" json:"id"`
	Version      string          `gorm:"primaryKey" json:"version"`
	DisplayName  string          `json:"display_name"`
	Description  string          `json:"description,omitempty"`
	ProvidedType string          `gorm:"index" json:"provided_type"`
	ClassName    string          `json:"class_name"`
	Package      string          `json:"package,omitempty"`
	Capabilities JSONBStringList `gorm:"type:jsonb" json:"capabilities"`
	// PropertiesSchema is a JSON schema for a profile's properties.
	PropertiesSchema RawJSON `gorm:"type:jsonb" json:"properties_schema,omitempty"`
	// Requirements, Needs and Presets are the implementation's YAML fields,
	// as JSON.
	Requirements RawJSON `gorm:"type:jsonb" json:"requirements,omitempty"`
	Needs        RawJSON `gorm:"type:jsonb" json:"needs,omitempty"`
	Presets      RawJSON `gorm:"type:jsonb" json:"presets,omitempty"`
	Source       string  `json:"source"`
	Signer       string  `json:"signer,omitempty"`
	// Publisher is who the store or Studio says published it.
	Publisher string    `json:"publisher,omitempty"`
	AddedAt   time.Time `json:"added_at"`
}

func (DependencyImplementation) TableName() string {
	return "dependency_implementation"
}

// SameContent reports whether two rows describe the same implementation
// from the same source: everything but who holds it and when it was added.
func (impl *DependencyImplementation) SameContent(other *DependencyImplementation) bool {
	if impl.ID != other.ID || impl.Version != other.Version || impl.DisplayName != other.DisplayName ||
		impl.Description != other.Description || impl.ProvidedType != other.ProvidedType ||
		impl.ClassName != other.ClassName || impl.Package != other.Package || impl.Source != other.Source {
		return false
	}
	if !sameStrings(impl.Capabilities, other.Capabilities) {
		return false
	}
	for _, pair := range [][2]RawJSON{
		{impl.PropertiesSchema, other.PropertiesSchema}, {impl.Requirements, other.Requirements},
		{impl.Needs, other.Needs}, {impl.Presets, other.Presets},
	} {
		if !sameJSON(pair[0], pair[1]) {
			return false
		}
	}
	return true
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// sameJSON compares two JSON documents by value, since a database may
// reorder an object's keys. Empty and null are the same.
func sameJSON(a, b RawJSON) bool {
	var left, right interface{}
	if len(a) > 0 && json.Unmarshal(a, &left) != nil {
		return string(a) == string(b)
	}
	if len(b) > 0 && json.Unmarshal(b, &right) != nil {
		return string(a) == string(b)
	}
	return reflect.DeepEqual(left, right)
}

// DependencyProfile is an implementation with its properties filled in,
// configured by an organization. It pins the implementation version it was
// set up from; nothing updates it on its own.
type DependencyProfile struct {
	OrgID                 string          `gorm:"primaryKey" json:"org_id"`
	ID                    string          `gorm:"primaryKey" json:"id"`
	DisplayName           string          `json:"display_name"`
	Description           string          `json:"description,omitempty"`
	Provider              string          `json:"provider,omitempty"`
	ImplementationID      string          `gorm:"index" json:"implementation_id"`
	ImplementationVersion string          `json:"implementation_version"`
	Properties            RawJSON         `gorm:"type:jsonb" json:"properties,omitempty"`
	Requirements          RawJSON         `gorm:"type:jsonb" json:"requirements,omitempty"`
	Aliases               JSONBStringList `gorm:"type:jsonb" json:"aliases"`
	// Capabilities narrow the implementation's (a model that can't use
	// tools); empty means the implementation's.
	Capabilities JSONBStringList `gorm:"type:jsonb" json:"capabilities"`
	CreatedAt    time.Time       `json:"created_at"`
	UpdatedAt    time.Time       `json:"updated_at"`
}

func (DependencyProfile) TableName() string {
	return "dependency_profile"
}

// Binding levels: where a binding is set and stored.
const (
	BindingLevelOrg = "org"
	BindingLevelApp = "app"
)

// DependencyBinding maps a need (key and type) to a profile, for every app
// of an organization (level org, the org default) or for one installed app
// (level app, any version of it).
type DependencyBinding struct {
	OrgID     string    `gorm:"primaryKey" json:"org_id"`
	Level     string    `gorm:"primaryKey" json:"level"`
	AppID     string    `gorm:"primaryKey" json:"app_id"`
	Key       string    `gorm:"column:need_key;primaryKey" json:"key"`
	Type      string    `gorm:"column:need_type;primaryKey" json:"type"`
	ProfileID string    `gorm:"index" json:"profile_id"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (DependencyBinding) TableName() string {
	return "dependency_binding"
}

// AppAgentEntry is one installed app version's entry for an agent class:
// how to run it (Entry, a registry entry with its needs) and its catalog
// fields (Catalog, as agents.json holds them).
type AppAgentEntry struct {
	AppID     string  `gorm:"primaryKey" json:"app_id"`
	Version   string  `gorm:"primaryKey" json:"version"`
	ClassName string  `gorm:"primaryKey" json:"class_name"`
	Entry     RawJSON `gorm:"type:jsonb" json:"entry,omitempty"`
	Catalog   RawJSON `gorm:"type:jsonb" json:"catalog,omitempty"`
}

func (AppAgentEntry) TableName() string {
	return "app_agent_entry"
}

// AgentOverride replaces a whole agent entry. A global override (no OrgID
// and no AppID) applies to every app; one for an installed app belongs to the
// organization that set it.
type AgentOverride struct {
	OrgID     string    `gorm:"primaryKey" json:"org_id,omitempty"`
	AppID     string    `gorm:"primaryKey" json:"app_id"`
	ClassName string    `gorm:"primaryKey" json:"class_name"`
	Entry     RawJSON   `gorm:"type:jsonb" json:"entry"`
	UpdatedBy string    `json:"updated_by,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (AgentOverride) TableName() string {
	return "agent_override"
}

// OrgAppInstall is an app version installed for an organization, with the
// blueprint that organization launches it from.
type OrgAppInstall struct {
	Install     AppInstall
	BlueprintID string
}

// ProfileUse is a chat that uses a dependency profile: its stored agents
// were launched with it, or its configuration offers it for adding agents.
type ProfileUse struct {
	GuildID    string   `json:"guild_id"`
	GuildName  string   `json:"guild_name"`
	AgentNames []string `json:"agent_names"`
}

// DependencyStore keeps implementations, profiles, bindings, the
// per-app-version agent catalog and agent overrides. Every method on
// profiles, bindings and overrides is scoped to one organization;
// implementation reads see the organization's own and the built-in ones.
type DependencyStore interface {
	// SaveDependencyImplementation stores a row as it is, replacing one with
	// the same organization, id and version: for built-ins and tests.
	SaveDependencyImplementation(impl *DependencyImplementation) error
	// AddDependencyImplementation stores an organization's implementation.
	// Adding the same content again changes nothing; a row of the same id and
	// version with other content or from another source, the organization's
	// or a built-in one, is ErrConflict.
	AddDependencyImplementation(impl *DependencyImplementation) error
	// GetOrgDependencyImplementation reads the organization's version of an
	// implementation, else the built-in one.
	GetOrgDependencyImplementation(orgID, id, version string) (*DependencyImplementation, error)
	// ListOrgDependencyImplementations lists the organization's and the
	// built-in implementations, by id then version; providedType filters
	// when not empty. The organization's row wins over a built-in one.
	ListOrgDependencyImplementations(orgID, providedType string) ([]DependencyImplementation, error)

	SaveDependencyProfile(profile *DependencyProfile) error
	GetDependencyProfile(orgID, id string) (*DependencyProfile, error)
	ListDependencyProfiles(orgID string) ([]DependencyProfile, error)
	// ListAllDependencyProfiles lists every organization's profiles.
	ListAllDependencyProfiles() ([]DependencyProfile, error)
	DeleteDependencyProfile(orgID, id string) error
	// ListProfileUses lists the organization's chats that use a profile.
	ListProfileUses(orgID, profileID string) ([]ProfileUse, error)

	SaveDependencyBinding(binding *DependencyBinding) error
	ListDependencyBindings(orgID string) ([]DependencyBinding, error)
	DeleteDependencyBinding(orgID, level, appID, key, providedType string) error

	// ListOrgAppInstalls lists the app versions installed for an
	// organization, of one app when appID is not empty.
	ListOrgAppInstalls(orgID, appID string) ([]OrgAppInstall, error)

	ReplaceAppAgentEntries(appID, version string, rows []AppAgentEntry) error
	ListAppAgentEntries(appID, version string) ([]AppAgentEntry, error)
	GetAppAgentEntry(appID, version, className string) (*AppAgentEntry, error)
	DeleteAppAgentEntries(appID, version string) error

	SaveAgentOverride(override *AgentOverride) error
	// ListAgentOverrides lists the global overrides and the organization's.
	ListAgentOverrides(orgID string) ([]AgentOverride, error)
	// ListAllAgentOverrides lists every organization's overrides, for the
	// registry's copy.
	ListAllAgentOverrides() ([]AgentOverride, error)
	DeleteAgentOverride(orgID, appID, className string) error
}

var _ DependencyStore = (*gormStore)(nil)

func notFound(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrNotFound
	}
	return err
}

// deleted is the error of a delete: ErrNotFound when it removed nothing.
func deleted(result *gorm.DB) error {
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *gormStore) SaveDependencyImplementation(impl *DependencyImplementation) error {
	if impl.AddedAt.IsZero() {
		impl.AddedAt = time.Now().UTC()
	}
	return s.db.Save(impl).Error
}

func (s *gormStore) AddDependencyImplementation(impl *DependencyImplementation) error {
	if impl.AddedAt.IsZero() {
		impl.AddedAt = time.Now().UTC()
	}
	return s.db.Transaction(func(tx *gorm.DB) error {
		var existing []DependencyImplementation
		if err := tx.Where("org_id IN ? AND id = ? AND version = ?", []string{impl.OrgID, ""}, impl.ID, impl.Version).
			Find(&existing).Error; err != nil {
			return err
		}
		for i := range existing {
			if !existing[i].SameContent(impl) {
				return fmt.Errorf("%w: %s %s is already stored with other content", ErrConflict, impl.ID, impl.Version)
			}
		}
		for i := range existing {
			if existing[i].OrgID == impl.OrgID {
				*impl = existing[i]
				return nil
			}
		}
		return tx.Create(impl).Error
	})
}

func (s *gormStore) GetOrgDependencyImplementation(orgID, id, version string) (*DependencyImplementation, error) {
	var rows []DependencyImplementation
	// An organization's row sorts before the built-in one ("").
	if err := s.db.Where("org_id IN ? AND id = ? AND version = ?", []string{orgID, ""}, id, version).
		Order("org_id DESC").Limit(1).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, ErrNotFound
	}
	return &rows[0], nil
}

func (s *gormStore) ListOrgDependencyImplementations(orgID, providedType string) ([]DependencyImplementation, error) {
	var rows []DependencyImplementation
	query := s.db.Where("org_id IN ?", []string{orgID, ""})
	if providedType != "" {
		query = query.Where("provided_type = ?", providedType)
	}
	if err := query.Order("id ASC, version ASC, org_id DESC").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := rows[:0]
	for i := range rows {
		if n := len(out); n > 0 && out[n-1].ID == rows[i].ID && out[n-1].Version == rows[i].Version {
			continue
		}
		out = append(out, rows[i])
	}
	return out, nil
}

func (s *gormStore) SaveDependencyProfile(profile *DependencyProfile) error {
	now := time.Now().UTC()
	if profile.CreatedAt.IsZero() {
		profile.CreatedAt = now
	}
	profile.UpdatedAt = now
	return s.db.Save(profile).Error
}

func (s *gormStore) GetDependencyProfile(orgID, id string) (*DependencyProfile, error) {
	var profile DependencyProfile
	if err := s.db.Where("org_id = ? AND id = ?", orgID, id).First(&profile).Error; err != nil {
		return nil, notFound(err)
	}
	return &profile, nil
}

func (s *gormStore) ListDependencyProfiles(orgID string) ([]DependencyProfile, error) {
	var profiles []DependencyProfile
	err := s.db.Where("org_id = ?", orgID).Order("id ASC").Find(&profiles).Error
	return profiles, err
}

func (s *gormStore) ListAllDependencyProfiles() ([]DependencyProfile, error) {
	var profiles []DependencyProfile
	err := s.db.Order("org_id ASC, id ASC").Find(&profiles).Error
	return profiles, err
}

func (s *gormStore) DeleteDependencyProfile(orgID, id string) error {
	return deleted(s.db.Where("org_id = ? AND id = ?", orgID, id).Delete(&DependencyProfile{}))
}

func (s *gormStore) ListProfileUses(orgID, profileID string) ([]ProfileUse, error) {
	var agents []struct {
		GuildID            string
		GuildName          string
		AgentName          string
		DependencyProfiles JSONBStringList
	}
	err := s.db.Table("agents").
		Select("agents.guild_id AS guild_id, guilds.name AS guild_name, agents.name AS agent_name, agents.dependency_profiles AS dependency_profiles").
		Joins("JOIN guilds ON guilds.id = agents.guild_id").
		Where("guilds.organization_id = ? AND agents.status <> ?", orgID, AgentStatusDeleted).
		Order("agents.guild_id ASC, agents.name ASC").
		Scan(&agents).Error
	if err != nil {
		return nil, err
	}
	uses := map[string]*ProfileUse{}
	var order []string
	use := func(guildID, guildName string) *ProfileUse {
		if _, ok := uses[guildID]; !ok {
			uses[guildID] = &ProfileUse{GuildID: guildID, GuildName: guildName, AgentNames: []string{}}
			order = append(order, guildID)
		}
		return uses[guildID]
	}
	for _, agent := range agents {
		if containsValue(agent.DependencyProfiles, profileID) {
			entry := use(agent.GuildID, agent.GuildName)
			entry.AgentNames = append(entry.AgentNames, agent.AgentName)
		}
	}
	var guilds []GuildModel
	if err := s.db.Select("id", "name", "properties").Where("organization_id = ?", orgID).Order("id ASC").Find(&guilds).Error; err != nil {
		return nil, err
	}
	for _, guild := range guilds {
		if offersProfile(guild.Properties, profileID) {
			use(guild.ID, guild.Name)
		}
	}
	out := make([]ProfileUse, 0, len(order))
	for _, id := range order {
		out = append(out, *uses[id])
	}
	return out, nil
}

// offersProfile reports whether a guild's configuration lets members add an
// agent with the profile later (properties.dependency_selections).
func offersProfile(properties JSONB, profileID string) bool {
	selections, _ := properties["dependency_selections"].(map[string]interface{})
	for _, raw := range selections {
		selection, _ := raw.(map[string]interface{})
		profiles, _ := selection["profiles"].(map[string]interface{})
		if _, ok := profiles[profileID]; ok {
			return true
		}
	}
	return false
}

func containsValue(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}

func (s *gormStore) SaveDependencyBinding(binding *DependencyBinding) error {
	binding.UpdatedAt = time.Now().UTC()
	return s.db.Save(binding).Error
}

func (s *gormStore) ListDependencyBindings(orgID string) ([]DependencyBinding, error) {
	var bindings []DependencyBinding
	err := s.db.Where("org_id = ?", orgID).Order("level ASC, app_id ASC, need_key ASC, need_type ASC").Find(&bindings).Error
	return bindings, err
}

func (s *gormStore) DeleteDependencyBinding(orgID, level, appID, key, providedType string) error {
	return deleted(s.db.Where("org_id = ? AND level = ? AND app_id = ? AND need_key = ? AND need_type = ?", orgID, level, appID, key, providedType).
		Delete(&DependencyBinding{}))
}

func (s *gormStore) ListOrgAppInstalls(orgID, appID string) ([]OrgAppInstall, error) {
	owned := s.db.Where("org_id = ?", orgID)
	shared := s.db.Where("org_id = ?", orgID)
	if appID != "" {
		owned = owned.Where("app_id = ?", appID)
		shared = shared.Where("app_id = ?", appID)
	}
	var installs []AppInstall
	if err := owned.Order("app_id ASC, version ASC").Find(&installs).Error; err != nil {
		return nil, err
	}
	out := make([]OrgAppInstall, 0, len(installs))
	for _, install := range installs {
		out = append(out, OrgAppInstall{Install: install, BlueprintID: install.BlueprintID})
	}
	var rows []AppOrgBlueprint
	if err := shared.Order("app_id ASC, version ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		install, err := s.GetAppInstall(row.AppID, row.Version)
		if err != nil || install.OrgID == orgID {
			continue
		}
		out = append(out, OrgAppInstall{Install: *install, BlueprintID: row.BlueprintID})
	}
	return out, nil
}

func (s *gormStore) ReplaceAppAgentEntries(appID, version string, rows []AppAgentEntry) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("app_id = ? AND version = ?", appID, version).Delete(&AppAgentEntry{}).Error; err != nil {
			return err
		}
		for i := range rows {
			rows[i].AppID, rows[i].Version = appID, version
			if err := tx.Create(&rows[i]).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *gormStore) ListAppAgentEntries(appID, version string) ([]AppAgentEntry, error) {
	var rows []AppAgentEntry
	err := s.db.Where("app_id = ? AND version = ?", appID, version).Order("class_name ASC").Find(&rows).Error
	return rows, err
}

func (s *gormStore) GetAppAgentEntry(appID, version, className string) (*AppAgentEntry, error) {
	var row AppAgentEntry
	if err := s.db.Where("app_id = ? AND version = ? AND class_name = ?", appID, version, className).First(&row).Error; err != nil {
		return nil, notFound(err)
	}
	return &row, nil
}

func (s *gormStore) DeleteAppAgentEntries(appID, version string) error {
	return s.db.Where("app_id = ? AND version = ?", appID, version).Delete(&AppAgentEntry{}).Error
}

func (s *gormStore) SaveAgentOverride(override *AgentOverride) error {
	override.UpdatedAt = time.Now().UTC()
	return s.db.Save(override).Error
}

func (s *gormStore) ListAgentOverrides(orgID string) ([]AgentOverride, error) {
	var overrides []AgentOverride
	err := s.db.Where("org_id IN ?", []string{orgID, ""}).Order("app_id ASC, class_name ASC").Find(&overrides).Error
	return overrides, err
}

func (s *gormStore) ListAllAgentOverrides() ([]AgentOverride, error) {
	var overrides []AgentOverride
	err := s.db.Order("app_id ASC, class_name ASC, org_id ASC").Find(&overrides).Error
	return overrides, err
}

func (s *gormStore) DeleteAgentOverride(orgID, appID, className string) error {
	return deleted(s.db.Where("org_id = ? AND app_id = ? AND class_name = ?", orgID, appID, className).Delete(&AgentOverride{}))
}

// migrateDependencyKeys moves dependency_implementation and agent_override
// rows stored before those tables were keyed by organization into the keyed
// tables. AutoMigrate can't change a primary key, so an old table's rows are
// read, and the table is recreated and refilled in one transaction: built-in
// implementations and global overrides stay shared, a store's implementation
// goes to the organization that added the store, an app override to the
// organization that installed the app. A row with no such organization is
// dropped.
func migrateDependencyKeys(db *gorm.DB) error {
	if err := rekey(db, &DependencyImplementation{}, func(row *DependencyImplementation) bool {
		if row.Source == "builtin" {
			return true
		}
		var source AppStoreSource
		if err := db.Where("id = ?", row.Source).First(&source).Error; err != nil {
			return false
		}
		row.OrgID = source.OrgID
		return row.OrgID != ""
	}); err != nil {
		return err
	}
	return rekey(db, &AgentOverride{}, func(row *AgentOverride) bool {
		if row.AppID == "" {
			return true
		}
		var install AppInstall
		if err := db.Where("app_id = ? AND org_id <> ''", row.AppID).Order("version DESC").First(&install).Error; err != nil {
			return false
		}
		row.OrgID = install.OrgID
		return true
	})
}

// rekey recreates model's table with its current keys when the stored table
// has no org_id column, refilling it with each old row that assign keeps.
func rekey[T any](db *gorm.DB, model *T, assign func(*T) bool) error {
	if !db.Migrator().HasTable(model) || db.Migrator().HasColumn(model, "org_id") {
		return nil
	}
	var rows []T
	if err := db.Model(model).Find(&rows).Error; err != nil {
		return fmt.Errorf("read rows to rekey: %w", err)
	}
	kept := rows[:0]
	for i := range rows {
		if assign(&rows[i]) {
			kept = append(kept, rows[i])
		}
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Migrator().DropTable(model); err != nil {
			return err
		}
		if err := tx.Migrator().AutoMigrate(model); err != nil {
			return err
		}
		if len(kept) == 0 {
			return nil
		}
		return tx.Create(&kept).Error
	})
}
