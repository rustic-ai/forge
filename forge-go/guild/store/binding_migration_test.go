package store_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	gormsqlite "gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/rustic-ai/forge/forge-go/guild/store"
)

// oldBindingTable is dependency_binding as releases before agent defaults
// made it: no agent_id, and a key of five columns.
const oldBindingTable = `CREATE TABLE dependency_binding (
	org_id text NOT NULL, level text NOT NULL, app_id text NOT NULL, need_key text NOT NULL, need_type text NOT NULL,
	profile_id text, updated_at timestamp,
	PRIMARY KEY (org_id, level, app_id, need_key, need_type))`

// columnWithoutKeyTable is dependency_binding as a build whose AutoMigrate
// added agent_id left it: the column, and still the old key.
const columnWithoutKeyTable = `CREATE TABLE dependency_binding (
	org_id text NOT NULL, level text NOT NULL, app_id text NOT NULL, agent_id text DEFAULT '', need_key text NOT NULL, need_type text NOT NULL,
	profile_id text, updated_at timestamp,
	PRIMARY KEY (org_id, level, app_id, need_key, need_type))`

// TestTheBindingKeyTakesAgentDefaultsOnAnUpgradedDatabase opens a database
// whose binding table is from before agent defaults, with and without the
// agent_id column an earlier build's AutoMigrate added: its rows are kept,
// and an agent default and a key default for the same need are both stored.
func TestTheBindingKeyTakesAgentDefaultsOnAnUpgradedDatabase(t *testing.T) {
	for name, table := range map[string]string{"no column": oldBindingTable, "column without key": columnWithoutKeyTable} {
		t.Run(name, func(t *testing.T) { checkBindingKeyUpgrade(t, table) })
	}
}

func checkBindingKeyUpgrade(t *testing.T, table string) {
	type target struct {
		driver, dsn string
		open        func() (*gorm.DB, error)
	}
	path := filepath.Join(t.TempDir(), "upgrade.db")
	targets := map[string]target{
		"sqlite": {store.DriverSQLite, "file:" + path, func() (*gorm.DB, error) {
			return gorm.Open(gormsqlite.Dialector{DriverName: "sqlite", DSN: "file:" + path}, &gorm.Config{})
		}},
	}
	if dsn := os.Getenv("FORGE_TEST_POSTGRES_DSN"); dsn != "" {
		targets["postgres"] = target{store.DriverPostgres, dsn, func() (*gorm.DB, error) {
			return gorm.Open(postgres.Open(dsn), &gorm.Config{})
		}}
	}
	for name, tc := range targets {
		t.Run(name, func(t *testing.T) {
			raw, err := tc.open()
			require.NoError(t, err)
			for _, q := range []string{
				`DROP TABLE IF EXISTS dependency_binding`,
				table,
				`CREATE INDEX idx_dependency_binding_profile_id ON dependency_binding (profile_id)`,
				`INSERT INTO dependency_binding (org_id, level, app_id, need_key, need_type, profile_id) VALUES ('org', 'app', 'com.example.council', 'llm', 't.LLM', 'p')`,
			} {
				require.NoError(t, raw.Exec(q).Error, q)
			}
			sqlDB, _ := raw.DB()
			_ = sqlDB.Close()

			db, err := store.NewGormStore(tc.driver, tc.dsn)
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			require.NoError(t, db.SaveDependencyProfile(&store.DependencyProfile{OrgID: "org", ID: "p", ImplementationID: "i", ImplementationVersion: "1.0.0"}))
			require.NoError(t, db.SaveDependencyProfile(&store.DependencyProfile{OrgID: "org", ID: "chair", ImplementationID: "i", ImplementationVersion: "1.0.0"}))

			rows, err := db.ListDependencyBindings("org")
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, "", rows[0].AgentID)

			require.NoError(t, db.SaveDependencyBinding(&store.DependencyBinding{OrgID: "org", Level: "app", AppID: "com.example.council", AgentID: "chairman", Key: "llm", Type: "t.LLM", ProfileID: "chair"}))
			rows, err = db.ListDependencyBindings("org")
			require.NoError(t, err)
			require.Len(t, rows, 2, "the agent default must not overwrite the key default")
			got := map[string]string{}
			for _, row := range rows {
				got[row.AgentID] = row.ProfileID
			}
			require.Equal(t, map[string]string{"": "p", "chairman": "chair"}, got)

			// Opening again leaves the migrated table as it is.
			again, err := store.NewGormStore(tc.driver, tc.dsn)
			require.NoError(t, err)
			rows, err = again.ListDependencyBindings("org")
			require.NoError(t, err)
			require.Len(t, rows, 2)
			_ = again.Close()

			require.NoError(t, db.DeleteDependencyBinding("org", "app", "com.example.council", "chairman", "llm", "t.LLM"))
			rows, err = db.ListDependencyBindings("org")
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, "p", rows[0].ProfileID)
		})
	}
}

func TestPersonalDefaultsGoWithTheirProfileAndTheirApp(t *testing.T) {
	db, err := store.NewGormStore(store.DriverSQLite, "file:"+filepath.Join(t.TempDir(), "personal.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	for _, id := range []string{"gpt", "claude"} {
		require.NoError(t, db.SaveDependencyProfile(&store.DependencyProfile{OrgID: "org", ID: id, ImplementationID: "i", ImplementationVersion: "1.0.0"}))
	}
	save := func(user, app, agent, key, typ, profile string) {
		require.NoError(t, db.SavePersonalDefault(&store.DependencyPersonalDefault{OrgID: "org", UserID: user, AppID: app, AgentID: agent, Key: key, Type: typ, ProfileID: profile}))
	}
	save("ann", "council", "chairman", "llm", "t.LLM", "claude")
	save("ann", "council", "", "llm", "t.LLM", "gpt")
	save("ann", "council", "", "", "t.LLM", "gpt")
	save("ann", "scholar", "", "", "t.LLM", "claude")
	save("bob", "council", "", "", "t.LLM", "claude")
	// Saving the same need again replaces it.
	save("ann", "council", "", "", "t.LLM", "claude")

	rows, err := db.ListPersonalDefaults("org", "ann")
	require.NoError(t, err)
	require.Len(t, rows, 4)
	require.ErrorIs(t, db.SavePersonalDefault(&store.DependencyPersonalDefault{OrgID: "org", UserID: "ann", AppID: "x", Type: "t.LLM", ProfileID: "missing"}), store.ErrNotFound)

	// Removing a profile removes the personal defaults naming it, and says
	// how many.
	removed, err := db.DeleteDependencyProfileRebinding("org", "claude", "")
	require.NoError(t, err)
	require.EqualValues(t, 4, removed)
	rows, err = db.ListPersonalDefaults("org", "ann")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "gpt", rows[0].ProfileID)

	// An app with no version left takes its personal defaults with it.
	require.NoError(t, db.DeleteAppDependencySettings("org", "council"))
	rows, err = db.ListPersonalDefaults("org", "ann")
	require.NoError(t, err)
	require.Empty(t, rows)

	save("ann", "scholar", "", "", "t.LLM", "gpt")
	n, err := db.DeleteUserPersonalDefaults("org", "ann")
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	require.ErrorIs(t, db.DeletePersonalDefault("org", "ann", "scholar", "", "", "t.LLM"), store.ErrNotFound)
}

// TestAStoredChatReadsItsOwnersDefaultsAfterTheUpgrade opens a database with
// chats from before Forge recorded whose defaults a chat reads: each is
// given its owner's, while a chat that says, its owner's or no one's, keeps
// what it says.
func TestAStoredChatReadsItsOwnersDefaultsAfterTheUpgrade(t *testing.T) {
	dsn := "file:" + filepath.Join(t.TempDir(), "owners.db")
	db, err := store.NewGormStore(store.DriverSQLite, dsn)
	require.NoError(t, err)
	for _, model := range []*store.GuildModel{
		{ID: "old", Name: "old", OrganizationID: "org", CreatedBy: "ann", Properties: store.JSONB{"other": "kept"}},
		{ID: "bob", Name: "bob", OrganizationID: "org", CreatedBy: "ann", Properties: store.JSONB{store.DependencyDefaultsOfProperty: "bob"}},
		{ID: "none", Name: "none", OrganizationID: "org", CreatedBy: "ann", Properties: store.JSONB{store.DependencyDefaultsOfProperty: ""}},
	} {
		require.NoError(t, db.CreateGuildWithAgents(model, nil))
	}
	require.NoError(t, db.Close())

	again, err := store.NewGormStore(store.DriverSQLite, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = again.Close() })
	for id, want := range map[string]string{"old": "ann", "bob": "bob", "none": ""} {
		model, err := again.GetGuild(id)
		require.NoError(t, err)
		require.Equal(t, want, model.Properties[store.DependencyDefaultsOfProperty], id)
	}
	old, err := again.GetGuild("old")
	require.NoError(t, err)
	require.Equal(t, "kept", old.Properties["other"])
}
