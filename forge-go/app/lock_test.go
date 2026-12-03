package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const lockTestRegistry = `entries:
  - id: ChatAgent
    class_name: com.example.chat.ChatAgent
    runtime: uvx
    package: example-chat
  - id: HelperAgent
    class_name: com.example.chat.HelperAgent
    runtime: uvx
    package: example-chat
  - id: ToolAgent
    class_name: com.example.chat.ToolAgent
    runtime: docker
    image: ghcr.io/example/tool:1.0
`

func lockTestPackage(t *testing.T) *Package {
	t.Helper()
	spec := map[string]interface{}{
		"name": "Chat", "description": "Chats",
		"agents": []interface{}{
			map[string]interface{}{"id": "chat", "name": "Chat", "description": "c", "class_name": "com.example.chat.ChatAgent"},
			map[string]interface{}{"id": "helper", "name": "Helper", "description": "h", "class_name": "com.example.chat.HelperAgent"},
			map[string]interface{}{"id": "tool", "name": "Tool", "description": "t", "class_name": "com.example.chat.ToolAgent"},
		},
	}
	manifest := Manifest{
		Schema: SchemaVersion, ID: "com.example.chat", Version: "1.0.0", Publisher: "Example",
		Listing:   Listing{Name: "Chat", Tagline: "Chats", Category: "Testing"},
		Blueprint: BlueprintSection{Exposure: "private"},
	}
	blueprint := BlueprintDoc{Name: "Chat", Description: "Chats", Version: "1.0.0", Exposure: "private", Spec: spec}
	pkg, err := NewPackage(manifest, blueprint, map[string][]byte{RegistryFile: []byte(lockTestRegistry)})
	if err != nil {
		t.Fatal(err)
	}
	return pkg
}

const platformExport = `rusticai-core==1.0.0 \
    --hash=sha256:01
rusticai-forge==1.0.0 \
    --hash=sha256:02
pydantic==2.0.0 \
    --hash=sha256:03
`

const environmentExport = `example-chat==1.2.0 \
    --hash=sha256:11
    # via rustic-app-environment
httpx==0.28.1 \
    --hash=sha256:12 \
    --hash=sha256:13
pydantic==2.1.0 \
    --hash=sha256:14
rusticai-core==1.0.0 \
    --hash=sha256:01
`

const environmentBOM = `{
  "bomFormat": "CycloneDX", "specVersion": "1.5", "version": 1,
  "components": [
    {"type": "library", "bom-ref": "example-chat-1", "name": "example-chat", "version": "1.2.0", "purl": "pkg:pypi/example-chat@1.2.0"},
    {"type": "library", "bom-ref": "httpx-2", "name": "httpx", "version": "0.28.1", "purl": "pkg:pypi/httpx@0.28.1"},
    {"type": "library", "bom-ref": "pydantic-3", "name": "pydantic", "version": "2.1.0", "purl": "pkg:pypi/pydantic@2.1.0"},
    {"type": "library", "bom-ref": "rusticai-core-4", "name": "rusticai-core", "version": "1.0.0", "purl": "pkg:pypi/rusticai-core@1.0.0"}
  ],
  "dependencies": [
    {"ref": "example-chat-1", "dependsOn": ["httpx-2", "rusticai-core-4"]}
  ]
}`

// fakeLockRun answers uv as if resolving: the platform project gets the
// platform export, any other project the environment export.
func fakeLockRun(t *testing.T, calls *[]string) func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error) {
	return func(_ context.Context, dir string, _ []string, _ string, args ...string) ([]byte, error) {
		joined := strings.Join(args, " ")
		*calls = append(*calls, joined)
		pyproject, err := os.ReadFile(filepath.Join(dir, "pyproject.toml"))
		if err != nil {
			return nil, err
		}
		platform := !strings.Contains(string(pyproject), "example-chat")
		switch {
		case args[0] == "lock":
			return nil, nil
		case strings.Contains(joined, "requirements.txt"):
			if platform {
				return []byte(platformExport), nil
			}
			return []byte(environmentExport), nil
		case strings.Contains(joined, "cyclonedx1.5"):
			return []byte(environmentBOM), nil
		}
		return nil, errors.New("unexpected uv call: " + joined)
	}
}

func TestLockSubtractsPlatformAndBuildsSBOM(t *testing.T) {
	pkg := lockTestPackage(t)
	var calls []string
	result, err := Lock(context.Background(), pkg, nil, LockOptions{
		UV: "uv", Python: "3.13", Platform: []string{"rusticai-forge==1.0.0", "rusticai-core"}, Env: []string{},
		Run: fakeLockRun(t, &calls),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Both uvx agents share one environment; the docker agent has none.
	if len(result.Set.Environments) != 2 {
		t.Fatalf("environments = %v", result.Set.Environments)
	}
	name := result.Set.Environments["com.example.chat.ChatAgent"]
	if name != "locks/chat-agent.txt" || result.Set.Environments["com.example.chat.HelperAgent"] != name {
		t.Fatalf("environments = %v", result.Set.Environments)
	}
	if result.Set.Agents["Chat"] != name || result.Set.Agents["Helper"] != name || len(result.Set.Agents) != 2 {
		t.Fatalf("agents = %v", result.Set.Agents)
	}
	lock := string(result.Files[name])
	for _, want := range []string{"example-chat==1.2.0", "httpx==0.28.1", "--hash=sha256:13"} {
		if !strings.Contains(lock, want) {
			t.Errorf("lock lacks %q:\n%s", want, lock)
		}
	}
	if strings.Contains(lock, "\nrusticai-core==") || strings.Contains(lock, "pydantic") {
		t.Errorf("lock includes a platform package:\n%s", lock)
	}

	warnings := strings.Join(result.Warnings, "\n")
	if !strings.Contains(warnings, "pydantic 2.1.0") || !strings.Contains(warnings, "isn't pinned by digest") {
		t.Errorf("warnings = %s", warnings)
	}

	locked, err := pkg.WithLocks(result)
	if err != nil {
		t.Fatal(err)
	}
	if locked.Manifest.Files[name] == "" || locked.Manifest.Files[SBOMFile] == "" {
		t.Fatalf("lock files aren't hashed in the manifest: %v", locked.Manifest.Files)
	}
	data, err := locked.Pack()
	if err != nil {
		t.Fatal(err)
	}
	read, err := Read(data)
	if err != nil {
		t.Fatal(err)
	}
	bom, err := read.ReadSBOM()
	if err != nil {
		t.Fatal(err)
	}
	summary := SummarizeSBOM(bom)
	if summary.Packages != 4 || summary.HostProvided != 2 || len(summary.Images) != 1 {
		t.Fatalf("summary = %+v", summary)
	}
	if len(summary.Agents) != 2 || len(summary.Agents[0].Packages) != 4 {
		t.Fatalf("agents = %+v", summary.Agents)
	}
	if purls := PackageURLs(bom); len(purls) != 4 {
		t.Fatalf("purls = %v", purls)
	}
}

func TestParseLockedRequirementsRejectsUnhashed(t *testing.T) {
	if _, err := parseLockedRequirements([]byte("httpx==0.28.1\n")); err == nil {
		t.Error("accepted a requirement without hashes")
	}
	if _, err := parseLockedRequirements([]byte("httpx>=0.28 \\\n    --hash=sha256:1\n")); err == nil {
		t.Error("accepted an unpinned requirement")
	}
	if _, err := parseLockedRequirements([]byte("-e ./local\n")); err == nil {
		t.Error("accepted an editable requirement")
	}
}

func TestCamelToKebab(t *testing.T) {
	cases := map[string]string{
		"LLMAgent":        "llm-agent",
		"ChatAgent":       "chat-agent",
		"HTTPServer2":     "http-server2",
		"simple":          "simple",
		"Agent_With.Dots": "agent-with-dots",
	}
	for in, want := range cases {
		if got := camelToKebab(in); got != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
	}
}

func TestSignaturesStayOutsideHashes(t *testing.T) {
	pkg := lockTestPackage(t)
	data, err := pkg.Pack()
	if err != nil {
		t.Fatal(err)
	}
	read, err := Read(data)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := read.ManifestJSON()
	if err != nil {
		t.Fatal(err)
	}
	name, err := read.AddSignature("ed25519", []byte(`{"type":"ed25519"}`))
	if err != nil {
		t.Fatal(err)
	}
	if name != "signatures/ed25519-1.json" {
		t.Fatalf("name = %s", name)
	}
	if second, _ := read.AddSignature("ed25519", []byte(`{"type":"ed25519","n":2}`)); second != "signatures/ed25519-2.json" {
		t.Fatalf("second name = %s", second)
	}
	if _, err := read.AddSignature("Bad/Kind", nil); err == nil {
		t.Fatal("accepted a bad signature kind")
	}
	signed, err := read.Pack()
	if err != nil {
		t.Fatal(err)
	}
	again, err := Read(signed)
	if err != nil {
		t.Fatalf("a signed package doesn't read back: %v", err)
	}
	after, err := again.ManifestJSON()
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(manifest) {
		t.Fatal("adding signatures changed the manifest bytes")
	}
	if len(again.SignatureNames()) != 2 {
		t.Fatalf("signatures = %v", again.SignatureNames())
	}

	// Signatures round-trip through an unpacked folder too.
	dir := t.TempDir()
	if err := again.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	fromDir, err := ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(fromDir.SignatureNames()) != 2 {
		t.Fatalf("signatures after ReadDir = %v", fromDir.SignatureNames())
	}
	repacked, err := fromDir.Pack()
	if err != nil {
		t.Fatal(err)
	}
	if string(repacked) != string(signed) {
		t.Fatal("an unpacked signed package doesn't repack to the same bytes")
	}

	// A signed package can't be locked again.
	if _, err := again.WithLocks(&LockResult{Set: &LockSet{}}); err == nil {
		t.Fatal("a read package was re-locked")
	}

	// Files outside the known paths are still refused.
	bad := rezip(t, signed, func(name string, content []byte) (string, []byte) {
		if name == "signatures/ed25519-1.json" {
			return "signatures/../evil.json", content
		}
		return name, content
	})
	if _, err := Read(bad); err == nil {
		t.Fatal("accepted a signature path that escapes")
	}
}

func TestLockSameClassDifferentRequirements(t *testing.T) {
	pkg := lockTestPackage(t)
	pkg.Blueprint.Spec["agents"] = []interface{}{
		map[string]interface{}{"name": "Plain", "description": "c", "class_name": "com.example.chat.ChatAgent"},
		map[string]interface{}{"name": "Extra", "description": "c", "class_name": "com.example.chat.ChatAgent", "forge_extra_deps": []interface{}{"rich==13.0"}},
		map[string]interface{}{"name": "Helper", "description": "h", "class_name": "com.example.chat.HelperAgent"},
	}
	var calls []string
	result, err := Lock(context.Background(), pkg, nil, LockOptions{
		UV: "uv", Python: "3.13", Platform: []string{"rusticai-forge==1.0.0", "rusticai-core"}, Env: []string{},
		Run: fakeLockRun(t, &calls),
	})
	if err != nil {
		t.Fatal(err)
	}
	plain, extra := result.Set.Agents["Plain"], result.Set.Agents["Extra"]
	if plain == "" || extra == "" || plain == extra {
		t.Fatalf("agents = %v", result.Set.Agents)
	}
	if result.Files[plain] == nil || result.Files[extra] == nil {
		t.Fatalf("lock files missing: %v", result.Files)
	}
	// The class has two environments, so it can't be looked up by class.
	if _, ok := result.Set.Environments["com.example.chat.ChatAgent"]; ok {
		t.Fatalf("environments = %v", result.Set.Environments)
	}
	if result.Set.Environments["com.example.chat.HelperAgent"] != result.Set.Agents["Helper"] {
		t.Fatalf("environments = %v", result.Set.Environments)
	}
	if _, err := pkg.WithLocks(result); err != nil {
		t.Fatal(err)
	}
}

func TestLockSetValidateChecksAgentPaths(t *testing.T) {
	files := map[string][]byte{"locks/a.txt": nil}
	ok := &LockSet{Environments: map[string]string{"C": "locks/a.txt"}, Agents: map[string]string{"A": "locks/a.txt"}}
	if err := ok.Validate(files); err != nil {
		t.Fatal(err)
	}
	for _, set := range []*LockSet{
		{Agents: map[string]string{"A": "locks/missing.txt"}},
		{Agents: map[string]string{"A": "other/a.txt"}},
		{Agents: map[string]string{"A": "locks/../a.txt"}},
	} {
		if err := set.Validate(files); err == nil {
			t.Errorf("accepted %v", set.Agents)
		}
	}
}

func TestValidateLockFile(t *testing.T) {
	if err := ValidateLockFile([]byte(environmentExport)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		"--extra-index-url https://evil.example/simple\n" + environmentExport,
		"example-chat @ git+https://example.com/chat \\\n    --hash=sha256:11\n",
		"example-chat>=1 \\\n    --hash=sha256:11\n",
	} {
		if err := ValidateLockFile([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
