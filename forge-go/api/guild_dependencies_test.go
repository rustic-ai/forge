package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

// Guild dependencies through Forge's handlers (guild-dependencies.md, "Tests
// the build must have").

func newDependencyEnv(t *testing.T) *upgradeTestEnv {
	t.Helper()
	env := newUpgradeTestEnv(t)
	env.mux.HandleFunc("POST /api/guilds/{id}/stop", env.srv.HandleStopGuild)
	env.mux.HandleFunc("POST /api/guilds", env.srv.HandleCreateGuild)
	return env
}

// depService adds a service of ai.example.scholar.
func depService(t *testing.T, db store.Store, id, owner string, status store.GuildStatus) {
	t.Helper()
	require.NoError(t, db.CreateGuild(&store.GuildModel{ID: id, Name: id, OrganizationID: "org-1", CreatedBy: owner, Status: status,
		Properties: store.JSONB{serviceProperty: true, guild.AppRecordKey: map[string]interface{}{"id": "ai.example.scholar", "version": "2.2.0"}}}))
	require.NoError(t, db.AddUserToGuild(id, owner))
}

// depGuild adds a guild bound to services, required.
func depGuild(t *testing.T, db store.Store, id, owner string, status store.GuildStatus, service bool, boundTo ...string) {
	t.Helper()
	properties := store.JSONB{}
	if service {
		properties[serviceProperty] = true
	}
	require.NoError(t, db.CreateGuild(&store.GuildModel{ID: id, Name: id, OrganizationID: "org-1", CreatedBy: owner, Status: status, Properties: properties}))
	var rows []store.GuildBinding
	for _, target := range boundTo {
		rows = append(rows, store.GuildBinding{Field: "f-" + target, BoundGuildID: target, AppID: "ai.example.scholar", Version: ">=2.0.0", Required: true, OrgID: "org-1"})
	}
	require.NoError(t, db.ReplaceGuildBindings(id, rows))
}

func managerRunning(t *testing.T, env *upgradeTestEnv, guildID string) {
	t.Helper()
	require.NoError(t, testWriteStatus(context.Background(), env.status, guildID, guildID+"#manager_agent",
		&supervisor.AgentStatusJSON{State: "running", Timestamp: time.Now()}, time.Hour))
}

func stopBody(t *testing.T, env *upgradeTestEnv, guildID string) (int, map[string]interface{}) {
	t.Helper()
	rr := env.call(t, http.MethodPost, "/api/guilds/"+guildID+"/stop", map[string]string{"user_id": "user-1"})
	var body map[string]interface{}
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	return rr.Code, body
}

func requiredByIDs(body map[string]interface{}) []string {
	var ids []string
	list, _ := body["required_by"].([]interface{})
	for _, raw := range list {
		entry, _ := raw.(map[string]interface{})
		ids = append(ids, entry["id"].(string))
	}
	return ids
}

func TestStopOfAServiceIsRefusedWhileItsOwnersDependentsRunThenSucceedsAfterTheirStops(t *testing.T) {
	env := newDependencyEnv(t)
	depService(t, env.db, "svc-a", "user-1", store.GuildStatusRunning)
	depGuild(t, env.db, "svc-b", "user-1", store.GuildStatusRunning, true, "svc-a")
	depGuild(t, env.db, "chat", "user-1", store.GuildStatusRunning, false, "svc-b")
	depGuild(t, env.db, "chat-stopped", "user-1", store.GuildStatusStopped, false, "svc-a")
	depGuild(t, env.db, "bens-chat", "ben", store.GuildStatusRunning, false, "svc-a")
	for _, id := range []string{"svc-b", "chat", "bens-chat"} {
		managerRunning(t, env, id)
	}

	code, body := stopBody(t, env, "svc-a")
	require.Equal(t, http.StatusConflict, code, body)
	require.Equal(t, "service_required", body["code"])
	require.Equal(t, []string{"chat", "svc-b"}, requiredByIDs(body), "dependents of dependents first, the stopped one left out")
	require.EqualValues(t, 1, body["required_by_others"], "another person's chat is counted, not named")
	svc, err := env.db.GetGuild("svc-a")
	require.NoError(t, err)
	require.Equal(t, store.GuildStatusRunning, svc.Status, "a refused stop writes nothing")

	// Studio stops them in that order: marked stopping at once, their
	// managers still up. The service's stop right after succeeds, and other
	// people's chats don't hold it back.
	require.NoError(t, env.db.UpdateGuildStatus("chat", store.GuildStatusStopping))
	require.NoError(t, env.db.UpdateGuildStatus("svc-b", store.GuildStatusStopping))
	code, body = stopBody(t, env, "svc-a")
	require.Equal(t, http.StatusAccepted, code, body)
}

func TestStopOfAServiceWaitsForADependentsOpeningUnderTheServiceLock(t *testing.T) {
	env := newDependencyEnv(t)
	depService(t, env.db, "svc", "user-1", store.GuildStatusRunning)
	// A chat whose manager is down: it doesn't hold the stop back until it is
	// opened.
	depGuild(t, env.db, "chat", "user-1", store.GuildStatusRunning, false, "svc")

	_, unlock := env.srv.lockServices(context.Background(), []string{"svc"})
	done := make(chan int, 1)
	go func() {
		code, _ := stopBody(t, env, "svc")
		done <- code
	}()
	select {
	case code := <-done:
		t.Fatalf("the stop ran while the chat's opening held the service's lock: %d", code)
	case <-time.After(100 * time.Millisecond):
	}
	// The opening writes the chat's status under the lock, then lets go.
	require.NoError(t, env.db.CommitDependentStart("chat", []string{"svc"}, nil, store.GuildStatusRequested, nil))
	unlock()
	select {
	case code := <-done:
		require.Equal(t, http.StatusConflict, code, "a chat that is starting holds the service's stop back")
	case <-time.After(5 * time.Second):
		t.Fatal("the stop never ran")
	}
}

func TestOpeningAChatRefusedWhileARequiredServiceIsStopping(t *testing.T) {
	env := newDependencyEnv(t)
	depService(t, env.db, "svc", "user-1", store.GuildStatusStopping)
	depGuild(t, env.db, "chat", "user-1", store.GuildStatusRunning, false, "svc")
	rr := env.call(t, http.MethodPost, "/api/guilds/chat/relaunch", nil)
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
}

func TestOpeningAChatStartsOnlyItsOwnersBoundServices(t *testing.T) {
	env := newDependencyEnv(t)
	depService(t, env.db, "svc-own", "user-1", store.GuildStatusStopped)
	depService(t, env.db, "svc-shared", "ben", store.GuildStatusStopped)
	shareService(t, env.db, "svc-shared")
	depGuild(t, env.db, "chat", "user-1", store.GuildStatusRunning, false, "svc-own")
	// Another person's service, shared with the organization: the chat may
	// use it, but opening the chat never starts it.
	rows, err := env.db.ListGuildBindings("chat")
	require.NoError(t, err)
	rows = append(rows, store.GuildBinding{Field: "g", BoundGuildID: "svc-shared", AppID: "ai.example.scholar", OrgID: "org-1"})
	require.NoError(t, env.db.ReplaceGuildBindings("chat", rows))

	rr := env.call(t, http.MethodPost, "/api/guilds/chat/relaunch", nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	own, err := env.db.GetGuild("svc-own")
	require.NoError(t, err)
	require.NotEqual(t, store.GuildStatusStopped, own.Status, "the owner's own service starts with the chat")
	shared, err := env.db.GetGuild("svc-shared")
	require.NoError(t, err)
	require.Equal(t, store.GuildStatusStopped, shared.Status, "a service its owner stopped stays stopped")
}

func TestDeleteOfAServiceIsRefusedByAnyDependent(t *testing.T) {
	env := newDependencyEnv(t)
	t.Setenv("FORGE_IDENTITY_MODE", "local")
	depService(t, env.db, "svc", "user-1", store.GuildStatusStopped)
	depGuild(t, env.db, "chat-stopped", "user-1", store.GuildStatusStopped, false, "svc")
	depGuild(t, env.db, "bens-chat", "ben", store.GuildStatusStopped, false, "svc")

	rr := env.call(t, http.MethodDelete, "/api/guilds/svc", nil)
	if rr.Code == http.StatusNotImplemented {
		t.Skip("guild deletion is off here")
	}
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	var body map[string]interface{}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	require.Equal(t, "service_in_use", body["code"])
	require.Equal(t, []string{"chat-stopped"}, requiredByIDs(body))
	require.EqualValues(t, 1, body["required_by_others"])
	entry := body["required_by"].([]interface{})[0].(map[string]interface{})
	require.Equal(t, true, entry["direct"])
	_, err := env.db.GetGuild("svc")
	require.NoError(t, err, "the service is kept")
}

func TestGuildListCarriesTheOwnersDependentsTransitivelyWithDirect(t *testing.T) {
	env := newDependencyEnv(t)
	depService(t, env.db, "svc-a", "user-1", store.GuildStatusRunning)
	depGuild(t, env.db, "svc-b", "user-1", store.GuildStatusStopped, true, "svc-a")
	depGuild(t, env.db, "chat", "user-1", store.GuildStatusStopped, false, "svc-b")
	depGuild(t, env.db, "bens-chat", "ben", store.GuildStatusRunning, false, "svc-a")
	svc, err := env.db.GetGuild("svc-a")
	require.NoError(t, err)
	entries := buildGuildListWithBlueprints(context.Background(), env.db, env.status, []store.GuildModel{*svc}, "user-1")
	list := entries[0]["required_by"].([]RequiredByGuild)
	require.Len(t, list, 2)
	require.Equal(t, "chat", list[0].ID)
	require.False(t, list[0].Direct)
	require.Equal(t, "svc-b", list[1].ID)
	require.True(t, list[1].Direct)
	require.True(t, list[1].Service)
	require.Equal(t, 1, entries[0]["required_by_others"])
}

func TestCreateGuildRefusesSvcIDsAndAForgedBinding(t *testing.T) {
	env := newDependencyEnv(t)
	depService(t, env.db, "svc", "user-1", store.GuildStatusRunning)
	spec := func(id string) map[string]interface{} {
		return map[string]interface{}{"spec": map[string]interface{}{
			"id": id, "name": "forged", "description": "d", "agents": []interface{}{},
			"properties": map[string]interface{}{legacyRequiresProperty: []interface{}{
				map[string]interface{}{"field": "f", "guild_id": "svc", "app_id": "ai.example.scholar", "required": true},
			}},
		}, "org_id": "org-1", "user_id": "user-1"}
	}
	rr := env.call(t, http.MethodPost, "/api/guilds", spec("svc-mine"))
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "ids beginning svc- are reserved")

	rr = env.call(t, http.MethodPost, "/api/guilds", spec("forged-chat"))
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	rows, err := env.db.ListGuildBindings("forged-chat")
	require.NoError(t, err)
	require.Empty(t, rows, "nothing a caller sends records a binding")
	code, body := stopBody(t, env, "svc")
	require.Equal(t, http.StatusAccepted, code, body)
}

func TestCommitFirstLaunchRefusesAStoppingRequiredService(t *testing.T) {
	env := newDependencyEnv(t)
	depService(t, env.db, "svc", "user-1", store.GuildStatusStopping)
	bindings := []serviceBinding{{Field: "f", GuildID: "svc", AppID: "ai.example.scholar", Required: true}}
	created := false
	_, err := env.srv.commitFirstLaunch(context.Background(), "new-chat", bindings, "org-1", "user-1", func(context.Context) (*store.GuildModel, error) {
		created = true
		return nil, nil
	})
	require.ErrorIs(t, err, errBoundServiceStopping)
	require.False(t, created)
	rows, err := env.db.ListGuildBindings("new-chat")
	require.NoError(t, err)
	require.Empty(t, rows)

	// A usable service is recorded once the guild exists; another person's
	// value isn't bound.
	require.NoError(t, env.db.UpdateGuildStatus("svc", store.GuildStatusRunning))
	managerRunning(t, env, "svc")
	depService(t, env.db, "svc-bens", "ben", store.GuildStatusRunning)
	bindings = append(bindings, serviceBinding{Field: "g", GuildID: "svc-bens", AppID: "ai.example.scholar"})
	model, err := env.srv.commitFirstLaunch(context.Background(), "new-chat", bindings, "org-1", "user-1", func(context.Context) (*store.GuildModel, error) {
		m := &store.GuildModel{ID: "new-chat", Name: "c", OrganizationID: "org-1", CreatedBy: "user-1"}
		return m, env.db.CreateGuild(m)
	})
	require.NoError(t, err)
	rows, err = env.db.ListGuildBindings(model.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "svc", rows[0].BoundGuildID)
}

func TestBackfillFillsTheTableOnlyWithServicesTheOwnerCanUse(t *testing.T) {
	env := newDependencyEnv(t)
	depService(t, env.db, "svc-own", "user-1", store.GuildStatusRunning)
	depService(t, env.db, "svc-bens", "ben", store.GuildStatusRunning)
	org := "org-1"
	blueprint := &store.Blueprint{ID: "bp-council", Name: "Council", Exposure: store.ExposurePrivate, AuthorID: "user-1", OrganizationID: &org,
		Spec: store.JSONB{"name": "Council", "agents": []interface{}{}, "configuration_schema": map[string]interface{}{"properties": map[string]interface{}{
			"research_guild_id": map[string]interface{}{"type": "string", "x-rustic-service": map[string]interface{}{"app": "ai.example.scholar"}},
		}}}}
	created, err := env.db.CreateBlueprint(blueprint)
	require.NoError(t, err)
	blueprint = created
	chat := func(id, value string) {
		spec, _ := json.Marshal(map[string]interface{}{"configuration": map[string]interface{}{"research_guild_id": value}})
		require.NoError(t, env.db.CreateGuild(&store.GuildModel{ID: id, Name: id, OrganizationID: "org-1", CreatedBy: "user-1",
			Status: store.GuildStatusRunning, SpecData: store.RawJSON(spec),
			Properties: store.JSONB{legacyRequiresProperty: []interface{}{map[string]interface{}{"guild_id": "svc-bens"}}}}))
		require.NoError(t, env.db.AddGuildToBlueprint(blueprint.ID, id))
	}
	chat("chat-own", "svc-own")
	chat("chat-bens", "svc-bens")

	env.srv.backfillGuildBindings()
	rows, err := env.db.ListGuildBindings("chat-own")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "svc-own", rows[0].BoundGuildID)
	rows, err = env.db.ListGuildBindings("chat-bens")
	require.NoError(t, err)
	require.Empty(t, rows, "another person's service isn't bound")
	model, err := env.db.GetGuild("chat-bens")
	require.NoError(t, err)
	_, kept := model.Properties[legacyRequiresProperty]
	require.False(t, kept, "revision 2's property is removed")

	// Once: a guild filled later by hand isn't touched again.
	require.NoError(t, env.db.ReplaceGuildBindings("chat-own", nil))
	env.srv.backfillGuildBindings()
	rows, err = env.db.ListGuildBindings("chat-own")
	require.NoError(t, err)
	require.Empty(t, rows)
}

func TestDownBoundServicesListsOnlyServicesDownForGood(t *testing.T) {
	env := newDependencyEnv(t)
	// Stopped, with a running dependent: listed.
	depService(t, env.db, "svc-stopped", "user-1", store.GuildStatusStopped)
	depGuild(t, env.db, "chat-1", "user-1", store.GuildStatusRunning, false, "svc-stopped")
	managerRunning(t, env, "chat-1")
	// Crashed, the restart loop still starting it: not listed.
	depService(t, env.db, "svc-crashed", "user-1", store.GuildStatusRunning)
	depGuild(t, env.db, "chat-2", "user-1", store.GuildStatusRunning, false, "svc-crashed")
	managerRunning(t, env, "chat-2")
	// Given up on by the loop: listed.
	depService(t, env.db, "svc-given-up", "user-1", store.GuildStatusRunning)
	depGuild(t, env.db, "chat-3", "user-1", store.GuildStatusRunning, false, "svc-given-up")
	managerRunning(t, env, "chat-3")
	for i := 0; i < serviceRestartAttempts; i++ {
		env.srv.serviceRestarts.record("svc-given-up")
	}
	// Deleted: listed.
	depGuild(t, env.db, "chat-4", "user-1", store.GuildStatusRunning, false, "svc-deleted")
	managerRunning(t, env, "chat-4")
	// Stopped, its only dependent stopped: not listed.
	depService(t, env.db, "svc-unused", "user-1", store.GuildStatusStopped)
	depGuild(t, env.db, "chat-5", "user-1", store.GuildStatusStopped, false, "svc-unused")
	// Running: not listed.
	depService(t, env.db, "svc-up", "user-1", store.GuildStatusRunning)
	managerRunning(t, env, "svc-up")
	depGuild(t, env.db, "chat-6", "user-1", store.GuildStatusRunning, false, "svc-up")
	managerRunning(t, env, "chat-6")

	down, err := env.srv.downBoundServices(context.Background())
	require.NoError(t, err)
	got := map[string]DownServiceReason{}
	for _, service := range down {
		got[service.ServiceID] = service.Reason
		require.Equal(t, "org-1", service.OrganizationID)
		require.Len(t, service.Dependents, 1)
	}
	require.Equal(t, map[string]DownServiceReason{
		"svc-stopped":  DownServiceStopped,
		"svc-given-up": DownServiceCouldNotStart,
		"svc-deleted":  DownServiceDeleted,
	}, got)
}

// dependencyApp builds an app that can serve (an enabled gateway), with the
// given requirements and service field.
func dependencyApp(t *testing.T, id, name, version string, requires []app.AppRequirement, serviceFor, needs string) *app.Package {
	t.Helper()
	class := "test." + strings.ReplaceAll(id, ".", "_") + ".EchoAgent"
	spec := map[string]interface{}{
		"name": name, "description": name,
		"agents":  []interface{}{map[string]interface{}{"name": "Assistant", "description": "a", "class_name": class}},
		"gateway": map[string]interface{}{"enabled": true, "input_formats": []interface{}{"app.Request"}},
	}
	if serviceFor != "" {
		spec["configuration_schema"] = map[string]interface{}{"type": "object", "properties": map[string]interface{}{
			"research_guild_id": map[string]interface{}{"type": "string", "x-rustic-service": map[string]interface{}{"app": serviceFor}},
		}}
		spec["configuration"] = map[string]interface{}{"research_guild_id": ""}
	}
	manifest := app.Manifest{
		Schema: app.SchemaVersion, ID: id, Version: version, Publisher: "Example",
		Listing:   app.Listing{Name: name, Tagline: name, Category: "Testing"},
		Blueprint: app.BlueprintSection{Exposure: "private"},
		Requires:  app.Requires{Apps: requires},
	}
	blueprint := app.BlueprintDoc{Name: name, Description: name, Version: version, Exposure: "private", Spec: spec}
	extra := map[string][]byte{
		app.RegistryFile: []byte("entries:\n  - id: EchoAgent\n    class_name: " + class +
			"\n    runtime: uvx\n    package: " + strings.ReplaceAll(id, ".", "-") + "-" + version + "\n    network:\n      - api.example.com\n" + needsLine(needs)),
		app.AgentsFile: []byte(`{"` + class + `": {"qualified_class_name": "` + class +
			`", "agent_name": "Agent", "agent_props_schema": {"type": "object"}, "message_handlers": {}, "agent_dependencies": []}}`),
	}
	pack, err := app.NewPackage(manifest, blueprint, extra)
	require.NoError(t, err)
	return pack
}

func TestInstallAndUninstallRefusalsThroughTheHandlers(t *testing.T) {
	env := newDependencyEnv(t)
	council := dependencyApp(t, "ai.example.council", "Council", "1.0.0",
		[]app.AppRequirement{{ID: "ai.example.scholar", Version: ">=2.1.0 <3.0.0", Required: true}, {ID: "ai.example.index", Version: ">=1.0.0", Required: true}},
		"ai.example.scholar", "")
	rr := env.upload(t, "/catalog/apps", council, approvedInstallFields)
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "Council needs ai.example.scholar version 2.1 or later, before 3.0 and ai.example.index version 1.0 or later. Install them first.")

	env.install(t, dependencyApp(t, "ai.example.scholar", "Scholar", "2.2.0", nil, "", ""))
	env.install(t, dependencyApp(t, "ai.example.index", "Index", "1.0.0", nil, "", ""))
	env.install(t, council)

	rr = env.call(t, http.MethodDelete, "/catalog/apps/ai.example.scholar/2.2.0", nil)
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "Scholar 2.2.0 can't be removed: Council needs it.")
}

func TestStartLaunchesTheNewestVersionInRangeOnceItsOwnRequirementsAreMet(t *testing.T) {
	env := newDependencyEnv(t)
	env.install(t, dependencyApp(t, "ai.example.scholar", "Scholar", "2.1.0", nil, "", ""))
	env.install(t, dependencyApp(t, "ai.example.scholar", "Scholar", "2.4.0", nil, "", ""))
	env.install(t, dependencyApp(t, "ai.example.scholar", "Scholar", "3.0.0", nil, "", ""))

	// Start's row, for a launch that requires Scholar in range.
	bindings := []serviceBinding{{Field: "research_guild_id", AppID: "ai.example.scholar", Version: ">=2.0.0 <3.0.0", Required: true}}
	response := LaunchPreflightResponse{Ready: true, Status: "ready"}
	env.srv.addAppDependencyRequirements(&response, &protocol.GuildSpec{}, "org-1", effectContext{ownerID: "user-1"}.withBindings(bindings))
	require.False(t, response.Ready)
	require.Len(t, response.Requirements, 1)
	row := response.Requirements[0]
	require.Equal(t, appDependencyNoService, row.AppDependency.Reason)
	require.Equal(t, "This app needs a Scholar service to work.", row.Detail)
	require.NotNil(t, row.Action)

	id := newServiceGuildID(env.db, "org-1", "ai.example.scholar", "user-1")
	model, err := env.srv.startFirstService(context.Background(), "org-1", "ai.example.scholar", ">=2.0.0 <3.0.0", "user-1", id)
	require.NoError(t, err)
	require.Equal(t, id, model.ID)
	require.Equal(t, "2.4.0", guildAppVersion(model.Properties), "the newest installed version in range")
	require.True(t, isServiceGuild(model.Properties))

	// Now the launch's requirement is met: no row.
	bindings[0].GuildID = model.ID
	response = LaunchPreflightResponse{Ready: true, Status: "ready"}
	env.srv.addAppDependencyRequirements(&response, &protocol.GuildSpec{}, "org-1", effectContext{ownerID: "user-1"}.withBindings(bindings))
	require.Empty(t, response.Requirements)
}

func TestStartStaysDisabledUntilTheServicesOwnRequirementsAreMet(t *testing.T) {
	env := newDependencyEnv(t)
	env.install(t, dependencyApp(t, "ai.example.scholar", "Scholar", "2.4.0", nil, "", "[{key: model, type: t.Chat, scopes: [agent]}]"))

	bindings := []serviceBinding{{Field: "research_guild_id", AppID: "ai.example.scholar", Version: ">=2.0.0 <3.0.0", Required: true}}
	response := LaunchPreflightResponse{Ready: true, Status: "ready"}
	env.srv.addAppDependencyRequirements(&response, &protocol.GuildSpec{}, "org-1", effectContext{ownerID: "user-1"}.withBindings(bindings))
	require.False(t, response.Ready)
	var start *LaunchRequirement
	var forService []LaunchRequirement
	for i := range response.Requirements {
		if response.Requirements[i].Kind == appDependencyRequirementKind {
			start = &response.Requirements[i]
		} else if response.Requirements[i].ForService != nil {
			forService = append(forService, response.Requirements[i])
		}
	}
	require.NotNil(t, start)
	require.Equal(t, "This app needs a Scholar service to work. Add what Scholar needs below to start it.", start.Detail)
	require.NotEmpty(t, forService, "the service's own requirements are listed with the launch's")
	require.True(t, strings.HasPrefix(forService[0].Label, "For Scholar: "), forService[0].Label)
	require.Equal(t, "ai.example.scholar", forService[0].ForService.AppID)

	id := newServiceGuildID(env.db, "org-1", "ai.example.scholar", "user-1")
	_, err := env.srv.startFirstService(context.Background(), "org-1", "ai.example.scholar", ">=2.0.0 <3.0.0", "user-1", id)
	require.ErrorIs(t, err, errServiceNeedsSomething, "Start can't fail for a reason the form already shows")
}
