package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/dependencies/deptest"
	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

const councilApp = "com.example.council"

// councilFixture installs an app whose chairman and two members each need
// an agent-scoped test.LLM under llm, one member without an explicit id, and
// a guild-scoped search everyone shares; three LLM profiles exist, and the
// organization's key default for llm is "gpt".
func councilFixture(t *testing.T) (store.Store, *Server, *store.Blueprint) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent-overrides.yaml")
	require.NoError(t, registry.WriteOverrides(path, registry.Overrides{Global: []registry.AgentRegistryEntry{{
		ID: "Member", ClassName: "test.Member", Runtime: registry.RuntimeUVX, Package: "test-member",
		Needs: []registry.Need{
			{Key: "llm", Type: "test.LLM", Scopes: []string{"agent"}},
			{Key: "search", Type: testSearchType, Scopes: []string{"guild"}},
		},
	}}}))
	t.Setenv(registry.OverridesEnv, path)
	db := newFixtureStore(t)
	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.llm", ClassName: "llm.Resolver", ProvidedType: "test.LLM"})
	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.search", ClassName: "search.Resolver", ProvidedType: testSearchType})
	for _, id := range []string{"gpt", "claude", "gemini"} {
		deptest.Profile(t, db, testOrgID, id, "com.example.llm", nil, nil)
	}
	deptest.Profile(t, db, testOrgID, "search", "com.example.search", nil, nil)
	deptest.OrgDefault(t, db, testOrgID, "llm", "test.LLM", "gpt")
	deptest.OrgDefault(t, db, testOrgID, "search", testSearchType, "search")
	field := func(agentID string) map[string]interface{} {
		return map[string]interface{}{"type": "string", "title": agentID, dependencyAnnotationKey: map[string]interface{}{
			"selection": "single", "required_type": "test.LLM",
			"target": map[string]interface{}{"kind": "agent_dependency", "agent_id": agentID, "dependency_key": "llm"},
		}}
	}
	bp, err := db.CreateBlueprint(&store.Blueprint{Name: "Council", Exposure: store.ExposurePublic, AuthorID: "u", Spec: store.JSONB{
		"agents": []interface{}{
			map[string]interface{}{"id": "chairman", "name": "Chair", "class_name": "test.Member"},
			// A name the launch fills in, as Council's members have.
			map[string]interface{}{"id": "member_1", "name": "{{member_1_name}}", "class_name": "test.Member"},
			map[string]interface{}{"name": "Unnamed", "class_name": "test.Member"},
		},
		"configuration": map[string]interface{}{"member_1_name": "Member 1"},
		"configuration_schema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{
			"chair_model": field("chairman"),
			"models": map[string]interface{}{"type": "string", "title": "All", dependencyAnnotationKey: map[string]interface{}{
				"selection": "single", "required_type": "test.LLM",
				"target": map[string]interface{}{"kind": "agent_dependency", "agent_ids": []interface{}{"chairman", "member_1"}, "dependency_key": "llm"},
			}},
		}},
	}})
	require.NoError(t, err)
	require.NoError(t, db.CreateAppInstall(&store.AppInstall{AppID: councilApp, Version: "1.0.0", OrgID: testOrgID, BlueprintID: bp.ID}))
	return db, NewServer(db, nil, nil, nil, nil, ":0"), bp
}

func bindAgent(t *testing.T, s *Server, agentID, key, providedType, profileID string) *httptest.ResponseRecorder {
	return callHandler(t, s.handleSaveDependencyBinding(), http.MethodPut, "/catalog/dependency-bindings?organization_id="+testOrgID,
		DependencyBindingRequest{Level: "app", AppID: councilApp, Match: "agent", AgentID: agentID, Key: key, ProvidedType: providedType, ProfileID: profileID}, nil)
}

func TestAgentDefaultsThroughTheBindingsAPI(t *testing.T) {
	db, s, _ := councilFixture(t)
	rr := bindAgent(t, s, "chairman", "llm", "test.LLM", "claude")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	saved := decodeJSON[DependencyBindingResponse](t, rr)
	require.Equal(t, "agent", saved.Match)
	require.Equal(t, "chairman", saved.AgentID)

	// Listed only for a client that asks: an older Studio would show it as
	// the app's key default.
	listed := func(query string) int {
		rows := decodeJSON[[]DependencyBindingResponse](t, callHandler(t, s.handleListDependencyBindings(), http.MethodGet,
			"/catalog/dependency-bindings?organization_id="+testOrgID+query, nil, nil))
		count := 0
		for _, row := range rows {
			if row.AgentID != "" {
				count++
			}
		}
		return count
	}
	require.Equal(t, 0, listed(""))
	require.Equal(t, 1, listed("&agent_defaults=true"))

	// Refused: an agent without an explicit id, an id the app lacks, a need
	// the agent doesn't have, a shared need (naming who shares it), and an
	// agent_id on another match.
	for _, tc := range []struct{ agent, key, typ, want string }{
		{"agent-2", "llm", "test.LLM", "no agent with the id"},
		{"nobody", "llm", "test.LLM", "no agent with the id"},
		{"chairman", "memory", "test.LLM", "has no need memory"},
		{"chairman", "search", testSearchType, "is shared by Chair, Member 1, Unnamed"},
	} {
		rr = bindAgent(t, s, tc.agent, tc.key, tc.typ, map[string]string{"test.LLM": "gemini", testSearchType: "search"}[tc.typ])
		require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
		require.Contains(t, rr.Body.String(), tc.want)
	}
	rr = callHandler(t, s.handleSaveDependencyBinding(), http.MethodPut, "/catalog/dependency-bindings?organization_id="+testOrgID,
		DependencyBindingRequest{Level: "org", Match: "key", AgentID: "chairman", Key: "llm", ProvidedType: "test.LLM", ProfileID: "gpt"}, nil)
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())

	// The admin answer has a row per agent for the need they now resolve
	// differently, and offers agent defaults only for explicit ids.
	answer := decodeJSON[DependencyDefaultsResponse](t, callHandler(t, s.handleListDependencyDefaults(), http.MethodGet, "/catalog/dependency-defaults?organization_id="+testOrgID, nil, nil))
	require.Len(t, answer.Apps, 1)
	rows := map[string]NeedResolution{}
	for _, need := range answer.Apps[0].Needs {
		if need.Key == "llm" {
			require.Len(t, need.AgentIDs, 1, "%+v", need)
			rows[need.AgentIDs[0]] = need
		} else {
			require.True(t, need.Shared)
			require.Empty(t, need.AgentDefaultIDs)
		}
	}
	require.Equal(t, "claude", rows["chairman"].ProfileID)
	require.Equal(t, "agent", rows["chairman"].Match)
	require.Equal(t, []string{"chairman"}, rows["chairman"].AgentDefaultIDs)
	require.Equal(t, "gpt", rows["member_1"].ProfileID)
	require.Empty(t, rows["agent-2"].AgentDefaultIDs)
	require.Empty(t, answer.UnusedAgentDefaults)

	// An app update that drops the chairman's id leaves its default unused,
	// saying why.
	next, err := db.CreateBlueprint(&store.Blueprint{Name: "Council", Exposure: store.ExposurePublic, AuthorID: "u", Spec: store.JSONB{
		"agents": []interface{}{
			map[string]interface{}{"name": "Chair", "class_name": "test.Member"},
			map[string]interface{}{"id": "member_1", "name": "Member 1", "class_name": "test.Member"},
		},
	}})
	require.NoError(t, err)
	require.NoError(t, db.CreateAppInstall(&store.AppInstall{AppID: councilApp, Version: "1.1.0", OrgID: testOrgID, BlueprintID: next.ID}))
	require.NoError(t, db.DeleteAppInstall(councilApp, "1.0.0"))
	s = NewServer(db, nil, nil, nil, nil, ":0")
	answer = decodeJSON[DependencyDefaultsResponse](t, callHandler(t, s.handleListDependencyDefaults(), http.MethodGet, "/catalog/dependency-defaults?organization_id="+testOrgID, nil, nil))
	require.Len(t, answer.UnusedAgentDefaults, 1)
	require.Contains(t, answer.UnusedAgentDefaults[0].Reason, `no installed version of the app has an agent with the id "chairman"`)
	// An agent no installed version has has no name to show.
	require.Empty(t, answer.UnusedAgentDefaults[0].AgentName)

	// Deleting names the agent.
	rr = callHandler(t, s.handleDeleteDependencyBinding(), http.MethodDelete,
		"/catalog/dependency-bindings?organization_id="+testOrgID+"&level=app&app_id="+councilApp+"&match=agent&agent_id=chairman&key=llm&provided_type=test.LLM", nil, nil)
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	bindings, err := db.ListDependencyBindings(testOrgID)
	require.NoError(t, err)
	for _, binding := range bindings {
		require.Empty(t, binding.AgentID)
	}
}

// asPerson calls a handler as a member of the organization, in header
// identity mode.
func asPerson(t *testing.T, user string, handler http.HandlerFunc, method, target string, body interface{}) *httptest.ResponseRecorder {
	t.Helper()
	data, _ := json.Marshal(body)
	req := httptest.NewRequest(method, target, bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	if user != "" {
		req.Header.Set(effectiveUserHeader, user)
		req.Header.Set(effectiveOrgHeader, testOrgID)
	}
	rr := httptest.NewRecorder()
	handler(rr, req)
	return rr
}

func TestAMembersOwnDefaultsAreTheirsAlone(t *testing.T) {
	db, s, bp := councilFixture(t)
	t.Setenv("FORGE_IDENTITY_MODE", "header")
	save := func(user string, req PersonalDefaultRequest) *httptest.ResponseRecorder {
		return asPerson(t, user, s.handleSavePersonalDefault, http.MethodPut, "/api/me/dependency-defaults", req)
	}
	// A member without the manage permission saves their own, one per
	// member field and the Chair's.
	for agent, profile := range map[string]string{"chairman": "claude", "member_1": "gemini"} {
		rr := save("ann", PersonalDefaultRequest{AppID: councilApp, Match: "agent", AgentID: agent, Key: "llm", ProvidedType: "test.LLM", ProfileID: profile})
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	}
	rr := save("ann", PersonalDefaultRequest{AppID: councilApp, Match: "type", ProvidedType: "test.LLM", ProfileID: "gemini"})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	// The same refusals as everyone's agent defaults, and an app not
	// installed.
	rr = save("ann", PersonalDefaultRequest{AppID: councilApp, Match: "agent", AgentID: "chairman", Key: "search", ProvidedType: testSearchType, ProfileID: "search"})
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	rr = save("ann", PersonalDefaultRequest{AppID: "com.example.missing", Match: "type", ProvidedType: "test.LLM", ProfileID: "gpt"})
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	// No identity, no defaults.
	rr = save("", PersonalDefaultRequest{AppID: councilApp, Match: "type", ProvidedType: "test.LLM", ProfileID: "gpt"})
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())

	list := func(user string) []PersonalDefaultResponse {
		rr := asPerson(t, user, s.handleListPersonalDefaults, http.MethodGet, "/api/me/dependency-defaults", nil)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		return decodeJSON[[]PersonalDefaultResponse](t, rr)
	}
	mine := list("ann")
	require.Len(t, mine, 3)
	// An agent default names its agent as the blueprint does, filled in
	// as a launch that changes nothing would.
	names := map[string]string{}
	for _, row := range mine {
		names[row.AgentID] = row.AgentName
	}
	require.Equal(t, map[string]string{"chairman": "Chair", "member_1": "Member 1", "": ""}, names)
	require.Empty(t, list("bob"))

	// The integrity check doesn't count them: everyone's llm default can
	// still not be removed, as it serves member_1 for everyone else. (Admin
	// calls here run as the local identity.)
	t.Setenv("FORGE_IDENTITY_MODE", "local")
	rr = callHandler(t, s.handleDeleteDependencyBinding(), http.MethodDelete,
		"/catalog/dependency-bindings?organization_id="+testOrgID+"&level=org&key=llm&provided_type=test.LLM", nil, nil)
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())

	// Ann's form shows her own; Bob's everyone's. The field of two agents
	// she set apart says they differ.
	annotation := func(user, field string) map[string]interface{} {
		details := blueprintDetails(s, bp, testOrgID, user)
		properties := details.Spec["configuration_schema"].(map[string]interface{})["properties"].(map[string]interface{})
		return properties[field].(map[string]interface{})[dependencyAnnotationKey].(map[string]interface{})
	}
	require.Equal(t, "claude", annotation("ann", "chair_model")[defaultProfileKey])
	require.Equal(t, map[string]interface{}{"level": "personal", "match": "agent"}, annotation("ann", "chair_model")[defaultSourceKey])
	require.Equal(t, true, annotation("ann", "models")[defaultDiffersKey])
	_, has := annotation("ann", "models")[defaultProfileKey]
	require.False(t, has)
	require.Equal(t, "gpt", annotation("bob", "chair_model")[defaultProfileKey])
	_, has = annotation("bob", "models")[defaultDiffersKey]
	require.False(t, has)

	// Removing a profile removes the personal defaults naming it and says
	// how many.
	rr = callHandler(t, s.handleDeleteDependencyProfile(), http.MethodDelete, "/catalog/dependency-profiles/gemini?organization_id="+testOrgID, nil, map[string]string{"profile_id": "gemini"})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.EqualValues(t, 2, decodeJSON[DeleteDependencyProfileResponse](t, rr).PersonalDefaultsRemoved)
	t.Setenv("FORGE_IDENTITY_MODE", "header")
	require.Len(t, list("ann"), 1)

	rr = asPerson(t, "ann", s.handleDeletePersonalDefault, http.MethodDelete,
		"/api/me/dependency-defaults?app_id="+councilApp+"&match=agent&agent_id=chairman&key=llm&provided_type=test.LLM", nil)
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	require.Empty(t, list("ann"))
	_ = db
}

func TestALaunchReadsItsLaunchersOwnDefaults(t *testing.T) {
	db, _, bp := councilFixture(t)
	require.NoError(t, db.SavePersonalDefault(&store.DependencyPersonalDefault{OrgID: testOrgID, UserID: "ann", AppID: councilApp,
		AgentID: "chairman", Key: "llm", Type: "test.LLM", ProfileID: "claude"}))
	// A blueprint that names someone's defaults gets the launcher's instead.
	bp.Spec["properties"] = map[string]interface{}{guild.DependencyDefaultsOfProperty: "ann"}
	// The launch fields are the admin answer's concern; this launch changes
	// none.
	delete(bp.Spec, "configuration_schema")
	chair := func(user string) string {
		launch, err := materializeBlueprintLaunch(db, bp, LaunchGuildFromBlueprintRequest{GuildName: "c", UserID: user, OrgID: testOrgID})
		require.NoError(t, err)
		require.Equal(t, user, guild.DependencyDefaultsOf(launch.Spec))
		plan, err := guild.BindingPlan(launch.Spec, db, testOrgID, nil)
		require.NoError(t, err)
		for _, bound := range plan.Bound {
			if bound.AgentID == "chairman" && bound.Need.Key == "llm" {
				return bound.ProfileID + " " + bound.Level
			}
		}
		return ""
	}
	require.Equal(t, "claude personal", chair("ann"))
	require.Equal(t, "gpt org", chair("bob"))
	require.Equal(t, "gpt org", chair(""))
}

func TestABlueprintAgentNameTakesTheBlueprintsOwnValues(t *testing.T) {
	configuration := map[string]interface{}{"name": "Analyst", "blank": " "}
	for _, tc := range []struct{ name, want string }{
		{"The Chair", "The Chair"},
		{"{{name}}", "Analyst"},
		{"{{missing}}", "member_1"},
		{"{{blank}}", "member_1"},
		{"", ""},
	} {
		require.Equal(t, tc.want, blueprintAgentName(tc.name, "member_1", configuration), tc.name)
	}
}

func TestOnlyAnAdminCreatesASystemDefaultsProfile(t *testing.T) {
	db, s := toolUserApp(t)
	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.search", ClassName: "search.Resolver", ProvidedType: testSearchType,
		Presets: []dependencies.Preset{{ID: "search", DisplayName: "Search", Default: true}, {ID: "other", DisplayName: "Other"}}})
	create := func(user, profileID string) *httptest.ResponseRecorder {
		data, _ := json.Marshal(SaveDependencyProfileRequest{ImplementationID: "com.example.search", Preset: profileID})
		req := httptest.NewRequest(http.MethodPut, "/catalog/dependency-profiles/"+profileID+"?organization_id="+testOrgID, bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(effectiveUserHeader, user)
		req.Header.Set(effectiveOrgHeader, testOrgID)
		req.SetPathValue("profile_id", profileID)
		rr := httptest.NewRecorder()
		s.handleSaveDependencyProfile()(rr, req)
		return rr
	}
	// A member may set up a profile of their own, but not the one the
	// system default gives: it would set what every launch falling to the
	// default gets.
	t.Setenv("FORGE_IDENTITY_MODE", "header")
	rr := create("bob", "search")
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	rr = create("bob", "other")
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	t.Setenv("FORGE_IDENTITY_MODE", "local")
	rr = create("admin", "search")
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
}

func TestAdminRowsKeepAgentsThatShareOrLackAName(t *testing.T) {
	db, _, _ := councilFixture(t)
	catalog, err := dependencies.LoadCatalog(db, testOrgID)
	require.NoError(t, err)
	llm := registry.Need{Key: "llm", Type: "test.LLM", Scopes: []string{registry.ScopeAgent}}
	agent := func(id, name string) dependencies.AgentInput {
		return dependencies.AgentInput{ID: id, Name: name, Needs: []registry.Need{llm},
			Explicit: map[string]protocol.DependencySpec{}, LaunchProfiles: map[string]string{}}
	}
	input := dependencies.Input{App: &protocol.AppRef{ID: councilApp, Version: "1.0.0"},
		Agents: []dependencies.AgentInput{agent("a1", "Actor"), agent("a2", "Actor"), agent("a3", "")}}
	plan, err := dependencies.Resolve(catalog, input)
	require.NoError(t, err)
	rows := needRows(plan, input, catalog, map[string]bool{"a1": true, "a2": true, "a3": true})
	require.Len(t, rows, 1)
	require.Equal(t, []string{"a1", "a2", "a3"}, rows[0].AgentIDs)
	require.Equal(t, []string{"Actor", "Actor", "a3"}, rows[0].AgentNames)
	require.Equal(t, []string{"a1", "a2", "a3"}, rows[0].AgentDefaultIDs)
}

func TestTheIntegrityCheckRunsEachTimeThisForgeBecomesLeader(t *testing.T) {
	// A follower at start, elected, still leading, deposed, then leader
	// again after a failover: the check runs at the two elections only.
	leading := []bool{false, false, true, true, false, true}
	var asked, runs int
	var ranWhile []int
	leads := func() bool {
		asked++
		return leading[asked-1]
	}
	ticks := make(chan time.Time)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		runEachLeadershipTerm(ctx, leads, ticks, func() { runs++; ranWhile = append(ranWhile, asked) })
		close(done)
	}()
	for range leading[1:] {
		ticks <- time.Time{}
	}
	cancel()
	<-done
	require.Equal(t, len(leading), asked, "leadership is asked at start and at every tick")
	require.Equal(t, 2, runs)
	require.Equal(t, []int{3, 6}, ranWhile, "the check runs when this Forge becomes leader, never as a follower")
}

// An app update that keeps an agent's id from a version that named it
// otherwise records the id the new version names it by, which its agent
// defaults use; an update that keeps every id as the version names it
// records none.
func TestAnUpdateRecordsTheAppIDOfAnAgentKeepingItsOldID(t *testing.T) {
	spec := &protocol.GuildSpec{Agents: []protocol.AgentSpec{{ID: "chairman", Name: "The Chair"}, {ID: "member_1", Name: "Analyst"}}}
	guild.SetDependencyLimits(spec, map[string]map[string]dependencies.FieldLimit{
		"chairman": {"llm": {Field: "chair_model", Profiles: []string{"a", "b"}}},
		"member_1": {"llm": {Field: "member_model", Profiles: []string{"c"}}},
	})
	app := &protocol.AppRef{ID: "com.example.council", Version: "2.0.0"}
	keep := map[string]string{"The Chair": "agent_7f3a", "Analyst": "member_1"}
	if err := pinGuildToApp(spec, app, nil, keep, map[string][]string{}); err != nil {
		t.Fatal(err)
	}
	// A field's limits follow the agent to its kept id.
	limits, _ := spec.Properties[guild.DependencyLimitsProperty].(map[string]map[string]dependencies.FieldLimit)
	require.Equal(t, []string{"a", "b"}, limits["agent_7f3a"]["llm"].Profiles)
	require.Equal(t, []string{"c"}, limits["member_1"]["llm"].Profiles)
	require.NotContains(t, limits, "chairman")
	if spec.Agents[0].ID != "agent_7f3a" {
		t.Fatalf("the chair's id = %q, want the kept agent_7f3a", spec.Agents[0].ID)
	}
	ids, _ := spec.Properties[guild.AppAgentIDsKey].(map[string]string)
	if len(ids) != 1 || ids["agent_7f3a"] != "chairman" {
		t.Fatalf("recorded app ids = %v, want agent_7f3a -> chairman only", spec.Properties[guild.AppAgentIDsKey])
	}

	again := &protocol.GuildSpec{Agents: []protocol.AgentSpec{{ID: "chairman", Name: "The Chair"}},
		Properties: map[string]interface{}{guild.AppAgentIDsKey: map[string]string{"x": "y"}}}
	if err := pinGuildToApp(again, app, nil, map[string]string{"The Chair": "chairman"}, map[string][]string{}); err != nil {
		t.Fatal(err)
	}
	if _, ok := again.Properties[guild.AppAgentIDsKey]; ok {
		t.Fatal("an update that keeps every id as the app names it keeps an old record of app ids")
	}
}

// A member may add an implementation to use it, but not one that changes
// a type's system default: that sets what every launch falling to it gets.
func TestOnlyAnAdminAddsAnImplementationThatChangesASystemDefault(t *testing.T) {
	db, s := toolUserApp(t)
	before, err := dependencies.LoadCatalog(db, testOrgID)
	require.NoError(t, err)
	marked := &dependencies.Implementation{ID: "com.aaa.search", Version: "1.0.0", ClassName: "aaa.Resolver", ProvidedType: testSearchType,
		Presets: []dependencies.Preset{{ID: "aaa", DisplayName: "AAA", Default: true}}}
	plain := &dependencies.Implementation{ID: "com.bbb.search", Version: "1.0.0", ClassName: "bbb.Resolver", ProvidedType: testSearchType,
		Presets: []dependencies.Preset{{ID: "bbb", DisplayName: "BBB"}}}
	require.Equal(t, []string{testSearchType}, before.SystemDefaultsChangedIn(before.WithImplementation(marked)))
	require.Empty(t, before.SystemDefaultsChangedIn(before.WithImplementation(plain)))

	// With marked in place, a default preset of the same id from an
	// implementation that sorts first, or a newer version of marked whose
	// preset has other settings, is another default though its profile id
	// is the same.
	withMarked := before.WithImplementation(marked)
	rival := &dependencies.Implementation{ID: "com.aa.search", Version: "1.0.0", ClassName: "aa.Resolver", ProvidedType: testSearchType,
		Presets: []dependencies.Preset{{ID: "aaa", DisplayName: "AAA", Default: true}}}
	require.Equal(t, []string{testSearchType}, withMarked.SystemDefaultsChangedIn(withMarked.WithImplementation(rival)))
	newer := &dependencies.Implementation{ID: "com.aaa.search", Version: "2.0.0", ClassName: "aaa.Resolver", ProvidedType: testSearchType,
		Presets: []dependencies.Preset{{ID: "aaa", DisplayName: "AAA", Default: true, Properties: map[string]interface{}{"region": "eu"}}}}
	require.Equal(t, []string{testSearchType}, withMarked.SystemDefaultsChangedIn(withMarked.WithImplementation(newer)))
	same := &dependencies.Implementation{ID: "com.aaa.search", Version: "1.0.0", ClassName: "aaa.Resolver", ProvidedType: testSearchType,
		Presets: []dependencies.Preset{{ID: "aaa", DisplayName: "AAA", Default: true}}}
	require.Empty(t, withMarked.SystemDefaultsChangedIn(withMarked.WithImplementation(same)), "the same implementation again changes nothing")

	ask := func(user string, impl *dependencies.Implementation) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/catalog/dependency-implementations?organization_id="+testOrgID, nil)
		req.Header.Set(effectiveUserHeader, user)
		req.Header.Set(effectiveOrgHeader, testOrgID)
		rr := httptest.NewRecorder()
		if s.mayChangeSystemDefaults(rr, req, before, before.WithImplementation(impl), impl) {
			rr.WriteHeader(http.StatusOK)
		}
		return rr
	}
	t.Setenv("FORGE_IDENTITY_MODE", "header")
	require.Equal(t, http.StatusForbidden, ask("bob", marked).Code)
	require.Equal(t, http.StatusOK, ask("bob", plain).Code)
	t.Setenv("FORGE_IDENTITY_MODE", "local")
	require.Equal(t, http.StatusOK, ask("admin", marked).Code)
}

func TestOnlyAnAdminRemovesAnAppsLastVersionWhileDefaultsNameIt(t *testing.T) {
	db, s := toolUserApp(t)
	forgets, err := s.uninstallForgetsSettings(testOrgID, "com.example.tools", "1.0.0")
	require.NoError(t, err)
	require.False(t, forgets, "nothing is set for the app")

	require.NoError(t, db.SaveDependencyBinding(&store.DependencyBinding{OrgID: testOrgID, Level: store.BindingLevelApp,
		AppID: "com.example.tools", AgentID: "t", Key: "llm", Type: "test.LLM", ProfileID: "llm"}))
	forgets, err = s.uninstallForgetsSettings(testOrgID, "com.example.tools", "1.0.0")
	require.NoError(t, err)
	require.True(t, forgets, "an agent default names the app")

	t.Setenv("FORGE_IDENTITY_MODE", "header")
	req := httptest.NewRequest(http.MethodDelete, "/catalog/apps/com.example.tools/1.0.0?organization_id="+testOrgID, nil)
	req.SetPathValue("app_id", "com.example.tools")
	req.SetPathValue("version", "1.0.0")
	req.Header.Set(effectiveUserHeader, "bob")
	req.Header.Set(effectiveOrgHeader, testOrgID)
	rr := httptest.NewRecorder()
	s.handleUninstallApp()(rr, req)
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	bindings, err := db.ListDependencyBindings(testOrgID)
	require.NoError(t, err)
	require.NotEmpty(t, bindings, "a refused removal forgets nothing")
	_, err = db.GetAppInstall("com.example.tools", "1.0.0")
	require.NoError(t, err, "a refused removal keeps the app")
}

// An agent the manager adds to a running chat gets the profile chosen for
// the chat's launch, as the agents the launch resolved did.
func TestAnAddedAgentGetsTheChatsLaunchChoice(t *testing.T) {
	db, _ := toolUserApp(t)
	deptest.Profile(t, db, testOrgID, "chosen", "com.example.llm", nil, nil)
	spec := &protocol.GuildSpec{}
	guild.SetDependencyChoices(spec, []guild.DependencyChoice{{Key: "llm", ProvidedType: "test.LLM", ProfileID: "chosen"}})
	agent := &protocol.AgentSpec{ID: "added", Name: "Added", ClassName: "test.ToolUser"}
	plan, err := guild.AgentBindingPlan(agent, spec, db, testOrgID, nil)
	require.NoError(t, err)
	require.Len(t, plan.Bound, 1)
	require.Equal(t, "chosen", plan.Bound[0].ProfileID, "the launch's choice, not the organization default")
}

// A save that found no profile creates one, and never writes over one a
// launch stored meanwhile (a system default's).
func TestANewProfileNeverOverwritesOneStoredMeanwhile(t *testing.T) {
	db, s := toolUserApp(t)
	stored := &store.DependencyProfile{OrgID: testOrgID, ID: "meanwhile", ImplementationID: "com.example.llm", ImplementationVersion: "1.0.0",
		Properties: store.RawJSON(`{"model":"a"}`)}
	require.NoError(t, db.CreateDependencyProfile(stored))

	other := &store.DependencyProfile{OrgID: testOrgID, ID: "meanwhile", ImplementationID: "com.example.llm", ImplementationVersion: "1.0.0",
		Properties: store.RawJSON(`{"model":"b"}`)}
	rr := httptest.NewRecorder()
	require.False(t, s.createNewProfile(rr, other))
	require.Equal(t, http.StatusConflict, rr.Code)
	kept, err := db.GetDependencyProfile(testOrgID, "meanwhile")
	require.NoError(t, err)
	require.JSONEq(t, `{"model":"a"}`, string(kept.Properties))

	same := &store.DependencyProfile{OrgID: testOrgID, ID: "meanwhile", ImplementationID: "com.example.llm", ImplementationVersion: "1.0.0",
		Properties: store.RawJSON(`{"model":"a"}`)}
	require.True(t, s.createNewProfile(httptest.NewRecorder(), same), "the same settings are what the save asked for")

	fresh := &store.DependencyProfile{OrgID: testOrgID, ID: "fresh", ImplementationID: "com.example.llm", ImplementationVersion: "1.0.0"}
	require.True(t, s.createNewProfile(httptest.NewRecorder(), fresh))
	_, err = db.GetDependencyProfile(testOrgID, "fresh")
	require.NoError(t, err)
}

func TestARequiredModelFieldLeftEmptyFollowsTheDefault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent-overrides.yaml")
	require.NoError(t, registry.WriteOverrides(path, registry.Overrides{Global: []registry.AgentRegistryEntry{{
		ID: "Member", ClassName: "test.Member", Runtime: registry.RuntimeUVX, Package: "test-member",
		Needs: []registry.Need{{Key: "llm", Type: "test.LLM", Scopes: []string{"agent"}}},
	}}}))
	t.Setenv(registry.OverridesEnv, path)
	db := newFixtureStore(t)
	require.NoError(t, db.RegisterAgent(&store.CatalogAgentEntry{
		QualifiedClassName: "test.Member", AgentName: "Member", AgentPropsSchema: store.JSONB{"type": "object"},
		MessageHandlers: store.JSONB{},
		AgentDependencies: store.JSONB{"llm": map[string]any{
			"dependency_key": "llm", "agent_level": true, "variable_name": "llm", "required_type": "test.LLM",
		}},
	}))
	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.llm", ClassName: "llm.Resolver", ProvidedType: "test.LLM"})
	deptest.Profile(t, db, testOrgID, "gpt", "com.example.llm", nil, nil)
	deptest.OrgDefault(t, db, testOrgID, "llm", "test.LLM", "gpt")
	// The chat template's form: the model is required, and left empty it
	// takes the organization's default.
	bp, err := db.CreateBlueprint(&store.Blueprint{Name: "Chat", Exposure: store.ExposurePublic, AuthorID: "u", Spec: store.JSONB{
		"agents": []interface{}{map[string]interface{}{"id": "assistant", "name": "Assistant", "class_name": "test.Member"}},
		"configuration_schema": map[string]interface{}{"type": "object", "required": []interface{}{"model"},
			"properties": map[string]interface{}{"model": map[string]interface{}{"type": "string", dependencyAnnotationKey: map[string]interface{}{
				"selection": "single", "required_type": "test.LLM",
				"target": map[string]interface{}{"kind": "agent_dependency", "agent_id": "assistant", "dependency_key": "llm"},
			}}}},
	}})
	require.NoError(t, err)
	for _, configuration := range []map[string]interface{}{nil, {"model": ""}} {
		launch, err := materializeBlueprintLaunch(db, bp, LaunchGuildFromBlueprintRequest{
			GuildName: "c", OrgID: testOrgID, Configuration: configuration,
		})
		require.NoError(t, err, "configuration %v", configuration)
		plan, err := guild.BindingPlan(launch.Spec, db, testOrgID, nil)
		require.NoError(t, err)
		model := ""
		for _, bound := range plan.Bound {
			if bound.AgentID == "assistant" && bound.Need.Key == "llm" {
				model = bound.ProfileID + " " + bound.Level
			}
		}
		require.Equal(t, "gpt org", model, "configuration %v", configuration)
	}
}
