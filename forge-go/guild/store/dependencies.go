package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/rustic-ai/forge/forge-go/registry"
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
	// Engines is the implementation's engines (engines.forge), when it has
	// any: a Forge whose version it doesn't accept leaves the row out of its
	// catalog.
	Engines RawJSON `gorm:"type:jsonb" json:"engines,omitempty"`
	// Effects are what the implementation's resolver does outside the chat
	// window (effect-consent.md, "The declaration"). A version's stored
	// effects never change: they are part of SameContent.
	Effects RawJSON `gorm:"type:jsonb" json:"effects,omitempty"`
	// CredentialSlots are the variables the resolver reads a credential from
	// (profile-schema.md, "Credential slots"), when it declares any.
	CredentialSlots RawJSON `gorm:"type:jsonb" json:"credential_slots,omitempty"`
	// PerKey says a resolved object must not serve two keys of one agent
	// (dependency-defaults.md, "Two keys of one type in one agent").
	PerKey bool   `json:"per_key,omitempty"`
	Source string `json:"source"`
	Signer string `json:"signer,omitempty"`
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
		impl.ClassName != other.ClassName || impl.Package != other.Package || impl.Source != other.Source ||
		impl.PerKey != other.PerKey {
		return false
	}
	if !sameStrings(impl.Capabilities, other.Capabilities) {
		return false
	}
	for _, pair := range [][2]RawJSON{
		{impl.PropertiesSchema, other.PropertiesSchema}, {impl.Requirements, other.Requirements},
		{impl.Needs, other.Needs}, {impl.Presets, other.Presets}, {impl.Engines, other.Engines},
		{impl.Effects, other.Effects}, {impl.CredentialSlots, other.CredentialSlots},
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

// DependencyVersionCheck records the checks a version of a profile's
// implementation stored after the profile was saved got before it may be
// chosen for the profile (implementation-version-per-launch.md, "New
// versions"): the fit check for the installed app versions it would serve,
// and the credential check. A version that failed them stays stored and is
// not chosen; one with no record yet is not chosen either.
type DependencyVersionCheck struct {
	OrgID                 string `gorm:"primaryKey" json:"org_id"`
	ProfileID             string `gorm:"primaryKey" json:"profile_id"`
	ImplementationID      string `gorm:"primaryKey" json:"implementation_id"`
	ImplementationVersion string `gorm:"primaryKey" json:"implementation_version"`
	// State is VersionCheckPending, VersionCheckPassed or VersionCheckFailed.
	State string `json:"state"`
	// Problem says why a version failed.
	Problem   string    `json:"problem,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
}

// Version check states. A pending version is one a profile save found
// stored after the profile's previous save and not yet checked: the save
// doesn't make it usable.
const (
	VersionCheckPending = "pending"
	VersionCheckPassed  = "passed"
	VersionCheckFailed  = "failed"
)

func (DependencyVersionCheck) TableName() string {
	return "dependency_version_check"
}

// Binding levels: where a binding is set and stored.
const (
	BindingLevelOrg = "org"
	BindingLevelApp = "app"
)

// DependencyBinding maps a need (key and type) to a profile, for every app
// of an organization (level org, the org default) or for one installed app
// (level app, any version of it). With AgentID set it is an agent default:
// for one agent's need of an app, named by its key
// (agent-and-personal-defaults.md).
type DependencyBinding struct {
	OrgID     string    `gorm:"primaryKey" json:"org_id"`
	Level     string    `gorm:"primaryKey" json:"level"`
	AppID     string    `gorm:"primaryKey" json:"app_id"`
	AgentID   string    `gorm:"primaryKey;not null;default:''" json:"agent_id,omitempty"`
	Key       string    `gorm:"column:need_key;primaryKey" json:"key"`
	Type      string    `gorm:"column:need_type;primaryKey" json:"type"`
	ProfileID string    `gorm:"index" json:"profile_id"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (DependencyBinding) TableName() string {
	return "dependency_binding"
}

// DependencyPersonalDefault is one person's own default for one app of an
// organization (agent-and-personal-defaults.md, "Personal defaults"): for
// one agent's need (AgentID and Key), a key (Key) or a type (neither). It
// is read only for that person's launches, and never counts for anyone
// else's.
type DependencyPersonalDefault struct {
	OrgID     string    `gorm:"primaryKey" json:"org_id"`
	UserID    string    `gorm:"primaryKey" json:"user_id"`
	AppID     string    `gorm:"primaryKey" json:"app_id"`
	AgentID   string    `gorm:"primaryKey;not null;default:''" json:"agent_id,omitempty"`
	Key       string    `gorm:"column:need_key;primaryKey;not null;default:''" json:"key,omitempty"`
	Type      string    `gorm:"column:need_type;primaryKey" json:"type"`
	ProfileID string    `gorm:"index" json:"profile_id"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (DependencyPersonalDefault) TableName() string {
	return "dependency_personal_default"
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
// organization that set it and applies to that organization's chats only.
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
	// DependencyWriteVersion is the organization's count of committed
	// dependency writes, 0 before the first. A write reads it before its
	// checks and passes it to LockDependencyWrites.
	DependencyWriteVersion(orgID string) (int64, error)
	// LockDependencyWrites serializes an organization's dependency writes
	// across every Forge node sharing the database: it holds the
	// organization's row of dependency_write_lock until the returned
	// commit, which the caller calls once its writes are done, and counts
	// the write. With expected at 0 or more it fails with
	// ErrDependencyWriteConflict when another write committed since the
	// caller read that version; with -1 it doesn't compare. The lock is held
	// only around the writes: checks run before it, against the version read
	// (dependency-defaults.md, "Integrity"). On SQLite, which one process
	// uses and which serializes writes itself, it compares and counts
	// without holding a transaction.
	LockDependencyWrites(orgID string, expected int64) (commit func() error, err error)
	// CreateDependencyProfile stores a profile unless one of its id exists,
	// which it leaves as it is.
	CreateDependencyProfile(profile *DependencyProfile) error
	GetDependencyProfile(orgID, id string) (*DependencyProfile, error)
	ListDependencyProfiles(orgID string) ([]DependencyProfile, error)
	// ListAllDependencyProfiles lists every organization's profiles.
	ListAllDependencyProfiles() ([]DependencyProfile, error)
	DeleteDependencyProfile(orgID, id string) error
	// DeleteDependencyProfileRebinding deletes a profile and, in the same
	// transaction, moves every binding that names it to rebindTo, or deletes
	// those bindings when rebindTo is empty, and deletes the personal
	// defaults that name it, returning how many. It refuses, changing
	// nothing, with ErrProfileInUse when a chat uses the profile and with
	// ErrNotFound when the profile or rebindTo doesn't exist.
	DeleteDependencyProfileRebinding(orgID, id, rebindTo string) (personalRemoved int64, err error)
	// ListProfileUses lists the organization's chats that use a profile.
	ListProfileUses(orgID, profileID string) ([]ProfileUse, error)
	// CountProfileChats counts, per profile id, the organization's chats
	// that use it, in one query.
	CountProfileChats(orgID string) (map[string]int, error)

	// SaveDependencyVersionCheck records a version check, replacing an
	// earlier one of the same profile and version.
	SaveDependencyVersionCheck(check *DependencyVersionCheck) error
	// ListDependencyVersionChecks lists an organization's version checks.
	ListDependencyVersionChecks(orgID string) ([]DependencyVersionCheck, error)

	SaveDependencyBinding(binding *DependencyBinding) error
	ListDependencyBindings(orgID string) ([]DependencyBinding, error)
	DeleteDependencyBinding(orgID, level, appID, agentID, key, providedType string) error

	// SavePersonalDefault stores a person's own default, of a profile that
	// exists (ErrNotFound otherwise), replacing one for the same need.
	SavePersonalDefault(row *DependencyPersonalDefault) error
	// ListPersonalDefaults lists one person's own defaults in an
	// organization.
	ListPersonalDefaults(orgID, userID string) ([]DependencyPersonalDefault, error)
	DeletePersonalDefault(orgID, userID, appID, agentID, key, providedType string) error
	// DeleteUserPersonalDefaults deletes all of a person's own defaults in
	// an organization, as when they leave it, returning how many.
	DeleteUserPersonalDefaults(orgID, userID string) (int64, error)

	// ListOrgAppInstalls lists the app versions installed for an
	// organization, of one app when appID is not empty: each with the
	// blueprint and the approved access that organization has (for a version
	// another organization installed, its AppOrgBlueprint's).
	ListOrgAppInstalls(orgID, appID string) ([]OrgAppInstall, error)

	ReplaceAppAgentEntries(appID, version string, rows []AppAgentEntry) error
	ListAppAgentEntries(appID, version string) ([]AppAgentEntry, error)
	// ListAppAgentEntriesForApps lists the entries of every installed
	// version of the given apps, in one query.
	ListAppAgentEntriesForApps(appIDs []string) ([]AppAgentEntry, error)
	// GetBlueprintSpecs reads the specs of the given blueprints, by id, in
	// one query; a blueprint that doesn't exist is left out.
	GetBlueprintSpecs(ids []string) (map[string]JSONB, error)
	GetAppAgentEntry(appID, version, className string) (*AppAgentEntry, error)
	DeleteAppAgentEntries(appID, version string) error

	SaveAgentOverride(override *AgentOverride) error
	// ListAgentOverrides lists the global overrides and the organization's.
	ListAgentOverrides(orgID string) ([]AgentOverride, error)
	// ListAllAgentOverrides lists every organization's overrides, for the
	// registry's copy.
	ListAllAgentOverrides() ([]AgentOverride, error)
	DeleteAgentOverride(orgID, appID, className string) error
	// DeleteAppDependencySettings deletes an organization's overrides,
	// app-level bindings and personal defaults for an app, once it has no
	// version of it.
	DeleteAppDependencySettings(orgID, appID string) error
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
	return upsert(s.db, impl, "org_id", "id", "version")
}

// upsert inserts row, or replaces every column of the row with the same
// key. db.Save can't do this for a key with an empty part (a built-in
// implementation's or a global override's org_id, an org default's app_id):
// it takes a zero key field for a new row and inserts, so saving such a row
// a second time fails on the primary key.
func upsert(db *gorm.DB, row interface{}, keys ...string) error {
	columns := make([]clause.Column, len(keys))
	for i, key := range keys {
		columns[i] = clause.Column{Name: key}
	}
	return db.Clauses(clause.OnConflict{Columns: columns, UpdateAll: true}).Create(row).Error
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
		// Another add of the same version may have stored it meanwhile: it
		// is the same add when its content is the same.
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(impl).Error; err != nil {
			return err
		}
		var stored DependencyImplementation
		if err := tx.Where("org_id = ? AND id = ? AND version = ?", impl.OrgID, impl.ID, impl.Version).First(&stored).Error; err != nil {
			return err
		}
		if !stored.SameContent(impl) {
			return fmt.Errorf("%w: %s %s is already stored with other content", ErrConflict, impl.ID, impl.Version)
		}
		*impl = stored
		return nil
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
	return upsert(s.db, profile, "org_id", "id")
}

// DependencyWriteLock is an organization's row that its dependency writes
// lock in turn (dependency-defaults.md, "Integrity").
type DependencyWriteLock struct {
	OrgID     string    `gorm:"primaryKey" json:"org_id"`
	Version   int64     `json:"version"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (DependencyWriteLock) TableName() string {
	return "dependency_write_lock"
}

// ErrDependencyWriteConflict is returned by LockDependencyWrites when
// another write committed after the caller read the version its checks ran
// against.
var ErrDependencyWriteConflict = errors.New("the organization's dependency settings changed while this change was checked; try again")

func (s *gormStore) DependencyWriteVersion(orgID string) (int64, error) {
	var row DependencyWriteLock
	err := s.db.Where("org_id = ?", orgID).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, nil
	}
	return row.Version, err
}

func (s *gormStore) LockDependencyWrites(orgID string, expected int64) (func() error, error) {
	if s.db.Name() != DriverPostgres {
		// One process: its caller's mutex serializes, so compare and count
		// at once.
		if err := countDependencyWrite(s.db, orgID, expected); err != nil {
			return nil, err
		}
		return func() error { return nil }, nil
	}
	tx := s.db.Begin()
	if tx.Error != nil {
		return nil, tx.Error
	}
	if err := countDependencyWrite(tx, orgID, expected); err != nil {
		tx.Rollback()
		return nil, err
	}
	return func() error { return tx.Commit().Error }, nil
}

// countDependencyWrite locks the organization's row (on Postgres), refuses
// a write whose checks read an older version, and counts this one.
func countDependencyWrite(db *gorm.DB, orgID string, expected int64) error {
	row := DependencyWriteLock{OrgID: orgID, UpdatedAt: time.Now().UTC()}
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
		return err
	}
	if err := lockForUpdate(db).Where("org_id = ?", orgID).First(&row).Error; err != nil {
		return err
	}
	if expected >= 0 && row.Version != expected {
		return ErrDependencyWriteConflict
	}
	return db.Model(&DependencyWriteLock{}).Where("org_id = ?", orgID).
		Updates(map[string]interface{}{"version": gorm.Expr("version + 1"), "updated_at": time.Now().UTC()}).Error
}

func (s *gormStore) CreateDependencyProfile(profile *DependencyProfile) error {
	now := time.Now().UTC()
	profile.CreatedAt, profile.UpdatedAt = now, now
	return s.db.Clauses(clause.OnConflict{DoNothing: true}).Create(profile).Error
}

func (s *gormStore) SaveDependencyVersionCheck(check *DependencyVersionCheck) error {
	if check.CheckedAt.IsZero() {
		check.CheckedAt = time.Now().UTC()
	}
	return upsert(s.db, check, "org_id", "profile_id", "implementation_id", "implementation_version")
}

func (s *gormStore) ListDependencyVersionChecks(orgID string) ([]DependencyVersionCheck, error) {
	var checks []DependencyVersionCheck
	err := s.db.Where("org_id = ?", orgID).Order("profile_id ASC, implementation_id ASC, implementation_version ASC").Find(&checks).Error
	return checks, err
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
	return s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("org_id = ? AND profile_id = ?", orgID, id).Delete(&DependencyPersonalDefault{}).Error; err != nil {
			return err
		}
		return deleted(tx.Where("org_id = ? AND id = ?", orgID, id).Delete(&DependencyProfile{}))
	})
}

// ErrProfileInUse refuses deleting a profile a chat uses.
var ErrProfileInUse = errors.New("the profile is used by a chat")

func (s *gormStore) DeleteDependencyProfileRebinding(orgID, id, rebindTo string) (int64, error) {
	var personalRemoved int64
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var profile DependencyProfile
		if err := lockForUpdate(tx).Where("org_id = ? AND id = ?", orgID, id).First(&profile).Error; err != nil {
			return notFound(err)
		}
		uses, err := listProfileUses(tx, orgID, id)
		if err != nil {
			return err
		}
		if len(uses) > 0 {
			return ErrProfileInUse
		}
		bindings := tx.Model(&DependencyBinding{}).Where("org_id = ? AND profile_id = ?", orgID, id)
		if rebindTo == "" {
			if err := bindings.Delete(&DependencyBinding{}).Error; err != nil {
				return err
			}
		} else {
			var target DependencyProfile
			if err := tx.Where("org_id = ? AND id = ?", orgID, rebindTo).First(&target).Error; err != nil {
				return notFound(err)
			}
			if err := bindings.Updates(map[string]interface{}{"profile_id": rebindTo, "updated_at": time.Now().UTC()}).Error; err != nil {
				return err
			}
		}
		// A person's own defaults never block the delete: they go with it.
		personal := tx.Where("org_id = ? AND profile_id = ?", orgID, id).Delete(&DependencyPersonalDefault{})
		if personal.Error != nil {
			return personal.Error
		}
		personalRemoved = personal.RowsAffected
		return deleted(tx.Where("org_id = ? AND id = ?", orgID, id).Delete(&DependencyProfile{}))
	})
	if err != nil {
		return 0, err
	}
	return personalRemoved, nil
}

// CountProfileChats reads, in one query, every agent of the organization's
// chats with its chat's configuration, and counts the chats that use each
// profile: an agent launched with it, or a configuration offering it.
func (s *gormStore) CountProfileChats(orgID string) (map[string]int, error) {
	var rows []struct {
		GuildID            string
		Properties         JSONB
		DependencyProfiles JSONBStringList
	}
	err := s.db.Table("guilds").
		Select("guilds.id AS guild_id, guilds.properties AS properties, agents.dependency_profiles AS dependency_profiles").
		Joins("LEFT JOIN agents ON agents.guild_id = guilds.id AND agents.status <> ?", AgentStatusDeleted).
		Where("guilds.organization_id = ?", orgID).
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	chats := map[string]map[string]bool{}
	add := func(profileID, guildID string) {
		if chats[profileID] == nil {
			chats[profileID] = map[string]bool{}
		}
		chats[profileID][guildID] = true
	}
	offered := map[string]bool{}
	for _, row := range rows {
		for _, profileID := range row.DependencyProfiles {
			add(profileID, row.GuildID)
		}
		if offered[row.GuildID] {
			continue
		}
		offered[row.GuildID] = true
		for _, profileID := range offeredProfiles(row.Properties) {
			add(profileID, row.GuildID)
		}
	}
	out := make(map[string]int, len(chats))
	for profileID, guilds := range chats {
		out[profileID] = len(guilds)
	}
	return out, nil
}

func (s *gormStore) ListProfileUses(orgID, profileID string) ([]ProfileUse, error) {
	return listProfileUses(s.db, orgID, profileID)
}

func listProfileUses(db *gorm.DB, orgID, profileID string) ([]ProfileUse, error) {
	var agents []struct {
		GuildID            string
		GuildName          string
		AgentName          string
		DependencyProfiles JSONBStringList
	}
	err := db.Table("agents").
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
	if err := db.Select("id", "name", "properties").Where("organization_id = ?", orgID).Order("id ASC").Find(&guilds).Error; err != nil {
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
	return containsValue(offeredProfiles(properties), profileID)
}

// offeredProfiles lists the profiles a guild's configuration offers.
func offeredProfiles(properties JSONB) []string {
	var out []string
	selections, _ := properties["dependency_selections"].(map[string]interface{})
	for _, raw := range selections {
		selection, _ := raw.(map[string]interface{})
		profiles, _ := selection["profiles"].(map[string]interface{})
		for profileID := range profiles {
			if !containsValue(out, profileID) {
				out = append(out, profileID)
			}
		}
	}
	return out
}

func containsValue(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}

// SaveDependencyBinding stores a binding of a profile that exists: the
// profile is read, locked where the database can, in the same transaction,
// so a profile deleted meanwhile leaves no binding naming it (ErrNotFound).
func (s *gormStore) SaveDependencyBinding(binding *DependencyBinding) error {
	binding.UpdatedAt = time.Now().UTC()
	return s.db.Transaction(func(tx *gorm.DB) error {
		var profile DependencyProfile
		if err := lockForUpdate(tx).Where("org_id = ? AND id = ?", binding.OrgID, binding.ProfileID).First(&profile).Error; err != nil {
			return notFound(err)
		}
		return upsert(tx, binding, "org_id", "level", "app_id", "agent_id", "need_key", "need_type")
	})
}

func (s *gormStore) SavePersonalDefault(row *DependencyPersonalDefault) error {
	row.UpdatedAt = time.Now().UTC()
	return s.db.Transaction(func(tx *gorm.DB) error {
		var profile DependencyProfile
		if err := lockForUpdate(tx).Where("org_id = ? AND id = ?", row.OrgID, row.ProfileID).First(&profile).Error; err != nil {
			return notFound(err)
		}
		return upsert(tx, row, "org_id", "user_id", "app_id", "agent_id", "need_key", "need_type")
	})
}

func (s *gormStore) ListPersonalDefaults(orgID, userID string) ([]DependencyPersonalDefault, error) {
	var rows []DependencyPersonalDefault
	err := s.db.Where("org_id = ? AND user_id = ?", orgID, userID).
		Order("app_id ASC, agent_id ASC, need_key ASC, need_type ASC").Find(&rows).Error
	return rows, err
}

func (s *gormStore) DeletePersonalDefault(orgID, userID, appID, agentID, key, providedType string) error {
	return deleted(s.db.Where("org_id = ? AND user_id = ? AND app_id = ? AND agent_id = ? AND need_key = ? AND need_type = ?",
		orgID, userID, appID, agentID, key, providedType).Delete(&DependencyPersonalDefault{}))
}

func (s *gormStore) DeleteUserPersonalDefaults(orgID, userID string) (int64, error) {
	result := s.db.Where("org_id = ? AND user_id = ?", orgID, userID).Delete(&DependencyPersonalDefault{})
	return result.RowsAffected, result.Error
}

// lockForUpdate locks the rows a query reads until the transaction ends,
// on databases that lock rows. SQLite has no row locks, and serializes
// write transactions instead.
func lockForUpdate(tx *gorm.DB) *gorm.DB {
	if tx.Name() == DriverPostgres {
		return tx.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	return tx
}

func (s *gormStore) ListDependencyBindings(orgID string) ([]DependencyBinding, error) {
	var bindings []DependencyBinding
	err := s.db.Where("org_id = ?", orgID).Order("level ASC, app_id ASC, agent_id ASC, need_key ASC, need_type ASC").Find(&bindings).Error
	return bindings, err
}

func (s *gormStore) DeleteDependencyBinding(orgID, level, appID, agentID, key, providedType string) error {
	return deleted(s.db.Where("org_id = ? AND level = ? AND app_id = ? AND agent_id = ? AND need_key = ? AND need_type = ?",
		orgID, level, appID, agentID, key, providedType).Delete(&DependencyBinding{}))
}

func (s *gormStore) ListOrgAppInstalls(orgID, appID string) ([]OrgAppInstall, error) {
	owned := s.db.Where("org_id = ?", orgID)
	shared := s.db.Table("app_org_blueprint").Where("app_org_blueprint.org_id = ?", orgID)
	if appID != "" {
		owned = owned.Where("app_id = ?", appID)
		shared = shared.Where("app_org_blueprint.app_id = ?", appID)
	}
	var installs []AppInstall
	if err := owned.Order("app_id ASC, version ASC").Find(&installs).Error; err != nil {
		return nil, err
	}
	out := make([]OrgAppInstall, 0, len(installs))
	for _, install := range installs {
		out = append(out, OrgAppInstall{Install: install, BlueprintID: install.BlueprintID})
	}
	// Versions another organization installed and this one has its own
	// blueprint for, in one query: the install with this organization's
	// blueprint and approved access.
	var rows []struct {
		AppInstall
		OrgBlueprintID    string
		OrgApprovedAccess RawJSON
	}
	if err := shared.Select("app_install.*, app_org_blueprint.blueprint_id AS org_blueprint_id, app_org_blueprint.approved_access AS org_approved_access").
		Joins("JOIN app_install ON app_install.app_id = app_org_blueprint.app_id AND app_install.version = app_org_blueprint.version").
		Where("app_install.org_id <> ?", orgID).
		Order("app_org_blueprint.app_id ASC, app_org_blueprint.version ASC").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		install := row.AppInstall
		install.ApprovedAccess = row.OrgApprovedAccess
		out = append(out, OrgAppInstall{Install: install, BlueprintID: row.OrgBlueprintID})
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

func (s *gormStore) ListAppAgentEntriesForApps(appIDs []string) ([]AppAgentEntry, error) {
	var rows []AppAgentEntry
	if len(appIDs) == 0 {
		return rows, nil
	}
	err := s.db.Where("app_id IN ?", appIDs).Order("app_id ASC, version ASC, class_name ASC").Find(&rows).Error
	return rows, err
}

func (s *gormStore) GetBlueprintSpecs(ids []string) (map[string]JSONB, error) {
	out := map[string]JSONB{}
	if len(ids) == 0 {
		return out, nil
	}
	var rows []Blueprint
	if err := s.db.Select("id", "spec").Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.ID] = row.Spec
	}
	return out, nil
}

// deleteStaleCatalogAgents removes global agent catalog rows of classes
// outside the platform, with the blueprint links to them. Earlier Studio
// versions seeded app classes into the global catalog, and the seed only
// adds; app classes now live in the per-app-version catalog (AppAgentEntry).
func deleteStaleCatalogAgents(db *gorm.DB) error {
	var classes []string
	if err := db.Model(&CatalogAgentEntry{}).Pluck("qualified_class_name", &classes).Error; err != nil {
		return err
	}
	var stale []string
	for _, className := range classes {
		if !registry.IsPlatformClass(className) {
			stale = append(stale, className)
		}
	}
	if len(stale) == 0 {
		return nil
	}
	return db.Transaction(func(tx *gorm.DB) error {
		for start := 0; start < len(stale); start += 500 {
			batch := stale[start:min(start+500, len(stale))]
			if err := tx.Where("qualified_class_name IN ?", batch).Delete(&BlueprintAgentLink{}).Error; err != nil {
				return err
			}
			if err := tx.Where("qualified_class_name IN ?", batch).Delete(&CatalogAgentEntry{}).Error; err != nil {
				return err
			}
		}
		return nil
	})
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
	return upsert(s.db, override, "org_id", "app_id", "class_name")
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

func (s *gormStore) DeleteAppDependencySettings(orgID, appID string) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("org_id = ? AND app_id = ?", orgID, appID).Delete(&AgentOverride{}).Error; err != nil {
			return err
		}
		if err := tx.Where("org_id = ? AND app_id = ?", orgID, appID).Delete(&DependencyPersonalDefault{}).Error; err != nil {
			return err
		}
		return tx.Where("org_id = ? AND level = ? AND app_id = ?", orgID, BindingLevelApp, appID).Delete(&DependencyBinding{}).Error
	})
}
