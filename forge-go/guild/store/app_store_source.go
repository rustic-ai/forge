package store

import (
	"errors"
	"time"

	"gorm.io/gorm"
)

// AppStoreSource is an app store an organization added: the URL of its
// catalog and the last catalog fetched from it. A removed store keeps its row
// (RemovedAt set), so a default store someone removed isn't added back.
type AppStoreSource struct {
	ID    string `gorm:"primaryKey" json:"id"`
	OrgID string `gorm:"uniqueIndex:idx_app_store_source_org_url" json:"org_id"`
	// URL is the catalog's URL, normalized.
	URL string `gorm:"uniqueIndex:idx_app_store_source_org_url" json:"url"`
	// Name is the catalog's name, from the last successful fetch.
	Name    string    `json:"name"`
	AddedBy string    `json:"added_by,omitempty"`
	AddedAt time.Time `json:"added_at"`
	// Default is set for a store added from FORGE_DEFAULT_STORES.
	Default   bool       `json:"default"`
	RemovedAt *time.Time `gorm:"index" json:"removed_at,omitempty"`

	ETag string `json:"-"`
	// FetchedAt is the last successful fetch; CheckedAt the last attempt.
	FetchedAt *time.Time `json:"fetched_at,omitempty"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
	LastError string     `json:"last_error,omitempty"`
	// Catalog is the last good catalog, as served.
	Catalog RawJSON `gorm:"type:jsonb" json:"-"`

	LeaseOwner string     `json:"-"`
	LeaseUntil *time.Time `json:"-"`
}

func (AppStoreSource) TableName() string {
	return "app_store_source"
}

// AppStoreFetch is the outcome of fetching a store's catalog. With Error set,
// only the error and CheckedAt are saved, so the last good catalog stays.
// With NotModified set, the catalog is kept and FetchedAt moves on.
type AppStoreFetch struct {
	CheckedAt   time.Time
	Error       string
	NotModified bool
	Name        string
	ETag        string
	Catalog     RawJSON
}

// AppStoreSourceStore manages the app stores organizations added.
type AppStoreSourceStore interface {
	// CreateAppStoreSource inserts a store; ErrConflict when the
	// organization already has a row for the URL (removed or not).
	CreateAppStoreSource(source *AppStoreSource) error
	// ListAppStoreSources lists an organization's stores, oldest first.
	ListAppStoreSources(orgID string, includeRemoved bool) ([]AppStoreSource, error)
	// GetAppStoreSource returns a store that isn't removed, or ErrNotFound.
	GetAppStoreSource(orgID, id string) (*AppStoreSource, error)
	// GetAppStoreSourceByURL returns the organization's row for a URL,
	// removed or not, or ErrNotFound.
	GetAppStoreSourceByURL(orgID, url string) (*AppStoreSource, error)
	// RemoveAppStoreSource marks a store removed and drops its catalog.
	RemoveAppStoreSource(orgID, id string) error
	// RestoreAppStoreSource brings a removed store back for addedBy.
	RestoreAppStoreSource(id, addedBy string) error
	// SaveAppStoreFetch records the outcome of a fetch.
	SaveAppStoreFetch(id string, fetch AppStoreFetch) error
	// ListDueAppStoreSources lists stores, not removed, last checked before
	// the given time (or never).
	ListDueAppStoreSources(checkedBefore time.Time) ([]AppStoreSource, error)
	// ClaimAppStoreSource takes or renews a store's refresh lease for owner;
	// ErrConflict while another owner's lease runs.
	ClaimAppStoreSource(id, owner string, until time.Time) error
	// ReleaseAppStoreSource gives the lease up.
	ReleaseAppStoreSource(id, owner string) error
}

var _ AppStoreSourceStore = (*gormStore)(nil)

func (s *gormStore) CreateAppStoreSource(source *AppStoreSource) error {
	if source.AddedAt.IsZero() {
		source.AddedAt = time.Now().UTC()
	}
	err := s.db.Create(source).Error
	if err != nil && isUniqueViolation(err) {
		return ErrConflict
	}
	return err
}

func (s *gormStore) ListAppStoreSources(orgID string, includeRemoved bool) ([]AppStoreSource, error) {
	var sources []AppStoreSource
	query := s.db.Where("org_id = ?", orgID)
	if !includeRemoved {
		query = query.Where("removed_at IS NULL")
	}
	err := query.Order("added_at ASC, id ASC").Find(&sources).Error
	return sources, err
}

func (s *gormStore) GetAppStoreSource(orgID, id string) (*AppStoreSource, error) {
	var source AppStoreSource
	err := s.db.Where("org_id = ? AND id = ? AND removed_at IS NULL", orgID, id).First(&source).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &source, nil
}

func (s *gormStore) GetAppStoreSourceByURL(orgID, url string) (*AppStoreSource, error) {
	var source AppStoreSource
	err := s.db.Where("org_id = ? AND url = ?", orgID, url).First(&source).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &source, nil
}

func (s *gormStore) RemoveAppStoreSource(orgID, id string) error {
	now := time.Now().UTC()
	result := s.db.Model(&AppStoreSource{}).Where("org_id = ? AND id = ? AND removed_at IS NULL", orgID, id).
		Updates(map[string]interface{}{"removed_at": &now, "catalog": nil, "e_tag": "", "last_error": ""})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *gormStore) RestoreAppStoreSource(id, addedBy string) error {
	result := s.db.Model(&AppStoreSource{}).Where("id = ?", id).
		Updates(map[string]interface{}{
			"removed_at": nil, "added_by": addedBy, "added_at": time.Now().UTC(),
			"fetched_at": nil, "checked_at": nil,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *gormStore) SaveAppStoreFetch(id string, fetch AppStoreFetch) error {
	checkedAt := fetch.CheckedAt.UTC()
	updates := map[string]interface{}{"checked_at": &checkedAt, "last_error": fetch.Error}
	if fetch.Error == "" {
		updates["fetched_at"] = &checkedAt
		if !fetch.NotModified {
			updates["name"] = fetch.Name
			updates["e_tag"] = fetch.ETag
			updates["catalog"] = fetch.Catalog
		}
	}
	// A store removed while it was being fetched stays removed and empty.
	result := s.db.Model(&AppStoreSource{}).Where("id = ? AND removed_at IS NULL", id).Updates(updates)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *gormStore) ListDueAppStoreSources(checkedBefore time.Time) ([]AppStoreSource, error) {
	var sources []AppStoreSource
	err := s.db.Select("id", "org_id", "url", "e_tag", "checked_at").
		Where("removed_at IS NULL AND (checked_at IS NULL OR checked_at < ?)", checkedBefore.UTC()).
		Order("checked_at ASC").Find(&sources).Error
	return sources, err
}

func (s *gormStore) ClaimAppStoreSource(id, owner string, until time.Time) error {
	now := time.Now().UTC()
	result := s.db.Model(&AppStoreSource{}).
		Where("id = ? AND removed_at IS NULL", id).
		Where("lease_owner = ? OR lease_owner = '' OR lease_owner IS NULL OR lease_until IS NULL OR lease_until < ?", owner, now).
		Updates(map[string]interface{}{"lease_owner": owner, "lease_until": until.UTC()})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrConflict
	}
	return nil
}

func (s *gormStore) ReleaseAppStoreSource(id, owner string) error {
	return s.db.Model(&AppStoreSource{}).Where("id = ? AND lease_owner = ?", id, owner).
		Updates(map[string]interface{}{"lease_owner": "", "lease_until": nil}).Error
}
