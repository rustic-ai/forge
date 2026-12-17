package store

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func newAgreementStore(t *testing.T) Store {
	t.Helper()
	db, err := NewGormStore(DriverSQLite, filepath.Join(t.TempDir(), "agreements.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func testAgreement(scope, userID string) *DependencyEffectAgreement {
	return &DependencyEffectAgreement{
		OrgID: "org-1", Scope: scope, UserID: userID, SourceKind: "implementation", SourceID: "ai.rustic.browser-search",
		EffectID: "browser-profile", DeclarationSHA256: "abc", AgreedBy: "user-a",
	}
}

func TestConcurrentAgreementsEndInOneRow(t *testing.T) {
	// Two servers recording the same agreement at once end with one row.
	concurrentAgreements(t, newAgreementStore(t), "org-1")
}

// TestConcurrentAgreementsEndInOneRowOnPostgres runs the same against the
// Postgres a hosted Forge shares, when FORGE_TEST_POSTGRES_DSN names one.
func TestConcurrentAgreementsEndInOneRowOnPostgres(t *testing.T) {
	dsn := os.Getenv("FORGE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("FORGE_TEST_POSTGRES_DSN not set")
	}
	servers := make([]Store, 2)
	for i := range servers {
		db, err := NewGormStore(DriverPostgres, dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		servers[i] = db
	}
	suffix := make([]byte, 6)
	_, _ = rand.Read(suffix)
	concurrentAgreements(t, &twoServers{Store: servers[0], other: servers[1]}, "org-"+hex.EncodeToString(suffix))
}

// twoServers sends every other agreement through a second connection pool,
// as two Forge servers would.
type twoServers struct {
	Store
	other Store
	mu    sync.Mutex
	n     int
}

func (s *twoServers) RecordEffectAgreement(a *DependencyEffectAgreement) (*DependencyEffectAgreement, bool, error) {
	s.mu.Lock()
	s.n++
	use := s.Store
	if s.n%2 == 0 {
		use = s.other
	}
	s.mu.Unlock()
	return use.RecordEffectAgreement(a)
}

func concurrentAgreements(t *testing.T, db EffectAgreementStore, orgID string) {
	t.Helper()
	const writers = 8
	var wg sync.WaitGroup
	ids := make([]string, writers)
	created := make([]bool, writers)
	errs := make([]error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			agreement := testAgreement(EffectScopeOrg, "")
			agreement.OrgID = orgID
			row, isNew, err := db.RecordEffectAgreement(agreement)
			errs[i] = err
			if err == nil {
				ids[i], created[i] = row.ID, isNew
			}
		}(i)
	}
	wg.Wait()
	newRows := 0
	for i := 0; i < writers; i++ {
		if errs[i] != nil {
			t.Fatalf("writer %d: %v", i, errs[i])
		}
		if ids[i] != ids[0] {
			t.Fatalf("writers got different agreements: %v", ids)
		}
		if created[i] {
			newRows++
		}
	}
	if newRows != 1 {
		t.Fatalf("%d writers created a row, want 1", newRows)
	}
	rows, err := db.ListEffectAgreementsForSource(orgID, "implementation", "ai.rustic.browser-search")
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows: %v %v", rows, err)
	}
}

func TestAgreementScopesAndWithdrawal(t *testing.T) {
	db := newAgreementStore(t)
	// An organization agreement never keeps a user, so the unique index holds.
	org, _, err := db.RecordEffectAgreement(testAgreement(EffectScopeOrg, "someone"))
	if err != nil || org.UserID != "" {
		t.Fatalf("org agreement: %+v %v", org, err)
	}
	userA, created, err := db.RecordEffectAgreement(testAgreement(EffectScopeUser, "user-a"))
	if err != nil || !created {
		t.Fatalf("user agreement: %v %v", created, err)
	}
	if _, _, err := db.RecordEffectAgreement(testAgreement(EffectScopeUser, "user-b")); err != nil {
		t.Fatal(err)
	}

	// A's guilds see the organization's and A's own, not B's.
	rows, err := db.ListActiveEffectAgreements("org-1", "user-a")
	if err != nil || len(rows) != 2 {
		t.Fatalf("A's agreements: %+v %v", rows, err)
	}
	for _, row := range rows {
		if row.UserID == "user-b" {
			t.Fatal("B's agreement covers A")
		}
	}
	// An owner unknown sees only the organization's.
	if rows, _ := db.ListActiveEffectAgreements("org-1", ""); len(rows) != 1 || rows[0].Scope != EffectScopeOrg {
		t.Fatalf("no owner: %+v", rows)
	}
	if rows, _ := db.ListActiveEffectAgreements("org-2", "user-a"); len(rows) != 0 {
		t.Fatalf("another organization's: %+v", rows)
	}

	// Withdrawal keeps the row, and a new agreement may follow it.
	if err := db.WithdrawEffectAgreement(userA.ID, "user-a", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := db.WithdrawEffectAgreement(userA.ID, "user-a", time.Now()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second withdrawal: %v", err)
	}
	withdrawn, err := db.GetEffectAgreement(userA.ID)
	if err != nil || withdrawn.WithdrawnAt == nil || withdrawn.WithdrawnBy != "user-a" {
		t.Fatalf("withdrawn row: %+v %v", withdrawn, err)
	}
	if rows, _ := db.ListActiveEffectAgreements("org-1", "user-a"); len(rows) != 1 {
		t.Fatalf("after withdrawal: %+v", rows)
	}
	again, created, err := db.RecordEffectAgreement(testAgreement(EffectScopeUser, "user-a"))
	if err != nil || !created || again.ID == userA.ID {
		t.Fatalf("agreeing again: %+v %v %v", again, created, err)
	}
}
