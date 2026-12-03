package store

import (
	"errors"
	"time"

	"gorm.io/gorm"
)

// AppInstall records one installed version of an app package. The package
// files live on disk under the apps folder; this row ties them to the
// blueprint the install created.
type AppInstall struct {
	AppID       string    `gorm:"primaryKey" json:"app_id"`
	Version     string    `gorm:"primaryKey" json:"version"`
	BlueprintID string    `gorm:"index" json:"blueprint_id"`
	Manifest    JSONB     `gorm:"type:jsonb" json:"manifest"`
	Source      string    `json:"source"`
	InstalledAt time.Time `gorm:"autoCreateTime" json:"installed_at"`

	// CreatedAgentClasses lists the catalog agent rows this install added, so
	// uninstall removes only those.
	CreatedAgentClasses JSONBStringList `gorm:"type:jsonb" json:"created_agent_classes"`

	// SignerType and SignerIdentity pin who signed this install; later
	// versions of the app id are compared against them. Empty when unsigned.
	SignerType     string `json:"signer_type,omitempty"`
	SignerIdentity string `json:"signer_identity,omitempty"`
	// SignerDisplay is the signer as people see it (an email, a workflow).
	SignerDisplay string `json:"signer_display,omitempty"`
	// TrustStatus and Publisher are the trust result at install time.
	TrustStatus string `json:"trust_status,omitempty"`
	Publisher   string `json:"publisher,omitempty"`
}

func (AppInstall) TableName() string {
	return "app_install"
}

// AppStore manages installed app packages.
type AppStore interface {
	CreateAppInstall(install *AppInstall) error
	ListAppInstalls() ([]AppInstall, error)
	GetAppInstall(appID, version string) (*AppInstall, error)
	GetAppInstallForBlueprint(blueprintID string) (*AppInstall, error)
	DeleteAppInstall(appID, version string) error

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

func (s *gormStore) GetAppInstallForBlueprint(blueprintID string) (*AppInstall, error) {
	var install AppInstall
	err := s.db.Where("blueprint_id = ?", blueprintID).First(&install).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &install, nil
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
