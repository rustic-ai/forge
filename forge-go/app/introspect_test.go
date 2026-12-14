package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/registry"
)

func introspectTestPackage(t *testing.T, registryYAML string, agents ...map[string]interface{}) *Package {
	t.Helper()
	list := make([]interface{}, 0, len(agents))
	for _, agent := range agents {
		list = append(list, agent)
	}
	manifest := Manifest{Schema: SchemaVersion, ID: "com.example.needs", Version: "1.0.0", Listing: Listing{Name: "Needs"}}
	pkg, err := NewPackage(manifest, BlueprintDoc{Name: "Needs", Spec: map[string]interface{}{"name": "Needs", "agents": list}},
		map[string][]byte{RegistryFile: []byte(registryYAML)})
	if err != nil {
		t.Fatal(err)
	}
	return pkg
}

const introspectRegistry = `entries:
  - id: Memory
    class_name: com.example.MemoryAgent
    runtime: uvx
    package: example-memory
`

func readClass(t *testing.T, raw string) IntrospectedClass {
	t.Helper()
	var read IntrospectedClass
	if err := json.Unmarshal([]byte(raw), &read); err != nil {
		t.Fatal(err)
	}
	return read
}

func TestWithIntrospectionWritesScopedNeedsAndCatalog(t *testing.T) {
	pkg := introspectTestPackage(t, introspectRegistry,
		map[string]interface{}{"name": "Memory", "class_name": "com.example.MemoryAgent",
			"additional_dependencies": []interface{}{"kb:guild"}})
	// One key at two scopes, as MemoryAgent uses filesystem at guild and agent scope.
	read := map[string]IntrospectedClass{"com.example.MemoryAgent": readClass(t, `{
		"entry": {"qualified_class_name": "com.example.MemoryAgent", "agent_name": "MemoryAgent"},
		"needs": {
			"filesystem": {"scopes": ["guild", "agent"], "type": "rustic_ai.core.guild.agent_ext.depends.filesystem.FileSystem"},
			"kvstore": {"scopes": ["agent"], "type": null}
		}}`)}
	sourceNeeds := NeedStatements{
		"com.example.MemoryAgent": {"kvstore": {Type: "rustic_ai.core.KVStore"}},
		"Memory":                  {"kb": {Type: "rustic_ai.core.KnowledgeBase"}},
	}
	out, err := pkg.WithIntrospection(read, sourceNeeds, nil)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := out.RegistryEntries()
	if err != nil {
		t.Fatal(err)
	}
	needs := entries[0].Needs
	if len(needs) != 2 || needs[0].Key != "filesystem" || strings.Join(needs[0].Scopes, ",") != "agent,guild" || !needs[0].Shared() {
		t.Fatalf("needs = %+v", needs)
	}
	if needs[1].Key != "kvstore" || needs[1].Type != "rustic_ai.core.KVStore" || needs[1].Shared() {
		t.Fatalf("kvstore takes its type from needs: %+v", needs[1])
	}
	agents, err := out.CatalogAgents()
	if err != nil || len(agents["com.example.MemoryAgent"]) == 0 {
		t.Fatalf("agents.json = %v, %v", agents, err)
	}
	plugin := out.Manifest.AgentNeeds["Memory"]
	if len(plugin) != 1 || plugin[0].Key != "kb" || plugin[0].Scopes[0] != registry.ScopeGuild {
		t.Fatalf("agent_needs = %+v", out.Manifest.AgentNeeds)
	}
}

func TestWithIntrospectionRefusesUntypedAndDisagreeingNeeds(t *testing.T) {
	pkg := introspectTestPackage(t, introspectRegistry,
		map[string]interface{}{"name": "Memory", "class_name": "com.example.MemoryAgent", "additional_dependencies": []interface{}{"tool"}})
	read := map[string]IntrospectedClass{"com.example.MemoryAgent": readClass(t, `{"entry": {}, "needs": {
		"kvstore": {"scopes": ["agent"], "type": null},
		"llm": {"scopes": ["agent"], "type": "a.LLM"}}}`)}
	_, err := pkg.WithIntrospection(read, NeedStatements{"Memory": {"llm": {Type: "b.LLM"}}}, nil)
	if err == nil {
		t.Fatal("expected refusals")
	}
	for _, want := range []string{`needs "kvstore" with no type`, `needs "llm" as a.LLM, but rustic-app.yaml states b.LLM`, `additional_dependencies; state its type`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error misses %q: %v", want, err)
		}
	}
}

func TestWithIntrospectionRefusesHandWrittenNeedsThatDiffer(t *testing.T) {
	pkg := introspectTestPackage(t, introspectRegistry+`    needs:
      - key: llm
        type: a.LLM
        scopes: [guild]
`, map[string]interface{}{"name": "Memory", "class_name": "com.example.MemoryAgent"})
	read := map[string]IntrospectedClass{"com.example.MemoryAgent": readClass(t, `{"entry": {}, "needs": {"llm": {"scopes": ["agent"], "type": "a.LLM"}}}`)}
	if _, err := pkg.WithIntrospection(read, nil, nil); err == nil || !strings.Contains(err.Error(), "differ from its class's") {
		t.Fatalf("err = %v", err)
	}
}

func TestLockIntrospectsNonPlatformClasses(t *testing.T) {
	pkg := lockTestPackage(t)
	var calls []string
	uvRun := fakeLockRun(t, &calls)
	run := func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error) {
		switch {
		case len(args) > 0 && args[0] == "venv":
			return nil, os.MkdirAll(args[len(args)-1], 0o755)
		case len(args) > 0 && args[0] == "pip":
			return nil, nil
		case strings.HasSuffix(name, "python"):
			if args[0] != "-I" || filepath.Base(args[1]) != "forge_introspect.py" {
				return nil, errors.New("unexpected python call")
			}
			out := map[string]interface{}{}
			for _, class := range args[3:] {
				out[class] = map[string]interface{}{"entry": map[string]interface{}{"qualified_class_name": class},
					"needs": map[string]interface{}{"llm": map[string]interface{}{"scopes": []string{"agent"}, "type": "a.LLM"}}}
			}
			data, err := json.Marshal(out)
			if err != nil {
				return nil, err
			}
			// Output on stdout, as an agent module printing at import gives,
			// must not matter: the result is read from the file.
			return []byte("imported!\n"), os.WriteFile(args[2], data, 0o644)
		}
		return uvRun(ctx, dir, env, name, args...)
	}
	result, err := Lock(context.Background(), pkg, nil, LockOptions{
		UV: "uv", Python: "3.13", Platform: []string{"rusticai-forge==1.0.0", "rusticai-core"}, Env: []string{}, Run: run, Introspect: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Read) != 2 || result.Read["com.example.chat.ChatAgent"].Needs["llm"].Type == nil {
		t.Fatalf("read = %+v", result.Read)
	}
}

func TestWithIntrospectionRefusesLaunchFieldsForSharedNeeds(t *testing.T) {
	field := func(key string) map[string]interface{} {
		return map[string]interface{}{"type": "string", "x-rustic-profile": map[string]interface{}{
			"selection": "single", "required_type": "a.Type",
			"target": map[string]interface{}{"kind": "agent_dependency", "agent_id": "memory", "dependency_key": key},
		}}
	}
	spec := map[string]interface{}{
		"name":   "Needs",
		"agents": []interface{}{map[string]interface{}{"id": "memory", "name": "Memory", "class_name": "com.example.MemoryAgent"}},
		"configuration_schema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{
			"memory_filesystem": field("filesystem"),
			"memory_llm":        field("llm"),
		}},
	}
	manifest := Manifest{Schema: SchemaVersion, ID: "com.example.needs", Version: "1.0.0", Listing: Listing{Name: "Needs"}}
	pkg, err := NewPackage(manifest, BlueprintDoc{Name: "Needs", Spec: spec}, map[string][]byte{RegistryFile: []byte(introspectRegistry)})
	if err != nil {
		t.Fatal(err)
	}
	read := map[string]IntrospectedClass{"com.example.MemoryAgent": readClass(t, `{"entry": {}, "needs": {
		"filesystem": {"scopes": ["guild"], "type": "a.FS"},
		"llm": {"scopes": ["agent"], "type": "a.LLM"}}}`)}
	_, err = pkg.WithIntrospection(read, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "launch field memory_filesystem binds filesystem for agent memory") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "memory_llm") {
		t.Fatalf("an agent-scoped need may be bound at launch: %v", err)
	}
}

func TestNeedStatementsTakeATypeOrAMapping(t *testing.T) {
	var manifest Manifest
	data := []byte(`{"needs": {"Chat": {"llm": {"type": "a.LLM", "capabilities": ["tools", "chat"]}, "kv": "a.KV"}}}`)
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	llm := manifest.Needs["Chat"]["llm"].need("llm", registry.ScopeAgent)
	if llm.Type != "a.LLM" || strings.Join(llm.Capabilities, ",") != "chat,tools" {
		t.Fatalf("llm = %+v", llm)
	}
	if manifest.Needs["Chat"]["kv"].Type != "a.KV" {
		t.Fatalf("kv = %+v", manifest.Needs["Chat"]["kv"])
	}
	if err := json.Unmarshal([]byte(`{"needs": {"Chat": {"llm": {"type": "a.LLM", "colour": "red"}}}}`), &manifest); err == nil {
		t.Fatal("an unknown field in a need mapping was accepted")
	}
}

func TestWithIntrospectionCarriesCapabilities(t *testing.T) {
	pkg := introspectTestPackage(t, introspectRegistry, map[string]interface{}{"name": "Memory", "class_name": "com.example.MemoryAgent"})
	read := map[string]IntrospectedClass{"com.example.MemoryAgent": readClass(t, `{"entry": {}, "needs": {"llm": {"scopes": ["agent"], "type": "a.LLM"}}}`)}
	out, err := pkg.WithIntrospection(read, NeedStatements{"Memory": {"llm": {Type: "a.LLM", Capabilities: []string{"tools"}}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	entries, _ := out.RegistryEntries()
	if needs := entries[0].Needs; len(needs) != 1 || strings.Join(needs[0].Capabilities, ",") != "tools" {
		t.Fatalf("needs = %+v", needs)
	}
}

const dockerRegistry = `entries:
  - id: Box
    class_name: com.example.BoxAgent
    runtime: docker
    image: example/box:1
`

func TestDockerClassesNeedStatedNeeds(t *testing.T) {
	pkg := introspectTestPackage(t, dockerRegistry, map[string]interface{}{"name": "Box", "class_name": "com.example.BoxAgent"})
	if _, err := pkg.WithIntrospection(nil, nil, nil); err == nil || !strings.Contains(err.Error(), "can't read its needs") {
		t.Fatalf("a docker class without stated needs was packed: %v", err)
	}
	out, err := pkg.WithIntrospection(nil, NeedStatements{"com.example.BoxAgent": {}}, nil)
	if err != nil {
		t.Fatalf("an explicit empty mapping states no needs: %v", err)
	}
	entries, _ := out.RegistryEntries()
	if len(entries[0].Needs) != 0 {
		t.Fatalf("needs = %+v", entries[0].Needs)
	}
	out, err = pkg.WithIntrospection(nil, NeedStatements{"Box": {"fs": {Type: "a.FS", Scopes: []string{"guild"}}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	entries, _ = out.RegistryEntries()
	if needs := entries[0].Needs; len(needs) != 1 || needs[0].Type != "a.FS" || !needs[0].Shared() {
		t.Fatalf("needs = %+v", needs)
	}
}

func TestLaunchFieldsAreCheckedAgainstPlatformNeeds(t *testing.T) {
	spec := map[string]interface{}{
		"name":   "Search",
		"agents": []interface{}{map[string]interface{}{"id": "vectors", "name": "Vectors", "class_name": "rustic_ai.core.agents.indexing.vector_agent.VectorAgent"}},
		"configuration_schema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{
			"store": map[string]interface{}{"type": "string", "x-rustic-profile": map[string]interface{}{
				"target": map[string]interface{}{"kind": "agent_dependency", "agent_id": "vectors", "dependency_key": "vectorstore"},
			}},
		}},
	}
	manifest := Manifest{Schema: SchemaVersion, ID: "com.example.search", Version: "1.0.0", Listing: Listing{Name: "Search"}}
	pkg, err := NewPackage(manifest, BlueprintDoc{Name: "Search", Spec: spec}, nil)
	if err != nil {
		t.Fatal(err)
	}
	platform := map[string]registry.AgentRegistryEntry{"rustic_ai.core.agents.indexing.vector_agent.VectorAgent": {
		ClassName: "rustic_ai.core.agents.indexing.vector_agent.VectorAgent", Runtime: registry.RuntimeUVX,
		Needs: []registry.Need{{Key: "vectorstore", Type: "a.VectorStore", Scopes: []string{registry.ScopeGuild}}},
	}}
	if _, err := pkg.WithIntrospection(nil, nil, platform); err == nil || !strings.Contains(err.Error(), "launch field store binds vectorstore") {
		t.Fatalf("err = %v", err)
	}
}

func TestResolverPackagesAreRefusedOnceNeedsAreRead(t *testing.T) {
	registryYAML := `entries:
  - id: Memory
    class_name: com.example.MemoryAgent
    runtime: uvx
    package: example-memory
    with_dependencies: [example-resolver==1.0.0]
`
	pkg := introspectTestPackage(t, registryYAML, map[string]interface{}{"name": "Memory", "class_name": "com.example.MemoryAgent"})
	host := &Host{Resolvers: map[string][]HostResolver{"example-resolver": {{ID: "com.example.chat-resolver", ProvidedType: "a.LLM"}}}}
	// Before its needs are read the source can't show the class needs a.LLM.
	if problems, _, err := ResolverPackageProblems(pkg, host); err != nil || len(problems) != 0 {
		t.Fatalf("problems before reading needs = %v %v", problems, err)
	}
	read := map[string]IntrospectedClass{"com.example.MemoryAgent": readClass(t, `{"entry": {}, "needs": {"llm": {"scopes": ["agent"], "type": "a.LLM"}}}`)}
	out, err := pkg.WithIntrospection(read, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	problems, _, err := ResolverPackageProblems(out, host)
	if err != nil || len(problems) != 1 || !strings.Contains(problems[0], "com.example.chat-resolver") {
		t.Fatalf("problems after reading needs = %v %v", problems, err)
	}
}

func TestWithIntrospectionCopiesRusticEffects(t *testing.T) {
	pkg := introspectTestPackage(t, introspectRegistry,
		map[string]interface{}{"name": "Reader", "class_name": "com.example.MemoryAgent"})
	read := map[string]IntrospectedClass{"com.example.MemoryAgent": readClass(t, `{"entry": {}, "needs": {},
		"effects": [
			{"id": "opens-window", "where": "desktop", "when": {"headless": false}, "summary": "Opens a Chrome window on this computer."},
			{"id": "browser-profile", "where": "desktop", "summary": "Keeps cookies here."},
			{"id": "browser-profile", "where": "hosted", "summary": "Keeps cookies on the server."}
		]}`)}
	out, err := pkg.WithIntrospection(read, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := out.RegistryEntries()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries[0].Effects) != 3 || entries[0].Effects[0].When["headless"] != false {
		t.Fatalf("effects = %+v", entries[0].Effects)
	}
	// Using a field Forge 0.11.0 introduced raises the app's engines.forge.
	if got := out.Manifest.Engines[EngineForge]; !strings.Contains(got, "0.11.0") {
		t.Fatalf("engines.forge = %q", got)
	}
}

func TestWithIntrospectionRefusesInvalidEffects(t *testing.T) {
	pkg := introspectTestPackage(t, introspectRegistry,
		map[string]interface{}{"name": "Reader", "class_name": "com.example.MemoryAgent"})
	for body, want := range map[string]string{
		`[{"id": "reads-files", "summary": "x"}]`:                                                "reads-files",
		`[{"id": "browser-profile", "summary": "a"}, {"id": "browser-profile", "summary": "b"}]`: "more than once",
		`[{"id": "opens-window"}]`:                                                               "summary is required",
	} {
		read := map[string]IntrospectedClass{"com.example.MemoryAgent": readClass(t, `{"entry": {}, "needs": {}, "effects": `+body+`}`)}
		if _, err := pkg.WithIntrospection(read, nil, nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", body, err)
		}
	}
	// Hand-written effects that differ from the class's are refused.
	differ := introspectTestPackage(t, introspectRegistry+"    effects:\n      - id: browser-profile\n        summary: Other.\n",
		map[string]interface{}{"name": "Reader", "class_name": "com.example.MemoryAgent"})
	read := map[string]IntrospectedClass{"com.example.MemoryAgent": readClass(t, `{"entry": {}, "needs": {},
		"effects": [{"id": "browser-profile", "summary": "Keeps cookies here."}]}`)}
	if _, err := differ.WithIntrospection(read, nil, nil); err == nil || !strings.Contains(err.Error(), "rustic_effects") {
		t.Fatalf("differing effects: %v", err)
	}
}
