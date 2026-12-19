package store

import (
	"errors"
	"time"

	"gorm.io/gorm"
)

// OAuthProvider is an OAuth provider an organization's admin added by its URL
// (oauth-providers.md §3, "What is stored"). A removed provider keeps its row
// (RemovedAt set), so adding the id again raises its revision past every
// token issued before.
type OAuthProvider struct {
	OrgID string `gorm:"primaryKey;column:org_id" json:"org_id"`
	ID    string `gorm:"primaryKey;column:id" json:"id"`
	Name  string `gorm:"column:name;not null" json:"name"`
	URL   string `gorm:"column:url;not null" json:"url"`
	// Scopes is the provider's allowlist: requirements ask only for these.
	Scopes JSONBStringList `gorm:"column:scopes;type:jsonb" json:"scopes"`
	// AuthURL and TokenURL are set only when the URL publishes no metadata.
	AuthURL  string `gorm:"column:auth_url" json:"auth_url,omitempty"`
	TokenURL string `gorm:"column:token_url" json:"token_url,omitempty"`
	UsePKCE  bool   `gorm:"column:use_pkce" json:"use_pkce"`
	// ClientID is set only when the provider doesn't register clients
	// itself. A client secret is never stored.
	ClientID  string     `gorm:"column:client_id" json:"client_id,omitempty"`
	Revision  int64      `gorm:"column:revision;not null" json:"revision"`
	CreatedBy string     `gorm:"column:created_by" json:"created_by,omitempty"`
	CreatedAt time.Time  `gorm:"column:created_at" json:"created_at"`
	UpdatedAt time.Time  `gorm:"column:updated_at" json:"updated_at"`
	RemovedAt *time.Time `gorm:"column:removed_at;index" json:"removed_at,omitempty"`
}

func (OAuthProvider) TableName() string { return "oauth_providers" }

// OAuthProviderStore keeps organizations' stored OAuth providers.
type OAuthProviderStore interface {
	// GetOAuthProvider returns an organization's provider that isn't removed,
	// or ErrNotFound.
	GetOAuthProvider(orgID, id string) (*OAuthProvider, error)
	// ListOAuthProviders lists an organization's providers that aren't
	// removed, by id.
	ListOAuthProviders(orgID string) ([]OAuthProvider, error)
	// CreateOAuthProvider adds a provider at revision 1, or, for an id the
	// organization removed, at the removed row's revision plus one. It sets
	// the provider's revision and times. ErrConflict when the organization
	// has the id already.
	CreateOAuthProvider(provider *OAuthProvider) error
	// UpdateOAuthProvider writes an edit of a provider that isn't removed and
	// sets provider's revision. decide sees the stored row, locked, and says
	// whether the edit raises the revision; an error it returns cancels the
	// edit and is returned as is, so an edit is checked against the row it
	// replaces, not one a concurrent edit has since changed. ErrNotFound
	// when there is no such provider.
	UpdateOAuthProvider(provider *OAuthProvider, decide func(current *OAuthProvider) (raise bool, err error)) error
	// RemoveOAuthProvider marks a provider removed; ErrNotFound when there is
	// no such provider.
	RemoveOAuthProvider(orgID, id string) error
}

var _ OAuthProviderStore = (*gormStore)(nil)

func (s *gormStore) GetOAuthProvider(orgID, id string) (*OAuthProvider, error) {
	var row OAuthProvider
	err := s.db.Where("org_id = ? AND id = ? AND removed_at IS NULL", orgID, id).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func (s *gormStore) ListOAuthProviders(orgID string) ([]OAuthProvider, error) {
	var rows []OAuthProvider
	err := s.db.Where("org_id = ? AND removed_at IS NULL", orgID).Order("id ASC").Find(&rows).Error
	return rows, err
}

func (s *gormStore) CreateOAuthProvider(provider *OAuthProvider) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		var existing OAuthProvider
		err := lockForUpdate(tx).
			Where("org_id = ? AND id = ?", provider.OrgID, provider.ID).First(&existing).Error
		now := time.Now().UTC()
		provider.UpdatedAt = now
		if provider.CreatedAt.IsZero() {
			provider.CreatedAt = now
		}
		provider.RemovedAt = nil
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			provider.Revision = 1
			if err := tx.Create(provider).Error; err != nil {
				if isUniqueViolation(err) {
					return ErrConflict
				}
				return err
			}
			return nil
		case err != nil:
			return err
		case existing.RemovedAt == nil:
			return ErrConflict
		}
		provider.Revision = existing.Revision + 1
		return tx.Model(&OAuthProvider{}).Where("org_id = ? AND id = ?", provider.OrgID, provider.ID).
			Select("*").Updates(provider).Error
	})
}

func (s *gormStore) UpdateOAuthProvider(provider *OAuthProvider, decide func(current *OAuthProvider) (bool, error)) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		var existing OAuthProvider
		err := lockForUpdate(tx).
			Where("org_id = ? AND id = ? AND removed_at IS NULL", provider.OrgID, provider.ID).First(&existing).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		raise, err := decide(&existing)
		if err != nil {
			return err
		}
		provider.Revision = existing.Revision
		if raise {
			provider.Revision++
		}
		provider.CreatedBy = existing.CreatedBy
		provider.CreatedAt = existing.CreatedAt
		provider.UpdatedAt = time.Now().UTC()
		provider.RemovedAt = nil
		return tx.Model(&OAuthProvider{}).Where("org_id = ? AND id = ?", provider.OrgID, provider.ID).
			Select("*").Updates(provider).Error
	})
}

func (s *gormStore) RemoveOAuthProvider(orgID, id string) error {
	now := time.Now().UTC()
	result := s.db.Model(&OAuthProvider{}).Where("org_id = ? AND id = ? AND removed_at IS NULL", orgID, id).
		Updates(map[string]interface{}{"removed_at": &now, "updated_at": now})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}
