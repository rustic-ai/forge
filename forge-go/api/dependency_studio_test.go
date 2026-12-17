package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/dependencies/deptest"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/oauth"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// profileState is what a profile delete may change: the profiles and the
// bindings, as stored.
func profileState(t *testing.T, db store.Store) ([]string, []store.DependencyBinding) {
	t.Helper()
	profiles, err := db.ListDependencyProfiles(testOrgID)
	require.NoError(t, err)
	ids := make([]string, 0, len(profiles))
	for _, profile := range profiles {
		ids = append(ids, profile.ID)
	}
	bindings, err := db.ListDependencyBindings(testOrgID)
	require.NoError(t, err)
	for i := range bindings {
		bindings[i].UpdatedAt = bindings[i].UpdatedAt.UTC().Truncate(0)
	}
	return ids, bindings
}

func TestDeleteDependencyProfileRebindsAtomically(t *testing.T) {
	db := newFixtureStore(t)
	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.search", ClassName: "search.Resolver", ProvidedType: testSearchType})
	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.other", ClassName: "other.Resolver", ProvidedType: "test.Other"})
	for _, id := range []string{"old", "new", "used"} {
		deptest.Profile(t, db, testOrgID, id, "com.example.search", nil, nil)
	}
	deptest.Profile(t, db, testOrgID, "wrong", "com.example.other", nil, nil)
	require.NoError(t, db.CreateAppInstall(&store.AppInstall{AppID: "com.example.app", Version: "1.0.0", OrgID: testOrgID, BlueprintID: "bp"}))
	deptest.OrgDefault(t, db, testOrgID, "search", testSearchType, "old")
	deptest.AppBinding(t, db, testOrgID, "com.example.app", "search", testSearchType, "old")
	deptest.AppBinding(t, db, testOrgID, "com.example.app", "other_search", "", "used")

	// A chat whose agent was launched with "used", and one whose
	// configuration offers "new".
	guildID := "g-uses"
	require.NoError(t, db.CreateGuild(&store.GuildModel{ID: guildID, Name: "Uses", OrganizationID: testOrgID, CreatedBy: "u"}))
	require.NoError(t, db.CreateAgent(&store.AgentModel{ID: "a", GuildID: &guildID, Name: "Agent", ClassName: "c", DependencyProfiles: store.JSONBStringList{"used"}}))
	require.NoError(t, db.CreateGuild(&store.GuildModel{ID: "g-offers", Name: "Offers", OrganizationID: testOrgID, CreatedBy: "u",
		Properties: store.JSONB{"dependency_selections": map[string]interface{}{"f": map[string]interface{}{"profiles": map[string]interface{}{"new": true}}}}}))
	s := NewServer(db, nil, nil, nil, nil, ":0")
	q := "?organization_id=" + testOrgID

	// The list counts each profile's chats and bindings.
	listed := decodeJSON[[]DependencyProfileListItem](t, callHandler(t, s.handleListDependencyProfiles(), http.MethodGet, "/catalog/dependency-profiles"+q, nil, nil))
	counts := map[string][2]int{}
	for _, item := range listed {
		counts[item.ID] = [2]int{item.ChatCount, item.BindingCount}
	}
	require.Equal(t, map[string][2]int{"old": {0, 2}, "new": {1, 0}, "used": {1, 1}, "wrong": {0, 0}}, counts)

	del := func(profileID, rebindTo string) int {
		target := "/catalog/dependency-profiles/" + profileID + q
		if rebindTo != "" {
			target += "&rebind_to=" + rebindTo
		}
		rr := callHandler(t, s.handleDeleteDependencyProfile(), http.MethodDelete, target, nil, map[string]string{"profile_id": profileID})
		return rr.Code
	}
	beforeProfiles, beforeBindings := profileState(t, db)

	// Refusals change nothing: a profile of another type, one that doesn't
	// exist, the profile itself, and a profile a chat uses.
	require.Equal(t, http.StatusUnprocessableEntity, del("old", "wrong"))
	require.Equal(t, http.StatusUnprocessableEntity, del("old", "missing"))
	require.Equal(t, http.StatusUnprocessableEntity, del("old", "old"))
	rr := callHandler(t, s.handleDeleteDependencyProfile(), http.MethodDelete, "/catalog/dependency-profiles/used"+q+"&rebind_to=new", nil, map[string]string{"profile_id": "used"})
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	refused := decodeJSON[DependencyProfileUsageResponse](t, rr)
	require.Equal(t, []store.ProfileUse{{GuildID: guildID, GuildName: "Uses", AgentNames: []string{"Agent"}}}, refused.Chats)
	require.Len(t, refused.Bindings, 1)
	require.Contains(t, refused.Detail, `used by chat "Uses"`)
	require.Equal(t, http.StatusConflict, del("used", ""))
	afterProfiles, afterBindings := profileState(t, db)
	require.Equal(t, beforeProfiles, afterProfiles)
	require.Equal(t, beforeBindings, afterBindings)

	// The store refuses a profile a chat uses inside its transaction too.
	_, err := db.DeleteDependencyProfileRebinding(testOrgID, "used", "")
	require.ErrorIs(t, err, store.ErrProfileInUse)
	afterProfiles, afterBindings = profileState(t, db)
	require.Equal(t, beforeProfiles, afterProfiles)
	require.Equal(t, beforeBindings, afterBindings)

	// Rebinding moves every binding of the profile, then deletes it.
	require.Equal(t, http.StatusOK, del("old", "new"))
	profiles, bindings := profileState(t, db)
	require.Equal(t, []string{"new", "used", "wrong"}, profiles)
	require.Len(t, bindings, 3)
	for _, binding := range bindings {
		if binding.Key == "search" {
			require.Equal(t, "new", binding.ProfileID, "%+v", binding)
		}
	}
	require.Equal(t, http.StatusNotFound, del("old", ""))
}

// useVectorRegistry gives guild creation a test.VectorUser, whose
// vectorstore need is of type test.Vector.
func useVectorRegistry(t *testing.T) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent-overrides.yaml")
	require.NoError(t, registry.WriteOverrides(path, registry.Overrides{Global: []registry.AgentRegistryEntry{{
		ID: "VectorUser", ClassName: "test.VectorUser", Runtime: registry.RuntimeUVX, Package: "test-vector-user",
		Needs: []registry.Need{{Key: "vectorstore", Type: "test.Vector", Scopes: []string{"agent"}}},
	}}}))
	t.Setenv(registry.OverridesEnv, path)
}

func TestProfileUpdateChecksTheResolverNeedsStillBind(t *testing.T) {
	useVectorRegistry(t)
	db := newFixtureStore(t)
	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.vector", ClassName: "vector.Resolver", ProvidedType: "test.Vector"})
	// Version 2 of the resolver injects an embeddings dependency of its own.
	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.vector", Version: "2.0.0", ClassName: "vector.Resolver", ProvidedType: "test.Vector",
		Needs: []dependencies.ImplementationNeed{{Key: "embeddings", Type: "test.Embeddings"}}})
	deptest.Profile(t, db, testOrgID, "vectors", "com.example.vector", nil, nil)
	deptest.OrgDefault(t, db, testOrgID, "vectorstore", "test.Vector", "vectors")
	bp, err := db.CreateBlueprint(&store.Blueprint{Name: "Vectors", Exposure: store.ExposurePublic, AuthorID: "u", Spec: store.JSONB{
		"agents": []interface{}{map[string]interface{}{"id": "v", "name": "Vector", "class_name": "test.VectorUser"}},
	}})
	require.NoError(t, err)
	require.NoError(t, db.CreateAppInstall(&store.AppInstall{AppID: "com.example.vectors", Version: "1.0.0", OrgID: testOrgID, BlueprintID: bp.ID}))
	s := NewServer(db, nil, nil, nil, nil, ":0")
	q := "?organization_id=" + testOrgID
	update := func() *httpResponse {
		rr := callHandler(t, s.handleUpdateProfileImplementation(), http.MethodPut, "/catalog/dependency-profiles/vectors/implementation"+q,
			UpdateProfileImplementationRequest{Version: "2.0.0"}, map[string]string{"profile_id": "vectors"})
		return &httpResponse{code: rr.Code, body: rr.Body.String()}
	}

	// The package is the same, but the new version's need has no binding for
	// the app that uses the profile.
	resp := update()
	require.Equal(t, http.StatusConflict, resp.code, resp.body)
	require.Contains(t, resp.body, "com.example.vectors 1.0.0: embeddings (test.Embeddings)")
	row, err := db.GetDependencyProfile(testOrgID, "vectors")
	require.NoError(t, err)
	require.Equal(t, "1.0.0", row.ImplementationVersion)

	// Once it binds, the update goes through.
	deptest.Bound(t, db, testOrgID, "embeddings", "test.Embeddings", "embeddings.Resolver", nil)
	resp = update()
	require.Equal(t, http.StatusOK, resp.code, resp.body)
}

type httpResponse struct {
	code int
	body string
}

func TestListAppsReportsEachVersionsNeeds(t *testing.T) {
	useVectorRegistry(t)
	db := newFixtureStore(t)
	bp, err := db.CreateBlueprint(&store.Blueprint{Name: "Research", Exposure: store.ExposurePublic, AuthorID: "u", Spec: store.JSONB{
		"agents": []interface{}{
			map[string]interface{}{"id": "r", "name": "Researcher", "class_name": "test.apps.Researcher"},
			map[string]interface{}{"id": "w", "name": "Writer", "class_name": "test.apps.Researcher"},
		},
	}})
	require.NoError(t, err)
	require.NoError(t, db.CreateAppInstall(&store.AppInstall{
		AppID: "com.example.research", Version: "1.0.0", OrgID: testOrgID, BlueprintID: bp.ID,
		Manifest: store.JSONB{"agent_needs": map[string]interface{}{
			"Writer": []interface{}{map[string]interface{}{"key": "search", "type": testSearchType, "scopes": []interface{}{"agent"}}},
		}},
	}))
	require.NoError(t, db.ReplaceAppAgentEntries("com.example.research", "1.0.0", []store.AppAgentEntry{{
		AppID: "com.example.research", Version: "1.0.0", ClassName: "test.apps.Researcher",
		Entry: store.RawJSON(`{"ClassName":"test.apps.Researcher","Runtime":"uvx","Needs":[` +
			`{"key":"llm","type":"test.LLM","scopes":["agent"],"capabilities":["tools"]},` +
			`{"key":"filesystem","type":"test.FS","scopes":["guild"]}]}`),
	}}))
	s := NewServer(db, nil, nil, nil, nil, ":0")
	installed := decodeJSON[[]AppInstallResponse](t, callHandler(t, s.handleListApps(), http.MethodGet, "/catalog/apps?organization_id="+testOrgID, nil, nil))
	require.Len(t, installed, 1)
	require.Equal(t, []registry.NeedUse{
		{Key: "filesystem", Type: "test.FS", Capabilities: []string{}, Scopes: []string{"guild"}, Shared: true, AgentNames: []string{"Researcher", "Writer"}},
		{Key: "llm", Type: "test.LLM", Capabilities: []string{"tools"}, Scopes: []string{"agent"}, AgentNames: []string{"Researcher", "Writer"}},
		{Key: "search", Type: testSearchType, Capabilities: []string{}, Scopes: []string{"agent"}, AgentNames: []string{"Writer"}},
	}, installed[0].Needs)
}

func TestListAgentOverridesForOneApp(t *testing.T) {
	db := newFixtureStore(t)
	bp, err := db.CreateBlueprint(&store.Blueprint{Name: "Mine", Exposure: store.ExposurePublic, AuthorID: "u", Spec: store.JSONB{
		"agents": []interface{}{map[string]interface{}{"name": "A", "class_name": "test.apps.Used"}},
	}})
	require.NoError(t, err)
	require.NoError(t, db.CreateAppInstall(&store.AppInstall{AppID: "com.example.mine", Version: "1.0.0", OrgID: testOrgID, BlueprintID: bp.ID}))
	for _, row := range []store.AgentOverride{
		{AppID: "", ClassName: "test.apps.Used", Entry: store.RawJSON(`{"class_name":"test.apps.Used"}`)},
		{AppID: "", ClassName: "test.apps.Unused", Entry: store.RawJSON(`{"class_name":"test.apps.Unused"}`)},
		{OrgID: testOrgID, AppID: "com.example.mine", ClassName: "test.apps.Used", Entry: store.RawJSON(`{"class_name":"test.apps.Used"}`)},
		{OrgID: testOrgID, AppID: "com.example.other", ClassName: "test.apps.Used", Entry: store.RawJSON(`{"class_name":"test.apps.Used"}`)},
	} {
		row := row
		require.NoError(t, db.SaveAgentOverride(&row))
	}
	s := NewServer(db, nil, nil, nil, nil, ":0")
	q := "?organization_id=" + testOrgID

	all := decodeJSON[[]AgentOverrideResponse](t, callHandler(t, s.handleListAgentOverrides(), http.MethodGet, "/catalog/agent-overrides"+q, nil, nil))
	require.Len(t, all, 4)

	// The app's own override, and the global override of a class it uses.
	mine := decodeJSON[[]AgentOverrideResponse](t, callHandler(t, s.handleListAgentOverrides(), http.MethodGet, "/catalog/agent-overrides"+q+"&app_id=com.example.mine", nil, nil))
	require.Len(t, mine, 2)
	got := map[string]bool{}
	for _, override := range mine {
		require.Equal(t, "test.apps.Used", override.ClassName)
		got[override.AppID] = override.Global
	}
	require.Equal(t, map[string]bool{"": true, "com.example.mine": false}, got)

	// An app the organization didn't install is refused.
	rr := callHandler(t, s.handleListAgentOverrides(), http.MethodGet, "/catalog/agent-overrides"+q+"&app_id=com.example.other", nil, nil)
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
}

// toolUserApp installs an app whose test.ToolUser needs an LLM that can use
// tools, bound by default to profile "llm" of an implementation that can
// use tools and see images.
func toolUserApp(t *testing.T) (store.Store, *Server) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent-overrides.yaml")
	require.NoError(t, registry.WriteOverrides(path, registry.Overrides{Global: []registry.AgentRegistryEntry{{
		ID: "ToolUser", ClassName: "test.ToolUser", Runtime: registry.RuntimeUVX, Package: "test-tool-user",
		Needs: []registry.Need{{Key: "llm", Type: "test.LLM", Scopes: []string{"agent"}, Capabilities: []string{"tools"}}},
	}}}))
	t.Setenv(registry.OverridesEnv, path)
	db := newFixtureStore(t)
	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.llm", ClassName: "llm.Resolver", ProvidedType: "test.LLM",
		Capabilities: []string{"tools", "vision"},
		Presets:      []dependencies.Preset{{ID: "audio", DisplayName: "Audio", Capabilities: []string{"audio"}}}})
	deptest.Profile(t, db, testOrgID, "llm", "com.example.llm", nil, nil)
	deptest.OrgDefault(t, db, testOrgID, "llm", "test.LLM", "llm")
	bp, err := db.CreateBlueprint(&store.Blueprint{Name: "Tools", Exposure: store.ExposurePublic, AuthorID: "u", Spec: store.JSONB{
		"agents": []interface{}{map[string]interface{}{"id": "t", "name": "Tooler", "class_name": "test.ToolUser"}},
	}})
	require.NoError(t, err)
	require.NoError(t, db.CreateAppInstall(&store.AppInstall{AppID: "com.example.tools", Version: "1.0.0", OrgID: testOrgID, BlueprintID: bp.ID}))
	return db, NewServer(db, nil, nil, nil, nil, ":0")
}

func TestProfileCapabilitiesMustBeTheImplementations(t *testing.T) {
	_, s := toolUserApp(t)
	q := "?organization_id=" + testOrgID
	save := func(id string, req SaveDependencyProfileRequest) *httptest.ResponseRecorder {
		return callHandler(t, s.handleSaveDependencyProfile(), http.MethodPut, "/catalog/dependency-profiles/"+id+q, req, map[string]string{"profile_id": id})
	}
	// A capability neither the implementation nor any of its presets has is
	// refused; one a preset has is allowed, with or without the preset: one
	// rule for saves, version moves and defaults (profile-schema.md).
	rr := save("claims", SaveDependencyProfileRequest{ImplementationID: "com.example.llm", Capabilities: []string{"tools", "speech"}})
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "speech")
	rr = save("claims", SaveDependencyProfileRequest{ImplementationID: "com.example.llm", Capabilities: []string{"tools", "audio"}})
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	// The preset's own capabilities are allowed with it; a narrower list too.
	rr = save("audio", SaveDependencyProfileRequest{ImplementationID: "com.example.llm", Preset: "audio", Capabilities: []string{"audio", "vision"}})
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	rr = save("narrow", SaveDependencyProfileRequest{ImplementationID: "com.example.llm", Capabilities: []string{"VISION"}})
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())

	// Dropping a capability a bound need wants leaves the need unbound: 409,
	// and the profile is unchanged.
	rr = save("llm", SaveDependencyProfileRequest{ImplementationID: "com.example.llm", Capabilities: []string{"vision"}})
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "com.example.tools 1.0.0: llm (test.LLM)")
	rr = save("llm", SaveDependencyProfileRequest{ImplementationID: "com.example.llm", Capabilities: []string{"tools"}})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
}

func TestBindingSaveRefusesLeavingANeedUnbound(t *testing.T) {
	db, s := toolUserApp(t)
	q := "?organization_id=" + testOrgID
	rr := callHandler(t, s.handleSaveDependencyProfile(), http.MethodPut, "/catalog/dependency-profiles/viewer"+q,
		SaveDependencyProfileRequest{ImplementationID: "com.example.llm", Capabilities: []string{"vision"}}, map[string]string{"profile_id": "viewer"})
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	bind := func(profileID string) *httptest.ResponseRecorder {
		return callHandler(t, s.handleSaveDependencyBinding(), http.MethodPut, "/catalog/dependency-bindings"+q,
			DependencyBindingRequest{Level: "org", Key: "llm", ProvidedType: "test.LLM", ProfileID: profileID}, nil)
	}
	// The org default moves to a profile that can't use tools: the app's
	// need would be left unbound.
	rr = bind("viewer")
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "llm (test.LLM)")
	bindings, err := db.ListDependencyBindings(testOrgID)
	require.NoError(t, err)
	require.Len(t, bindings, 1)
	require.Equal(t, "llm", bindings[0].ProfileID)

	// Saving the org default (no app id) again, and changing it, replaces
	// the row.
	rr = callHandler(t, s.handleSaveDependencyProfile(), http.MethodPut, "/catalog/dependency-profiles/other"+q,
		SaveDependencyProfileRequest{ImplementationID: "com.example.llm"}, map[string]string{"profile_id": "other"})
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	for _, profileID := range []string{"llm", "other", "other"} {
		rr = bind(profileID)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	}
	bindings, err = db.ListDependencyBindings(testOrgID)
	require.NoError(t, err)
	require.Len(t, bindings, 1)
	require.Equal(t, "other", bindings[0].ProfileID)
}

func TestImplementationUpdateActivatesOAuthBeforeSaving(t *testing.T) {
	db := newFixtureStore(t)
	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.mail", ClassName: "mail.Resolver", ProvidedType: "test.Mail"})
	// Version 2 needs an OAuth provider the host doesn't configure.
	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.mail", Version: "2.0.0", ClassName: "mail.Resolver", ProvidedType: "test.Mail",
		Requirements: protocol.CredentialRequirements{OAuth: []protocol.OAuthNeed{{Provider: "unknown-provider", Env: "MAIL_TOKEN", Scopes: []string{"mail.read"}}}}})
	deptest.Profile(t, db, testOrgID, "mail", "com.example.mail", nil, nil)
	s := NewServer(db, nil, nil, nil, nil, ":0")
	s.oauthManager = oauth.NewManager(&oauth.ProvidersConfig{})
	rr := callHandler(t, s.handleUpdateProfileImplementation(), http.MethodPut, "/catalog/dependency-profiles/mail/implementation?organization_id="+testOrgID,
		UpdateProfileImplementationRequest{Version: "2.0.0"}, map[string]string{"profile_id": "mail"})
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "unknown-provider")
	row, err := db.GetDependencyProfile(testOrgID, "mail")
	require.NoError(t, err)
	require.Equal(t, "1.0.0", row.ImplementationVersion, "a version the provider catalog refuses was stored")
}

// A resolver's own need is asked for once its profile is bound: binding a
// router whose resolver needs a model isn't refused for the model it needs
// next, while one that breaks a need already served still is.
func TestBindingSaveAllowsTheNeedsOfAResolverItBringsIn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent-overrides.yaml")
	require.NoError(t, registry.WriteOverrides(path, registry.Overrides{Global: []registry.AgentRegistryEntry{{
		ID: "Sorter", ClassName: "test.Sorter", Runtime: registry.RuntimeUVX, Package: "test-sorter",
		Needs: []registry.Need{{Key: "router", Type: "test.Router", Scopes: []string{"agent"}}},
	}}}))
	t.Setenv(registry.OverridesEnv, path)
	db := newFixtureStore(t)
	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.router", ClassName: "router.Resolver", ProvidedType: "test.Router",
		Needs: []dependencies.ImplementationNeed{{Key: "router_llm", Type: "test.LLM"}}})
	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.llm", ClassName: "llm.Resolver", ProvidedType: "test.LLM"})
	deptest.Profile(t, db, testOrgID, "router", "com.example.router", nil, nil)
	deptest.Profile(t, db, testOrgID, "llm", "com.example.llm", nil, nil)
	bp, err := db.CreateBlueprint(&store.Blueprint{Name: "Sorted", Exposure: store.ExposurePublic, AuthorID: "u", Spec: store.JSONB{
		"agents": []interface{}{map[string]interface{}{"id": "s", "name": "Request Sorter", "class_name": "test.Sorter"}},
	}})
	require.NoError(t, err)
	require.NoError(t, db.CreateAppInstall(&store.AppInstall{AppID: "com.example.sorted", Version: "1.0.0", OrgID: testOrgID, BlueprintID: bp.ID}))
	s := NewServer(db, nil, nil, nil, nil, ":0")
	q := "?organization_id=" + testOrgID
	bind := func(key, providedType, profileID string) *httptest.ResponseRecorder {
		return callHandler(t, s.handleSaveDependencyBinding(), http.MethodPut, "/catalog/dependency-bindings"+q,
			DependencyBindingRequest{Level: "app", AppID: "com.example.sorted", Key: key, ProvidedType: providedType, ProfileID: profileID}, nil)
	}

	// The router binds, though nothing binds its model yet; the model is the
	// app's next unbound need.
	rr := bind("router", "test.Router", "router")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	rr = bind("router_llm", "test.LLM", "llm")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	// Moving the bound key to another router whose model nothing binds
	// would break an app that worked: refused.
	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.other-router", ClassName: "other.Resolver", ProvidedType: "test.Router",
		Needs: []dependencies.ImplementationNeed{{Key: "other_llm", Type: "test.LLM"}}})
	deptest.Profile(t, db, testOrgID, "other-router", "com.example.other-router", nil, nil)
	rr = bind("router", "test.Router", "other-router")
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "other_llm (test.LLM)")

	// A router already serving the app that moves to a version needing a
	// key nothing binds would break it: still refused.
	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.router", Version: "2.0.0", ClassName: "router.Resolver",
		ProvidedType: "test.Router", Needs: []dependencies.ImplementationNeed{{Key: "router_llm", Type: "test.LLM"}, {Key: "router_cache", Type: "test.Cache"}}})
	rr = callHandler(t, s.handleUpdateProfileImplementation(), http.MethodPut, "/catalog/dependency-profiles/router/implementation"+q,
		UpdateProfileImplementationRequest{Version: "2.0.0"}, map[string]string{"profile_id": "router"})
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "router_cache (test.Cache)")
}

func TestTypeDefaultsThroughTheBindingsAPI(t *testing.T) {
	db, s := toolUserApp(t)
	q := "?organization_id=" + testOrgID
	put := func(req DependencyBindingRequest) *httptest.ResponseRecorder {
		return callHandler(t, s.handleSaveDependencyBinding(), http.MethodPut, "/catalog/dependency-bindings"+q, req, nil)
	}
	del := func(query string) *httptest.ResponseRecorder {
		return callHandler(t, s.handleDeleteDependencyBinding(), http.MethodDelete, "/catalog/dependency-bindings"+q+query, nil, nil)
	}
	// A type default names no key but a type; a key default names its key.
	require.Equal(t, http.StatusUnprocessableEntity, put(DependencyBindingRequest{Level: "org", Match: "type", Key: "llm", ProvidedType: "test.LLM", ProfileID: "llm"}).Code)
	require.Equal(t, http.StatusUnprocessableEntity, put(DependencyBindingRequest{Level: "org", Match: "type", ProfileID: "llm"}).Code)
	require.Equal(t, http.StatusUnprocessableEntity, put(DependencyBindingRequest{Level: "org", Match: "key", ProvidedType: "test.LLM", ProfileID: "llm"}).Code)
	rr := put(DependencyBindingRequest{Level: "org", Match: "type", ProvidedType: "test.LLM", ProfileID: "llm"})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	saved := decodeJSON[DependencyBindingResponse](t, rr)
	require.Equal(t, "type", saved.Match)

	// With the type default in place, the key default can go: the need still
	// resolves.
	rr = del("&level=org&key=llm&provided_type=test.LLM")
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	// The type default can't: nothing else would bind the app's need.
	rr = del("&level=org&match=type&provided_type=test.LLM")
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "leaves needs without a binding")
	bindings, err := db.ListDependencyBindings(testOrgID)
	require.NoError(t, err)
	require.Len(t, bindings, 1)
	require.Empty(t, bindings[0].Key)

	// Nor can the profile it names be removed.
	rr = callHandler(t, s.handleDeleteDependencyProfile(), http.MethodDelete, "/catalog/dependency-profiles/llm"+q, nil, map[string]string{"profile_id": "llm"})
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "leaves needs without a binding")
}

func TestDependencyDefaultsWriteNeedsTheManagePermission(t *testing.T) {
	_, s := toolUserApp(t)
	t.Setenv("FORGE_IDENTITY_MODE", "header")
	member := func(method, target string, body interface{}) *httptest.ResponseRecorder {
		var reader *bytes.Reader
		data, _ := json.Marshal(body)
		reader = bytes.NewReader(data)
		req := httptest.NewRequest(method, target, reader)
		req.Header.Set(effectiveUserHeader, "user-1")
		req.Header.Set(effectiveOrgHeader, testOrgID)
		rr := httptest.NewRecorder()
		switch method {
		case http.MethodPut:
			s.handleSaveDependencyBinding()(rr, req)
		default:
			s.handleDeleteDependencyBinding()(rr, req)
		}
		return rr
	}
	rr := member(http.MethodPut, "/catalog/dependency-bindings", DependencyBindingRequest{Level: "org", Match: "type", ProvidedType: "test.LLM", ProfileID: "llm"})
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), string(PermissionOrgDependenciesManage))
	rr = member(http.MethodDelete, "/catalog/dependency-bindings?level=org&key=llm&provided_type=test.LLM", nil)
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
}

func TestChangingOrRemovingAProfileNeedsTheManagePermission(t *testing.T) {
	db, s := toolUserApp(t)
	t.Setenv("FORGE_IDENTITY_MODE", "header")
	as := func(handler http.HandlerFunc, method, target string, body interface{}, path map[string]string) *httptest.ResponseRecorder {
		data, _ := json.Marshal(body)
		req := httptest.NewRequest(method, target, bytes.NewReader(data))
		for key, value := range path {
			req.SetPathValue(key, value)
		}
		req.Header.Set(effectiveUserHeader, "user-1")
		req.Header.Set(effectiveOrgHeader, testOrgID)
		rr := httptest.NewRecorder()
		handler(rr, req)
		return rr
	}
	existing, err := db.GetDependencyProfile(testOrgID, "llm")
	require.NoError(t, err)

	// A member may set up a new profile, as a launch's requirements step
	// does, but not change or remove one.
	rr := as(s.handleSaveDependencyProfile(), http.MethodPut, "/catalog/dependency-profiles/llm2", SaveDependencyProfileRequest{
		ImplementationID: existing.ImplementationID, DisplayName: "Another"}, map[string]string{"profile_id": "llm2"})
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	rr = as(s.handleSaveDependencyProfile(), http.MethodPut, "/catalog/dependency-profiles/llm", SaveDependencyProfileRequest{
		ImplementationID: existing.ImplementationID, DisplayName: "Renamed"}, map[string]string{"profile_id": "llm"})
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	rr = as(s.handleDeleteDependencyProfile(), http.MethodDelete, "/catalog/dependency-profiles/llm2", nil, map[string]string{"profile_id": "llm2"})
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	rr = as(s.handleUpdateProfileImplementation(), http.MethodPost, "/catalog/dependency-profiles/llm/implementation", UpdateProfileImplementationRequest{Version: "1.0.0"}, map[string]string{"profile_id": "llm"})
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
}

func TestADependencyWriteCheckedAgainstOlderSettingsIsRefused(t *testing.T) {
	db, s := toolUserApp(t)
	version, err := db.DependencyWriteVersion(testOrgID)
	require.NoError(t, err)
	commit, err := db.LockDependencyWrites(testOrgID, version)
	require.NoError(t, err)
	require.NoError(t, commit())
	// A write that read the version before that one committed is refused.
	_, err = db.LockDependencyWrites(testOrgID, version)
	require.ErrorIs(t, err, store.ErrDependencyWriteConflict)
	next, err := db.DependencyWriteVersion(testOrgID)
	require.NoError(t, err)
	require.Equal(t, version+1, next)

	write := &dependencyWrite{s: s, orgID: testOrgID, version: version}
	rr := httptest.NewRecorder()
	require.False(t, write.lock(rr))
	require.Equal(t, http.StatusConflict, rr.Code)
	require.Contains(t, rr.Body.String(), "changed while this change was checked")
}

func TestDependencyDefaultsListsSystemDefaultsAndUnboundNeeds(t *testing.T) {
	db, s := toolUserApp(t)
	q := "?organization_id=" + testOrgID
	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.search", ClassName: "search.Resolver", ProvidedType: testSearchType,
		Presets: []dependencies.Preset{{ID: "search", DisplayName: "Search", Default: true}}})
	rr := callHandler(t, s.handleDeleteDependencyBinding(), http.MethodDelete, "/catalog/dependency-bindings"+q+"&level=org&key=llm&provided_type=test.LLM", nil, nil)
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())

	answer := decodeJSON[DependencyDefaultsResponse](t, callHandler(t, s.handleListDependencyDefaults(), http.MethodGet, "/catalog/dependency-defaults"+q, nil, nil))
	require.Len(t, answer.System, 1)
	require.Equal(t, testSearchType, answer.System[0].ProvidedType)
	require.Equal(t, dependencies.SystemSourceImplementation, answer.System[0].Source)
	require.Equal(t, "Search", answer.System[0].ProfileName)
	require.False(t, answer.System[0].Stored, "the first launch that uses it stores it")
	require.Empty(t, answer.Unbound)
	require.Len(t, answer.Apps, 1)
	require.Equal(t, "com.example.tools", answer.Apps[0].AppID)
	require.Equal(t, []NeedResolution{{Key: "llm", ProvidedType: "test.LLM", AgentNames: []string{"Tooler"}, Via: []string{},
		AgentIDs: []string{"t"}, AgentDefaultIDs: []string{"t"},
		ProfileID: "llm", ProfileName: "llm", Level: "org", Match: "key"}}, answer.Apps[0].Needs)
}

func TestALaunchFieldsDefaultIsWhatTheLaunchBinds(t *testing.T) {
	db, s := toolUserApp(t)
	// The organization's only LLM default is a type default to a profile
	// without tools, which the agent's need asks for.
	require.NoError(t, db.DeleteDependencyBinding(testOrgID, store.BindingLevelOrg, "", "", "llm", "test.LLM"))
	rr := callHandler(t, s.handleSaveDependencyProfile(), http.MethodPut, "/catalog/dependency-profiles/viewer?organization_id="+testOrgID,
		SaveDependencyProfileRequest{ImplementationID: "com.example.llm", Capabilities: []string{"vision"}}, map[string]string{"profile_id": "viewer"})
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	require.NoError(t, db.SaveDependencyBinding(&store.DependencyBinding{OrgID: testOrgID, Level: store.BindingLevelOrg, Type: "test.LLM", ProfileID: "viewer"}))
	field := func(filters map[string]interface{}) map[string]interface{} {
		return map[string]interface{}{"type": "string", "title": "Model", dependencyAnnotationKey: map[string]interface{}{
			"selection": "single", "required_type": "test.LLM", "filters": filters,
			"target": map[string]interface{}{"kind": "agent_dependency", "agent_id": "t", "dependency_key": "llm"},
		}}
	}
	bp, err := db.CreateBlueprint(&store.Blueprint{Name: "Form", Exposure: store.ExposurePublic, AuthorID: "u", Spec: store.JSONB{
		"agents": []interface{}{map[string]interface{}{"id": "t", "name": "Tooler", "class_name": "test.ToolUser"}},
		"configuration_schema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{
			"model": field(map[string]interface{}{}),
		}},
	}})
	require.NoError(t, err)
	require.NoError(t, db.CreateAppInstall(&store.AppInstall{AppID: "com.example.form", Version: "1.0.0", OrgID: testOrgID, BlueprintID: bp.ID}))
	annotation := func() map[string]interface{} {
		details := blueprintDetails(s, bp, testOrgID, "")
		properties := details.Spec["configuration_schema"].(map[string]interface{})["properties"].(map[string]interface{})
		return properties["model"].(map[string]interface{})[dependencyAnnotationKey].(map[string]interface{})
	}
	// The need alone would take viewer; the launch passes it over, as it
	// lacks tools, so the field shows no default.
	_, hasDefault := annotation()[defaultProfileKey]
	require.False(t, hasDefault, "%v", annotation())

	// With a key default that fits, the field shows what the launch binds.
	require.NoError(t, db.SaveDependencyBinding(&store.DependencyBinding{OrgID: testOrgID, Level: store.BindingLevelOrg, Key: "llm", Type: "test.LLM", ProfileID: "llm"}))
	require.Equal(t, "llm", annotation()[defaultProfileKey])
	require.Equal(t, map[string]interface{}{"level": "org", "match": "key"}, annotation()[defaultSourceKey])
}
