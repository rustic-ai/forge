package app

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/registry"
)

// checkSpec is a small debate-like blueprint: two named agents, a persona
// in a prompt section, a bounded number used in a route's JSONata.
func checkSpec(t *testing.T, edit func(map[string]interface{})) map[string]interface{} {
	t.Helper()
	raw := `{
  "agents": [
    {"id": "first", "name": "{{ actor_1 }}", "class_name": "x.Agent",
     "properties": {"default_system_prompt": "Argue.{{#actor_1_profile}} {{actor_1_profile}}{{/actor_1_profile}}", "limit": "{{rounds}}"}},
    {"id": "second", "name": "{{ actor_2 }}", "class_name": "x.Agent", "properties": {}}
  ],
  "routes": {"steps": [{"transformer": {"handler": "$count < {{rounds}}"}, "route_times": 1}]},
  "configuration": {"actor_1": "Futurist", "actor_2": "Philosopher", "rounds": 3},
  "configuration_schema": {"type": "object", "required": ["actor_1", "actor_2"],
    "properties": {
      "actor_1": {"type": "string", "minLength": 1, "x-rustic-field": {"agent": "first"}},
      "actor_2": {"type": "string", "minLength": 1, "x-rustic-field": {"agent": "second", "different_from": "actor_1"}},
      "actor_1_profile": {"type": "string", "maxLength": 100},
      "rounds": {"type": "integer", "minimum": 1, "maximum": 5}
  }}
}`
	var spec map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &spec); err != nil {
		t.Fatal(err)
	}
	if edit != nil {
		edit(spec)
	}
	return spec
}

func props(spec map[string]interface{}) map[string]interface{} {
	return spec["configuration_schema"].(map[string]interface{})["properties"].(map[string]interface{})
}

func checkManifest(presets ...LaunchPreset) Manifest {
	return Manifest{Blueprint: BlueprintSection{LaunchQuestion: "What would you like to do?", LaunchPresets: presets}}
}

func requireProblem(t *testing.T, problems []string, want string) {
	t.Helper()
	joined := strings.Join(problems, "\n")
	if want == "" {
		if joined != "" {
			t.Fatalf("unexpected problems:\n%s", joined)
		}
		return
	}
	if !strings.Contains(joined, want) {
		t.Fatalf("problems don't mention %q:\n%s", want, joined)
	}
}

func TestLaunchFormChecksPassAValidForm(t *testing.T) {
	trial := LaunchPreset{ID: "trial", Title: "t", Summary: "s", Values: map[string]any{"actor_1": "Prosecution", "actor_2": "Defense"}}
	requireProblem(t, LaunchFormProblems(checkManifest(trial), checkSpec(t, nil)), "")
}

func TestLaunchFormChecksLetAServiceFieldIntoRoutes(t *testing.T) {
	spec := checkSpec(t, func(s map[string]interface{}) {
		props(s)["actor_1"].(map[string]interface{})["x-rustic-service"] = map[string]interface{}{"app": "ai.example.scholar"}
		s["routes"].(map[string]interface{})["steps"].([]interface{})[0].(map[string]interface{})["transformer"] =
			map[string]interface{}{"handler": `"{{actor_1}}"`}
	})
	manifest := checkManifest()
	manifest.Requires.Apps = []AppRequirement{{ID: "ai.example.scholar", Version: ">=1.0.0"}}
	for _, problem := range LaunchFormProblems(manifest, spec) {
		if strings.Contains(problem, "actor_1") {
			t.Fatalf("a service field holds a guild id Forge sets, so routes may use it: %s", problem)
		}
	}
}

func TestLaunchFormChecks(t *testing.T) {
	cases := map[string]struct {
		edit    func(map[string]interface{})
		presets []LaunchPreset
		want    string
	}{
		"unused field": {edit: func(s map[string]interface{}) {
			props(s)["orphan"] = map[string]interface{}{"type": "string"}
		}, want: "launch field orphan is not used"},
		"number without bounds": {edit: func(s map[string]interface{}) {
			delete(props(s)["rounds"].(map[string]interface{}), "maximum")
		}, want: "number without its own minimum and maximum"},
		"free text in JSONata": {edit: func(s map[string]interface{}) {
			s["routes"].(map[string]interface{})["steps"].([]interface{})[0].(map[string]interface{})["transformer"] =
				map[string]interface{}{"handler": `"{{actor_1}}"`}
		}, want: "used in a route's JSONata but is free text"},
		"service field without its app": {edit: func(s map[string]interface{}) {
			props(s)["actor_1"].(map[string]interface{})["x-rustic-service"] = map[string]interface{}{}
		}, want: "x-rustic-service needs the id of the app"},
		"placeholder in route_times": {edit: func(s map[string]interface{}) {
			s["routes"].(map[string]interface{})["steps"].([]interface{})[0].(map[string]interface{})["route_times"] = "{{rounds}}"
		}, want: "route_times has a placeholder"},
		"unknown agent in x-rustic-field": {edit: func(s map[string]interface{}) {
			props(s)["actor_1"].(map[string]interface{})["x-rustic-field"] = map[string]interface{}{"agent": "nobody"}
		}, want: "x-rustic-field.agent names nobody"},
		"unknown agent in x-rustic-layout": {edit: func(s map[string]interface{}) {
			s["configuration_schema"].(map[string]interface{})["x-rustic-layout"] = map[string]interface{}{"order": []interface{}{"ghost"}}
		}, want: "x-rustic-layout.order names ghost"},
		"section without a title": {edit: func(s map[string]interface{}) {
			s["configuration_schema"].(map[string]interface{})["x-rustic-layout"] = map[string]interface{}{
				"sections": []interface{}{map[string]interface{}{"id": "research"}}}
		}, want: "x-rustic-layout.sections.research has no title"},
		"section listed twice": {edit: func(s map[string]interface{}) {
			section := map[string]interface{}{"id": "research", "title": "Research"}
			s["configuration_schema"].(map[string]interface{})["x-rustic-layout"] = map[string]interface{}{
				"sections": []interface{}{section, section}}
		}, want: "lists research twice"},
		"section orders an unknown field": {edit: func(s map[string]interface{}) {
			s["configuration_schema"].(map[string]interface{})["x-rustic-layout"] = map[string]interface{}{
				"sections": []interface{}{map[string]interface{}{"id": "first", "title": "First debater", "fields": []interface{}{"nope"}}}}
		}, want: "sections.first.fields names nope"},
		"field in an undeclared section": {edit: func(s map[string]interface{}) {
			props(s)["rounds"].(map[string]interface{})["x-rustic-field"] = map[string]interface{}{"section": "research"}
		}, want: "x-rustic-field.section names research"},
		"field section naming an agent": {edit: func(s map[string]interface{}) {
			s["configuration_schema"].(map[string]interface{})["x-rustic-layout"] = map[string]interface{}{
				"sections": []interface{}{map[string]interface{}{"id": "first", "title": "First debater"}}}
			props(s)["rounds"].(map[string]interface{})["x-rustic-field"] = map[string]interface{}{"section": "first"}
		}, want: "x-rustic-field.section names first"},
		"preset sets an unknown field": {presets: []LaunchPreset{{ID: "p", Values: map[string]any{"nope": "x"}}},
			want: "values sets nope, which is not a launch field"},
		"preset asks an unknown field": {presets: []LaunchPreset{{ID: "p", Ask: []string{"nope"}}},
			want: "ask lists nope"},
		"preset value with a placeholder": {presets: []LaunchPreset{{ID: "p", Values: map[string]any{"actor_1_profile": "Be {{bold}}"}}},
			want: "contains {{ or }}"},
		"preset value out of bounds": {presets: []LaunchPreset{{ID: "p", Values: map[string]any{"rounds": float64(9)}}},
			want: "don't fit the launch form"},
		"preset names that must differ": {presets: []LaunchPreset{{ID: "p", Values: map[string]any{"actor_1": "Judge", "actor_2": " judge"}}},
			want: "actor_2 and actor_1 hold the same value"},
		"empty field not asked": {presets: []LaunchPreset{{ID: "p", Values: map[string]any{"actor_1": ""}}},
			want: "actor_1 is left empty, so the preset must ask for it"},
		"presets without a form": {edit: func(s map[string]interface{}) { delete(s, "configuration_schema") },
			presets: []LaunchPreset{{ID: "p"}}, want: "has no launch form"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			requireProblem(t, LaunchFormProblems(checkManifest(tc.presets...), checkSpec(t, tc.edit)), tc.want)
		})
	}
}

// withModelField adds a required launch field binding agent first's llm need.
func withModelField(s map[string]interface{}) {
	props(s)["model"] = map[string]interface{}{"type": "string", "x-rustic-profile": map[string]interface{}{
		"selection": "single", "required_type": "t.LLM",
		"target": map[string]interface{}{"kind": "agent_dependency", "agent_id": "first", "dependency_key": "llm"}}}
	schema := s["configuration_schema"].(map[string]interface{})
	schema["required"] = append(schema["required"].([]interface{}), "model")
}

func TestADependencyFieldFollowsTheDefaults(t *testing.T) {
	// Required and unset by the preset, it needn't be asked for.
	preset := LaunchPreset{ID: "p", Title: "t", Summary: "s", Values: map[string]any{"actor_1": "A", "actor_2": "B"}}
	requireProblem(t, LaunchFormProblems(checkManifest(preset), checkSpec(t, withModelField)), "")
	// Naming a profile itself would override the organization's defaults.
	requireProblem(t, LaunchFormProblems(checkManifest(), checkSpec(t, func(s map[string]interface{}) {
		withModelField(s)
		props(s)["model"].(map[string]interface{})["default"] = "llm"
	})), "launch field model binds an agent's dependency, so it can't have a default")
	requireProblem(t, LaunchFormProblems(checkManifest(), checkSpec(t, func(s map[string]interface{}) {
		withModelField(s)
		s["configuration"].(map[string]interface{})["model"] = "llm"
	})), "configuration sets model, which binds an agent's dependency")
}

func TestLaunchFormAcceptsTitlesAndDeclaredSections(t *testing.T) {
	spec := checkSpec(t, func(s map[string]interface{}) {
		s["configuration_schema"].(map[string]interface{})["x-rustic-layout"] = map[string]interface{}{
			"order": []interface{}{"research", "first"},
			"sections": []interface{}{
				map[string]interface{}{"id": "first", "title": "First debater"},
				map[string]interface{}{"id": "research", "title": "Research"},
			}}
		props(s)["rounds"].(map[string]interface{})["x-rustic-field"] = map[string]interface{}{"section": "research"}
	})
	requireProblem(t, LaunchFormProblems(checkManifest(), spec), "")
}

func TestEmptyAskedFieldIsAccepted(t *testing.T) {
	ask := LaunchPreset{ID: "p", Values: map[string]any{"actor_1": ""}, Ask: []string{"actor_1"}}
	requireProblem(t, LaunchFormProblems(checkManifest(ask), checkSpec(t, nil)), "")
}

func TestLaunchPropertyChecksAgainstTheAgentClass(t *testing.T) {
	read := func(limit string) map[string]IntrospectedClass {
		return map[string]IntrospectedClass{"x.Agent": {Catalog: json.RawMessage(
			`{"agent_props_schema": {"type": "object", "properties": {"limit": ` + limit + `}}}`)}}
	}
	spec := checkSpec(t, nil)
	requireProblem(t, launchPropertyProblems(spec, read(`{"type": "integer", "minimum": 1, "maximum": 10}`)), "")
	requireProblem(t, launchPropertyProblems(spec, read(`{"type": "integer", "minimum": 2, "maximum": 4}`)), "minimum must be at least")
	requireProblem(t, launchPropertyProblems(spec, read(`{"type": "string"}`)), "the field is integer but the property is string")
	requireProblem(t, launchPropertyProblems(spec, read(`{"type": "integer", "minimum": 4, "maximum": 5}`)), "default doesn't fit")
	requireProblem(t, launchPropertyProblems(spec, read(`{"$ref": "#/$defs/Limit"}`)), "")
}

// pluginSpec gives the first agent a plugin in its properties: a bounded
// launch field substituted into the plugin, and a model field bound for the
// plugin's need.
func pluginSpec(t *testing.T, dependsOn string, additional string) map[string]interface{} {
	return checkSpec(t, func(spec map[string]interface{}) {
		agent := spec["agents"].([]interface{})[0].(map[string]interface{})
		var plugin map[string]interface{}
		_ = json.Unmarshal([]byte(`{"kind": "x.plugins.Summarizer", "max_words": "{{rounds}}"`+dependsOn+`}`), &plugin)
		agent["properties"].(map[string]interface{})["llm_request_wrappers"] = []interface{}{plugin}
		if additional != "" {
			agent["additional_dependencies"] = []interface{}{additional}
		}
		props(spec)["summary_llm"] = map[string]interface{}{"type": "string", "x-rustic-profile": map[string]interface{}{
			"selection": "single", "required_type": "x.LLM",
			"target": map[string]interface{}{"kind": "agent_dependency", "agent_id": "first", "dependency_key": "summary_llm"},
		}}
	})
}

func TestLaunchPropertyChecksAgainstAPluginClass(t *testing.T) {
	read := func(maxWords string) map[string]IntrospectedClass {
		var schema map[string]interface{}
		_ = json.Unmarshal([]byte(`{"type": "object", "properties": {"max_words": `+maxWords+`}}`), &schema)
		return map[string]IntrospectedClass{PluginKey("x.plugins.Summarizer"): {PluginSchema: schema}}
	}
	spec := pluginSpec(t, "", "")
	requireProblem(t, launchPropertyProblems(spec, read(`{"type": "integer", "minimum": 1, "maximum": 10}`)), "")
	requireProblem(t, launchPropertyProblems(spec, read(`{"type": "integer", "minimum": 2, "maximum": 10}`)),
		"substituted into {{ actor_1 }}'s plugin Summarizer's max_words")
	requireProblem(t, launchPropertyProblems(spec, read(`{"type": "string"}`)), "the field is integer but the property is string")
	// A plugin pack could not read is not checked.
	requireProblem(t, launchPropertyProblems(spec, nil), "")
}

func TestPluginDependencyChecks(t *testing.T) {
	entries := []registry.AgentRegistryEntry{{ClassName: "x.Agent", Needs: []registry.Need{{Key: "llm", Scopes: []string{"agent"}}}}}
	read := map[string]IntrospectedClass{PluginKey("x.plugins.Summarizer"): {PluginDependsOn: []string{"summary_llm"}}}

	// Stated in both places: accepted, as launch accepts it.
	requireProblem(t, pluginDependencyProblems(pluginSpec(t, `, "depends_on": ["summary_llm"]`, "summary_llm"), entries, nil, read), "")
	// The plugin uses it only by default: say where to list it.
	requireProblem(t, pluginDependencyProblems(pluginSpec(t, "", ""), entries, nil, read),
		"plugin Summarizer uses it by default: list summary_llm in its depends_on")
	// Nothing uses it.
	requireProblem(t, pluginDependencyProblems(pluginSpec(t, "", ""), entries, nil, nil),
		"neither its class nor a plugin it configures uses summary_llm; remove the field")
	// The class uses it itself.
	used := []registry.AgentRegistryEntry{{ClassName: "x.Agent", Needs: []registry.Need{{Key: "summary_llm", Scopes: []string{"agent"}}}}}
	requireProblem(t, pluginDependencyProblems(pluginSpec(t, "", ""), used, nil, nil), "")
	// A class pack doesn't know is skipped.
	requireProblem(t, pluginDependencyProblems(pluginSpec(t, "", ""), nil, nil, nil), "")
}

func serviceFieldSpec(t *testing.T, annotation map[string]interface{}) map[string]interface{} {
	t.Helper()
	return checkSpec(t, func(s map[string]interface{}) {
		props(s)["actor_1"].(map[string]interface{})["x-rustic-service"] = annotation
	})
}

func TestLaunchFormChecksHoldAServiceFieldToRequiresApps(t *testing.T) {
	listed := func(required bool) Manifest {
		manifest := checkManifest()
		manifest.Requires.Apps = []AppRequirement{{ID: "ai.example.scholar", Version: ">=2.1.0 <3.0.0", Required: required}}
		return manifest
	}
	requireProblem(t, LaunchFormProblems(checkManifest(), serviceFieldSpec(t, map[string]interface{}{"app": "ai.example.scholar"})),
		"which requires.apps in rustic-app.yaml doesn't list")
	// The field needs only the app: requires.apps gives the range and required.
	requireProblem(t, LaunchFormProblems(listed(true), serviceFieldSpec(t, map[string]interface{}{"app": "ai.example.scholar"})), "")
	// A field from revision 2 that still carries them must match.
	requireProblem(t, LaunchFormProblems(listed(false), serviceFieldSpec(t, map[string]interface{}{"app": "ai.example.scholar", "version": ">=2.0.0"})),
		"x-rustic-service.version \">=2.0.0\" differs")
	requireProblem(t, LaunchFormProblems(listed(true), serviceFieldSpec(t, map[string]interface{}{"app": "ai.example.scholar", "required": false})),
		"x-rustic-service.required is false, and requires.apps says true")
	matching := serviceFieldSpec(t, map[string]interface{}{"app": "ai.example.scholar", "version": ">=2.1.0 <3.0.0", "required": true})
	requireProblem(t, LaunchFormProblems(listed(true), matching), "")
	warnings := LaunchFormWarnings(matching)
	if len(warnings) != 2 || !strings.Contains(warnings[0], "x-rustic-service.version is no longer needed") ||
		!strings.Contains(warnings[1], "x-rustic-service.required is no longer needed") {
		t.Fatalf("pack warns the field's version and required are no longer needed: %v", warnings)
	}
	if warnings := LaunchFormWarnings(serviceFieldSpec(t, map[string]interface{}{"app": "ai.example.scholar"})); len(warnings) != 0 {
		t.Fatalf("a field with only the app has nothing to warn of: %v", warnings)
	}
	requireProblem(t, LaunchFormProblems(listed(false), checkSpec(t, nil)),
		"requires.apps lists ai.example.scholar, but no launch field marked x-rustic-service binds a service of it")
}
