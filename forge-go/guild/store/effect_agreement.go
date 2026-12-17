package store

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Agreement scopes (effect-consent.md, "What is stored"): an organization's
// agreement covers every guild in it; a user's covers the guilds they own.
const (
	EffectScopeOrg  = "org"
	EffectScopeUser = "user"
)

// DependencyEffectAgreement is an agreement to one effect of one source, in
// the database every Forge server shares. A withdrawal sets WithdrawnBy and
// WithdrawnAt; rows are never deleted, so the history stays. At most one row
// is active (not withdrawn) per organization, scope, user, source, effect and
// declaration, so concurrent agreements through different servers end in one.
type DependencyEffectAgreement struct {
	ID    string `gorm:"primaryKey" json:"id"`
	OrgID string `gorm:"index" json:"org_id"`
	// Scope is org or user. UserID is the owner for user, and "" (never
	// NULL) for org, so the unique index holds on Postgres and SQLite alike.
	Scope  string `json:"scope"`
	UserID string `gorm:"not null;default:''" json:"user_id"`
	// SourceKind is implementation or agent. SourceID is the implementation
	// id, or "<app id>:<class>" (or "platform:<class>") for an agent.
	SourceKind string `json:"source_kind"`
	SourceID   string `json:"source_id"`
	EffectID   string `json:"effect_id"`
	// DeclarationSHA256 hashes the effect's id, where and summary.
	DeclarationSHA256 string     `gorm:"column:declaration_sha256" json:"declaration_sha256"`
	AgreedBy          string     `json:"agreed_by"`
	AgreedAt          time.Time  `json:"agreed_at"`
	WithdrawnBy       string     `json:"withdrawn_by,omitempty"`
	WithdrawnAt       *time.Time `json:"withdrawn_at,omitempty"`
}

func (DependencyEffectAgreement) TableName() string { return "dependency_effect_agreement" }

// EffectAgreementStore keeps effect agreements.
type EffectAgreementStore interface {
	// RecordEffectAgreement stores an agreement, unless an active one with the
	// same organization, scope, user, source, effect and declaration exists:
	// then it returns that one, with created false. Concurrent calls through
	// different servers end in one row.
	RecordEffectAgreement(agreement *DependencyEffectAgreement) (stored *DependencyEffectAgreement, created bool, err error)
	// GetEffectAgreement reads an agreement, active or withdrawn.
	GetEffectAgreement(id string) (*DependencyEffectAgreement, error)
	// ListEffectAgreementsForSource lists an organization's active agreements
	// for one source, of both scopes and every user.
	ListEffectAgreementsForSource(orgID, sourceKind, sourceID string) ([]DependencyEffectAgreement, error)
	// ListActiveEffectAgreements lists the active agreements that can cover a
	// guild of userID's in orgID: the organization's, and userID's own.
	ListActiveEffectAgreements(orgID, userID string) ([]DependencyEffectAgreement, error)
	// WithdrawEffectAgreement marks an active agreement withdrawn. It is
	// ErrNotFound when no active agreement has the id.
	WithdrawEffectAgreement(id, by string, at time.Time) error
}

var _ EffectAgreementStore = (*gormStore)(nil)

// ensureEffectAgreementIndexes creates the partial unique index that keeps
// one active agreement per key. It works on Postgres and SQLite, since user_id
// is "" rather than NULL for an organization's agreement.
func ensureEffectAgreementIndexes(db *gorm.DB) error {
	if err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS dependency_effect_agreement_one_active
		ON dependency_effect_agreement (org_id, scope, user_id, source_kind, source_id, effect_id, declaration_sha256)
		WHERE withdrawn_at IS NULL`).Error; err != nil {
		return fmt.Errorf("create dependency_effect_agreement index: %w", err)
	}
	return nil
}

func newEffectAgreementID() string {
	buf := make([]byte, 12)
	_, _ = rand.Read(buf)
	return "eag_" + hex.EncodeToString(buf)
}

func (s *gormStore) RecordEffectAgreement(agreement *DependencyEffectAgreement) (*DependencyEffectAgreement, bool, error) {
	row := *agreement
	if row.Scope == EffectScopeOrg {
		row.UserID = ""
	}
	if row.ID == "" {
		row.ID = newEffectAgreementID()
	}
	if row.AgreedAt.IsZero() {
		row.AgreedAt = time.Now().UTC()
	}
	row.WithdrawnBy, row.WithdrawnAt = "", nil
	// A concurrent agreement through another server may hold the active row
	// already: the insert then does nothing, and that row is the answer.
	result := s.db.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
	if result.Error != nil {
		return nil, false, result.Error
	}
	if result.RowsAffected == 1 {
		return &row, true, nil
	}
	var existing DependencyEffectAgreement
	err := s.db.Where("org_id = ? AND scope = ? AND user_id = ? AND source_kind = ? AND source_id = ? AND effect_id = ? AND declaration_sha256 = ? AND withdrawn_at IS NULL",
		row.OrgID, row.Scope, row.UserID, row.SourceKind, row.SourceID, row.EffectID, row.DeclarationSHA256).First(&existing).Error
	if err != nil {
		return nil, false, notFound(err)
	}
	return &existing, false, nil
}

func (s *gormStore) GetEffectAgreement(id string) (*DependencyEffectAgreement, error) {
	var row DependencyEffectAgreement
	if err := s.db.Where("id = ?", id).First(&row).Error; err != nil {
		return nil, notFound(err)
	}
	return &row, nil
}

func (s *gormStore) ListEffectAgreementsForSource(orgID, sourceKind, sourceID string) ([]DependencyEffectAgreement, error) {
	var rows []DependencyEffectAgreement
	err := s.db.Where("org_id = ? AND source_kind = ? AND source_id = ? AND withdrawn_at IS NULL", orgID, sourceKind, sourceID).
		Order("effect_id ASC, scope ASC, user_id ASC, agreed_at ASC").Find(&rows).Error
	return rows, err
}

func (s *gormStore) ListActiveEffectAgreements(orgID, userID string) ([]DependencyEffectAgreement, error) {
	var rows []DependencyEffectAgreement
	err := s.db.Where("org_id = ? AND withdrawn_at IS NULL AND (scope = ? OR (scope = ? AND user_id = ? AND user_id <> ''))",
		orgID, EffectScopeOrg, EffectScopeUser, userID).Order("agreed_at ASC").Find(&rows).Error
	return rows, err
}

func (s *gormStore) WithdrawEffectAgreement(id, by string, at time.Time) error {
	result := s.db.Model(&DependencyEffectAgreement{}).Where("id = ? AND withdrawn_at IS NULL", id).
		Updates(map[string]interface{}{"withdrawn_by": by, "withdrawn_at": at.UTC()})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}
