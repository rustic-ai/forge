package api

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/guild/store"
)

func dependencyStore(t *testing.T) store.Store {
	t.Helper()
	db, err := store.NewGormStore(store.DriverSQLite, filepath.Join(t.TempDir(), "deps.db"))
	require.NoError(t, err)
	return db
}

func dependencyManifest(id, name, version string, requires ...app.AppRequirement) app.Manifest {
	return app.Manifest{Schema: app.SchemaVersion, ID: id, Version: version, Listing: app.Listing{Name: name},
		Requires: app.Requires{Apps: requires}}
}

func installDependencyManifest(t *testing.T, db store.Store, orgID string, manifest app.Manifest) {
	t.Helper()
	data, err := json.Marshal(manifest)
	require.NoError(t, err)
	var raw store.JSONB
	require.NoError(t, json.Unmarshal(data, &raw))
	require.NoError(t, db.CreateAppInstall(&store.AppInstall{
		AppID: manifest.ID, Version: manifest.Version, OrgID: orgID, BlueprintID: "bp-" + manifest.ID + "-" + manifest.Version, Manifest: raw,
	}))
}

func requiredApp(id, constraint string) app.AppRequirement {
	return app.AppRequirement{ID: id, Version: constraint, Required: true}
}

func TestInstallNeedsARequiredAppInItsRange(t *testing.T) {
	db := dependencyStore(t)
	council := dependencyManifest("ai.rustic.council", "Council", "9.0.0", requiredApp("ai.rustic.scholar", ">=2.1.0 <3.0.0"))

	problem, err := installDependencyProblem(db, council, testOrgID)
	require.NoError(t, err)
	require.Equal(t, "Council needs ai.rustic.scholar version 2.1 or later, before 3.0. Install that first.", problem)

	installDependencyManifest(t, db, testOrgID, dependencyManifest("ai.rustic.scholar", "Scholar", "2.0.4"))
	problem, err = installDependencyProblem(db, council, testOrgID)
	require.NoError(t, err)
	require.Equal(t, "Council needs Scholar version 2.1 or later, before 3.0. Install that first.", problem)

	installDependencyManifest(t, db, "another-org", dependencyManifest("ai.rustic.scholar", "Scholar", "2.5.0"))
	problem, err = installDependencyProblem(db, council, testOrgID)
	require.NoError(t, err)
	require.NotEmpty(t, problem, "another organization's install doesn't count")

	require.NoError(t, db.CreateAppOrgBlueprint(&store.AppOrgBlueprint{AppID: "ai.rustic.scholar", Version: "2.5.0", OrgID: testOrgID, BlueprintID: "bp-org"}))
	problem, err = installDependencyProblem(db, council, testOrgID)
	require.NoError(t, err)
	require.Empty(t, problem, "a version the organization added from another's install counts")

	optional := dependencyManifest("ai.rustic.other", "Other", "1.0.0", app.AppRequirement{ID: "ai.rustic.missing", Version: ">=1.0.0"})
	problem, err = installDependencyProblem(db, optional, testOrgID)
	require.NoError(t, err)
	require.Empty(t, problem, "an optional dependency installs as today")
}

func TestInstallRefusesACycleOfRequiredApps(t *testing.T) {
	db := dependencyStore(t)
	installDependencyManifest(t, db, testOrgID, dependencyManifest("ai.rustic.index", "Index", "1.0.0"))
	installDependencyManifest(t, db, testOrgID, dependencyManifest("ai.rustic.scholar", "Scholar", "2.0.0", requiredApp("ai.rustic.index", ">=1.0.0")))
	installDependencyManifest(t, db, testOrgID, dependencyManifest("ai.rustic.council", "Council", "1.0.0", requiredApp("ai.rustic.scholar", ">=2.0.0")))

	// Index 2.0 would require Council: Council → Scholar → Index → Council.
	next := dependencyManifest("ai.rustic.index", "Index", "2.0.0", requiredApp("ai.rustic.council", ">=1.0.0"))
	problem, err := installDependencyProblem(db, next, testOrgID)
	require.NoError(t, err)
	require.Equal(t, "Index can't be installed: it needs Council, which needs Scholar, which needs Index.", problem)

	// An optional link in the loop is fine.
	loose := dependencyManifest("ai.rustic.index", "Index", "2.0.0", app.AppRequirement{ID: "ai.rustic.council", Version: ">=1.0.0"})
	problem, err = installDependencyProblem(db, loose, testOrgID)
	require.NoError(t, err)
	require.Empty(t, problem)
}

func TestUninstallKeepsTheLastVersionARequiredAppNeeds(t *testing.T) {
	db := dependencyStore(t)
	installDependencyManifest(t, db, testOrgID, dependencyManifest("ai.rustic.scholar", "Scholar", "2.5.0"))
	installDependencyManifest(t, db, testOrgID, dependencyManifest("ai.rustic.council", "Council", "1.0.0", requiredApp("ai.rustic.scholar", ">=2.1.0 <3.0.0")))

	problem, err := uninstallDependencyProblem(db, "ai.rustic.scholar", "2.5.0", testOrgID)
	require.NoError(t, err)
	require.Equal(t, "Scholar 2.5.0 can't be removed: Council needs it.", problem)

	installDependencyManifest(t, db, testOrgID, dependencyManifest("ai.rustic.scholar", "Scholar", "2.6.0"))
	problem, err = uninstallDependencyProblem(db, "ai.rustic.scholar", "2.5.0", testOrgID)
	require.NoError(t, err)
	require.Empty(t, problem, "another version in range is left")

	installDependencyManifest(t, db, testOrgID, dependencyManifest("ai.rustic.scholar", "Scholar", "3.0.0"))
	problem, err = uninstallDependencyProblem(db, "ai.rustic.scholar", "3.0.0", testOrgID)
	require.NoError(t, err)
	require.Empty(t, problem, "a version outside every range is free to go")
}

func TestRangeInWords(t *testing.T) {
	for constraint, want := range map[string]string{
		">=2.1.0 <3.0.0": "version 2.1 or later, before 3.0",
		">=2.1.0":        "version 2.1 or later",
		"=2.1.0":         "version 2.1.0",
		"<3.0.0":         "a version before 3.0",
		">=2.1.3":        "version 2.1.3 or later",
	} {
		require.Equal(t, want, rangeInWords(constraint), constraint)
	}
}
