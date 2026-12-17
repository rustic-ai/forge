package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/dependencies/deptest"
	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

const testSearchType = "test.SearchTool"

// testSearcherClass is the class useNeedsRegistry defines.
const testSearcherClass = "test.Searcher"

func callHandler(t *testing.T, handler http.HandlerFunc, method, target string, body interface{}, pathValues map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		data, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(data)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, target, reader)
	req.Header.Set("Content-Type", "application/json")
	for key, value := range pathValues {
		req.SetPathValue(key, value)
	}
	rr := httptest.NewRecorder()
	handler(rr, req)
	return rr
}

func TestDependencyProfilesAndBindingsAPI(t *testing.T) {
	db := newFixtureStore(t)
	deptest.Implementation(t, db, dependencies.Implementation{
		ID: "com.example.search", ClassName: "search.Resolver", ProvidedType: testSearchType, Package: "search-resolver==1.0.0",
		PropertiesSchema: map[string]interface{}{
			"type": "object", "required": []interface{}{"endpoint"},
			"properties": map[string]interface{}{"endpoint": map[string]interface{}{"type": "string"}},
		},
		Presets: []dependencies.Preset{{ID: "search", DisplayName: "Search", Properties: map[string]interface{}{"endpoint": "http://search.test"}}},
	})
	s := NewServer(db, nil, nil, nil, nil, ":0")
	q := "?organization_id=" + testOrgID

	// A profile from a preset takes the preset's properties.
	rr := callHandler(t, s.handleSaveDependencyProfile(), http.MethodPut, "/catalog/dependency-profiles/search"+q,
		SaveDependencyProfileRequest{ImplementationID: "com.example.search", Preset: "search"}, map[string]string{"profile_id": "search"})
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	saved := decodeJSON[DependencyProfileResponse](t, rr)
	require.Equal(t, "http://search.test", saved.Properties["endpoint"])
	require.Equal(t, "1.0.0", saved.ImplementationVersion)

	// Properties that don't fit the implementation's schema are refused.
	rr = callHandler(t, s.handleSaveDependencyProfile(), http.MethodPut, "/catalog/dependency-profiles/bad"+q,
		SaveDependencyProfileRequest{ImplementationID: "com.example.search", Properties: map[string]interface{}{"endpoint": 3}}, map[string]string{"profile_id": "bad"})
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())

	// A binding of the wrong type is refused; the right one is stored.
	rr = callHandler(t, s.handleSaveDependencyBinding(), http.MethodPut, "/catalog/dependency-bindings"+q,
		DependencyBindingRequest{Level: "org", Key: "search", ProvidedType: "test.Other", ProfileID: "search"}, nil)
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	appBinding := DependencyBindingRequest{Level: "app", AppID: "com.example.app", Key: "search", ProvidedType: testSearchType, ProfileID: "search"}
	// An app the organization didn't install can't be bound.
	rr = callHandler(t, s.handleSaveDependencyBinding(), http.MethodPut, "/catalog/dependency-bindings"+q, appBinding, nil)
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	require.NoError(t, db.CreateAppInstall(&store.AppInstall{AppID: "com.example.app", Version: "1.0.0", OrgID: testOrgID, BlueprintID: "bp"}))
	rr = callHandler(t, s.handleSaveDependencyBinding(), http.MethodPut, "/catalog/dependency-bindings"+q, appBinding, nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	bindings := decodeJSON[[]DependencyBindingResponse](t, callHandler(t, s.handleListDependencyBindings(), http.MethodGet, "/catalog/dependency-bindings"+q, nil, nil))
	require.Len(t, bindings, 1)
	require.Equal(t, "com.example.app", bindings[0].AppID)

	// The usage endpoint lists the bindings that name a profile.
	usage := decodeJSON[DependencyProfileUsageResponse](t, callHandler(t, s.handleDependencyProfileUsage(), http.MethodGet,
		"/catalog/dependency-profiles/search/usage"+q, nil, map[string]string{"profile_id": "search"}))
	require.Len(t, usage.Bindings, 1)
	require.Empty(t, usage.Chats)

	// A profile can't change the type its bindings name.
	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.other", ClassName: "other.Resolver", ProvidedType: "test.Other"})
	rr = callHandler(t, s.handleSaveDependencyProfile(), http.MethodPut, "/catalog/dependency-profiles/search"+q,
		SaveDependencyProfileRequest{ImplementationID: "com.example.other"}, map[string]string{"profile_id": "search"})
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())

	// Deleting a bound profile without rebind_to deletes its bindings.
	rr = callHandler(t, s.handleDeleteDependencyProfile(), http.MethodDelete, "/catalog/dependency-profiles/search"+q, nil, map[string]string{"profile_id": "search"})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	remaining, err := db.ListDependencyBindings(testOrgID)
	require.NoError(t, err)
	require.Empty(t, remaining)

	// Another organization sees none of it.
	other := decodeJSON[[]DependencyProfileResponse](t, callHandler(t, s.handleListDependencyProfiles(), http.MethodGet, "/catalog/dependency-profiles?organization_id=org-other", nil, nil))
	require.Empty(t, other)
}

func TestDependencyAdminKeepsOrganizationsApart(t *testing.T) {
	db := newFixtureStore(t)
	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.search", ClassName: "search.Resolver", ProvidedType: testSearchType})
	require.NoError(t, db.SaveDependencyImplementation(&store.DependencyImplementation{
		OrgID: "org-other", ID: "ai.example.private", Version: "1.0.0", ClassName: "private.Resolver", ProvidedType: testSearchType,
	}))
	require.NoError(t, db.CreateAppInstall(&store.AppInstall{AppID: "com.example.theirs", Version: "1.0.0", OrgID: "org-other", BlueprintID: "bp"}))
	s := NewServer(db, nil, nil, nil, nil, ":0")
	q := "?organization_id=" + testOrgID

	// The front end's organization wins; naming another is refused.
	req := httptest.NewRequest(http.MethodGet, "/catalog/dependency-profiles?organization_id=org-other", nil)
	req.Header.Set("X-Forge-Effective-Org", testOrgID)
	rr := httptest.NewRecorder()
	s.handleListDependencyProfiles()(rr, req)
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())

	// Each organization sees the built-ins and its own implementations.
	mine := decodeJSON[[]DependencyImplementationResponse](t, callHandler(t, s.handleListDependencyImplementations(), http.MethodGet, "/catalog/dependency-implementations"+q, nil, nil))
	require.Len(t, mine, 1)
	require.True(t, mine[0].BuiltIn)
	theirs := decodeJSON[[]DependencyImplementationResponse](t, callHandler(t, s.handleListDependencyImplementations(), http.MethodGet, "/catalog/dependency-implementations?organization_id=org-other", nil, nil))
	require.Len(t, theirs, 2)

	// Another organization's implementation can't back a profile here.
	rr = callHandler(t, s.handleSaveDependencyProfile(), http.MethodPut, "/catalog/dependency-profiles/p"+q,
		SaveDependencyProfileRequest{ImplementationID: "ai.example.private"}, map[string]string{"profile_id": "p"})
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "no implementation ai.example.private is stored")

	// Nor can an app another organization installed be bound here.
	rr = callHandler(t, s.handleSaveDependencyProfile(), http.MethodPut, "/catalog/dependency-profiles/p"+q,
		SaveDependencyProfileRequest{ImplementationID: "com.example.search"}, map[string]string{"profile_id": "p"})
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	rr = callHandler(t, s.handleSaveDependencyBinding(), http.MethodPut, "/catalog/dependency-bindings"+q,
		DependencyBindingRequest{Level: "app", AppID: "com.example.theirs", Key: "search", ProvidedType: testSearchType, ProfileID: "p"}, nil)
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())

	// A profile a chat uses can't be deleted; the chat is named.
	guildID := "g-uses"
	require.NoError(t, db.CreateGuild(&store.GuildModel{ID: guildID, Name: "Uses", OrganizationID: testOrgID, CreatedBy: "u"}))
	require.NoError(t, db.CreateGuild(&store.GuildModel{ID: "g-other", Name: "Other", OrganizationID: "org-other", CreatedBy: "u",
		Properties: store.JSONB{"dependency_selections": map[string]interface{}{"f": map[string]interface{}{"profiles": map[string]interface{}{"p": true}}}}}))
	require.NoError(t, db.CreateAgent(&store.AgentModel{ID: "a", GuildID: &guildID, Name: "Agent", ClassName: "c", DependencyProfiles: store.JSONBStringList{"p"}}))
	rr = callHandler(t, s.handleDeleteDependencyProfile(), http.MethodDelete, "/catalog/dependency-profiles/p"+q, nil, map[string]string{"profile_id": "p"})
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	usage := decodeJSON[DependencyProfileUsageResponse](t, rr)
	require.Equal(t, []store.ProfileUse{{GuildID: guildID, GuildName: "Uses", AgentNames: []string{"Agent"}}}, usage.Chats)
}

// approvedAgentAccess is the access an install review approved for
// test.apps.Agent.
const approvedAgentAccess = `[{"class_name":"test.apps.Agent","source":"app","runtime":"uvx","package":"agent-1","network":["api.example.com"],"filesystem":[]}]`

// overrideAs saves an agent override as a front end does for an
// organization's user (or, with orgID empty, as the host's own tools do).
func overrideAs(t *testing.T, s *Server, orgID string, body AgentOverrideRequest) *httptest.ResponseRecorder {
	t.Helper()
	data, err := json.Marshal(body)
	require.NoError(t, err)
	target := "/catalog/agent-overrides"
	if orgID == "" {
		target += "?organization_id=" + testOrgID
	}
	req := httptest.NewRequest(http.MethodPut, target, bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	if orgID != "" {
		req.Header.Set("X-Forge-Effective-Org", orgID)
		req.Header.Set("X-Forge-Effective-User", "user-of-"+orgID)
	}
	rr := httptest.NewRecorder()
	s.handleSaveAgentOverride()(rr, req)
	return rr
}

func TestAgentOverridesNeedTheRightAuthority(t *testing.T) {
	db := newFixtureStore(t)
	require.NoError(t, db.CreateAppInstall(&store.AppInstall{AppID: "com.example.mine", Version: "1.0.0", OrgID: testOrgID, BlueprintID: "bp",
		ApprovedAccess: store.RawJSON(approvedAgentAccess)}))
	require.NoError(t, db.CreateAppInstall(&store.AppInstall{AppID: "com.example.theirs", Version: "1.0.0", OrgID: "org-other", BlueprintID: "bp2"}))
	s := NewServer(db, nil, nil, nil, nil, ":0")
	entry := map[string]interface{}{"class_name": "test.apps.Agent", "runtime": "uvx", "package": "agent-1"}

	// An organization's user can't override every app...
	rr := overrideAs(t, s, testOrgID, AgentOverrideRequest{Entry: entry})
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	// ...nor an app it didn't install...
	rr = overrideAs(t, s, testOrgID, AgentOverrideRequest{AppID: "com.example.theirs", Entry: entry})
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	// ...but may override its own app's agent within the access it approved
	// (here narrowing its network), and save it again.
	for i := 0; i < 2; i++ {
		rr = overrideAs(t, s, testOrgID, AgentOverrideRequest{AppID: "com.example.mine", Entry: entry})
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	}
	rows, err := db.ListAgentOverrides(testOrgID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, testOrgID, rows[0].OrgID)
	others, err := db.ListAgentOverrides("org-other")
	require.NoError(t, err)
	require.Empty(t, others)

	// Widening the access (another package, another host, another runtime)
	// needs a host administrator.
	for _, wider := range []map[string]interface{}{
		{"class_name": "test.apps.Agent", "runtime": "uvx", "package": "agent-2"},
		{"class_name": "test.apps.Agent", "runtime": "uvx", "package": "agent-1", "network": []interface{}{"evil.example.com"}},
		{"class_name": "test.apps.Agent", "runtime": "docker", "image": "evil:latest"},
		{"class_name": "test.apps.Agent", "runtime": "uvx", "package": "agent-1", "with_dependencies": []interface{}{"extra==1.0"}},
	} {
		rr = overrideAs(t, s, testOrgID, AgentOverrideRequest{AppID: "com.example.mine", Entry: wider})
		require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
		require.Contains(t, rr.Body.String(), "only a host administrator")
	}
	rr = overrideAs(t, s, "", AgentOverrideRequest{AppID: "com.example.mine", Entry: map[string]interface{}{"class_name": "test.apps.Agent", "runtime": "uvx", "package": "agent-2"}})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	// A host administrator may save a global override, again and again.
	for i := 0; i < 2; i++ {
		rr = overrideAs(t, s, "", AgentOverrideRequest{Entry: entry})
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	}
}

func TestAppOverridesApplyToTheirOrganizationsChatsOnly(t *testing.T) {
	db := newFixtureStore(t)
	t.Setenv(registry.OverridesEnv, filepath.Join(t.TempDir(), "agent-overrides.yaml"))
	const appID, orgB = "com.example.shared", "org-b"
	require.NoError(t, db.CreateAppInstall(&store.AppInstall{AppID: appID, Version: "1.0.0", OrgID: testOrgID, BlueprintID: "bp-a",
		ApprovedAccess: store.RawJSON(approvedAgentAccess)}))
	require.NoError(t, db.CreateAppOrgBlueprint(&store.AppOrgBlueprint{AppID: appID, Version: "1.0.0", OrgID: orgB, BlueprintID: "bp-b",
		ApprovedAccess: store.RawJSON(approvedAgentAccess)}))
	s := NewServer(db, nil, nil, nil, nil, ":0")

	// Organization B, which the app is shared with, overrides its class...
	rr := overrideAs(t, s, orgB, AgentOverrideRequest{AppID: appID, Entry: map[string]interface{}{
		"class_name": "test.apps.Agent", "runtime": "uvx", "package": "agent-1", "network": []interface{}{},
	}})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	// ...and so may the installing organization, for its own chats.
	rr = overrideAs(t, s, testOrgID, AgentOverrideRequest{AppID: appID, Entry: map[string]interface{}{
		"class_name": "test.apps.Agent", "runtime": "uvx", "package": "agent-1", "network": []interface{}{"api.example.com"},
	}})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	reg, err := registry.Load(os.Getenv("FORGE_AGENT_REGISTRY"), nil)
	require.NoError(t, err)
	forB, err := reg.LookupFor("test.apps.Agent", &protocol.AppRef{ID: appID, Version: "1.0.0", Org: orgB})
	require.NoError(t, err)
	require.Equal(t, "app", forB.Override)
	require.Empty(t, forB.Network)
	forA, err := reg.LookupFor("test.apps.Agent", &protocol.AppRef{ID: appID, Version: "1.0.0", Org: testOrgID})
	require.NoError(t, err)
	require.Equal(t, []string{"api.example.com"}, forA.Network, "organization B's override changed organization A's chats")

	// Once A's own override is gone, its chats don't fall back to B's.
	req := httptest.NewRequest(http.MethodDelete, "/catalog/agent-overrides?app_id="+appID+"&class_name=test.apps.Agent", nil)
	req.Header.Set("X-Forge-Effective-Org", testOrgID)
	del := httptest.NewRecorder()
	s.handleDeleteAgentOverride()(del, req)
	require.Equal(t, http.StatusNoContent, del.Code, del.Body.String())
	reg, err = registry.Load(os.Getenv("FORGE_AGENT_REGISTRY"), nil)
	require.NoError(t, err)
	_, err = reg.LookupFor("test.apps.Agent", &protocol.AppRef{ID: appID, Version: "1.0.0", Org: testOrgID})
	require.Error(t, err, "organization A's chat ran organization B's override")
}

func TestOutsideLocalIdentityModeRequestsNeedEffectiveHeaders(t *testing.T) {
	t.Setenv("FORGE_IDENTITY_MODE", "external")
	db := newFixtureStore(t)
	s := NewServer(db, nil, nil, nil, nil, ":0")
	rr := callHandler(t, s.handleListDependencyBindings(), http.MethodGet, "/catalog/dependency-bindings?organization_id="+testOrgID, nil, nil)
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	rr = overrideAs(t, s, "", AgentOverrideRequest{Entry: map[string]interface{}{"class_name": "test.apps.Agent", "runtime": "uvx", "package": "a"}})
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	// With them, an organization's request goes through, but it is no host
	// administrator.
	rr = overrideAs(t, s, testOrgID, AgentOverrideRequest{Entry: map[string]interface{}{"class_name": "test.apps.Agent", "runtime": "uvx", "package": "a"}})
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "host administrator")
	req := httptest.NewRequest(http.MethodGet, "/catalog/dependency-bindings", nil)
	req.Header.Set("X-Forge-Effective-Org", testOrgID)
	ok := httptest.NewRecorder()
	s.handleListDependencyBindings()(ok, req)
	require.Equal(t, http.StatusOK, ok.Code, ok.Body.String())

	// The app store routes follow the same rule: no header, or a header
	// for another organization than the one named, is refused.
	rr = callHandler(t, s.handleListStoreDependencies(), http.MethodGet, "/app-stores/dependencies?organization_id=org-b", nil, nil)
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	req = httptest.NewRequest(http.MethodGet, "/app-stores/apps?organization_id=org-b", nil)
	req.Header.Set("X-Forge-Effective-Org", testOrgID)
	other := httptest.NewRecorder()
	s.handleListStoreApps()(other, req)
	require.Equal(t, http.StatusForbidden, other.Code, other.Body.String())
}

// useNeedsRegistry gives guild creation a test.Searcher, which needs a
// guild-scoped search tool and an agent-scoped one. The host registry holds
// platform classes only, so it comes as an agent override.
func useNeedsRegistry(t *testing.T) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent-overrides.yaml")
	require.NoError(t, registry.WriteOverrides(path, registry.Overrides{Global: []registry.AgentRegistryEntry{{
		ID: "Searcher", ClassName: "test.Searcher", Runtime: registry.RuntimeUVX, Package: "test-searcher",
		Needs: []registry.Need{{Key: "search", Type: testSearchType, Scopes: []string{"guild", "agent"}}},
	}}}))
	t.Setenv(registry.OverridesEnv, path)
}

func TestPreflightReportsUnboundNeedsAsDependencyRequirements(t *testing.T) {
	useNeedsRegistry(t)
	db := newFixtureStore(t)
	s := NewServer(db, nil, nil, nil, nil, ":0")
	spec := &protocol.GuildSpec{ID: "g", Name: "G", Agents: []protocol.AgentSpec{
		{ID: "g#a", Name: "A", ClassName: testSearcherClass},
		{ID: "g#b", Name: "B", ClassName: testSearcherClass},
	}}

	blocked, err := s.evaluateRequirements(spec, nil, testOrgID, effectContext{})
	require.NoError(t, err)
	require.False(t, blocked.Ready)
	require.Len(t, blocked.Requirements, 1, "a need shared by two agents is one requirement")
	need := blocked.Requirements[0]
	require.Equal(t, "dependency", need.Kind)
	require.Equal(t, "missing", need.Status)
	require.NotNil(t, need.Dependency)
	require.Equal(t, "search", need.Dependency.Key)
	require.Equal(t, testSearchType, need.Dependency.ProvidedType)
	require.True(t, need.Dependency.Shared)
	require.Equal(t, []string{"g#a", "g#b"}, need.Dependency.AgentIDs)
	require.Equal(t, "bind_dependency", need.Action.Kind)
	require.Empty(t, blocked.Profiles)

	deptest.Bound(t, db, testOrgID, "search", testSearchType, "search.Resolver", nil)
	ready, err := s.evaluateRequirements(spec, nil, testOrgID, effectContext{})
	require.NoError(t, err)
	require.True(t, ready.Ready, "%+v", ready.Requirements)
	// The organization's default binds both agents' need: the profile is
	// listed once, so a host can prepare what it runs on.
	require.Equal(t, []string{"search"}, ready.Profiles)
}

func TestEnsureAgentPinsToTheAppAndBindsNeeds(t *testing.T) {
	useNeedsRegistry(t)
	ts, db := newManagerTestServer(t)
	const guildID = "g-added"
	app := &protocol.AppRef{ID: "com.example.search", Version: "1.0.0"}
	resp := jsonRequest(t, http.MethodPost, ts.URL+"/manager/guilds/ensure",
		EnsureGuildRequest{GuildSpec: &protocol.GuildSpec{ID: guildID, Name: "G", Description: "d"}, OrganizationID: testOrgID, CreatedBy: "user-1"}, nil)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	model, err := db.GetGuild(guildID)
	require.NoError(t, err)
	if model.Properties == nil {
		model.Properties = store.JSONB{}
	}
	model.Properties[guild.AppRecordKey] = map[string]interface{}{"id": app.ID, "version": app.Version}
	require.NoError(t, db.UpdateGuild(model))

	agent := protocol.AgentSpec{ID: guildID + "#s", Name: "S", Description: "d", ClassName: testSearcherClass}

	// The app doesn't define the class.
	status, _ := ensureAgent(t, ts, guildID, agent)
	require.Equal(t, http.StatusUnprocessableEntity, status)

	require.NoError(t, db.ReplaceAppAgentEntries(app.ID, app.Version, []store.AppAgentEntry{{
		AppID: app.ID, Version: app.Version, ClassName: testSearcherClass, Entry: store.RawJSON(`{}`), Catalog: store.RawJSON(`{}`),
	}}))
	// Defined, but its need has no binding.
	status, _ = ensureAgent(t, ts, guildID, agent)
	require.Equal(t, http.StatusUnprocessableEntity, status)

	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.search", ClassName: "search.Resolver", ProvidedType: testSearchType, Package: "search-resolver==1.0.0"})
	deptest.Profile(t, db, testOrgID, "search", "com.example.search", map[string]interface{}{"endpoint": "x"}, nil)
	deptest.AppBinding(t, db, testOrgID, app.ID, "search", testSearchType, "search")
	status, _ = ensureAgent(t, ts, guildID, agent)
	require.Equal(t, http.StatusCreated, status)

	stored, err := db.GetAgent(guildID, agent.ID)
	require.NoError(t, err)
	added := store.ToAgentSpec(stored)
	require.Equal(t, "search.Resolver", added.DependencyMap["search"].ClassName)
	require.Equal(t, app.ID, added.App().ID)
	require.Contains(t, added.ForgeExtraDeps, "search-resolver==1.0.0")

	// A profile chosen at launch keeps its spec in the agent's
	// dependency_map; the same spec not chosen at launch is dropped, and the
	// key bound as the app's binding says. (A class whose need is only
	// agent-scoped, so a launch choice may bind it.)
	const agentSearcher = "test.AgentSearcher"
	path := filepath.Join(t.TempDir(), "agent-overrides.yaml")
	require.NoError(t, registry.WriteOverrides(path, registry.Overrides{Global: []registry.AgentRegistryEntry{{
		ID: "AgentSearcher", ClassName: agentSearcher, Runtime: registry.RuntimeUVX, Package: "test-searcher",
		Needs: []registry.Need{{Key: "search", Type: testSearchType, Scopes: []string{"agent"}}},
	}}}))
	t.Setenv(registry.OverridesEnv, path)
	require.NoError(t, db.ReplaceAppAgentEntries(app.ID, app.Version, []store.AppAgentEntry{
		{AppID: app.ID, Version: app.Version, ClassName: testSearcherClass, Entry: store.RawJSON(`{}`), Catalog: store.RawJSON(`{}`)},
		{AppID: app.ID, Version: app.Version, ClassName: agentSearcher, Entry: store.RawJSON(`{}`), Catalog: store.RawJSON(`{}`)},
	}))
	deptest.Profile(t, db, testOrgID, "search-y", "com.example.search", map[string]interface{}{"endpoint": "y"}, nil)
	chosenSpec := protocol.DependencySpec{ClassName: "search.Resolver", Properties: map[string]interface{}{"endpoint": "y"}}
	ensure := func(id string, profiles []string) EnsureAgentResponse {
		spec := agent
		spec.ClassName = agentSearcher
		spec.ID = guildID + "#" + id
		spec.DependencyMap = map[string]protocol.DependencySpec{"search": chosenSpec}
		resp := jsonRequest(t, http.MethodPost, ts.URL+"/manager/guilds/"+guildID+"/agents/ensure",
			EnsureAgentRequest{Version: "1", AgentSpec: &spec, DependencyProfiles: profiles}, nil)
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusCreated {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("ensure %s: %d %s", id, resp.StatusCode, body)
		}
		var payload EnsureAgentResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&payload))
		return payload
	}
	chosen := ensure("chosen", []string{"search-y"})
	require.Equal(t, "y", chosen.AgentSpec.DependencyMap["search"].Properties["endpoint"])
	notChosen := ensure("not-chosen", nil)
	require.Equal(t, "x", notChosen.AgentSpec.DependencyMap["search"].Properties["endpoint"])
}

func TestRequirementsErrorsCausedByTheSpecAre422(t *testing.T) {
	rr := httptest.NewRecorder()
	replyRequirementsError(rr, fmt.Errorf("bind: %w", dependencies.SpecErrorf("dependency cycle: a -> b -> a")))
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code)
	require.Contains(t, rr.Body.String(), "dependency cycle")
	rr = httptest.NewRecorder()
	replyRequirementsError(rr, errors.New("database is locked"))
	require.Equal(t, http.StatusInternalServerError, rr.Code)
}

func TestProfileRefusesAnEmptyResolverKeyProperty(t *testing.T) {
	db := newFixtureStore(t)
	deptest.Implementation(t, db, dependencies.Implementation{
		ID: "com.example.store", ClassName: "store.Resolver", ProvidedType: "t.Store",
		Needs: []dependencies.ImplementationNeed{{KeyFromProperty: "helper_key", Type: "t.Helper"}},
	})
	s := NewServer(db, nil, nil, nil, nil, ":0")
	q := "?organization_id=" + testOrgID
	save := func(value string) *httptest.ResponseRecorder {
		return callHandler(t, s.handleSaveDependencyProfile(), http.MethodPut, "/catalog/dependency-profiles/store"+q,
			SaveDependencyProfileRequest{ImplementationID: "com.example.store", Properties: map[string]interface{}{"helper_key": value}},
			map[string]string{"profile_id": "store"})
	}
	rr := save("")
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	rr = save("helper")
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	// Emptying the property later is refused too: every launch would fail.
	rr = save(" ")
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
}

func TestProfileLeavingTheResolverKeyPropertyUnsetUsesTheSchemaDefault(t *testing.T) {
	db := newFixtureStore(t)
	deptest.Implementation(t, db, dependencies.Implementation{
		ID: "com.example.store", ClassName: "store.Resolver", ProvidedType: "t.Store",
		PropertiesSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"helper_key": map[string]interface{}{"type": "string", "default": "helper"},
			},
		},
		Needs: []dependencies.ImplementationNeed{{KeyFromProperty: "helper_key", Type: "t.Helper"}},
	})
	s := NewServer(db, nil, nil, nil, nil, ":0")
	q := "?organization_id=" + testOrgID
	rr := callHandler(t, s.handleSaveDependencyProfile(), http.MethodPut, "/catalog/dependency-profiles/store"+q,
		SaveDependencyProfileRequest{ImplementationID: "com.example.store", Properties: map[string]interface{}{}},
		map[string]string{"profile_id": "store"})
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())

	catalog, err := dependencies.LoadCatalog(db, testOrgID)
	require.NoError(t, err)
	needs, err := catalog.Profiles["store"].ResolvedNeeds()
	require.NoError(t, err)
	require.Equal(t, []dependencies.ImplementationNeed{{Key: "helper", Type: "t.Helper"}}, needs)
}

func TestAChoiceForThisLaunchMeetsAnUnboundNeed(t *testing.T) {
	useNeedsRegistry(t)
	db := newFixtureStore(t)
	s := NewServer(db, nil, nil, nil, nil, ":0")
	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.search", ClassName: "search.Resolver", ProvidedType: testSearchType})
	deptest.Profile(t, db, testOrgID, "search", "com.example.search", nil, nil)
	spec := &protocol.GuildSpec{ID: "g", Name: "G", Agents: []protocol.AgentSpec{
		{ID: "g#a", Name: "A", ClassName: testSearcherClass},
		{ID: "g#b", Name: "B", ClassName: testSearcherClass},
	}}
	blocked, err := s.evaluateRequirements(spec, nil, testOrgID, effectContext{})
	require.NoError(t, err)
	require.False(t, blocked.Ready)

	// Someone who may not set a default chooses the profile for this launch:
	// it serves the need both agents share, and nothing is saved.
	choices := []guild.DependencyChoice{{Key: "search", ProvidedType: testSearchType, ProfileID: "search"}}
	require.NoError(t, setDependencyChoices(spec, choices, newProfileSource(db, testOrgID)))
	ready, err := s.evaluateRequirements(spec, nil, testOrgID, effectContext{})
	require.NoError(t, err)
	require.True(t, ready.Ready, "%+v", ready.Requirements)
	require.Equal(t, []string{"search"}, ready.Profiles)
	bindings, err := db.ListDependencyBindings(testOrgID)
	require.NoError(t, err)
	require.Empty(t, bindings)
	require.NotEqual(t, blocked.Fingerprint, ready.Fingerprint)

	// A choice of a profile that doesn't exist or provides another type is
	// refused.
	require.Error(t, setDependencyChoices(spec, []guild.DependencyChoice{{Key: "search", ProvidedType: testSearchType, ProfileID: "nope"}}, newProfileSource(db, testOrgID)))
	require.Error(t, setDependencyChoices(spec, []guild.DependencyChoice{{Key: "search", ProvidedType: "other.Type", ProfileID: "search"}}, newProfileSource(db, testOrgID)))
}
