package api

import (
	"context"
	"testing"

	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
)

func gatewaySpec(inputFormats ...interface{}) map[string]interface{} {
	return map[string]interface{}{
		"agents": []interface{}{
			map[string]interface{}{"class_name": "rustic_ai.core.agents.utils.user_proxy_agent.UserProxyAgent"},
			map[string]interface{}{
				"class_name": "rustic_ai.core.guild.g2g.gateway_agent.GatewayAgent",
				"properties": map[string]interface{}{"input_formats": inputFormats},
			},
		},
	}
}

func TestBlueprintCanServeNeedsAGatewayThatTakesRequests(t *testing.T) {
	if !blueprintCanServe(gatewaySpec("app.Request")) {
		t.Fatal("a gateway agent with input formats can serve")
	}
	if blueprintCanServe(gatewaySpec()) {
		t.Fatal("a gateway that takes no requests (a consumer's) can't serve")
	}
	if blueprintCanServe(map[string]interface{}{"agents": []interface{}{}}) {
		t.Fatal("a blueprint without a gateway can't serve")
	}
	enabled := map[string]interface{}{"gateway": map[string]interface{}{"enabled": true, "input_formats": []interface{}{"app.Request"}}}
	if !blueprintCanServe(enabled) {
		t.Fatal("an enabled gateway with input formats can serve")
	}
}

func TestDefaultServiceGuildIDIsStableAndPerPerson(t *testing.T) {
	a := defaultServiceGuildID("org", "app", "ana")
	if a != defaultServiceGuildID("org", "app", "ana") {
		t.Fatal("the id must be the same on every call, so two launches meet on one guild")
	}
	if a == defaultServiceGuildID("org", "app", "ben") || a == defaultServiceGuildID("org", "other", "ana") {
		t.Fatal("each person and app gets their own")
	}
	if err := guild.ValidateID(a); err != nil {
		t.Fatalf("the id must be a valid guild id: %v", err)
	}
}

func serviceSchema() map[string]interface{} {
	return map[string]interface{}{"properties": map[string]interface{}{
		"research_guild_id": map[string]interface{}{
			"type": "string", "x-rustic-service": map[string]interface{}{"app": "ai.example.scholar"},
		},
		"name": map[string]interface{}{"type": "string"},
	}}
}

func addService(t *testing.T, s store.Store, id, owner, appID, startedAt string, status store.GuildStatus) {
	t.Helper()
	properties := store.JSONB{
		serviceProperty:    true,
		guild.AppRecordKey: map[string]interface{}{"id": appID, "version": "1.0.0"},
	}
	if startedAt != "" {
		properties[serviceStartedAtProperty] = startedAt
	}
	if err := s.CreateGuild(&store.GuildModel{ID: id, Name: id, OrganizationID: "org", CreatedBy: owner, Status: status, Properties: properties}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddUserToGuild(id, owner); err != nil {
		t.Fatal(err)
	}
}

func TestFillServiceFieldsPicksThePersonsMostRecentService(t *testing.T) {
	s := newFixtureStore(t)
	addService(t, s, "older", "ana", "ai.example.scholar", "2026-12-01T00:00:00Z", store.GuildStatusStopped)
	addService(t, s, "newer", "ana", "ai.example.scholar", "2026-12-10T00:00:00Z", store.GuildStatusRunning)
	addService(t, s, "bens", "ben", "ai.example.scholar", "2026-12-12T00:00:00Z", store.GuildStatusRunning)
	addService(t, s, "other-app", "ana", "ai.example.todo", "2026-12-14T00:00:00Z", store.GuildStatusRunning)

	configuration := map[string]interface{}{"research_guild_id": ""}
	if err := fillServiceFields(s, serviceFieldSpecs(serviceSchema(), nil), configuration, "org", "ana"); err != nil {
		t.Fatal(err)
	}
	if got := configuration["research_guild_id"]; got != "newer" {
		t.Fatalf("an empty field takes the most recently started of the person's services of the app, got %v", got)
	}

	configuration = map[string]interface{}{"research_guild_id": "older"}
	if err := fillServiceFields(s, serviceFieldSpecs(serviceSchema(), nil), configuration, "org", "ana"); err != nil {
		t.Fatal(err)
	}
	if got := configuration["research_guild_id"]; got != "older" {
		t.Fatalf("a chosen service of the person's is kept, got %v", got)
	}

	configuration = map[string]interface{}{"research_guild_id": "bens"}
	if err := fillServiceFields(s, serviceFieldSpecs(serviceSchema(), nil), configuration, "org", "ana"); err != nil {
		t.Fatal(err)
	}
	if got := configuration["research_guild_id"]; got != "newer" {
		t.Fatalf("someone else's service is never used, got %v", got)
	}
}

func TestFillServiceFieldsWithoutServicesOrTheApp(t *testing.T) {
	s := newFixtureStore(t)
	configuration := map[string]interface{}{}
	if err := fillServiceFields(s, serviceFieldSpecs(serviceSchema(), nil), configuration, "org", "ana"); err != nil {
		t.Fatal(err)
	}
	if got := configuration["research_guild_id"]; got != "" {
		t.Fatalf("an app that isn't installed leaves the field empty, got %v", got)
	}

	if err := s.CreateAppInstall(&store.AppInstall{AppID: "ai.example.scholar", Version: "1.0.0", BlueprintID: "bp", OrgID: "org", Manifest: store.JSONB{}}); err != nil {
		t.Fatal(err)
	}
	configuration = map[string]interface{}{}
	if err := fillServiceFields(s, serviceFieldSpecs(serviceSchema(), nil), configuration, "org", "ana"); err != nil {
		t.Fatal(err)
	}
	if got := configuration["research_guild_id"]; got != defaultServiceGuildID("org", "ai.example.scholar", "ana") {
		t.Fatalf("with the app installed and no service yet, the field names the one the launch will start, got %v", got)
	}
}

func TestGuildListMarksServicesAndTheirApp(t *testing.T) {
	s := newFixtureStore(t)
	addService(t, s, "svc", "ana", "ai.example.scholar", "", store.GuildStatusRunning)
	if err := s.CreateGuild(&store.GuildModel{ID: "chat", Name: "chat", OrganizationID: "org", CreatedBy: "ana", Status: store.GuildStatusRunning}); err != nil {
		t.Fatal(err)
	}
	models := []store.GuildModel{}
	for _, id := range []string{"svc", "chat"} {
		model, err := s.GetGuild(id)
		if err != nil {
			t.Fatal(err)
		}
		models = append(models, *model)
	}
	entries := buildGuildListWithBlueprints(context.Background(), s, nil, models, "")
	if entries[0]["service"] != true || entries[0]["app_id"] != "ai.example.scholar" {
		t.Fatalf("a service is marked with its app: %v", entries[0])
	}
	if entries[1]["service"] != false {
		t.Fatalf("a chat is not a service: %v", entries[1])
	}
}

func TestRelaunchStartsAStoppedServiceButNotAStoppedChat(t *testing.T) {
	env := newUpgradeTestEnv(t)
	addService(t, env.db, "svc-stopped", "ana", "ai.example.scholar", "", store.GuildStatusStopped)
	if err := env.db.CreateGuild(&store.GuildModel{ID: "chat-stopped", Name: "chat", OrganizationID: "org", CreatedBy: "ana", Status: store.GuildStatusStopped}); err != nil {
		t.Fatal(err)
	}

	rr := env.call(t, "POST", "/api/guilds/chat-stopped/relaunch", nil)
	if rr.Code != 400 {
		t.Fatalf("a stopped chat stays stopped: %d %s", rr.Code, rr.Body.String())
	}

	rr = env.call(t, "POST", "/api/guilds/svc-stopped/relaunch", nil)
	if rr.Code != 200 {
		t.Fatalf("a stopped service starts again: %d %s", rr.Code, rr.Body.String())
	}
	model, err := env.db.GetGuild("svc-stopped")
	if err != nil {
		t.Fatal(err)
	}
	if model.Status == store.GuildStatusStopped {
		t.Fatal("the service is no longer stopped")
	}
	if _, ok := model.Properties[serviceStartedAtProperty].(string); !ok {
		t.Fatal("its start is recorded, so launches offer it first")
	}
}

func TestMaterializeAsServiceOnlyForAnAppThatCanServe(t *testing.T) {
	s := newFixtureStore(t)
	id := "g1"
	req := LaunchGuildFromBlueprintRequest{GuildID: &id, GuildName: "Scholar", UserID: "ana", OrgID: "org", AsService: true}
	serving := &store.Blueprint{ID: "bp-serve", Spec: store.JSONB(gatewaySpec("app.Request"))}
	serving.Spec["name"] = "Scholar"
	launch, err := materializeBlueprintLaunch(s, serving, req)
	if err != nil {
		t.Fatal(err)
	}
	if launch.Spec.Properties[serviceProperty] != true {
		t.Fatal("a launch as a service marks the guild")
	}
	plain := &store.Blueprint{ID: "bp-plain", Spec: store.JSONB{"name": "Chat", "agents": []interface{}{}}}
	if _, err := materializeBlueprintLaunch(s, plain, req); err == nil {
		t.Fatal("an app that can't serve can't be launched as a service")
	}
}

func TestLaunchFormListsThePersonsServices(t *testing.T) {
	s := newFixtureStore(t)
	addService(t, s, "older", "ana", "ai.example.scholar", "2026-12-01T00:00:00Z", store.GuildStatusStopped)
	addService(t, s, "newer", "ana", "ai.example.scholar", "2026-12-10T00:00:00Z", store.GuildStatusRunning)
	spec := store.JSONB{"configuration_schema": serviceSchema()}
	out := withServiceChoices(s, spec, nil, "org", "ana")
	field := out["configuration_schema"].(map[string]interface{})["properties"].(map[string]interface{})["research_guild_id"].(map[string]interface{})
	choices := field[serviceAnnotationKey].(map[string]interface{})[serviceChoicesKey].([]interface{})
	if len(choices) != 2 || choices[0].(map[string]interface{})["id"] != "newer" {
		t.Fatalf("the person's services, the most recent first: %v", choices)
	}
	original := spec["configuration_schema"].(map[string]interface{})["properties"].(map[string]interface{})["research_guild_id"].(map[string]interface{})
	if _, listed := original[serviceAnnotationKey].(map[string]interface{})[serviceChoicesKey]; listed {
		t.Fatal("the blueprint's own spec is not changed")
	}
}

func rangedSchema(required bool) map[string]interface{} {
	return map[string]interface{}{"properties": map[string]interface{}{
		"research_guild_id": map[string]interface{}{
			"type": "string", "x-rustic-service": map[string]interface{}{"app": "ai.example.scholar", "version": ">=2.0.0 <3.0.0", "required": required},
		},
	}}
}

func addServiceAt(t *testing.T, s store.Store, id, owner, version, startedAt string) {
	t.Helper()
	addService(t, s, id, owner, "ai.example.scholar", startedAt, store.GuildStatusRunning)
	model, err := s.GetGuild(id)
	if err != nil {
		t.Fatal(err)
	}
	model.Properties[guild.AppRecordKey] = map[string]interface{}{"id": "ai.example.scholar", "version": version}
	if err := s.UpdateGuildProperties(id, model.Properties); err != nil {
		t.Fatal(err)
	}
}

func TestFillServiceFieldsOffersOnlyServicesInRange(t *testing.T) {
	s := newFixtureStore(t)
	addServiceAt(t, s, "old", "ana", "1.4.0", "2026-12-12T00:00:00Z")
	addServiceAt(t, s, "fits", "ana", "2.3.0", "2026-12-01T00:00:00Z")
	configuration := map[string]interface{}{"research_guild_id": "old"}
	if err := fillServiceFields(s, serviceFieldSpecs(rangedSchema(false), nil), configuration, "org", "ana"); err != nil {
		t.Fatal(err)
	}
	if got := configuration["research_guild_id"]; got != "fits" {
		t.Fatalf("a service outside the range is never bound, got %v", got)
	}
}

func TestFillServiceFieldsLeavesARequiredFieldWithoutAServiceEmpty(t *testing.T) {
	s := newFixtureStore(t)
	if err := s.CreateAppInstall(&store.AppInstall{AppID: "ai.example.scholar", Version: "2.1.0", BlueprintID: "bp", OrgID: "org", Manifest: store.JSONB{}}); err != nil {
		t.Fatal(err)
	}
	configuration := map[string]interface{}{}
	if err := fillServiceFields(s, serviceFieldSpecs(rangedSchema(true), nil), configuration, "org", "ana"); err != nil {
		t.Fatal(err)
	}
	if got := configuration["research_guild_id"]; got != "" {
		t.Fatalf("a required service is started by the person, never named before it exists, got %v", got)
	}
	configuration = map[string]interface{}{}
	if err := fillServiceFields(s, serviceFieldSpecs(rangedSchema(false), nil), configuration, "org", "ana"); err != nil {
		t.Fatal(err)
	}
	if got := configuration["research_guild_id"]; got != defaultServiceGuildID("org", "ai.example.scholar", "ana") {
		t.Fatalf("an optional one still names the service the launch starts, got %v", got)
	}
}

func TestKeptServiceFieldsComeFromTheBindingsTable(t *testing.T) {
	scholar := func(field string, required bool) serviceField {
		return serviceField{Field: field, AppID: "ai.example.scholar", Version: ">=2.0.0", Required: required}
	}
	row := func(field, bound string) store.GuildBinding {
		return store.GuildBinding{GuildID: "chat", Field: field, BoundGuildID: bound, AppID: "ai.example.scholar", Required: true}
	}

	// The binding is kept, whatever the request says.
	configuration := map[string]interface{}{"research_guild_id": "someone-elses"}
	needed := keptServiceFields([]store.GuildBinding{row("research_guild_id", "svc-1")}, []serviceField{scholar("research_guild_id", true)}, configuration)
	if len(needed) != 0 || configuration["research_guild_id"] != "svc-1" {
		t.Fatalf("a guild only ever uses the service it was launched with: %v %v", configuration, needed)
	}

	// A renamed field follows when the new version has one field for the app.
	configuration = map[string]interface{}{}
	needed = keptServiceFields([]store.GuildBinding{row("old_name", "svc-1")}, []serviceField{scholar("new_name", true)}, configuration)
	if len(needed) != 0 || configuration["new_name"] != "svc-1" {
		t.Fatalf("the binding follows a renamed field: %v %v", configuration, needed)
	}

	// With two fields for the app, neither takes it: both are Needed.
	configuration = map[string]interface{}{}
	needed = keptServiceFields([]store.GuildBinding{row("old_name", "svc-1")}, []serviceField{scholar("a", false), scholar("b", false)}, configuration)
	if len(needed) != 2 || configuration["a"] != "" || configuration["b"] != "" {
		t.Fatalf("an ambiguous rename is Needed: %v %v", configuration, needed)
	}

	// A newly required dependency with none bound is Needed, never bound.
	configuration = map[string]interface{}{"research_guild_id": "svc-newest"}
	needed = keptServiceFields(nil, []serviceField{scholar("research_guild_id", true)}, configuration)
	if len(needed) != 1 || configuration["research_guild_id"] != "" {
		t.Fatalf("a new required dependency is Needed: %v %v", configuration, needed)
	}
	// A new optional one runs without.
	configuration = map[string]interface{}{}
	if needed = keptServiceFields(nil, []serviceField{scholar("research_guild_id", false)}, configuration); len(needed) != 0 {
		t.Fatalf("a new optional dependency isn't Needed: %v", needed)
	}
}

func TestLaterMaterializationIgnoresARequestValueForAServiceField(t *testing.T) {
	s := newFixtureStore(t)
	addServiceAt(t, s, "svc-bound", "ana", "2.3.0", "2026-12-01T00:00:00Z")
	addServiceAt(t, s, "svc-newer", "ana", "2.4.0", "2026-12-12T00:00:00Z")
	if err := s.ReplaceGuildBindings("chat", []store.GuildBinding{{Field: "research_guild_id", BoundGuildID: "svc-bound", AppID: "ai.example.scholar", OrgID: "org"}}); err != nil {
		t.Fatal(err)
	}
	blueprint := &store.Blueprint{ID: "bp-chat", Spec: store.JSONB{"name": "Chat", "agents": []interface{}{}, "configuration_schema": rangedSchema(false)}}
	id := "chat"
	req := LaunchGuildFromBlueprintRequest{GuildID: &id, GuildName: "Chat", UserID: "ana", OrgID: "org",
		Configuration: map[string]interface{}{"research_guild_id": "svc-newer"}}
	launch, err := materializeBlueprintLaunchWith(s, blueprint, req, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if got := launch.Spec.Configuration["research_guild_id"]; got != "svc-bound" {
		t.Fatalf("an update takes the service from the table, not the request: %v", got)
	}
	if len(launch.Bindings) != 1 || launch.Bindings[0].GuildID != "svc-bound" {
		t.Fatalf("bindings: %+v", launch.Bindings)
	}
	// A first launch takes no binding from the table, and never someone
	// else's service from the request.
	addServiceAt(t, s, "svc-bens", "ben", "2.5.0", "2026-12-13T00:00:00Z")
	other := "chat-2"
	req = LaunchGuildFromBlueprintRequest{GuildID: &other, GuildName: "Chat", UserID: "ana", OrgID: "org",
		Configuration: map[string]interface{}{"research_guild_id": "svc-bens"}}
	launch, err = materializeBlueprintLaunch(s, blueprint, req)
	if err != nil {
		t.Fatal(err)
	}
	if got := launch.Spec.Configuration["research_guild_id"]; got != "svc-newer" {
		t.Fatalf("a first launch binds the person's own newest service, got %v", got)
	}
	if _, set := launch.Spec.Properties[legacyRequiresProperty]; set {
		t.Fatal("bindings are not kept in the guild's properties")
	}
}

func TestNewServiceGuildIDIsTheDefaultOnlyWhenFree(t *testing.T) {
	s := newFixtureStore(t)
	id := newServiceGuildID(s, "org", "ai.example.scholar", "ana")
	if id != defaultServiceGuildID("org", "ai.example.scholar", "ana") {
		t.Fatalf("a free default id is used: %s", id)
	}
	if err := s.CreateGuild(&store.GuildModel{ID: id, Name: "taken", OrganizationID: "org", CreatedBy: "ben"}); err != nil {
		t.Fatal(err)
	}
	next := newServiceGuildID(s, "org", "ai.example.scholar", "ana")
	if next == id || !reservedGuildID(next) || next != newServiceGuildID(s, "org", "ai.example.scholar", "ana") {
		t.Fatalf("a taken default gives way to a stable fresh svc- id: %s", next)
	}
}
