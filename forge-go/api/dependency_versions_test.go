package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/dependencies/deptest"
	"github.com/rustic-ai/forge/forge-go/forgepath"
	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/lockedenv"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// useAppsDir points this machine's apps folder at a temporary one.
func useAppsDir(t *testing.T) {
	t.Helper()
	t.Setenv("FORGE_APPS_DIR", filepath.Join(t.TempDir(), "apps"))
}

// writeAppLock writes an installed app version's lock file into the apps
// folder and returns its hash.
func writeAppLock(t *testing.T, appID, version, file, content string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(content))
	lock := protocol.AgentLock{App: appID, Version: version, File: file}
	path, err := lockedenv.LockPath(&lock)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return hex.EncodeToString(sum[:])
}

// The implementation-version-per-launch tests at the API: a search profile
// saved at 1.1.3, with 1.3.0 stored beside it, and app versions whose locks
// pin each version's package.

const versionedClass = "test.VersionedSearcher"

func useVersionedRegistry(t *testing.T) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent-overrides.yaml")
	require.NoError(t, registry.WriteOverrides(path, registry.Overrides{Global: []registry.AgentRegistryEntry{{
		ID: "VersionedSearcher", ClassName: versionedClass, Runtime: registry.RuntimeUVX, Package: "test-searcher",
		Needs: []registry.Need{{Key: "search", Type: testSearchType, Scopes: []string{"agent"}}},
	}}}))
	t.Setenv(registry.OverridesEnv, path)
}

// versionedSearch stores search 1.1.3 and 1.3.0 (whose credential
// requirements differ) and the "search" profile at 1.1.3, the org default.
func versionedSearch(t *testing.T, db store.Store) {
	t.Helper()
	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.search", Version: "1.1.3", ClassName: "search.V1",
		ProvidedType: testSearchType, Package: "serp==1.5.3"})
	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.search", Version: "1.3.0", ClassName: "search.V3",
		ProvidedType: testSearchType, Package: "serp==1.7.0",
		Requirements: protocol.CredentialRequirements{Secrets: []protocol.SecretNeed{{Key: "SERP_KEY", Env: "SERP_KEY", Label: "Search key"}}}})
	require.NoError(t, db.SaveDependencyProfile(&store.DependencyProfile{OrgID: testOrgID, ID: "search", DisplayName: "Browser Search",
		ImplementationID: "com.example.search", ImplementationVersion: "1.1.3"}))
	deptest.OrgDefault(t, db, testOrgID, "search", testSearchType, "search")
}

// scoutLock writes Scout's lock for a version, pinning serp at serpVersion.
func scoutLock(t *testing.T, version, serpVersion string) *protocol.AgentLock {
	t.Helper()
	sum := writeAppLock(t, "com.example.scout", version, "locks/searcher.txt", "serp=="+serpVersion+" --hash=sha256:aaaa\n")
	return &protocol.AgentLock{App: "com.example.scout", Version: version, File: "locks/searcher.txt", SHA256: sum, Python: "3.13"}
}

func versionedAgent(id string, lock *protocol.AgentLock) protocol.AgentSpec {
	return protocol.AgentSpec{ID: id, Name: id, ClassName: versionedClass, ForgeLock: lock,
		ForgeApp: &protocol.AppRef{ID: lock.App, Version: lock.Version}}
}

func secretKeys(requirements []LaunchRequirement) []string {
	var keys []string
	for _, requirement := range requirements {
		if requirement.Kind == "secret" {
			keys = append(keys, requirement.secretKey)
		}
	}
	return keys
}

func TestLaunchChoosesAVersionForEachAgentsLockAndRecordsIt(t *testing.T) {
	useVersionedRegistry(t)
	useAppsDir(t)
	db := newFixtureStore(t)
	versionedSearch(t, db)
	s := NewServer(db, nil, nil, nil, nil, ":0")
	spec := &protocol.GuildSpec{ID: "g", Name: "G", Agents: []protocol.AgentSpec{
		versionedAgent("g#old", scoutLock(t, "6.1.0", "1.5.3")),
		versionedAgent("g#new", scoutLock(t, "6.2.0", "1.7.0")),
	}}

	// Preflight: the newer agent's version brings its credentials.
	result, err := s.evaluateRequirements(spec, nil, testOrgID, effectContext{})
	require.NoError(t, err)
	require.Contains(t, secretKeys(result.Requirements), "SERP_KEY")

	// Launch records the version each agent was bound to.
	model, agents, err := guild.BuildGuildModels(spec, db, testOrgID, "user-1", nil)
	require.NoError(t, err)
	byID := map[string]protocol.AgentSpec{}
	for _, agent := range agents {
		byID[agent.ID] = *store.ToAgentSpec(&agent)
	}
	old, newer := byID["g#old"].DependencyMap["search"], byID["g#new"].DependencyMap["search"]
	if old.ClassName == "" {
		old = store.ToGuildSpec(model).DependencyMap["search"]
	}
	require.Equal(t, "1.1.3", old.ImplementationVersion)
	require.Equal(t, "search.V1", old.ClassName)
	require.Equal(t, "1.3.0", newer.ImplementationVersion)
	require.Equal(t, "search.V3", newer.ClassName)
	require.Equal(t, []string{"serp==1.7.0"}, byID["g#new"].ForgeLock.Resolvers)

	// Stored, it survives a store round trip, and relaunch and re-placement
	// reuse it after a new version is stored and the profile moves: the
	// stored agent still needs 1.3.0's credentials.
	model.Agents = agents
	require.NoError(t, db.CreateGuild(model))
	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.search", Version: "1.4.0", ClassName: "search.V4",
		ProvidedType: testSearchType, Package: "serp==1.8.0"})
	row, err := db.GetDependencyProfile(testOrgID, "search")
	require.NoError(t, err)
	row.ImplementationVersion = "1.4.0"
	require.NoError(t, db.SaveDependencyProfile(row))
	stored, err := db.GetGuild("g")
	require.NoError(t, err)
	storedSpec := store.ToGuildSpec(stored)
	var storedNew *protocol.AgentSpec
	for i := range storedSpec.Agents {
		if storedSpec.Agents[i].ID == "g#new" {
			storedNew = &storedSpec.Agents[i]
		}
	}
	require.NotNil(t, storedNew)
	var storedProfiles []string
	for _, agent := range stored.Agents {
		if agent.ID == "g#new" {
			storedProfiles = agent.DependencyProfiles
		}
	}
	require.Equal(t, []string{"search"}, storedProfiles)
	require.Equal(t, "1.3.0", storedNew.DependencyMap["search"].ImplementationVersion)
	reg, err := s.agentRegistry()
	require.NoError(t, err)
	credentials, err := ResolveAgentCredentialRequirements(storedNew, storedSpec.DependencyMap, storedProfiles, reg, db, testOrgID)
	require.NoError(t, err)
	require.Len(t, credentials.Secrets, 1)
	require.Equal(t, "SERP_KEY", credentials.Secrets[0].Key)
	plan, err := guild.BindingPlan(storedSpec, db, testOrgID, nil)
	require.NoError(t, err)
	require.Empty(t, plan.Bound, "a stored agent's bindings are kept, not chosen again")
	require.Empty(t, plan.Unbound)

	// A chat update materializes the new version's spec, so it chooses
	// again against the new locks.
	updated := &protocol.GuildSpec{ID: "g2", Name: "G", Agents: []protocol.AgentSpec{versionedAgent("g2#old", scoutLock(t, "6.2.0", "1.7.0"))}}
	updatedModel, _, err := guild.BuildGuildModels(updated, db, testOrgID, "user-1", nil)
	require.NoError(t, err)
	require.Equal(t, "1.3.0", store.ToGuildSpec(updatedModel).DependencyMap["search"].ImplementationVersion)
}

func TestPreflightReportsAProfileWithNoFittingVersion(t *testing.T) {
	useVersionedRegistry(t)
	useAppsDir(t)
	db := newFixtureStore(t)
	versionedSearch(t, db)
	s := NewServer(db, nil, nil, nil, nil, ":0")
	spec := &protocol.GuildSpec{ID: "g", Name: "G", Agents: []protocol.AgentSpec{versionedAgent("g#a", scoutLock(t, "7.0.0", "2.0.0"))}}

	result, err := s.evaluateRequirements(spec, nil, testOrgID, effectContext{})
	require.NoError(t, err)
	require.False(t, result.Ready)
	var need *LaunchDependencyNeed
	for _, requirement := range result.Requirements {
		if requirement.Kind == "dependency" {
			need = requirement.Dependency
		}
	}
	require.NotNil(t, need)
	require.Equal(t, &LaunchNoFittingVersion{
		ProfileID: "search", ProfileName: "Browser Search", ImplementationID: "com.example.search", SavedVersion: "1.1.3",
		VersionsConsidered: []string{"1.1.3", "1.3.0"}, AppID: "com.example.scout", AppVersion: "7.0.0",
	}, need.NoFittingVersion)
	require.NotEmpty(t, need.Reasons)
	data, err := json.Marshal(need)
	require.NoError(t, err)
	require.Contains(t, string(data), `"no_fitting_version":{"profile_id":"search"`)
}

func TestALockThatCantBeReadFailsAsAMisconfiguration(t *testing.T) {
	useVersionedRegistry(t)
	useAppsDir(t)
	db := newFixtureStore(t)
	versionedSearch(t, db)
	s := NewServer(db, nil, nil, nil, nil, ":0")
	lock := scoutLock(t, "6.1.0", "1.5.3")
	changed := *lock
	changed.SHA256 = strings.Repeat("b", 64)
	missing := *lock
	missing.Version = "6.3.0"
	for name, cases := range map[string]struct {
		lock *protocol.AgentLock
		text string
	}{
		"mismatch": {&changed, "This machine's copy of com.example.scout 6.1.0 doesn't match the installed one"},
		"missing":  {&missing, "This machine has no copy of com.example.scout 6.3.0"},
	} {
		t.Run(name, func(t *testing.T) {
			spec := &protocol.GuildSpec{ID: "g", Name: "G", Agents: []protocol.AgentSpec{versionedAgent("g#a", cases.lock)}}
			_, err := s.evaluateRequirements(spec, nil, testOrgID, effectContext{})
			require.True(t, guild.IsLockUnreadable(err), "%v", err)
			rr := httptest.NewRecorder()
			replyRequirementsError(rr, err)
			require.Equal(t, http.StatusInternalServerError, rr.Code)
			require.Contains(t, rr.Body.String(), cases.text)
			_, _, err = guild.BuildGuildModels(spec, db, testOrgID, "user-1", nil)
			require.True(t, guild.IsLockUnreadable(err), "launch fell back to a version: %v", err)
		})
	}
	// An agent without a lock gets the saved version, never a read.
	unlocked := protocol.AgentSpec{ID: "g#u", Name: "u", ClassName: versionedClass}
	model, _, err := guild.BuildGuildModels(&protocol.GuildSpec{ID: "g3", Name: "G", Agents: []protocol.AgentSpec{unlocked}}, db, testOrgID, "user-1", nil)
	require.NoError(t, err)
	require.Equal(t, "1.1.3", store.ToGuildSpec(model).DependencyMap["search"].ImplementationVersion)
}

// succeedingBuilds makes every environment build succeed.
func succeedingBuilds(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("FORGE_HOME", home)
	forgepath.SetHome(home)
	t.Cleanup(func() { forgepath.SetHome("") })
	t.Setenv("FORGE_UV_PYTHON", "3.13")
	previous := lockedenv.Run
	lockedenv.Run = func(_ context.Context, _ string, args, _ []string) ([]byte, error) {
		if args[0] == "venv" {
			return nil, os.MkdirAll(args[len(args)-1], 0o755)
		}
		return nil, nil
	}
	t.Cleanup(func() { lockedenv.Run = previous })
}

// installScout installs a Scout version for the organization, its searcher
// locked to serp==serpVersion.
func installScout(t *testing.T, db store.Store, version, serpVersion string) {
	t.Helper()
	sum := writeAppLock(t, "com.example.scout", version, "locks/searcher.txt", "serp=="+serpVersion+" --hash=sha256:aaaa\n")
	bp, err := db.CreateBlueprint(&store.Blueprint{Name: "Scout " + version, Exposure: store.ExposurePublic, AuthorID: "u", Spec: store.JSONB{
		"agents": []interface{}{map[string]interface{}{"id": "s", "name": "Searcher", "class_name": versionedClass}},
	}})
	require.NoError(t, err)
	require.NoError(t, db.CreateAppInstall(&store.AppInstall{AppID: "com.example.scout", Version: version, OrgID: testOrgID, BlueprintID: bp.ID,
		Manifest: store.JSONB{
			"locks": map[string]interface{}{"python": "3.13", "platform": []interface{}{}, "environments": map[string]interface{}{versionedClass: "locks/searcher.txt"}},
			"files": map[string]interface{}{"locks/searcher.txt": sum},
		}}))
}

func TestFitCheckAcceptsAMoveSomeAppVersionFitsThroughAnotherVersion(t *testing.T) {
	useVersionedRegistry(t)
	useAppsDir(t)
	succeedingBuilds(t)
	db := newFixtureStore(t)
	versionedSearch(t, db)
	installScout(t, db, "6.1.0", "1.5.3")
	installScout(t, db, "6.2.0", "1.7.0")
	s := NewServer(db, nil, nil, nil, nil, ":0")
	q := "?organization_id=" + testOrgID
	move := func(version string) *httptest.ResponseRecorder {
		return callHandler(t, s.handleUpdateProfileImplementation(), http.MethodPut, "/catalog/dependency-profiles/search/implementation"+q,
			UpdateProfileImplementationRequest{Version: version}, map[string]string{"profile_id": "search"})
	}

	// Scout 6.1.0 fits 1.3.0 only through 1.1.3: the move is accepted.
	rr := move("1.3.0")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	// A Scout version none of the profile's versions fits is refused, with
	// the fit check's text.
	installScout(t, db, "7.0.0", "2.0.0")
	rr = move("1.1.3")
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	failure := decodeJSON[DependencyFitFailure](t, rr)
	require.Equal(t, `profile "search"'s packages don't fit the locked packages of com.example.scout 7.0.0`, failure.Detail)
	require.Len(t, failure.Conflicts, 1)
	require.Equal(t, "locks/searcher.txt", failure.Conflicts[0].Lock)

	// A binding that leaves an app version with none is refused the same
	// way; one every app version fits is accepted.
	rr = callHandler(t, s.handleSaveDependencyBinding(), http.MethodPut, "/catalog/dependency-bindings"+q,
		DependencyBindingRequest{Level: "app", AppID: "com.example.scout", Key: "search", ProvidedType: testSearchType, ProfileID: "search"}, nil)
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	require.NoError(t, db.DeleteAppInstall("com.example.scout", "7.0.0"))
	rr = callHandler(t, s.handleSaveDependencyBinding(), http.MethodPut, "/catalog/dependency-bindings"+q,
		DependencyBindingRequest{Level: "app", AppID: "com.example.scout", Key: "search", ProvidedType: testSearchType, ProfileID: "search"}, nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	// A profile created at a version only one app version fits is
	// accepted: the other fits through another version.
	rr = callHandler(t, s.handleSaveDependencyProfile(), http.MethodPut, "/catalog/dependency-profiles/search-2"+q,
		SaveDependencyProfileRequest{ImplementationID: "com.example.search", ImplementationVersion: "1.1.3"}, map[string]string{"profile_id": "search-2"})
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
}

func TestANewVersionIsChosenOnlyOnceItPassedItsChecks(t *testing.T) {
	useVersionedRegistry(t)
	useAppsDir(t)
	succeedingBuilds(t)
	db := newFixtureStore(t)
	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.search", Version: "1.1.3", ClassName: "search.V1",
		ProvidedType: testSearchType, Package: "serp==1.5.3"})
	require.NoError(t, db.SaveDependencyProfile(&store.DependencyProfile{OrgID: testOrgID, ID: "search", DisplayName: "Browser Search",
		ImplementationID: "com.example.search", ImplementationVersion: "1.1.3"}))
	deptest.OrgDefault(t, db, testOrgID, "search", testSearchType, "search")
	installScout(t, db, "6.2.0", "1.7.0")
	// 1.3.0 is stored after the profile was saved.
	newer := dependencies.Implementation{ID: "com.example.search", Version: "1.3.0", DisplayName: "search", ClassName: "search.V3",
		ProvidedType: testSearchType, Package: "serp==1.7.0"}
	row, err := newer.Record(dependencies.SourceBuiltin, "", "")
	require.NoError(t, err)
	row.AddedAt = time.Now().UTC().Add(time.Minute)
	require.NoError(t, db.SaveDependencyImplementation(row))
	s := NewServer(db, nil, nil, nil, nil, ":0")
	spec := &protocol.GuildSpec{ID: "g", Name: "G", Agents: []protocol.AgentSpec{versionedAgent("g#a", scoutLock(t, "6.2.0", "1.7.0"))}}

	result, err := s.evaluateRequirements(spec, nil, testOrgID, effectContext{})
	require.NoError(t, err)
	require.False(t, result.Ready, "a version that hasn't passed its checks was chosen")

	// The leader checks it: the fit check and the credential check pass.
	s.checkPendingVersions(context.Background(), testOrgID)
	checks, err := db.ListDependencyVersionChecks(testOrgID)
	require.NoError(t, err)
	require.Len(t, checks, 1)
	require.Equal(t, store.VersionCheckPassed, checks[0].State, checks[0].Problem)
	result, err = s.evaluateRequirements(spec, nil, testOrgID, effectContext{})
	require.NoError(t, err)
	require.True(t, result.Ready, "%+v", result.Requirements)

	// A follower doesn't run them.
	s.WithLeadership(followerLeadership{})
	require.NoError(t, db.SaveDependencyVersionCheck(&store.DependencyVersionCheck{OrgID: testOrgID, ProfileID: "search",
		ImplementationID: "com.example.search", ImplementationVersion: "1.3.0", State: store.VersionCheckPending}))
	s.startVersionChecks(testOrgID)
	checks, err = db.ListDependencyVersionChecks(testOrgID)
	require.NoError(t, err)
	require.Equal(t, store.VersionCheckPending, checks[0].State)
}

// followerLeadership is a replica that doesn't lead.
type followerLeadership struct{}

func (followerLeadership) IsLeader() bool                       { return false }
func (followerLeadership) LeaderAddress() (string, bool, error) { return "", false, nil }

func TestEffectsAreEvaluatedWithTheChosenVersionsDefaults(t *testing.T) {
	useVersionedRegistry(t)
	useAppsDir(t)
	t.Setenv("FORGE_IDENTITY_MODE", "local")
	db := newFixtureStore(t)
	// The saved version keeps the browser headless by default; 1.2.0 shows
	// it. The window effect is the newest's: it applies when headless is
	// false.
	deptest.Implementation(t, db, dependencies.Implementation{ID: testBrowserImpl, Version: "1.0.0", ClassName: testBrowserClass,
		ProvidedType: testSearchType, Package: "browser-search==1.0.0", PropertiesSchema: headlessSchema(true), Effects: testBrowserEffects})
	deptest.Implementation(t, db, dependencies.Implementation{ID: testBrowserImpl, Version: "1.2.0", ClassName: testBrowserClass,
		ProvidedType: testSearchType, Package: "browser-search==1.2.0", PropertiesSchema: headlessSchema(false), Effects: testBrowserEffects})
	deptest.Profile(t, db, testOrgID, "browser", testBrowserImpl, nil, nil)
	deptest.OrgDefault(t, db, testOrgID, "search", "", "browser")
	srv := NewServer(db, nil, nil, nil, nil, ":0").WithBuiltInNode(true)
	launch := func(serpVersion string) []LaunchRequirement {
		sum := writeAppLock(t, "com.example.scout", serpVersion, "locks/searcher.txt", "browser-search=="+serpVersion+" --hash=sha256:aaaa\n")
		lock := &protocol.AgentLock{App: "com.example.scout", Version: serpVersion, File: "locks/searcher.txt", SHA256: sum}
		spec := &protocol.GuildSpec{ID: "g", Name: "G", Agents: []protocol.AgentSpec{versionedAgent("g#a", lock)}}
		response, err := srv.evaluateRequirements(spec, nil, testOrgID, effectContext{ownerID: "user-a"})
		require.NoError(t, err)
		return effectRows(response.Requirements)
	}
	for _, row := range launch("1.0.0") {
		require.NotEqual(t, registry.EffectOpensWindow, row.Effect.ID, "the saved version's default keeps the browser headless")
	}
	findEffect(t, launch("1.2.0"), testBrowserImpl, registry.EffectOpensWindow)
}

func TestHostedFitCheckRunsOnAFollower(t *testing.T) {
	useVersionedRegistry(t)
	useAppsDir(t)
	succeedingBuilds(t)
	db := newFixtureStore(t)
	versionedSearch(t, db)
	installScout(t, db, "6.1.0", "1.5.3")
	installScout(t, db, "7.0.0", "2.0.0")
	// A follower answers a profile move itself, reading the shared apps
	// folder; a launch goes to the leader.
	s := NewServer(db, nil, nil, nil, nil, ":0").WithLeadership(followerLeadership{})
	q := "?organization_id=" + testOrgID
	rr := callHandler(t, s.handleUpdateProfileImplementation(), http.MethodPut, "/catalog/dependency-profiles/search/implementation"+q,
		UpdateProfileImplementationRequest{Version: "1.3.0"}, map[string]string{"profile_id": "search"})
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "com.example.scout 7.0.0")
	require.False(t, isLeaderRoute(httptest.NewRequest(http.MethodPut, "/catalog/dependency-profiles/search/implementation", nil)))
	require.True(t, isLeaderRoute(httptest.NewRequest(http.MethodPost, "/catalog/blueprints/bp/guilds", nil)))
	require.True(t, isLeaderRoute(httptest.NewRequest(http.MethodPost, "/catalog/blueprints/bp/guilds/preflight", nil)))
	// The start reads the plan from the memory of the node that made it.
	require.True(t, isLeaderRoute(httptest.NewRequest(http.MethodPost, "/api/guilds/g/upgrade/plan", nil)))
	require.True(t, isLeaderRoute(httptest.NewRequest(http.MethodPost, "/rustic/api/guilds/g/upgrade/plan", nil)))
}
