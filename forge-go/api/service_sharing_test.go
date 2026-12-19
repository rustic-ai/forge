package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/oauth"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// A service at install, and sharing it with the organization
// (service-at-install.md, "Tests").

// shareService marks a service shared with its organization, as a launch
// with share_with_org does.
func shareService(t *testing.T, db store.Store, id string) {
	t.Helper()
	model, err := db.GetGuild(id)
	require.NoError(t, err)
	model.Properties[serviceSharedProperty] = true
	require.NoError(t, db.UpdateGuildProperties(id, model.Properties))
}

func serviceIDs(services []store.GuildModel) []string {
	ids := []string{}
	for _, service := range services {
		ids = append(ids, service.ID)
	}
	return ids
}

func TestUsableServicesListOwnThenSharedEachMostRecentFirst(t *testing.T) {
	s := newFixtureStore(t)
	addService(t, s, "ana-older", "ana", "ai.example.scholar", "2026-12-01T00:00:00Z", store.GuildStatusStopped)
	addService(t, s, "ana-newer", "ana", "ai.example.scholar", "2026-12-10T00:00:00Z", store.GuildStatusRunning)
	addService(t, s, "ben-shared", "ben", "ai.example.scholar", "2026-12-05T00:00:00Z", store.GuildStatusRunning)
	shareService(t, s, "ben-shared")
	addService(t, s, "cara-shared", "cara", "ai.example.scholar", "2026-12-12T00:00:00Z", store.GuildStatusRunning)
	shareService(t, s, "cara-shared")
	addService(t, s, "dan-private", "dan", "ai.example.scholar", "2026-12-14T00:00:00Z", store.GuildStatusRunning)
	addService(t, s, "cara-todo", "cara", "ai.example.todo", "2026-12-14T00:00:00Z", store.GuildStatusRunning)
	shareService(t, s, "cara-todo")
	require.NoError(t, s.CreateGuild(&store.GuildModel{ID: "elsewhere", Name: "elsewhere", OrganizationID: "org-2", CreatedBy: "cara",
		Status: store.GuildStatusRunning, Properties: store.JSONB{serviceProperty: true, serviceSharedProperty: true,
			guild.AppRecordKey: map[string]interface{}{"id": "ai.example.scholar", "version": "1.0.0"}}}))

	services, err := usableServices(s, "org", "ai.example.scholar", "ana")
	require.NoError(t, err)
	require.Equal(t, []string{"ana-newer", "ana-older", "cara-shared", "ben-shared"}, serviceIDs(services),
		"the person's own first, then others' shared ones, each the most recently started first")

	services, err = usableServices(s, "org", "ai.example.scholar", "ben")
	require.NoError(t, err)
	require.Equal(t, []string{"ben-shared", "cara-shared"}, serviceIDs(services), "a person's own shared service is their own")

	services, err = usableServices(s, "org", "ai.example.scholar", "eve")
	require.NoError(t, err)
	require.Equal(t, []string{"cara-shared", "ben-shared"}, serviceIDs(services),
		"with none of their own, the most recently started shared one is the default")
	require.False(t, canUseService(mustGuild(t, s, "dan-private"), "eve", "org"), "an unshared service stays its owner's")
	require.True(t, canUseService(mustGuild(t, s, "ben-shared"), "eve", "org"))
	require.False(t, canUseService(mustGuild(t, s, "elsewhere"), "eve", "org"), "sharing is within the organization")
}

func mustGuild(t *testing.T, s store.Store, id string) *store.GuildModel {
	t.Helper()
	model, err := s.GetGuild(id)
	require.NoError(t, err)
	return model
}

func TestServiceSharedWithOrgReadsTheGuildsProperty(t *testing.T) {
	require.False(t, serviceSharedWithOrg(nil))
	require.False(t, serviceSharedWithOrg(&store.GuildModel{Properties: store.JSONB{serviceProperty: true}}))
	require.False(t, serviceSharedWithOrg(&store.GuildModel{Properties: store.JSONB{serviceSharedProperty: true}}), "only a service is shared")
	require.True(t, serviceSharedWithOrg(&store.GuildModel{Properties: store.JSONB{serviceProperty: true, serviceSharedProperty: true}}))
	require.Equal(t, guild.AppRecordKey, "forge_app", "the store's shared-service query reads the app record by this key")
}

func TestAnOptionalDependencyBindsToASharedServiceAndStartsNone(t *testing.T) {
	s := newFixtureStore(t)
	require.NoError(t, s.CreateAppInstall(&store.AppInstall{AppID: "ai.example.scholar", Version: "1.0.0", BlueprintID: "bp", OrgID: "org", Manifest: store.JSONB{}}))
	addService(t, s, "ben-shared", "ben", "ai.example.scholar", "2026-12-05T00:00:00Z", store.GuildStatusRunning)
	shareService(t, s, "ben-shared")

	configuration := map[string]interface{}{}
	require.NoError(t, fillServiceFields(s, serviceFieldSpecs(serviceSchema(), nil), configuration, "org", "ana"))
	require.Equal(t, "ben-shared", configuration["research_guild_id"], "no personal default when a shared one exists")

	srv := NewServer(s, nil, nil, nil, nil, ":0")
	bindings := launchBindings(serviceFieldSpecs(serviceSchema(), nil), configuration)
	srv.ensureServices(t.Context(), bindings, "org", "ana")
	_, err := s.GetGuild(defaultServiceGuildID("org", "ai.example.scholar", "ana"))
	require.ErrorIs(t, err, store.ErrNotFound, "no personal service is started")
	require.Equal(t, store.GuildStatusRunning, mustGuild(t, s, "ben-shared").Status, "another person's service is theirs to start")
	rows := srv.launchBindingRows(bindings, "org", "ana")
	require.Len(t, rows, 1, "the binding to the shared service is recorded")
	require.Equal(t, "ben-shared", rows[0].BoundGuildID)

	// The person's own service still comes first.
	addService(t, s, "ana-own", "ana", "ai.example.scholar", "2026-12-01T00:00:00Z", store.GuildStatusStopped)
	configuration = map[string]interface{}{}
	require.NoError(t, fillServiceFields(s, serviceFieldSpecs(serviceSchema(), nil), configuration, "org", "ana"))
	require.Equal(t, "ana-own", configuration["research_guild_id"], "privacy first: the person's own service is the default")
}

func TestARequiredDependencyIsMetByASharedService(t *testing.T) {
	db := newFixtureStore(t)
	srv := NewServer(db, nil, nil, nil, nil, ":0")
	installDependencyManifest(t, db, "org", dependencyManifest("ai.example.scholar", "Scholar", "2.2.0"))
	addServiceAt(t, db, "svc-bens", "ben", "2.2.0", "2026-12-01T00:00:00Z")
	shareService(t, db, "svc-bens")

	fields := []serviceField{{Field: "research_guild_id", AppID: "ai.example.scholar", Version: ">=2.0.0 <3.0.0", Required: true}}
	configuration := map[string]interface{}{}
	require.NoError(t, fillServiceFields(db, fields, configuration, "org", "ana"))
	require.Equal(t, "svc-bens", configuration["research_guild_id"])

	response := LaunchPreflightResponse{Ready: true, Status: "ready"}
	srv.addAppDependencyRequirements(&response, &protocol.GuildSpec{}, "org", effectContext{ownerID: "ana"}.withBindings(launchBindings(fields, configuration)))
	require.True(t, response.Ready)
	require.Nil(t, appDependencyOf(t, response), "a shared service meets the requirement: no Start row")
}

func TestStartActionUsesASharedServiceMadeMeanwhile(t *testing.T) {
	db := newFixtureStore(t)
	srv := NewServer(db, nil, nil, nil, nil, ":0")
	installDependencyManifest(t, db, "org", dependencyManifest("ai.example.scholar", "Scholar", "2.2.0"))
	response := LaunchPreflightResponse{Ready: true, Status: "ready"}
	srv.addAppDependencyRequirements(&response, &protocol.GuildSpec{}, "org", effectContext{ownerID: "ana"}.withBindings(dependentBindings("")))
	start := appDependencyOf(t, response)
	require.NotNil(t, start)
	require.Equal(t, appDependencyNoService, start.AppDependency.Reason)
	srv.rememberLaunchPreflight(&response, "ana", "org", "bp")

	// An admin shares one while the person's launch form is open.
	addServiceAt(t, db, "svc-bens", "ben", "2.2.0", "2026-12-01T00:00:00Z")
	shareService(t, db, "svc-bens")

	req := httptest.NewRequest(http.MethodPost, start.Action.Href, nil)
	req.SetPathValue("preflight_id", response.ID)
	req.SetPathValue("requirement_id", start.ID)
	req.Header.Set(effectiveUserHeader, "ana")
	req.Header.Set(effectiveOrgHeader, "org")
	rr := httptest.NewRecorder()
	srv.handleLaunchServiceAction()(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.Equal(t, "svc-bens", decodeJSON[map[string]string](t, rr)["guild_id"], "Start uses the shared service instead of starting one")
}

func TestLaunchFormListsOwnServicesThenShared(t *testing.T) {
	s := newFixtureStore(t)
	addService(t, s, "ana-own", "ana", "ai.example.scholar", "2026-12-01T00:00:00Z", store.GuildStatusRunning)
	addService(t, s, "ben-shared", "ben", "ai.example.scholar", "2026-12-10T00:00:00Z", store.GuildStatusRunning)
	shareService(t, s, "ben-shared")
	addService(t, s, "dan-private", "dan", "ai.example.scholar", "2026-12-12T00:00:00Z", store.GuildStatusRunning)

	spec := withServiceChoices(s, store.JSONB{"configuration_schema": serviceSchema()}, nil, "org", "ana")
	property := spec["configuration_schema"].(map[string]interface{})["properties"].(map[string]interface{})["research_guild_id"].(map[string]interface{})
	choices := property[serviceAnnotationKey].(map[string]interface{})[serviceChoicesKey].([]interface{})
	var ids []string
	for _, choice := range choices {
		ids = append(ids, choice.(map[string]interface{})["id"].(string))
	}
	require.Equal(t, []string{"ana-own", "ben-shared"}, ids)
}

func TestGuildListMarksSharedServicesAndLeavesOutOtherPeoples(t *testing.T) {
	s := newFixtureStore(t)
	addService(t, s, "ana-own", "ana", "ai.example.scholar", "", store.GuildStatusRunning)
	addService(t, s, "ben-shared", "ben", "ai.example.scholar", "", store.GuildStatusRunning)
	shareService(t, s, "ben-shared")

	list := func(user string) map[string]map[string]interface{} {
		req := httptest.NewRequest(http.MethodGet, "/catalog/users/"+user+"/guilds?org_id=org", nil)
		req.SetPathValue("user_id", user)
		rr := httptest.NewRecorder()
		handleGetGuildsForUser(s, nil)(rr, req)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		byID := map[string]map[string]interface{}{}
		for _, entry := range decodeJSON[[]map[string]interface{}](t, rr) {
			byID[entry["id"].(string)] = entry
		}
		return byID
	}
	ana := list("ana")
	require.Contains(t, ana, "ana-own")
	require.Equal(t, false, ana["ana-own"]["shared"])
	require.NotContains(t, ana, "ben-shared", "another person's shared service isn't in a person's list, so not in their Services panel")
	ben := list("ben")
	require.Equal(t, true, ben["ben-shared"]["shared"], "its owner's list says it is shared")
}

func TestStopAndDeleteOfASharedServiceFollowGuildDependencies(t *testing.T) {
	env := newDependencyEnv(t)
	t.Setenv("FORGE_IDENTITY_MODE", "local")
	depService(t, env.db, "svc", "user-1", store.GuildStatusRunning)
	shareService(t, env.db, "svc")
	depGuild(t, env.db, "bens-chat", "ben", store.GuildStatusRunning, false, "svc")
	managerRunning(t, env, "bens-chat")

	// Another person's running chat doesn't hold its owner's stop back.
	code, body := stopBody(t, env, "svc")
	require.Equal(t, http.StatusAccepted, code, body)

	require.NoError(t, env.db.UpdateGuildStatus("svc", store.GuildStatusStopped))
	rr := env.call(t, http.MethodDelete, "/api/guilds/svc", nil)
	if rr.Code == http.StatusNotImplemented {
		t.Skip("guild deletion is off here")
	}
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	var refused map[string]interface{}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &refused))
	require.Equal(t, "service_in_use", refused["code"])
	require.EqualValues(t, 1, refused["required_by_others"], "another person's chat blocks deleting it")
}

// servingPreflightFixture is a blueprint that can serve, whose one agent has
// the given registry requirements (YAML under requirements:, or "").
func servingPreflightFixture(t *testing.T, requirements string) (*Server, *store.Blueprint, LaunchGuildFromBlueprintRequest) {
	t.Helper()
	dir := t.TempDir()
	registryPath := filepath.Join(dir, "registry.yaml")
	entry := "entries:\n  - id: Agent\n    class_name: rustic_ai.core.test.Agent\n    runtime: binary\n    executable: test-agent\n"
	if requirements != "" {
		entry += "    requirements:\n" + requirements
	}
	require.NoError(t, os.WriteFile(registryPath, []byte(entry), 0o600))
	t.Setenv("FORGE_AGENT_REGISTRY", registryPath)
	reg, err := registry.Load(registryPath, nil)
	require.NoError(t, err)
	db, err := store.NewGormStore("sqlite", filepath.Join(dir, "forge.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, db.RegisterAgent(&store.CatalogAgentEntry{
		QualifiedClassName: "rustic_ai.core.test.Agent", AgentName: "Agent", AgentPropsSchema: store.JSONB{"type": "object"}, MessageHandlers: store.JSONB{},
	}))
	blueprint, err := db.CreateBlueprint(&store.Blueprint{
		Name: "Scholar", Description: "test", Exposure: store.ExposurePublic, AuthorID: "author",
		Spec: store.JSONB{"name": "Scholar", "description": "test",
			"properties": map[string]interface{}{serviceProperty: true, serviceSharedProperty: true, "kept": "yes"},
			"gateway":    map[string]interface{}{"enabled": true, "input_formats": []interface{}{"app.Request"}, "output_formats": []interface{}{}},
			"agents": []interface{}{map[string]interface{}{
				"id": "agent", "name": "Agent", "description": "test", "class_name": "rustic_ai.core.test.Agent",
			}}},
	})
	require.NoError(t, err)
	server := &Server{store: db, credentialRegistry: reg, launchPreflights: newLaunchPreflightCache()}
	guildID := "scholar-1"
	return server, blueprint, LaunchGuildFromBlueprintRequest{
		GuildID: &guildID, GuildName: "Scholar", UserID: "user-1", OrgID: "org-1", Configuration: map[string]interface{}{},
	}
}

func TestServiceLaunchNeedingAPersonsSignInIsBlockedAtPreflight(t *testing.T) {
	server, blueprint, req := servingPreflightFixture(t,
		"      oauth:\n        - provider: dragonscale\n          env: DRAGON_TOKEN\n          label: Dragonscale\n")
	server.oauthManager = oauth.NewManager(&oauth.ProvidersConfig{Providers: map[string]oauth.ProviderConfig{
		"dragonscale": {DisplayName: "Dragonscale", SignIn: oauth.SignInPerson},
	}})
	server.oauthManager.CheckAndUpdateProvider("dragonscale", nil)
	server.oauthManager.SeedToken(oauth.PersonSubject("org-1", "user-1"), "dragonscale", "token")

	chat := performPreflightRequest(t, server, blueprint.ID, req)
	require.True(t, chat.Ready, "the person's own sign-in serves their chat: %+v", chat.Requirements)

	req.AsService = true
	service := performPreflightRequest(t, server, blueprint.ID, req)
	require.False(t, service.Ready, "a service has no one behind it to sign in")
	require.Len(t, service.Requirements, 1)
	require.Equal(t, "provider_unavailable", service.Requirements[0].Status)
	require.Contains(t, service.Requirements[0].Detail, "Dragonscale")
	require.NotEqual(t, chat.Fingerprint, service.Fingerprint)
}

// sendLaunchRequest posts a launch, preflight or preparation request as a
// person; admin adds the organization admin role the front end vouches for.
func sendLaunchRequest(t *testing.T, handler http.HandlerFunc, pathKey, blueprintID string, req LaunchGuildFromBlueprintRequest, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(req)
	httpRequest := httptest.NewRequest(http.MethodPost, "/catalog/blueprints/"+blueprintID+"/guilds", bytes.NewReader(body))
	httpRequest.SetPathValue(pathKey, blueprintID)
	for key, value := range headers {
		httpRequest.Header.Set(key, value)
	}
	rr := httptest.NewRecorder()
	handler(rr, httpRequest)
	return rr
}

func TestShareWithOrgIsRefusedWithoutAsServiceOrThePermission(t *testing.T) {
	server, blueprint, base := servingPreflightFixture(t, "")
	server.preparationControl = &preparationControlStub{}
	routes := map[string]struct {
		handler http.HandlerFunc
		pathKey string
	}{
		"launch":      {handleLaunchGuildFromBlueprint(server), "id"},
		"preflight":   {server.handlePreflightGuildFromBlueprint(), "blueprint_id"},
		"preparation": {server.handleCreateLaunchPreparation(), "blueprint_id"},
	}
	for name, route := range routes {
		t.Run(name, func(t *testing.T) {
			t.Setenv("FORGE_IDENTITY_MODE", "local")
			req := base
			req.PreflightID, req.Fingerprint, req.PreparationID = "p", "f", "prep"
			req.ShareWithOrg = true
			rr := sendLaunchRequest(t, route.handler, route.pathKey, blueprint.ID, req, nil)
			require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
			require.Contains(t, rr.Body.String(), "share_with_org needs as_service")

			t.Setenv("FORGE_IDENTITY_MODE", "header")
			t.Setenv(trustRoleHeaderEnv, "1")
			req.AsService = true
			member := map[string]string{effectiveUserHeader: "user-1", effectiveOrgHeader: "org-1"}
			rr = sendLaunchRequest(t, route.handler, route.pathKey, blueprint.ID, req, member)
			require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
			require.Equal(t, PermissionOrgServicesShare, refusedPermission(t, rr))
		})
	}
}

func TestShareWithOrgMarksTheServiceSharedInTheCheckedSpec(t *testing.T) {
	t.Setenv("FORGE_IDENTITY_MODE", "header")
	t.Setenv(trustRoleHeaderEnv, "1")
	server, blueprint, req := servingPreflightFixture(t, "")
	admin := map[string]string{effectiveUserHeader: "user-1", effectiveOrgHeader: "org-1", effectiveRoleHeader: roleOrgAdmin}
	preflight := func(req LaunchGuildFromBlueprintRequest) LaunchPreflightResponse {
		rr := sendLaunchRequest(t, server.handlePreflightGuildFromBlueprint(), "blueprint_id", blueprint.ID, req, admin)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		return decodeJSON[LaunchPreflightResponse](t, rr)
	}
	req.AsService = true
	personal := preflight(req)
	req.ShareWithOrg = true
	shared := preflight(req)
	require.True(t, shared.Ready)
	require.NotEqual(t, personal.Fingerprint, shared.Fingerprint, "the fingerprint covers the shared flag")

	req.PreflightID, req.Fingerprint = shared.ID, shared.Fingerprint
	authorizePreparedLaunchForTest(server, blueprint.ID, &req)
	rr := sendLaunchRequest(t, handleLaunchGuildFromBlueprint(server), "id", blueprint.ID, req, admin)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	model := mustGuild(t, server.store, *req.GuildID)
	require.Equal(t, true, model.Properties[serviceProperty])
	require.Equal(t, true, model.Properties[serviceSharedProperty])
	require.True(t, serviceSharedWithOrg(model))
}

func TestMaterializeStripsTheBlueprintsOwnServiceProperties(t *testing.T) {
	server, blueprint, req := servingPreflightFixture(t, "")
	chat, err := materializeBlueprintLaunch(server.store, blueprint, req)
	require.NoError(t, err)
	assert.NotContains(t, chat.Spec.Properties, serviceProperty, "a blueprint can't make its chat a service")
	assert.NotContains(t, chat.Spec.Properties, serviceSharedProperty, "a blueprint can't share its guild")
	assert.Equal(t, "yes", chat.Spec.Properties["kept"])

	req.AsService = true
	service, err := materializeBlueprintLaunch(server.store, blueprint, req)
	require.NoError(t, err)
	assert.Equal(t, true, service.Spec.Properties[serviceProperty])
	assert.NotContains(t, service.Spec.Properties, serviceSharedProperty, "only share_with_org shares it")

	req.AsService, req.ShareWithOrg = false, true
	_, err = materializeBlueprintLaunch(server.store, blueprint, req)
	require.Error(t, err, "only a service can be shared")
}

func TestCreateGuildRefusesTheServiceProperties(t *testing.T) {
	env := newDependencyEnv(t)
	for _, key := range []string{serviceProperty, serviceSharedProperty} {
		rr := env.call(t, http.MethodPost, "/api/guilds", map[string]interface{}{"spec": map[string]interface{}{
			"id": "forged-" + key, "name": "forged", "description": "d", "agents": []interface{}{},
			"properties": map[string]interface{}{key: true},
		}, "org_id": "org-1", "user_id": "user-1"})
		require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
		require.Contains(t, rr.Body.String(), key)
		_, err := env.db.GetGuild("forged-" + key)
		require.ErrorIs(t, err, store.ErrNotFound)
	}
}

func TestInstallRefusesABlueprintThatSetsTheServiceProperties(t *testing.T) {
	env := newAppTestEnv(t, emptyHostRegistry)
	for _, key := range []string{serviceProperty, serviceSharedProperty} {
		rr := env.upload(t, "/catalog/apps", buildTestApp(t, testAppOptions{properties: map[string]interface{}{key: true}}), installFields)
		require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
		require.Contains(t, rr.Body.String(), key)
	}
}

func TestInstallOffersAServiceOnlyForTheOrganizationsFirstVersionOfAServingApp(t *testing.T) {
	env := newAppTestEnv(t, emptyHostRegistry)
	t.Setenv("FORGE_IDENTITY_MODE", "local")
	install := func(opts testAppOptions, fields map[string]string) AppInstallResult {
		t.Helper()
		rr := env.upload(t, "/catalog/apps", buildTestApp(t, opts), fields)
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		return decodeJSON[AppInstallResult](t, rr)
	}

	require.False(t, install(testAppOptions{id: "com.example.chat"}, installFields).OfferService, "an app that can't serve")
	require.True(t, install(testAppOptions{serve: true}, installFields).OfferService, "the first version of an app that can serve")
	require.False(t, install(testAppOptions{serve: true, version: "1.1.0"}, approvedInstallFields).OfferService, "an update")

	// Another organization's first install of the same version gets its own offer.
	org2 := map[string]string{"user_id": "user-2", "organization_id": "org-2"}
	require.True(t, install(testAppOptions{serve: true}, org2).OfferService)

	// An organization that already shares a service of the app gets none.
	require.NoError(t, env.db.CreateGuild(&store.GuildModel{ID: "shared", Name: "shared", OrganizationID: "org-3", CreatedBy: "user-3",
		Status: store.GuildStatusStopped, Properties: store.JSONB{serviceProperty: true, serviceSharedProperty: true,
			guild.AppRecordKey: map[string]interface{}{"id": "com.example.echo", "version": "0.9.0"}}}))
	org3 := map[string]string{"user_id": "user-3", "organization_id": "org-3"}
	require.False(t, install(testAppOptions{serve: true}, org3).OfferService)

	// A caller who may not share is offered nothing.
	srv := &Server{store: env.db}
	require.False(t, srv.offerService(buildTestApp(t, testAppOptions{id: "com.example.new", serve: true}), "org-1", false))
	require.True(t, srv.offerService(buildTestApp(t, testAppOptions{id: "com.example.new", serve: true}), "org-1", true))
}

func TestConcurrentInstallsOfAnAppOfferAServiceOnce(t *testing.T) {
	env := newAppTestEnv(t, emptyHostRegistry)
	t.Setenv("FORGE_IDENTITY_MODE", "local")
	versions := []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0"}
	results := make([]*httptest.ResponseRecorder, len(versions))
	var wg sync.WaitGroup
	for i, version := range versions {
		pkg := buildTestApp(t, testAppOptions{serve: true, version: version})
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = env.upload(t, "/catalog/apps", pkg, approvedInstallFields)
		}(i)
	}
	wg.Wait()
	offers := 0
	for _, rr := range results {
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		if decodeJSON[AppInstallResult](t, rr).OfferService {
			offers++
		}
	}
	require.Equal(t, 1, offers, "only the first of installs at once is the organization's first version")
}

func TestStoreInstallNeedsThePermissionAndOffersAService(t *testing.T) {
	env := newStoreTestEnv(t)
	t.Setenv("FORGE_IDENTITY_MODE", "local")
	fake := newFakeStore(t)
	fake.publish(t, buildTestApp(t, testAppOptions{serve: true}), "1.0.0")
	info := env.addStore(t, fake.server.URL+"/")
	base := "/catalog/app-stores/" + info.ID + "/apps/com.example.echo/1.0.0/install"

	t.Setenv("FORGE_IDENTITY_MODE", "header")
	t.Setenv(trustRoleHeaderEnv, "1")
	member := map[string]string{effectiveUserHeader: "user-1", effectiveOrgHeader: "org-1"}
	rr := env.send(http.MethodPost, base, map[string]string{}, member)
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	require.Equal(t, PermissionOrgServicesShare, refusedPermission(t, rr))

	admin := map[string]string{effectiveUserHeader: "user-1", effectiveOrgHeader: "org-1", effectiveRoleHeader: roleOrgAdmin}
	rr = env.send(http.MethodPost, base, map[string]string{}, admin)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	require.True(t, decodeJSON[AppInstallResult](t, rr).OfferService)
}

func TestFileInstallNeedsThePermissionOutsideLocalIdentity(t *testing.T) {
	env := newAppTestEnv(t, emptyHostRegistry)
	t.Setenv("FORGE_IDENTITY_MODE", "header")
	t.Setenv(trustRoleHeaderEnv, "1")
	member := map[string]string{effectiveUserHeader: "user-1", effectiveOrgHeader: "org-1"}
	rr := env.uploadAs(t, "/catalog/apps", "1.0.0", member)
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	require.Equal(t, PermissionOrgServicesShare, refusedPermission(t, rr))

	admin := map[string]string{effectiveUserHeader: "user-1", effectiveOrgHeader: "org-1", effectiveRoleHeader: roleOrgAdmin}
	rr = env.uploadAs(t, "/catalog/apps", "1.0.0", admin)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
}

// A shared service its owner stopped, or whose start failed (the restart
// loop's serviceShouldRun), stays among the choices but is never the default
// and never meets a new launch's requirement; a running one comes first.
func TestADownSharedServiceIsNeverTheDefault(t *testing.T) {
	cases := map[string]func(t *testing.T, s store.Store, id string){
		"stopped": func(t *testing.T, s store.Store, id string) {
			require.NoError(t, s.UpdateGuildStatus(id, store.GuildStatusStopped))
		},
		"given up": func(t *testing.T, s store.Store, id string) {
			require.NoError(t, s.SetGuildError(id, store.NullableJSON(`{"message":"could not start"}`)))
		},
	}
	for name, down := range cases {
		t.Run(name, func(t *testing.T) {
			s := newFixtureStore(t)
			srv := NewServer(s, nil, nil, nil, nil, ":0")
			installDependencyManifest(t, s, "org", dependencyManifest("ai.example.scholar", "Scholar", "2.2.0"))
			addServiceAt(t, s, "svc-down", "ben", "2.2.0", "2026-12-10T00:00:00Z")
			shareService(t, s, "svc-down")
			down(t, s, "svc-down")

			services, err := usableServices(s, "org", "ai.example.scholar", "ana")
			require.NoError(t, err)
			require.Equal(t, []string{"svc-down"}, serviceIDs(services), "it stays among the choices")
			require.Nil(t, defaultService(services, "ana"))

			optional := []serviceField{{Field: "research_guild_id", AppID: "ai.example.scholar"}}
			configuration := map[string]interface{}{}
			require.NoError(t, fillServiceFields(s, optional, configuration, "org", "ana"))
			require.Equal(t, defaultServiceGuildID("org", "ai.example.scholar", "ana"), configuration["research_guild_id"],
				"an optional field falls back to starting the person's own")

			required := []serviceField{{Field: "research_guild_id", AppID: "ai.example.scholar", Version: ">=2.0.0 <3.0.0", Required: true}}
			configuration = map[string]interface{}{}
			require.NoError(t, fillServiceFields(s, required, configuration, "org", "ana"))
			require.Equal(t, "", configuration["research_guild_id"])

			// Chosen anyway, it doesn't meet the requirement of a new launch:
			// the Start row starts the person's own.
			response := LaunchPreflightResponse{Ready: true, Status: "ready"}
			srv.addAppDependencyRequirements(&response, &protocol.GuildSpec{}, "org", effectContext{ownerID: "ana"}.withBindings(dependentBindings("svc-down")))
			start := appDependencyOf(t, response)
			require.NotNil(t, start)
			require.Equal(t, appDependencyNoService, start.AppDependency.Reason)
			require.NotNil(t, start.Action)

			// A chat already bound to it keeps its binding: it gets Forge's
			// answer when it asks the service.
			stored := LaunchPreflightResponse{Ready: true, Status: "ready"}
			sctx := effectContext{ownerID: "ana", stored: true}.withBindings(dependentBindings("svc-down"))
			srv.addAppDependencyRequirements(&stored, &protocol.GuildSpec{}, "org", sctx)
			require.Nil(t, appDependencyOf(t, stored))

			// With another shared service that runs, that one is the default.
			addServiceAt(t, s, "svc-up", "cara", "2.2.0", "2026-12-01T00:00:00Z")
			shareService(t, s, "svc-up")
			configuration = map[string]interface{}{}
			require.NoError(t, fillServiceFields(s, required, configuration, "org", "ana"))
			require.Equal(t, "svc-up", configuration["research_guild_id"])
		})
	}
}

func TestSharedServicesThatRunComeBeforeNewerOnesThatDont(t *testing.T) {
	s := newFixtureStore(t)
	addService(t, s, "running-old", "ben", "ai.example.scholar", "2026-12-01T00:00:00Z", store.GuildStatusRunning)
	addService(t, s, "starting-newer", "cara", "ai.example.scholar", "2026-12-05T00:00:00Z", store.GuildStatusStarting)
	addService(t, s, "stopped-newest", "dan", "ai.example.scholar", "2026-12-10T00:00:00Z", store.GuildStatusStopped)
	addService(t, s, "failed-newest", "fay", "ai.example.scholar", "2026-12-11T00:00:00Z", store.GuildStatusError)
	require.NoError(t, s.SetGuildError("failed-newest", store.NullableJSON(`{"message":"blocked"}`)))
	addService(t, s, "ana-stopped", "ana", "ai.example.scholar", "2026-11-01T00:00:00Z", store.GuildStatusStopped)
	for _, id := range []string{"running-old", "starting-newer", "stopped-newest", "failed-newest"} {
		shareService(t, s, id)
	}

	services, err := usableServices(s, "org", "ai.example.scholar", "eve")
	require.NoError(t, err)
	require.Equal(t, []string{"running-old", "starting-newer", "failed-newest", "stopped-newest"}, serviceIDs(services))
	require.Equal(t, "running-old", defaultService(services, "eve").ID)

	services, err = usableServices(s, "org", "ai.example.scholar", "ana")
	require.NoError(t, err)
	require.Equal(t, "ana-stopped", defaultService(services, "ana").ID, "the person's own comes first, stopped or not: they can start it")
}
