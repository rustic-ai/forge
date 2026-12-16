package api

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// buildPresetTestApp builds a version of the upgrade test app whose launch
// form has two names that must differ, and the given presets.
func buildPresetTestApp(t *testing.T, version string, presets ...app.LaunchPreset) *app.Package {
	t.Helper()
	pkg := buildUpgradeTestApp(t, version, []string{"Assistant", "Critic"}, "helper-"+version, "")
	spec := pkg.Blueprint.Spec
	agents := spec["agents"].([]interface{})
	agents[0].(map[string]interface{})["description"] = "Speaks as {{first_name}}"
	agents[1].(map[string]interface{})["description"] = "Speaks as {{second_name}}"
	spec["configuration"] = map[string]interface{}{"first_name": "Optimist", "second_name": "Skeptic"}
	spec["configuration_schema"] = map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"first_name":  map[string]interface{}{"type": "string"},
			"second_name": map[string]interface{}{"type": "string", "x-rustic-field": map[string]interface{}{"different_from": "first_name"}},
		},
	}
	manifest := pkg.Manifest
	if len(presets) > 0 {
		manifest.Blueprint.LaunchQuestion = "What would you like to do?"
		manifest.Blueprint.LaunchPresets = presets
	}
	extra := map[string][]byte{app.RegistryFile: pkg.File(app.RegistryFile), app.AgentsFile: pkg.File(app.AgentsFile)}
	rebuilt, err := app.NewPackage(manifest, pkg.Blueprint, extra)
	require.NoError(t, err)
	return rebuilt
}

var trialPreset = app.LaunchPreset{
	ID: "put-on-trial", Title: "Put something on trial", Summary: "Two sides argue.", Recommended: true,
	Values: map[string]any{"first_name": "Prosecution", "second_name": "Defense"},
}

func (env *upgradeTestEnv) launchWith(t *testing.T, blueprintID, guildID string, req LaunchGuildFromBlueprintRequest) (*store.GuildModel, error) {
	t.Helper()
	blueprint, err := env.db.GetBlueprint(blueprintID)
	require.NoError(t, err)
	req.GuildID, req.GuildName, req.UserID, req.OrgID = &guildID, "Chat "+guildID, "user-1", "org-1"
	launch, err := materializeBlueprintLaunch(env.db, blueprint, req)
	if err != nil {
		return nil, err
	}
	model, err := guild.BootstrapWithDependencyProfiles(t.Context(), env.db, env.pusher, nil, launch.Spec, "org-1", "user-1", launch.DependencyProfiles)
	require.NoError(t, err)
	require.NoError(t, env.db.AddGuildToBlueprint(blueprintID, model.ID))
	stored, err := env.db.GetGuild(model.ID)
	require.NoError(t, err)
	return stored, nil
}

func TestBlueprintDetailsServePresetsAndLayout(t *testing.T) {
	env := newUpgradeTestEnv(t)
	id := env.install(t, buildPresetTestApp(t, "0.1.0", trialPreset))

	rr := env.call(t, http.MethodGet, "/catalog/blueprints/"+id, nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	details := decodeJSON[BlueprintDetailsResponse](t, rr)
	require.Equal(t, "What would you like to do?", details.LaunchQuestion)
	require.Len(t, details.LaunchPresets, 1)
	require.Equal(t, "put-on-trial", details.LaunchPresets[0].ID)
	require.Equal(t, "Prosecution", details.LaunchPresets[0].Values["first_name"])
	require.Len(t, details.LaunchLayout, 2, "one section per agent, no chat-wide fields")
	require.Equal(t, []string{"first_name"}, details.LaunchLayout[0].Fields)
	require.Equal(t, []string{"second_name"}, details.LaunchLayout[1].Fields)
}

func TestLaunchRecordsThePresetOnTheAppRecord(t *testing.T) {
	env := newUpgradeTestEnv(t)
	id := env.install(t, buildPresetTestApp(t, "0.1.0", trialPreset))

	model, err := env.launchWith(t, id, "trial-guild", LaunchGuildFromBlueprintRequest{
		LaunchPreset:  "put-on-trial",
		Configuration: map[string]interface{}{"first_name": "Prosecution", "second_name": "Defense"},
	})
	require.NoError(t, err)
	record := readGuildAppRecord(model.Properties)
	require.Equal(t, "put-on-trial", record.LaunchPreset)
	require.Equal(t, "Put something on trial", record.LaunchPresetTitle)

	rr := env.call(t, http.MethodGet, "/api/guilds/trial-guild/app", nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	resp := decodeJSON[GuildAppResponse](t, rr)
	require.Equal(t, "put-on-trial", resp.LaunchPreset)
	require.Equal(t, "Put something on trial", resp.LaunchPresetTitle)

	plain, err := env.launchWith(t, id, "plain-guild", LaunchGuildFromBlueprintRequest{})
	require.NoError(t, err)
	require.Empty(t, readGuildAppRecord(plain.Properties).LaunchPreset)
}

func TestPreflightAndLaunchAgreeOnThePreset(t *testing.T) {
	env := newUpgradeTestEnv(t)
	id := env.install(t, buildPresetTestApp(t, "0.1.0", trialPreset))
	blueprint, err := env.db.GetBlueprint(id)
	require.NoError(t, err)
	guildID := "fingerprint-guild"
	req := LaunchGuildFromBlueprintRequest{GuildID: &guildID, GuildName: "Chat", UserID: "user-1", OrgID: "org-1", LaunchPreset: "put-on-trial"}

	first, err := materializeBlueprintLaunch(env.db, blueprint, req)
	require.NoError(t, err)
	second, err := materializeBlueprintLaunch(env.db, blueprint, req)
	require.NoError(t, err)
	require.Equal(t, materializationFingerprint(first.Spec, "org-1"), materializationFingerprint(second.Spec, "org-1"))

	req.LaunchPreset = ""
	without, err := materializeBlueprintLaunch(env.db, blueprint, req)
	require.NoError(t, err)
	require.NotEqual(t, materializationFingerprint(first.Spec, "org-1"), materializationFingerprint(without.Spec, "org-1"),
		"a launch must send the preset its preflight sent")
}

func TestLaunchRefusesUnknownAndOrganizationPresets(t *testing.T) {
	env := newUpgradeTestEnv(t)
	withPresets := env.install(t, buildPresetTestApp(t, "0.1.0", trialPreset))

	_, err := env.launchWith(t, withPresets, "unknown-guild", LaunchGuildFromBlueprintRequest{LaunchPreset: "no-such-preset"})
	require.ErrorContains(t, err, "not one of this app's presets")
	_, err = env.launchWith(t, withPresets, "org-guild", LaunchGuildFromBlueprintRequest{LaunchPreset: "org:abc"})
	require.ErrorContains(t, err, "organization presets are not available")
}

func TestLaunchRefusesNamesThatMustDiffer(t *testing.T) {
	env := newUpgradeTestEnv(t)
	id := env.install(t, buildPresetTestApp(t, "0.1.0"))

	_, err := env.launchWith(t, id, "same-guild", LaunchGuildFromBlueprintRequest{
		Configuration: map[string]interface{}{"first_name": "Critic", "second_name": "  critic "},
	})
	require.ErrorContains(t, err, "second_name and first_name must be different")
	_, err = env.launchWith(t, id, "different-guild", LaunchGuildFromBlueprintRequest{
		Configuration: map[string]interface{}{"first_name": "Critic", "second_name": "Fan"},
	})
	require.NoError(t, err)
}

func TestUpgradeKeepsOrDropsThePreset(t *testing.T) {
	for _, tc := range []struct {
		name     string
		next     []app.LaunchPreset
		wantID   string
		wantText string
	}{
		{"kept while the new version has it", []app.LaunchPreset{{ID: "put-on-trial", Title: "Renamed", Summary: "s",
			Values: map[string]any{"first_name": "Judge", "second_name": "Jury"}}}, "put-on-trial", "Put something on trial"},
		{"dropped when the new version lacks it", nil, "", "Put something on trial"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newUpgradeTestEnv(t)
			shortUpgradeTimings(env)
			v1 := env.install(t, buildPresetTestApp(t, "0.1.0", trialPreset))
			model, err := env.launchWith(t, v1, "upgrade-guild", LaunchGuildFromBlueprintRequest{
				LaunchPreset:  "put-on-trial",
				Configuration: map[string]interface{}{"first_name": "Prosecution", "second_name": "Defense"},
			})
			require.NoError(t, err)
			env.clearStatuses(t, model.ID)
			require.NoError(t, env.db.UpdateGuildStatus(model.ID, store.GuildStatusStopped))
			env.install(t, buildPresetTestApp(t, "0.2.0", tc.next...))

			plan := env.plan(t, model.ID)
			require.True(t, plan.Ready, plan.Errors)
			id := env.start(t, model.ID, plan, upgradeApplyNextRestart)
			env.waitStatus(t, id, store.UpgradeDone)

			after, err := env.db.GetGuild(model.ID)
			require.NoError(t, err)
			record := readGuildAppRecord(after.Properties)
			require.Equal(t, "0.2.0", record.Version)
			require.Equal(t, tc.wantID, record.LaunchPreset)
			require.Equal(t, tc.wantText, record.LaunchPresetTitle, "the recorded title stays")
		})
	}
}

// A launched spec is rendered once, by Forge, and marked so core doesn't
// render it again: a {{name}} typed into a value must reach the agent as typed.
func TestLaunchMarksTheSpecRendered(t *testing.T) {
	env := newUpgradeTestEnv(t)
	id := env.install(t, buildPresetTestApp(t, "0.1.0"))
	blueprint, err := env.db.GetBlueprint(id)
	require.NoError(t, err)
	guildID := "g-rendered"
	launch, err := materializeBlueprintLaunch(env.db, blueprint, LaunchGuildFromBlueprintRequest{
		GuildID: &guildID, GuildName: "Chat", UserID: "user-1", OrgID: "org-1",
		Configuration: map[string]interface{}{"first_name": "Judge {{second_name}}", "second_name": "Jury"},
	})
	require.NoError(t, err)
	require.Equal(t, true, launch.Spec.Properties[guild.ConfigurationRenderedProperty])
	require.Equal(t, "Speaks as Judge {{second_name}}", launch.Spec.Agents[0].Description)
}

func TestWithDefaultProfilesNamesEachDependencyFieldsDefault(t *testing.T) {
	field := func(key string) map[string]interface{} {
		return map[string]interface{}{
			"type": "string",
			dependencyAnnotationKey: map[string]interface{}{
				"selection": "single", "required_type": "t.LLM",
				"target": map[string]interface{}{"kind": "agent_dependency", "agent_id": "a1", "dependency_key": key},
			},
		}
	}
	spec := store.JSONB{"configuration_schema": map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"model":  field("llm"),
			"search": field("search"),
			"name":   map[string]interface{}{"type": "string"},
		},
	}}
	catalog := &dependencies.Catalog{
		OrgID:    "org",
		Profiles: map[string]*dependencies.Profile{"org-llm": {ID: "org-llm", ProvidedType: "t.LLM"}},
		Bindings: []store.DependencyBinding{{OrgID: "org", Level: dependencies.LevelOrg, Key: "llm", Type: "t.LLM", ProfileID: "org-llm"}},
	}

	got := withDefaultProfiles(spec, catalog, "com.example.a", nil, nil)
	properties := got["configuration_schema"].(map[string]interface{})["properties"].(map[string]interface{})
	annotation := func(field string) map[string]interface{} {
		return properties[field].(map[string]interface{})[dependencyAnnotationKey].(map[string]interface{})
	}
	require.Equal(t, "org-llm", annotation("model")[defaultProfileKey])
	require.Equal(t, map[string]interface{}{"level": "org", "match": "key"}, annotation("model")[defaultSourceKey])
	require.Equal(t, []interface{}{"org-llm"}, annotation("model")[choiceOrderKey])
	require.NotContains(t, annotation("search"), defaultProfileKey, "nothing binds search")

	require.Equal(t, false, annotation("model")[agentDefaultsKey], "a1 has no explicit id in the blueprint, so no agent default can name it")

	stored := spec["configuration_schema"].(map[string]interface{})["properties"].(map[string]interface{})
	require.NotContains(t, stored["model"].(map[string]interface{})[dependencyAnnotationKey], defaultProfileKey, "the stored spec is not changed")

	spec["agents"] = []interface{}{map[string]interface{}{"id": "a1", "name": "Analyst"}}
	got = withDefaultProfiles(spec, catalog, "com.example.a", nil, nil)
	properties = got["configuration_schema"].(map[string]interface{})["properties"].(map[string]interface{})
	require.NotContains(t, annotation("model"), agentDefaultsKey, "a1's id is explicit")
}

func TestAFieldWhoseNeedTheChatSharesTakesNoAgentDefault(t *testing.T) {
	spec := store.JSONB{
		"agents": []interface{}{map[string]interface{}{"id": "a1"}, map[string]interface{}{"id": "a2"}},
		"configuration_schema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{
			"shared": map[string]interface{}{"type": "string", dependencyAnnotationKey: map[string]interface{}{
				"selection": "single", "required_type": "t.KV",
				"target": map[string]interface{}{"kind": "agent_dependency", "agent_id": "a1", "dependency_key": "kv"},
			}},
			"own": map[string]interface{}{"type": "string", dependencyAnnotationKey: map[string]interface{}{
				"selection": "single", "required_type": "t.LLM",
				"target": map[string]interface{}{"kind": "agent_dependency", "agent_id": "a2", "dependency_key": "llm"},
			}},
		}},
	}
	catalog := &dependencies.Catalog{OrgID: "org", Profiles: map[string]*dependencies.Profile{}}
	plan := &dependencies.Resolution{Unbound: []dependencies.UnboundNeed{
		{Need: registry.Need{Key: "kv", Type: "t.KV", Scopes: []string{registry.ScopeGuild}}, AgentIDs: []string{"a1"}},
		{Need: registry.Need{Key: "llm", Type: "t.LLM", Scopes: []string{"agent"}}, AgentIDs: []string{"a2"}},
	}}
	got := withDefaultProfiles(spec, catalog, "com.example.a", nil, plan)
	properties := got["configuration_schema"].(map[string]interface{})["properties"].(map[string]interface{})
	annotation := func(field string) map[string]interface{} {
		return properties[field].(map[string]interface{})[dependencyAnnotationKey].(map[string]interface{})
	}
	require.Equal(t, false, annotation("shared")[agentDefaultsKey], "Forge refuses an agent default for a need the chat shares")
	require.NotContains(t, annotation("own"), agentDefaultsKey)
}
