package api

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/dependencies/deptest"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

const testLLMType = "rustic_ai.core.guild.agent_ext.depends.llm.llm.LLM"
const testUnikoType = "uniko._uniko.Agent"

func TestDependencyAnnotationUsesCanonicalProfileKey(t *testing.T) {
	if dependencyAnnotationKey != "x-rustic-profile" {
		t.Fatalf("dependency annotation key = %q", dependencyAnnotationKey)
	}

	bp := &store.Blueprint{Spec: store.JSONB{
		"configuration_schema": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"legacy": map[string]interface{}{
					"type": "string",
					"x-rustic-dependency": map[string]interface{}{
						"selection": "invalid",
					},
				},
			},
		},
	}}

	if err := validateBlueprintDependencyAnnotations(nil, bp); err != nil {
		t.Fatalf("legacy annotation should not be interpreted: %v", err)
	}
}

func TestMaterializeAgentDependencySelection(t *testing.T) {
	db, err := store.NewGormStore("sqlite", filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.RegisterAgent(&store.CatalogAgentEntry{
		QualifiedClassName: "example.EmbeddingAgent",
		AgentName:          "EmbeddingAgent",
		AgentPropsSchema:   store.JSONB{"type": "object"},
		MessageHandlers:    store.JSONB{},
		AgentDependencies: store.JSONB{
			"vectors": map[string]interface{}{
				"dependency_key": "vectors", "required_type": vectorsType,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	annotation := map[string]interface{}{
		"selection": "single", "required_type": vectorsType,
		"filters": map[string]interface{}{"capabilities": []interface{}{"vectors"}},
		"target": map[string]interface{}{
			"kind": "agent_dependency", "agent_id": "embedder", "dependency_key": "vectors",
		},
	}
	bp := &store.Blueprint{Spec: store.JSONB{
		"name": "Embedding Guild", "description": "test",
		"configuration_schema": map[string]interface{}{
			"type": "object", "required": []interface{}{"embedding_profile"},
			"properties": map[string]interface{}{
				"embedding_profile": map[string]interface{}{
					"type": "string", dependencyAnnotationKey: annotation,
				},
			},
		},
		"configuration": map[string]interface{}{"embedding_profile": "vectors_local"},
		"agents": []interface{}{map[string]interface{}{
			"id": "embedder", "name": "Embedder", "description": "test", "class_name": "example.EmbeddingAgent",
		}},
	}}

	var spec protocol.GuildSpec
	data, _ := json.Marshal(bp.Spec)
	if err := spec.UnmarshalJSON(data); err != nil {
		t.Fatal(err)
	}
	configuration := map[string]interface{}{"embedding_profile": "vectors_local"}
	deptest.Presets(t, db, filepath.Join("testdata", "implementations"), testOrgID)
	configPath := newProfileSource(db, testOrgID)
	dependencyProfiles, err := materializeBlueprintDependencySelections(db, bp, &spec, configuration, configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(dependencyProfiles["embedder"], []string{"vectors_local"}) {
		t.Fatalf("dependency profiles = %#v", dependencyProfiles)
	}
	if _, leaked := spec.Agents[0].Properties["_forge_dependency_profiles"]; leaked {
		t.Fatalf("Forge scheduling metadata leaked into agent properties: %#v", spec.Agents[0].Properties)
	}

	resolved := spec.Agents[0].DependencyMap["vectors"]
	if resolved.ClassName != "com.example.resolvers.VectorsResolver" {
		t.Fatalf("resolver = %q", resolved.ClassName)
	}
	if resolved.Properties["model_name"] != "local-model" {
		t.Fatalf("embedding properties = %#v", resolved.Properties)
	}
}

func TestNestedPluginDependencyAnnotationAndMaterialization(t *testing.T) {
	db, err := store.NewGormStore("sqlite", filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	registerTestLLMAgent(t, db)

	deptest.Legacy(t, db, `
memory:
  class_name: example.UnikoResolver
  provided_type: `+testUnikoType+`
  catalog:
    display_name: Local Memory
    capabilities: [memory]
    selectable: true
  properties:
    model: local/memory
`, testOrgID)
	configPath := newProfileSource(db, testOrgID)

	bp := testNestedPluginDependencyBlueprint()
	if err := validateBlueprintDependencyAnnotations(db, bp); err != nil {
		t.Fatalf("nested plugin dependency should validate: %v", err)
	}

	var spec protocol.GuildSpec
	data, _ := json.Marshal(bp.Spec)
	if err := spec.UnmarshalJSON(data); err != nil {
		t.Fatal(err)
	}
	profiles, err := materializeBlueprintDependencySelections(
		db, bp, &spec, map[string]interface{}{"memory": "memory"}, configPath,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(profiles["model-agent"], []string{"memory"}) {
		t.Fatalf("dependency profiles = %#v", profiles)
	}
	if got := spec.Agents[0].DependencyMap["uniko"].ClassName; got != "example.UnikoResolver" {
		t.Fatalf("nested dependency resolver = %q", got)
	}

	summaries, err := resolveBlueprintDependencies(db, bp, configPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 1 {
		t.Fatalf("dependency summaries = %#v", summaries)
	}
	var nested *BlueprintAgentDependencyEntry
	for index := range summaries[0].Dependencies {
		if summaries[0].Dependencies[index].DependencyKey == "uniko" {
			nested = &summaries[0].Dependencies[index]
			break
		}
	}
	if nested == nil || nested.RequiredType == nil || *nested.RequiredType != testUnikoType {
		t.Fatalf("nested dependency summary = %#v", summaries[0].Dependencies)
	}
	if nested.AgentLevel == nil || !*nested.AgentLevel || len(nested.Providers) != 1 || nested.Providers[0].Key != "memory" {
		t.Fatalf("nested dependency providers = %#v", nested)
	}
}

func TestNestedPluginDependencyRequiresBothDeclarations(t *testing.T) {
	db, err := store.NewGormStore("sqlite", filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	registerTestLLMAgent(t, db)

	tests := []struct {
		name   string
		mutate func(agent map[string]interface{})
	}{
		{
			name: "missing additional dependency",
			mutate: func(agent map[string]interface{}) {
				agent["additional_dependencies"] = []interface{}{}
			},
		},
		{
			name: "plugin does not declare dependency",
			mutate: func(agent map[string]interface{}) {
				properties := agent["properties"].(map[string]interface{})
				wrappers := properties["llm_request_wrappers"].([]interface{})
				wrappers[0].(map[string]interface{})["depends_on"] = []interface{}{"other"}
			},
		},
		{
			name: "dependency list without plugin kind",
			mutate: func(agent map[string]interface{}) {
				properties := agent["properties"].(map[string]interface{})
				wrappers := properties["llm_request_wrappers"].([]interface{})
				delete(wrappers[0].(map[string]interface{}), "kind")
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			bp := testNestedPluginDependencyBlueprint()
			agents := bp.Spec["agents"].([]interface{})
			test.mutate(agents[0].(map[string]interface{}))
			err := validateBlueprintDependencyAnnotations(db, bp)
			if err == nil || !strings.Contains(err.Error(), "does not match registered agent metadata") {
				t.Fatalf("validation error = %v", err)
			}
		})
	}
}

func TestNestedPluginDependencyStillRequiresMatchingProfileType(t *testing.T) {
	db, err := store.NewGormStore("sqlite", filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	registerTestLLMAgent(t, db)

	deptest.Legacy(t, db, `
wrong:
  class_name: example.WrongResolver
  provided_type: example.WrongType
  catalog:
    display_name: Wrong
    capabilities: [memory]
    selectable: true
`, testOrgID)
	configPath := newProfileSource(db, testOrgID)
	bp := testNestedPluginDependencyBlueprint()
	var spec protocol.GuildSpec
	data, _ := json.Marshal(bp.Spec)
	if err := spec.UnmarshalJSON(data); err != nil {
		t.Fatal(err)
	}
	_, err = materializeBlueprintDependencySelections(
		db, bp, &spec, map[string]interface{}{"memory": "wrong"}, configPath,
	)
	if err == nil || !strings.Contains(err.Error(), `profile "wrong" is not allowed`) {
		t.Fatalf("materialization error = %v", err)
	}
}

func TestNestedPluginDependencyCannotOverrideRegisteredDependencyType(t *testing.T) {
	db, err := store.NewGormStore("sqlite", filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	registerTestLLMAgent(t, db)

	bp := testNestedPluginDependencyBlueprint()
	agent := bp.Spec["agents"].([]interface{})[0].(map[string]interface{})
	agent["additional_dependencies"] = []interface{}{"llm"}
	properties := agent["properties"].(map[string]interface{})
	wrappers := properties["llm_request_wrappers"].([]interface{})
	wrappers[0].(map[string]interface{})["depends_on"] = []interface{}{"llm"}
	schema := bp.Spec["configuration_schema"].(map[string]interface{})
	field := schema["properties"].(map[string]interface{})["memory"].(map[string]interface{})
	annotation := field[dependencyAnnotationKey].(map[string]interface{})
	annotation["target"].(map[string]interface{})["dependency_key"] = "llm"

	err = validateBlueprintDependencyAnnotations(db, bp)
	if err == nil || !strings.Contains(err.Error(), "does not match registered agent metadata") {
		t.Fatalf("validation error = %v", err)
	}
}

func TestBlueprintDependencyAnnotationsAndMaterialization(t *testing.T) {
	db, err := store.NewGormStore("sqlite", "file::memory:")
	if err != nil {
		t.Fatal(err)
	}
	registerTestLLMAgent(t, db)

	config := `
local:
  class_name: example.LLMResolver
  provided_type: ` + testLLMType + `
  catalog:
    display_name: Local Model
    provider: local
    capabilities: [chat]
    aliases: [local-model]
    selectable: true
  properties:
    model: local/model
cloud:
  class_name: example.LLMResolver
  provided_type: ` + testLLMType + `
  catalog:
    display_name: Cloud Model
    provider: cloud
    capabilities: [chat]
    aliases: [cloud-model]
    selectable: true
  requirements:
    secrets:
      - key: TEST_CLOUD_API_KEY
        env: TEST_CLOUD_API_KEY
        label: Test Cloud API Key
  properties:
    model: cloud/model
`
	deptest.Legacy(t, db, config, testOrgID)
	configPath := newProfileSource(db, testOrgID)
	entries, err := safeConfiguredDependencyEntries(configPath, testLLMType, "chat", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("credential readiness must not hide selectable profiles: %#v", entries)
	}
	allSelectable, err := safeConfiguredDependencyEntries(configPath, testLLMType, "chat", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(allSelectable) != 2 {
		t.Fatalf("catalog including unavailable = %#v, want two profiles", allSelectable)
	}
	encodedEntries, _ := json.Marshal(allSelectable)
	if bytes.Contains(encodedEntries, []byte("class_name")) || bytes.Contains(encodedEntries, []byte("properties")) {
		t.Fatalf("safe catalog leaked runtime resolver configuration: %s", encodedEntries)
	}

	bp, err := db.CreateBlueprint(testDependencyBlueprint())
	if err != nil {
		t.Fatal(err)
	}
	if err := validateBlueprintDependencyAnnotations(db, bp); err != nil {
		t.Fatalf("validate dependency annotations: %v", err)
	}

	var spec protocol.GuildSpec
	data, _ := json.Marshal(bp.Spec)
	if err := spec.UnmarshalJSON(data); err != nil {
		t.Fatal(err)
	}
	configuration := map[string]interface{}{
		"model":          "local",
		"dynamic_models": []interface{}{"local"},
	}
	dependencyProfiles, err := materializeBlueprintDependencySelections(db, bp, &spec, configuration, configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(dependencyProfiles[spec.Agents[0].ID], []string{"local"}) {
		t.Fatalf("dependency profiles = %#v", dependencyProfiles)
	}
	if spec.Agents[0].DependencyMap["llm"].Properties["model"] != "local/model" {
		t.Fatalf("starter agent did not receive selected resolver: %#v", spec.Agents[0].DependencyMap)
	}
	if _, ok := spec.DependencyMap["__selection_dynamic_models_0"]; !ok {
		t.Fatalf("dynamic resolver snapshot missing: %#v", spec.DependencyMap)
	}
	if _, ok := spec.Properties["dependency_selections"]; !ok {
		t.Fatalf("safe dynamic selection metadata missing: %#v", spec.Properties)
	}
	catalogs := spec.Properties["dependency_selections"].(map[string]interface{})
	profiles := catalogs["dynamic_models"].(map[string]interface{})["profiles"].(map[string]interface{})
	metadata := profiles["local"].(map[string]interface{})
	if metadata["display_name"] != "Local Model" {
		t.Fatalf("client metadata replaced trusted catalog snapshot: %#v", metadata)
	}
}

func TestSelectedProfileKeys_RequiresProfileKeyStrings(t *testing.T) {
	tests := []struct {
		name      string
		value     interface{}
		want      []string
		wantError string
	}{
		{name: "keys", value: []interface{}{"local", "remote"}, want: []string{"local", "remote"}},
		{name: "objects rejected", value: []interface{}{map[string]interface{}{"key": "local"}}, wantError: "must contain strings"},
		{name: "duplicate key", value: []interface{}{"local", "local"}, wantError: "unique keys"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := selectedProfileKeys(test.value, "multiple")
			if test.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("selectedProfileKeys() error = %v, want containing %q", err, test.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("selectedProfileKeys() = %#v, want %#v", got, test.want)
			}
		})
	}
}

func TestProfileConfigurationSchemaAcceptsOnlyKeys(t *testing.T) {
	schema := testDependencyBlueprint().Spec["configuration_schema"].(map[string]interface{})
	configuration := map[string]interface{}{
		"model":          "local",
		"dynamic_models": []interface{}{"local", "remote"},
	}
	if err := validateAgainstSchema(schema, configuration); err != nil {
		t.Fatalf("profile-key selections should satisfy launch schema: %v", err)
	}
	configuration["dynamic_models"] = []interface{}{map[string]interface{}{"key": "local"}}
	if err := validateAgainstSchema(schema, configuration); err == nil {
		t.Fatal("expanded public entries must be rejected")
	}
}

func TestValidateDependencyAnnotation_SelectionShape(t *testing.T) {
	tests := []struct {
		name       string
		annotation blueprintDependencyAnnotation
		property   map[string]interface{}
		want       string
	}{
		{
			name: "single must be string",
			annotation: blueprintDependencyAnnotation{
				Selection: "single", RequiredType: testLLMType,
				Target: blueprintDependencyTarget{Kind: "runtime_catalog", CatalogKey: "models", DependencyKey: "llm"},
			},
			property: map[string]interface{}{"type": "array"},
			want:     "single selection must be a string",
		},
		{
			name: "multiple must be unique array",
			annotation: blueprintDependencyAnnotation{
				Selection: "multiple", RequiredType: testLLMType,
				Target: blueprintDependencyTarget{Kind: "runtime_catalog", CatalogKey: "models", DependencyKey: "llm"},
			},
			property: map[string]interface{}{"type": "array"},
			want:     "multiple selection must be an array with uniqueItems",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateDependencyAnnotation(nil, &store.Blueprint{}, nil, "models", test.property, test.annotation)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("validateDependencyAnnotation() error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func TestMaterializeBlueprintDependencySelections_OptionalAnnotatedFieldsMayBeOmitted(t *testing.T) {
	db, err := store.NewGormStore("sqlite", filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	registerTestLLMAgent(t, db)

	deptest.Legacy(t, db, `
local:
  class_name: example.LLMResolver
  provided_type: `+testLLMType+`
  catalog:
    display_name: Local Model
    capabilities: [chat]
    selectable: true
  properties:
    model: local/model
`, testOrgID)
	configPath := newProfileSource(db, testOrgID)

	bp := testDependencyBlueprint()
	schema := bp.Spec["configuration_schema"].(map[string]interface{})
	schema["required"] = []interface{}{}
	bp.Spec["configuration"] = map[string]interface{}{}

	var spec protocol.GuildSpec
	data, _ := json.Marshal(bp.Spec)
	if err := spec.UnmarshalJSON(data); err != nil {
		t.Fatal(err)
	}
	if _, err := materializeBlueprintDependencySelections(db, bp, &spec, map[string]interface{}{}, configPath); err != nil {
		t.Fatalf("optional annotated fields should be omittable: %v", err)
	}
	if _, exists := spec.Agents[0].DependencyMap["llm"]; exists {
		t.Fatal("omitted optional agent dependency was unexpectedly materialized")
	}
	if _, exists := spec.Properties["dependency_selections"]; exists {
		t.Fatal("omitted optional runtime catalog was unexpectedly materialized")
	}

	// A required field that binds an agent's need, left out, follows the
	// default; a required runtime catalog has none and must be given.
	schema["required"] = []interface{}{"model"}
	if _, err = materializeBlueprintDependencySelections(db, bp, &spec, map[string]interface{}{}, configPath); err != nil {
		t.Fatalf("a required agent dependency field left out returned %v", err)
	}
	schema["required"] = []interface{}{"dynamic_models"}
	_, err = materializeBlueprintDependencySelections(db, bp, &spec, map[string]interface{}{}, configPath)
	if err == nil || !strings.Contains(err.Error(), `configuration field "dynamic_models" is required`) {
		t.Fatalf("missing required runtime catalog returned %v", err)
	}
}

func registerTestLLMAgent(t *testing.T, db store.Store) {
	t.Helper()
	requiredType := testLLMType
	if err := db.RegisterAgent(&store.CatalogAgentEntry{
		QualifiedClassName: "example.LLMAgent",
		AgentName:          "LLMAgent",
		AgentPropsSchema:   store.JSONB{"type": "object"},
		MessageHandlers:    store.JSONB{},
		AgentDependencies: store.JSONB{
			"llm": map[string]interface{}{
				"dependency_key": "llm", "required_type": requiredType,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
}

func testDependencyBlueprint() *store.Blueprint {
	annotation := map[string]interface{}{
		"selection": "single", "required_type": testLLMType,
		"filters": map[string]interface{}{"capabilities": []interface{}{"chat"}},
		"target": map[string]interface{}{
			"kind": "agent_dependency", "agent_id": "model-agent", "dependency_key": "llm",
		},
	}
	dynamicAnnotation := map[string]interface{}{
		"selection": "multiple", "required_type": testLLMType,
		"filters": map[string]interface{}{"capabilities": []interface{}{"chat"}},
		"target": map[string]interface{}{
			"kind": "runtime_catalog", "catalog_key": "dynamic_models", "dependency_key": "llm",
		},
	}
	return &store.Blueprint{
		Name: "Dependency Blueprint", Description: "test", Exposure: store.ExposurePublic, AuthorID: "author",
		Spec: store.JSONB{
			"name": "Dependency Blueprint", "description": "test", "properties": map[string]interface{}{},
			"configuration_schema": map[string]interface{}{
				"type": "object", "required": []interface{}{"model", "dynamic_models"},
				"properties": map[string]interface{}{
					"model": map[string]interface{}{"type": "string", dependencyAnnotationKey: annotation},
					"dynamic_models": map[string]interface{}{
						"type": "array", "items": map[string]interface{}{"type": "string"}, "uniqueItems": true,
						dependencyAnnotationKey: dynamicAnnotation,
					},
				},
			},
			"configuration":  map[string]interface{}{"model": "local", "dynamic_models": []interface{}{"local"}},
			"dependency_map": map[string]interface{}{},
			"agents": []interface{}{map[string]interface{}{
				"id": "model-agent", "name": "Model", "description": "test", "class_name": "example.LLMAgent",
			}},
		},
	}
}

func testNestedPluginDependencyBlueprint() *store.Blueprint {
	annotation := map[string]interface{}{
		"selection": "single", "required_type": testUnikoType,
		"filters": map[string]interface{}{"capabilities": []interface{}{"memory"}},
		"target": map[string]interface{}{
			"kind": "agent_dependency", "agent_id": "model-agent", "dependency_key": "uniko",
		},
	}
	return &store.Blueprint{
		Name: "Nested Plugin Blueprint", Description: "test", Exposure: store.ExposurePublic, AuthorID: "author",
		Spec: store.JSONB{
			"name": "Nested Plugin Blueprint", "description": "test", "properties": map[string]interface{}{},
			"configuration_schema": map[string]interface{}{
				"type": "object", "required": []interface{}{"memory"},
				"properties": map[string]interface{}{
					"memory": map[string]interface{}{"type": "string", dependencyAnnotationKey: annotation},
				},
			},
			"configuration":  map[string]interface{}{"memory": "memory"},
			"dependency_map": map[string]interface{}{},
			"agents": []interface{}{map[string]interface{}{
				"id": "model-agent", "name": "Model", "description": "test", "class_name": "example.LLMAgent",
				"additional_dependencies": []interface{}{"uniko"},
				"properties": map[string]interface{}{
					"llm_request_wrappers": []interface{}{map[string]interface{}{
						"kind": "example.UnikoMemoriesStore", "depends_on": []interface{}{"uniko"},
					}},
				},
			}},
		},
	}
}

// A blueprint template sees each model picked for a multiple selection with its
// name, while the configuration the guild keeps still holds the keys.
func TestProfileSelectionTemplateValuesNameTheSelectedModels(t *testing.T) {
	db, err := store.NewGormStore("sqlite", "file::memory:")
	if err != nil {
		t.Fatal(err)
	}
	registerTestLLMAgent(t, db)
	config := `
local:
  class_name: example.LLMResolver
  provided_type: ` + testLLMType + `
  catalog:
    display_name: Local Model
    capabilities: [chat]
    selectable: true
  properties:
    model: local/model
`
	deptest.Legacy(t, db, config, testOrgID)
	configPath := newProfileSource(db, testOrgID)
	bp, err := db.CreateBlueprint(testDependencyBlueprint())
	if err != nil {
		t.Fatal(err)
	}
	configuration := map[string]interface{}{
		"model":          "local",
		"dynamic_models": []interface{}{"local", "unlisted"},
	}

	view := profileSelectionTemplateValues(bp, configuration, configPath)

	want := []interface{}{
		map[string]interface{}{"key": "local", "display_name": "Local Model"},
		map[string]interface{}{"key": "unlisted", "display_name": "unlisted"},
	}
	if !reflect.DeepEqual(view["dynamic_models"], want) {
		t.Fatalf("template dynamic_models = %#v, want %#v", view["dynamic_models"], want)
	}
	if view["model"] != "local" {
		t.Fatalf("single selections must stay keys: %#v", view["model"])
	}
	if !reflect.DeepEqual(configuration["dynamic_models"], []interface{}{"local", "unlisted"}) {
		t.Fatalf("configuration was changed: %#v", configuration)
	}
}

func TestProfileSelectionTemplateValuesListTheModelsByName(t *testing.T) {
	db, err := store.NewGormStore("sqlite", "file::memory:")
	if err != nil {
		t.Fatal(err)
	}
	registerTestLLMAgent(t, db)
	profile := func(key, name string) string {
		return key + `:
  class_name: example.LLMResolver
  provided_type: ` + testLLMType + `
  catalog:
    display_name: ` + name + `
    capabilities: [chat]
    selectable: true
  properties:
    model: ` + key + `/model
`
	}
	config := profile("zeta", "Zeta") + profile("alpha", "alpha") + profile("beta", "Beta") + profile("beta2", "Beta")
	deptest.Legacy(t, db, config, testOrgID)
	configPath := newProfileSource(db, testOrgID)
	bp, err := db.CreateBlueprint(testDependencyBlueprint())
	if err != nil {
		t.Fatal(err)
	}
	configuration := map[string]interface{}{"model": "zeta", "dynamic_models": []interface{}{"zeta", "beta2", "alpha", "beta"}}

	view := profileSelectionTemplateValues(bp, configuration, configPath)

	got := []string{}
	for _, entry := range view["dynamic_models"].([]interface{}) {
		got = append(got, entry.(map[string]interface{})["key"].(string))
	}
	if want := []string{"alpha", "beta", "beta2", "zeta"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("models = %v, want %v (by name ignoring case, then key)", got, want)
	}
}

// One launch field may bind the same need of several agents, such as one
// memory store for two agents; each gets the chosen profile.
func TestMaterializeOneFieldForSeveralAgents(t *testing.T) {
	db, err := store.NewGormStore("sqlite", filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.RegisterAgent(&store.CatalogAgentEntry{
		QualifiedClassName: "example.EmbeddingAgent",
		AgentName:          "EmbeddingAgent",
		AgentPropsSchema:   store.JSONB{"type": "object"},
		MessageHandlers:    store.JSONB{},
		AgentDependencies: store.JSONB{
			"vectors": map[string]interface{}{"dependency_key": "vectors", "required_type": vectorsType},
		},
	}); err != nil {
		t.Fatal(err)
	}
	target := func(extra map[string]interface{}) map[string]interface{} {
		out := map[string]interface{}{"kind": "agent_dependency", "dependency_key": "vectors"}
		for key, value := range extra {
			out[key] = value
		}
		return out
	}
	blueprint := func(target map[string]interface{}) *store.Blueprint {
		return &store.Blueprint{Spec: store.JSONB{
			"name": "Embedding Guild", "description": "test",
			"configuration_schema": map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"embedding_profile": map[string]interface{}{
						"type": "string", dependencyAnnotationKey: map[string]interface{}{
							"selection": "single", "required_type": vectorsType, "target": target,
						},
					},
				},
			},
			"agents": []interface{}{
				map[string]interface{}{"id": "first", "name": "First", "description": "test", "class_name": "example.EmbeddingAgent"},
				map[string]interface{}{"id": "second", "name": "Second", "description": "test", "class_name": "example.EmbeddingAgent"},
			},
		}}
	}
	deptest.Presets(t, db, filepath.Join("testdata", "implementations"), testOrgID)
	configuration := map[string]interface{}{"embedding_profile": "vectors_local"}

	bp := blueprint(target(map[string]interface{}{"agent_ids": []interface{}{"first", "second"}}))
	var spec protocol.GuildSpec
	data, _ := json.Marshal(bp.Spec)
	if err := spec.UnmarshalJSON(data); err != nil {
		t.Fatal(err)
	}
	profiles, err := materializeBlueprintDependencySelections(db, bp, &spec, configuration, newProfileSource(db, testOrgID))
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"first", "second"} {
		if !reflect.DeepEqual(profiles[id], []string{"vectors_local"}) {
			t.Fatalf("profiles[%s] = %#v", id, profiles[id])
		}
		if spec.Agents[i].DependencyMap["vectors"].ClassName != "com.example.resolvers.VectorsResolver" {
			t.Fatalf("agent %s binding = %#v", id, spec.Agents[i].DependencyMap["vectors"])
		}
	}

	for name, bad := range map[string]map[string]interface{}{
		"both":      {"agent_id": "first", "agent_ids": []interface{}{"second"}},
		"duplicate": {"agent_ids": []interface{}{"first", "first"}},
		"unknown":   {"agent_ids": []interface{}{"first", "nobody"}},
	} {
		if err := validateBlueprintDependencyAnnotations(db, blueprint(target(bad))); err == nil {
			t.Fatalf("%s: target %v was accepted", name, bad)
		}
	}
}
