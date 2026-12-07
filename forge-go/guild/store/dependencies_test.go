package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAddDependencyImplementationRefusesOtherContent(t *testing.T) {
	db := newUpgradeTestStore(t)
	builtin := DependencyImplementation{ID: "com.example.kv", Version: "1.0.0", ClassName: "kv.Resolver", ProvidedType: "t.KV", Source: "builtin"}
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
	got, err := db.GetOrgDependencyImplementation("org-c", "com.example.kv", "1.0.0")
	require.NoError(t, err)
	require.Equal(t, "kv.Resolver", got.ClassName)
}

func TestBindingNeedsAStoredProfile(t *testing.T) {
	db := newUpgradeTestStore(t)
	binding := DependencyBinding{OrgID: "org-a", Level: BindingLevelOrg, Key: "llm", Type: "t.LLM", ProfileID: "gone"}
	require.True(t, errors.Is(db.SaveDependencyBinding(&binding), ErrNotFound))
	bindings, err := db.ListDependencyBindings("org-a")
	require.NoError(t, err)
	require.Empty(t, bindings)
}

func TestSavesReplaceRowsWithEmptyKeyParts(t *testing.T) {
	db := newUpgradeTestStore(t)

	// An organization default has no app id; changing it replaces the row.
	for _, id := range []string{"first", "second"} {
		require.NoError(t, db.SaveDependencyProfile(&DependencyProfile{OrgID: "org-a", ID: id, ImplementationID: "com.example.chat", ImplementationVersion: "1.0.0"}))
	}
	binding := DependencyBinding{OrgID: "org-a", Level: BindingLevelOrg, Key: "llm", Type: "t.LLM", ProfileID: "first"}
	require.NoError(t, db.SaveDependencyBinding(&binding))
	binding.ProfileID = "second"
	require.NoError(t, db.SaveDependencyBinding(&binding))
	bindings, err := db.ListDependencyBindings("org-a")
	require.NoError(t, err)
	require.Len(t, bindings, 1)
	require.Equal(t, "second", bindings[0].ProfileID)

	// A global override has neither organization nor app.
	override := AgentOverride{ClassName: "x.Agent", Entry: RawJSON(`{"package":"x-1"}`)}
	require.NoError(t, db.SaveAgentOverride(&override))
	override.Entry = RawJSON(`{"package":"x-2"}`)
	require.NoError(t, db.SaveAgentOverride(&override))
	overrides, err := db.ListAllAgentOverrides()
	require.NoError(t, err)
	require.Len(t, overrides, 1)
	require.JSONEq(t, `{"package":"x-2"}`, string(overrides[0].Entry))

	// A built-in implementation has no organization.
	impl := DependencyImplementation{ID: "com.example.kv", Version: "1.0.0", ClassName: "kv.Resolver", ProvidedType: "t.KV", Source: "builtin"}
	require.NoError(t, db.SaveDependencyImplementation(&impl))
	impl.DisplayName = "KV"
	require.NoError(t, db.SaveDependencyImplementation(&impl))
	got, err := db.GetOrgDependencyImplementation("org-a", "com.example.kv", "1.0.0")
	require.NoError(t, err)
	require.Equal(t, "KV", got.DisplayName)

	profile := DependencyProfile{OrgID: "org-a", ID: "kv", ImplementationID: "com.example.kv", ImplementationVersion: "1.0.0"}
	require.NoError(t, db.SaveDependencyProfile(&profile))
	created := profile.CreatedAt
	profile.DisplayName = "Renamed"
	require.NoError(t, db.SaveDependencyProfile(&profile))
	stored, err := db.GetDependencyProfile("org-a", "kv")
	require.NoError(t, err)
	require.Equal(t, "Renamed", stored.DisplayName)
	require.WithinDuration(t, created, stored.CreatedAt, time.Second)
}

func TestListOrgAppInstallsIncludesSharedVersions(t *testing.T) {
	db := newUpgradeTestStore(t)
	require.NoError(t, db.CreateAppInstall(&AppInstall{AppID: "com.a", Version: "1.0.0", OrgID: "org-a", BlueprintID: "bp-a", ApprovedAccess: RawJSON(`["owner"]`)}))
	require.NoError(t, db.CreateAppInstall(&AppInstall{AppID: "com.b", Version: "1.0.0", OrgID: "org-a", BlueprintID: "bp-b"}))
	require.NoError(t, db.CreateAppOrgBlueprint(&AppOrgBlueprint{AppID: "com.a", Version: "1.0.0", OrgID: "org-b", BlueprintID: "bp-a-for-b", ApprovedAccess: RawJSON(`["b"]`)}))

	installs, err := db.ListOrgAppInstalls("org-b", "")
	require.NoError(t, err)
	require.Len(t, installs, 1)
	require.Equal(t, "com.a", installs[0].Install.AppID)
	require.Equal(t, "bp-a-for-b", installs[0].BlueprintID)
	require.JSONEq(t, `["b"]`, string(installs[0].Install.ApprovedAccess), "the organization's own approval")

	installs, err = db.ListOrgAppInstalls("org-b", "com.b")
	require.NoError(t, err)
	require.Empty(t, installs)
	installs, err = db.ListOrgAppInstalls("org-a", "com.a")
	require.NoError(t, err)
	require.Len(t, installs, 1)
	require.Equal(t, "bp-a", installs[0].BlueprintID)
}

func TestStartupRemovesAppClassesFromTheGlobalCatalog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "catalog.db")
	db, err := NewGormStore(DriverSQLite, path)
	require.NoError(t, err)
	for _, className := range []string{"rustic_ai.core.agents.Platform", "com.example.AppAgent"} {
		require.NoError(t, db.RegisterAgent(&CatalogAgentEntry{QualifiedClassName: className, AgentName: className}))
	}
	_, err = db.CreateBlueprint(&Blueprint{ID: "bp", Name: "bp", Spec: JSONB{"agents": []interface{}{
		map[string]interface{}{"class_name": "com.example.AppAgent"},
		map[string]interface{}{"class_name": "rustic_ai.core.agents.Platform"},
	}}})
	require.NoError(t, err)
	require.NoError(t, db.Close())

	db, err = NewGormStore(DriverSQLite, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.GetAgentByClassName("com.example.AppAgent")
	require.ErrorIs(t, err, ErrNotFound)
	_, err = db.GetAgentByClassName("rustic_ai.core.agents.Platform")
	require.NoError(t, err)
	count, err := db.CountBlueprintsForAgent("com.example.AppAgent")
	require.NoError(t, err)
	require.Zero(t, count, "the stale class's blueprint links are gone")
	count, err = db.CountBlueprintsForAgent("rustic_ai.core.agents.Platform")
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
}

func TestDeleteAppDependencySettingsKeepsOtherAppsAndOrgs(t *testing.T) {
	db := newUpgradeTestStore(t)
	for _, org := range []string{"org-a", "org-b"} {
		require.NoError(t, db.SaveDependencyProfile(&DependencyProfile{OrgID: org, ID: "p", ImplementationID: "com.example.chat", ImplementationVersion: "1.0.0"}))
		for _, app := range []string{"com.example.one", "com.example.two"} {
			require.NoError(t, db.SaveDependencyBinding(&DependencyBinding{OrgID: org, Level: BindingLevelApp, AppID: app, Key: "llm", Type: "t.LLM", ProfileID: "p"}))
			require.NoError(t, db.SaveAgentOverride(&AgentOverride{OrgID: org, AppID: app, ClassName: "x.Agent", Entry: RawJSON(`{}`)}))
		}
		require.NoError(t, db.SaveDependencyBinding(&DependencyBinding{OrgID: org, Level: BindingLevelOrg, Key: "llm", Type: "t.LLM", ProfileID: "p"}))
	}

	require.NoError(t, db.DeleteAppDependencySettings("org-a", "com.example.one"))

	bindings, err := db.ListDependencyBindings("org-a")
	require.NoError(t, err)
	require.Len(t, bindings, 2, "the org default and the other app's binding stay")
	for _, binding := range bindings {
		require.NotEqual(t, "com.example.one", binding.AppID)
	}
	overrides, err := db.ListAllAgentOverrides()
	require.NoError(t, err)
	require.Len(t, overrides, 3)
	bindings, err = db.ListDependencyBindings("org-b")
	require.NoError(t, err)
	require.Len(t, bindings, 3)
}
