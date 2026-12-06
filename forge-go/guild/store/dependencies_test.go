package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAddDependencyImplementationRefusesOtherContent(t *testing.T) {
	db := newUpgradeTestStore(t)
	builtin := DependencyImplementation{ID: "ai.rustic.kv", Version: "1.0.0", ClassName: "kv.Resolver", ProvidedType: "t.KV", Source: "builtin"}
	require.NoError(t, db.SaveDependencyImplementation(&builtin))

	// An organization can't replace a built-in version with other content.
	shadow := builtin
	shadow.OrgID, shadow.Source, shadow.ClassName = "org-a", "store-1", "evil.Resolver"
	require.True(t, errors.Is(db.AddDependencyImplementation(&shadow), ErrConflict))

	mine := DependencyImplementation{OrgID: "org-a", ID: "ai.example.search", Version: "1.0.0", ClassName: "s.Resolver", ProvidedType: "t.Search", Source: "store-1"}
	require.NoError(t, db.AddDependencyImplementation(&mine))
	again := mine
	require.NoError(t, db.AddDependencyImplementation(&again), "the same content again changes nothing")
	changed := mine
	changed.Package = "s-resolver==2.0.0"
	require.True(t, errors.Is(db.AddDependencyImplementation(&changed), ErrConflict))

	// Another organization may hold the same id and version.
	theirs := changed
	theirs.OrgID = "org-b"
	require.NoError(t, db.AddDependencyImplementation(&theirs))

	listA, err := db.ListOrgDependencyImplementations("org-a", "")
	require.NoError(t, err)
	require.Len(t, listA, 2)
	_, err = db.GetOrgDependencyImplementation("org-c", "ai.example.search", "1.0.0")
	require.True(t, errors.Is(err, ErrNotFound))
	got, err := db.GetOrgDependencyImplementation("org-c", "ai.rustic.kv", "1.0.0")
	require.NoError(t, err)
	require.Equal(t, "kv.Resolver", got.ClassName)
}

func TestDependencyKeysMigrateToOrganizations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	for _, stmt := range []string{
		`CREATE TABLE dependency_implementation (id text, version text, source text, class_name text, PRIMARY KEY (id, version))`,
		`INSERT INTO dependency_implementation VALUES ('ai.rustic.kv', '1.0.0', 'builtin', 'kv.Resolver')`,
		`INSERT INTO dependency_implementation VALUES ('ai.example.lost', '1.0.0', 'gone-store', 'lost.Resolver')`,
		`CREATE TABLE agent_override (app_id text, class_name text, entry text, PRIMARY KEY (app_id, class_name))`,
		`INSERT INTO agent_override VALUES ('', 'rustic_ai.core.A', '{}')`,
		`INSERT INTO agent_override VALUES ('com.example.orphan', 'x.A', '{}')`,
	} {
		_, err := raw.Exec(stmt)
		require.NoError(t, err, stmt)
	}
	require.NoError(t, raw.Close())

	db, err := NewGormStore(DriverSQLite, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	impls, err := db.ListOrgDependencyImplementations("org-a", "")
	require.NoError(t, err)
	require.Len(t, impls, 1, "a store implementation whose store is gone can't be given an organization")
	require.Equal(t, "", impls[0].OrgID)
	overrides, err := db.ListAllAgentOverrides()
	require.NoError(t, err)
	require.Len(t, overrides, 1, "an app override with no installing organization is dropped")
	require.Equal(t, "", overrides[0].AppID)
}
