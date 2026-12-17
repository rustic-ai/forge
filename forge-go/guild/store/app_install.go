package store

import (
	"errors"
	"sort"
	"time"

	"gorm.io/gorm"
)

// AppInstall records one installed version of an app package. The package
// files live on disk under the apps folder; this row ties them to the
// blueprint the install created.
type AppInstall struct {
	AppID       string `gorm:"primaryKey" json:"app_id"`
	Version     string `gorm:"primaryKey" json:"version"`
	BlueprintID string `gorm:"index" json:"blueprint_id"`
	// OrgID owns BlueprintID. Other organizations get their own blueprint
	// for the same installed files (AppOrgBlueprint). Empty on installs
	// recorded before this column existed.
	OrgID       string    `gorm:"index" json:"org_id,omitempty"`
	Manifest    JSONB     `gorm:"type:jsonb" json:"manifest"`
	Source      string    `json:"source"`
	InstalledAt time.Time `gorm:"autoCreateTime" json:"installed_at"`

	// SignerType and SignerIdentity pin who signed this install; later
	// versions of the app id are compared against them. Empty when unsigned.
	SignerType     string `json:"signer_type,omitempty"`
	SignerIdentity string `json:"signer_identity,omitempty"`
	// SignerDisplay is the signer as people see it (an email, a workflow).
	SignerDisplay string `json:"signer_display,omitempty"`
	// TrustStatus and Publisher are the trust result at install time.
	TrustStatus string `json:"trust_status,omitempty"`
	Publisher   string `json:"publisher,omitempty"`

	// StoreID and StoreURL name the app store the package came from, when it
	// was installed from one; PackageSHA256 is the package's digest.
	StoreID       string `json:"store_id,omitempty"`
	StoreURL      string `json:"store_url,omitempty"`
	PackageSHA256 string `json:"package_sha256,omitempty"`

	// ApprovedAccess records the agent access (runtime, packages, network
	// and filesystem per class) approved when this version was installed.
	ApprovedAccess RawJSON `gorm:"type:jsonb" json:"approved_access,omitempty"`
}

func (AppInstall) TableName() string {
	return "app_install"
}

// AppOrgBlueprint is the blueprint another organization got for an app
// version that is already installed. The files on disk are shared.
type AppOrgBlueprint struct {
	AppID       string    `gorm:"primaryKey" json:"app_id"`
	Version     string    `gorm:"primaryKey" json:"version"`
	OrgID       string    `gorm:"primaryKey" json:"org_id"`
	BlueprintID string    `gorm:"index" json:"blueprint_id"`
	CreatedAt   time.Time `gorm:"autoCreateTime" json:"created_at"`
	// StoreID and StoreURL name the app store this organization installed
	// the version from, when it came from one.
	StoreID  string `json:"store_id,omitempty"`
	StoreURL string `json:"store_url,omitempty"`
	// ApprovedAccess records the agent access this organization approved
	// when it installed the version, as AppInstall.ApprovedAccess does for
	// the installing organization. An upgrade for this organization is
	// compared with it.
	ApprovedAccess RawJSON `gorm:"type:jsonb" json:"approved_access,omitempty"`
}

func (AppOrgBlueprint) TableName() string {
	return "app_org_blueprint"
}

// AppSignerPin remembers who signed an app id and the highest version
// installed. It outlives uninstalls, so removing an app doesn't reset the
// pin, and an unsigned install in between doesn't clear it.
type AppSignerPin struct {
	AppID          string    `gorm:"primaryKey" json:"app_id"`
	SignerType     string    `json:"signer_type,omitempty"`
	SignerIdentity string    `json:"signer_identity,omitempty"`
	SignerDisplay  string    `json:"signer_display,omitempty"`
	HighestVersion string    `json:"highest_version,omitempty"`
	UpdatedAt      time.Time `gorm:"autoUpdateTime" json:"updated_at"`
}

func (AppSignerPin) TableName() string {
	return "app_signer_pin"
}

// AppStore manages installed app packages.
type AppStore interface {
	CreateAppInstall(install *AppInstall) error
	ListAppInstalls() ([]AppInstall, error)
	// ListAppInstallOrgs lists, sorted, the organizations with an app
	// installed: owning an install or holding a blueprint of one.
	ListAppInstallOrgs() ([]string, error)
	GetAppInstall(appID, version string) (*AppInstall, error)
	GetAppInstallForBlueprint(blueprintID string) (*AppInstall, error)
	DeleteAppInstall(appID, version string) error
	// UpdateAppInstallOwner hands an install to another organization's
	// blueprint, and the access it approved (used when the owning
	// organization uninstalls).
	UpdateAppInstallOwner(owner AppOrgBlueprint) error

	CreateAppOrgBlueprint(row *AppOrgBlueprint) error
	ListAppOrgBlueprints(appID, version string) ([]AppOrgBlueprint, error)
	ListAppOrgBlueprintsForOrg(orgID string) ([]AppOrgBlueprint, error)
	DeleteAppOrgBlueprint(appID, version, orgID string) error

	GetAppSignerPin(appID string) (*AppSignerPin, error)
	SaveAppSignerPin(pin *AppSignerPin) error

	// DeleteBlueprint removes a blueprint and the rows that hang off it.
	DeleteBlueprint(id string) error
	// CountGuildsForBlueprint counts guilds launched from a blueprint.
	CountGuildsForBlueprint(blueprintID string) (int64, error)
	// DeleteCatalogAgent removes a catalog agent entry. Links from
	// blueprints are removed with it.
	DeleteCatalogAgent(className string) error
	// CountBlueprintsForAgent counts blueprints linked to a catalog agent.
	CountBlueprintsForAgent(className string) (int64, error)
}

var _ AppStore = (*gormStore)(nil)

func (s *gormStore) CreateAppInstall(install *AppInstall) error {
	return s.db.Create(install).Error
}

func (s *gormStore) ListAppInstalls() ([]AppInstall, error) {
	var installs []AppInstall
	err := s.db.Order("app_id ASC, version ASC").Find(&installs).Error
	return installs, err
}

func (s *gormStore) ListAppInstallOrgs() ([]string, error) {
	var owners, holders []string
	if err := s.db.Model(&AppInstall{}).Where("org_id <> ''").Distinct().Pluck("org_id", &owners).Error; err != nil {
		return nil, err
	}
	if err := s.db.Model(&AppOrgBlueprint{}).Distinct().Pluck("org_id", &holders).Error; err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := []string{}
	for _, id := range append(owners, holders...) {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (s *gormStore) GetAppInstall(appID, version string) (*AppInstall, error) {
	var install AppInstall
	err := s.db.Where("app_id = ? AND version = ?", appID, version).First(&install).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &install, nil
}

// GetAppInstallForBlueprint finds the install a blueprint came from, whether
// it is the install's own blueprint or another organization's.
func (s *gormStore) GetAppInstallForBlueprint(blueprintID string) (*AppInstall, error) {
	var install AppInstall
	err := s.db.Where("blueprint_id = ?", blueprintID).First(&install).Error
	if err == nil {
		return &install, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	var row AppOrgBlueprint
	if err := s.db.Where("blueprint_id = ?", blueprintID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return s.GetAppInstall(row.AppID, row.Version)
}

func (s *gormStore) UpdateAppInstallOwner(owner AppOrgBlueprint) error {
	result := s.db.Model(&AppInstall{}).Where("app_id = ? AND version = ?", owner.AppID, owner.Version).
		Updates(map[string]interface{}{"org_id": owner.OrgID, "blueprint_id": owner.BlueprintID, "approved_access": owner.ApprovedAccess})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *gormStore) CreateAppOrgBlueprint(row *AppOrgBlueprint) error {
	return s.db.Create(row).Error
}

func (s *gormStore) ListAppOrgBlueprints(appID, version string) ([]AppOrgBlueprint, error) {
	var rows []AppOrgBlueprint
	err := s.db.Where("app_id = ? AND version = ?", appID, version).Order("created_at ASC").Find(&rows).Error
	return rows, err
}

func (s *gormStore) ListAppOrgBlueprintsForOrg(orgID string) ([]AppOrgBlueprint, error) {
	var rows []AppOrgBlueprint
	err := s.db.Where("org_id = ?", orgID).Order("app_id ASC, version ASC").Find(&rows).Error
	return rows, err
}

func (s *gormStore) DeleteAppOrgBlueprint(appID, version, orgID string) error {
	result := s.db.Where("app_id = ? AND version = ? AND org_id = ?", appID, version, orgID).Delete(&AppOrgBlueprint{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *gormStore) GetAppSignerPin(appID string) (*AppSignerPin, error) {
	var pin AppSignerPin
	if err := s.db.Where("app_id = ?", appID).First(&pin).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &pin, nil
}

func (s *gormStore) SaveAppSignerPin(pin *AppSignerPin) error {
	return s.db.Save(pin).Error
}

func (s *gormStore) DeleteAppInstall(appID, version string) error {
	result := s.db.Where("app_id = ? AND version = ?", appID, version).Delete(&AppInstall{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *gormStore) DeleteBlueprint(id string) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		cleanups := []struct {
			model interface{}
		}{
			{&BlueprintTag{}},
			{&BlueprintCommand{}},
			{&BlueprintStarterPrompt{}},
			{&BlueprintReview{}},
			{&BlueprintAgentLink{}},
			{&BlueprintAgentIcon{}},
			{&BlueprintSharedWithOrganization{}},
		}
		for _, c := range cleanups {
			if err := tx.Where("blueprint_id = ?", id).Delete(c.model).Error; err != nil {
				return err
			}
		}
		result := tx.Where("id = ?", id).Delete(&Blueprint{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func (s *gormStore) CountGuildsForBlueprint(blueprintID string) (int64, error) {
	var count int64
	err := s.db.Model(&BlueprintGuild{}).Where("blueprint_id = ?", blueprintID).Count(&count).Error
	return count, err
}

func (s *gormStore) DeleteCatalogAgent(className string) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("qualified_class_name = ?", className).Delete(&BlueprintAgentLink{}).Error; err != nil {
			return err
		}
		return tx.Where("qualified_class_name = ?", className).Delete(&CatalogAgentEntry{}).Error
	})
}

func (s *gormStore) CountBlueprintsForAgent(className string) (int64, error) {
	var count int64
	err := s.db.Model(&BlueprintAgentLink{}).Where("qualified_class_name = ?", className).Count(&count).Error
	return count, err
}
