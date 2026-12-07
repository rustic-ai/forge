package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// writeTemp writes content to a file named name inside a fresh temp dir and
// returns its path.
func writeTemp(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("failed to write temp file: %v", err)
	}
	return path
}

func TestLoadGuild_DirectJSONSpec(t *testing.T) {
	path := writeTemp(t, "guild.json", `{"name":"Echo Guild","description":"d","agents":[]}`)

	spec, err := (&GuildRuntime{}).LoadGuild(path)
	if err != nil {
		t.Fatalf("LoadGuild returned error: %v", err)
	}
	if spec.Name != "Echo Guild" {
		t.Fatalf("expected name %q, got %q", "Echo Guild", spec.Name)
	}
}

func TestLoadGuild_BlueprintWrapper(t *testing.T) {
	// A blueprint wrapper nests the guild under a "spec" field; LoadGuild must
	// unwrap it and return the inner spec, not the wrapper.
	path := writeTemp(t, "blueprint.json",
		`{"name":"Wrapper","exposure":"public","spec":{"name":"Inner Guild","description":"d","agents":[]}}`)

	spec, err := (&GuildRuntime{}).LoadGuild(path)
	if err != nil {
		t.Fatalf("LoadGuild returned error: %v", err)
	}
	if spec.Name != "Inner Guild" {
		t.Fatalf("expected unwrapped name %q, got %q", "Inner Guild", spec.Name)
	}
}

func TestLoadGuild_YAMLSpecFallsThrough(t *testing.T) {
	// YAML is not valid JSON, so the blueprint sniff fails and LoadGuild must
	// fall through to the extension-based parser.
	path := writeTemp(t, "guild.yaml", "name: YAML Guild\ndescription: d\nagents: []\n")

	spec, err := (&GuildRuntime{}).LoadGuild(path)
	if err != nil {
		t.Fatalf("LoadGuild returned error: %v", err)
	}
	if spec.Name != "YAML Guild" {
		t.Fatalf("expected name %q, got %q", "YAML Guild", spec.Name)
	}
}

func TestLoadGuild_MissingFile(t *testing.T) {
	_, err := (&GuildRuntime{}).LoadGuild(filepath.Join(t.TempDir(), "does-not-exist.json"))
	if err == nil {
		t.Fatal("expected an error for a missing file, got nil")
	}
}

func TestLoadGuild_UnsupportedExtension(t *testing.T) {
	// Not a blueprint (no "spec") and an extension ParseFile rejects.
	path := writeTemp(t, "guild.txt", "not a guild")
	_, err := (&GuildRuntime{}).LoadGuild(path)
	if err == nil {
		t.Fatal("expected an error for an unsupported extension, got nil")
	}
}

func TestPlanRunBindingsChoosesBuiltinImplementations(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "registry.yaml")
	registryYAML := "entries:\n" +
		"  - id: LLM\n    class_name: rustic_ai.core.agents.llm.simple_llm_agent.SimpleLLMAgent\n    runtime: uvx\n" +
		"    needs:\n      - {key: llm, type: t.LLM, scopes: [agent]}\n" +
		"  - id: Vec\n    class_name: rustic_ai.core.agents.indexing.vector_agent.VectorAgent\n    runtime: uvx\n" +
		"    needs:\n      - {key: filesystem, type: t.FS, scopes: [guild]}\n"
	if err := os.WriteFile(path, []byte(registryYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FORGE_APPS_DIR", filepath.Join(dir, "apps"))
	t.Setenv(registry.OverridesEnv, filepath.Join(dir, "overrides.yaml"))
	reg, err := registry.Load(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	spec := &protocol.GuildSpec{Agents: []protocol.AgentSpec{
		{Name: "Chat", ClassName: "rustic_ai.core.agents.llm.simple_llm_agent.SimpleLLMAgent"},
		{Name: "Vectors", ClassName: "rustic_ai.core.agents.indexing.vector_agent.VectorAgent"},
	}}
	impls := []*dependencies.Implementation{
		{ID: "ai.rustic.a-llm", ProvidedType: "t.LLM", Presets: []dependencies.Preset{{ID: "a-default"}}},
		{ID: "ai.rustic.b-llm", ProvidedType: "t.LLM"},
		{ID: "ai.rustic.local-fs", ProvidedType: "t.FS"},
	}
	if _, err := PlanRunBindings(spec, reg, impls, nil, nil); err == nil || !strings.Contains(err.Error(), "none is preferred") {
		t.Fatalf("two fitting implementations and no preference: %v", err)
	}
	plan, err := PlanRunBindings(spec, reg, impls, map[string]string{"llm": "ai.rustic.a-llm"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != 2 || plan[0].Need.Key != "filesystem" || plan[0].Implementation != "ai.rustic.local-fs" || plan[0].Profile != "ai.rustic.local-fs" ||
		plan[1].Implementation != "ai.rustic.a-llm" || plan[1].Profile != "a-default" {
		t.Fatalf("plan = %+v", plan)
	}
	if plan, err = PlanRunBindings(spec, reg, impls, nil, map[string]bool{BindingID("llm", "t.LLM"): true}); err != nil || len(plan) != 1 {
		t.Fatalf("a bound need is left alone: %+v %v", plan, err)
	}
	// A binding of the key for another type leaves the need unbound.
	if _, err = PlanRunBindings(spec, reg, impls, nil, map[string]bool{BindingID("llm", "t.Other"): true}); err == nil {
		t.Fatal("a binding of another type bound the need")
	}
}

func TestPlanRunBindingsBindsPerTypeResolverNeedsAndPresetCapabilities(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "registry.yaml")
	registryYAML := "entries:\n" +
		"  - id: A\n    class_name: rustic_ai.core.agents.testutils.a.A\n    runtime: uvx\n" +
		"    needs:\n      - {key: model, type: t.Chat, scopes: [agent], capabilities: [tools]}\n" +
		"  - id: B\n    class_name: rustic_ai.core.agents.testutils.b.B\n    runtime: uvx\n" +
		"    needs:\n      - {key: model, type: t.Vectors, scopes: [agent]}\n"
	if err := os.WriteFile(path, []byte(registryYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FORGE_APPS_DIR", filepath.Join(dir, "apps"))
	t.Setenv(registry.OverridesEnv, filepath.Join(dir, "overrides.yaml"))
	reg, err := registry.Load(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	spec := &protocol.GuildSpec{Agents: []protocol.AgentSpec{{Name: "A", ClassName: "rustic_ai.core.agents.testutils.a.A"}, {Name: "B", ClassName: "rustic_ai.core.agents.testutils.b.B"}}}
	impls := []*dependencies.Implementation{
		// Tool calling comes from the second preset only.
		{ID: "com.example.chat", ProvidedType: "t.Chat", Presets: []dependencies.Preset{
			{ID: "plain"}, {ID: "with-tools", Capabilities: []string{"tools"}}}},
		{ID: "com.example.vectors", ProvidedType: "t.Vectors",
			Needs:   []dependencies.ImplementationNeed{{KeyFromProperty: "helper_key", Type: "t.Helper"}, {Key: "extra", Type: "t.Extra", Optional: true}},
			Presets: []dependencies.Preset{{ID: "vectors", Properties: map[string]interface{}{"helper_key": "helper"}}}},
		{ID: "com.example.helper", ProvidedType: "t.Helper"},
	}
	plan, err := PlanRunBindings(spec, reg, impls, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, binding := range plan {
		got = append(got, binding.Need.Key+"/"+binding.Need.Type+"="+binding.Profile)
	}
	if strings.Join(got, ",") != "model/t.Chat=with-tools,model/t.Vectors=vectors,helper/t.Helper=com.example.helper" {
		t.Fatalf("plan = %v", got)
	}
}
