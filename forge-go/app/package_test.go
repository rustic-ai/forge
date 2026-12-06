package app

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/registry"
)

func initTemplate(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "starter")
	if err := Init(dir, InitOptions{ID: "com.example.starter", Name: "Starter", Publisher: "Example"}); err != nil {
		t.Fatalf("init: %v", err)
	}
	return dir
}

func buildTemplate(t *testing.T, dir string) *Package {
	t.Helper()
	pkg, report, err := Build(dir, nil)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if !report.OK() {
		t.Fatalf("report not ok: %+v", report)
	}
	return pkg
}

func TestTemplateBuildsAndPacksDeterministically(t *testing.T) {
	dir := initTemplate(t)
	first, err := buildTemplate(t, dir).Pack()
	if err != nil {
		t.Fatal(err)
	}
	second, err := buildTemplate(t, dir).Pack()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("packing the same source twice gave different bytes")
	}

	pkg, err := Read(first)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if pkg.Manifest.ID != "com.example.starter" || pkg.Manifest.Listing.Name != "Starter" {
		t.Fatalf("unexpected manifest: %+v", pkg.Manifest)
	}
	if !strings.HasPrefix(pkg.Blueprint.Icon, "data:image/svg+xml;base64,") {
		t.Fatalf("icon is not a data URI: %.40s", pkg.Blueprint.Icon)
	}
	prompt, _ := pkg.Blueprint.Spec["configuration"].(map[string]interface{})["system_prompt"].(string)
	if prompt == "" {
		t.Fatal("!code system prompt was not resolved")
	}
}

func TestBuildRejectsIncludesOutsideTheApp(t *testing.T) {
	dir := initTemplate(t)
	outside := filepath.Join(filepath.Dir(dir), "secret.md")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	guildPath := filepath.Join(dir, "blueprint", "guild.yaml")
	data, err := os.ReadFile(guildPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"../../secret.md", outside} {
		patched := strings.Replace(string(data), "!code ../prompts/system.md", "!code "+target, 1)
		if patched == string(data) {
			t.Fatal("template no longer includes ../prompts/system.md")
		}
		if err := os.WriteFile(guildPath, []byte(patched), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := Build(dir, nil); err == nil {
			t.Fatalf("build accepted an include of %s", target)
		}
	}
}

func TestBuildRejectsSymlinkEscape(t *testing.T) {
	dir := initTemplate(t)
	outside := filepath.Join(filepath.Dir(dir), "secret.md")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	prompt := filepath.Join(dir, "prompts", "system.md")
	if err := os.Remove(prompt); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, prompt); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Build(dir, nil); err == nil {
		t.Fatal("build followed a symlink out of the app folder")
	}
}

func rezip(t *testing.T, data []byte, edit func(name string, content []byte) (string, []byte)) []byte {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	for _, file := range reader.File {
		rc, _ := file.Open()
		var content bytes.Buffer
		_, _ = content.ReadFrom(rc)
		_ = rc.Close()
		name, body := edit(file.Name, content.Bytes())
		if name == "" {
			continue
		}
		w, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(body)
	}
	_ = writer.Close()
	return buf.Bytes()
}

func TestReadRejectsTamperedAndUnsafePackages(t *testing.T) {
	data, err := buildTemplate(t, initTemplate(t)).Pack()
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string][]byte{
		"tampered file": rezip(t, data, func(name string, content []byte) (string, []byte) {
			if name == BlueprintFile {
				return name, append(content, ' ')
			}
			return name, content
		}),
		"zip slip": rezip(t, data, func(name string, content []byte) (string, []byte) {
			if name == "assets/icon.svg" {
				return "../evil.svg", content
			}
			return name, content
		}),
		"unknown file": rezip(t, data, func(name string, content []byte) (string, []byte) {
			if name == "assets/icon.svg" {
				return "run.sh", content
			}
			return name, content
		}),
		"missing file": rezip(t, data, func(name string, content []byte) (string, []byte) {
			if name == "assets/icon.svg" {
				return "", nil
			}
			return name, content
		}),
		"not a zip": []byte("hello"),
	}
	for name, pkg := range cases {
		if _, err := Read(pkg); err == nil {
			t.Errorf("%s: Read accepted it", name)
		}
	}
}

func TestReadDirMatchesPackage(t *testing.T) {
	pkg := buildTemplate(t, initTemplate(t))
	dir := filepath.Join(t.TempDir(), "unpacked")
	if err := pkg.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "installed.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	loaded, err := ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	want, _ := pkg.Pack()
	got, _ := loaded.Pack()
	if !bytes.Equal(want, got) {
		t.Fatal("package read from its folder packs differently")
	}

	if err := os.WriteFile(filepath.Join(dir, "assets", "icon.svg"), []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadDir(dir); err == nil {
		t.Fatal("ReadDir accepted a changed file")
	}
}

func TestCheckAppliesSchemaTwoRules(t *testing.T) {
	manifest := Manifest{Schema: SchemaVersion, ID: "com.example.check", Version: "1.0.0", Listing: Listing{Name: "Check"}}
	blueprint := BlueprintDoc{Name: "Check", Spec: map[string]interface{}{
		"dependency_map": map[string]interface{}{"llm": map[string]interface{}{"class_name": "r.Resolver"}},
		"agents": []interface{}{
			map[string]interface{}{"name": "Mine", "class_name": "x.Agent"},
			map[string]interface{}{"name": "Missing", "class_name": "x.Missing"},
			map[string]interface{}{"name": "Proxy", "class_name": "rustic_ai.core.agents.utils.user_proxy_agent.UserProxyAgent"},
		},
	}}
	pkg, err := NewPackage(manifest, blueprint, map[string][]byte{
		RegistryFile: []byte(`entries:
  - id: A
    class_name: x.Agent
    runtime: uvx
    package: mine
    with_dependencies: [rusticai-litellm==1.0.0, rusticai-core]
    needs:
      - {key: llm, type: r.LLM, scopes: [agent]}
  - id: P
    class_name: rustic_ai.forge.agents.Replaced
    runtime: uvx
    package: theirs
  - id: S
    class_name: x.Search
    runtime: uvx
    package: rusticai-litellm==1.0.0
`),
		ProfilesFile: []byte("llm_x:\n  class_name: r.Resolver\n  provided_type: r.LLM\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	host := &Host{
		Registry: map[string]registry.AgentRegistryEntry{
			"x.Agent": {ID: "A", ClassName: "x.Agent", Runtime: "uvx", Package: "theirs"},
			"rustic_ai.core.agents.utils.user_proxy_agent.UserProxyAgent": {ID: "U", ClassName: "rustic_ai.core.agents.utils.user_proxy_agent.UserProxyAgent", Runtime: "uvx", Package: "rusticai-core"},
		},
		Resolvers: map[string][]HostResolver{"rusticai-litellm": {{ID: "ai.rustic.litellm", ProvidedType: "r.LLM"}}},
	}
	report := Check(pkg, host)
	// An app's own class may differ from a host entry; a platform class may not be replaced.
	if len(report.Conflicts) != 1 || report.Conflicts[0].Name != "rustic_ai.forge.agents.Replaced" {
		t.Fatalf("conflicts = %+v", report.Conflicts)
	}
	errors := strings.Join(report.Errors, "\n")
	for _, want := range []string{
		"rusticai-core, a platform package",
		"profiles.yaml is no longer packaged",
		"the blueprint binds dependencies",
		"agent class x.Missing has no entry",
		"x.Agent lists rusticai-litellm in with_dependencies, the package of dependency implementation ai.rustic.litellm, which provides r.LLM that it needs",
	} {
		if !strings.Contains(errors, want) {
			t.Errorf("errors miss %q:\n%s", want, errors)
		}
	}
	if strings.Contains(errors, "x.Search") {
		t.Errorf("an agent whose own package holds a resolver is fine:\n%s", errors)
	}
	if strings.Contains(errors, "UserProxyAgent") {
		t.Errorf("a platform class from the host registry is fine:\n%s", errors)
	}
}

func TestResolverPackageIsRefusedOnlyForANeedItProvides(t *testing.T) {
	resolvers := map[string][]HostResolver{"rusticai-pandas-analyst": {{ID: "ai.rustic.pandas", ProvidedType: "p.DataAnalyzer"}}}
	entry := registry.AgentRegistryEntry{ClassName: "x.ReAct", Package: "x-react", WithDependencies: []string{"rusticai-pandas-analyst==1.0.0"}}

	// Its plugins import the package; it needs no data analyzer.
	problems, notes := entryPackageProblems(entry, []string{"r.LLM"}, resolvers)
	if len(problems) != 0 || len(notes) != 1 || !strings.Contains(notes[0], "ai.rustic.pandas") {
		t.Fatalf("problems = %v, notes = %v", problems, notes)
	}
	// Needing the type it provides, the app would bring its own resolver.
	problems, _ = entryPackageProblems(entry, []string{"r.LLM", "p.DataAnalyzer"}, resolvers)
	if len(problems) != 1 || !strings.Contains(problems[0], "provides p.DataAnalyzer") {
		t.Fatalf("problems = %v", problems)
	}
}

func TestVersionsAndRanges(t *testing.T) {
	m := Manifest{ID: "com.example.v", Engines: map[string]string{EngineForge: ">=0.8.0 <1.0.0"}}
	for running, ok := range map[string]bool{"0.8.3": true, "0.9.0-rc.1": true, "1.0.0": false, "0.7.9": false, "dev": true, "0.8.3-12-gabc": true} {
		err := m.CheckEngine(EngineForge, running)
		if (err == nil) != ok {
			t.Errorf("running %s: got %v, want ok=%v", running, err, ok)
		}
	}
	if CompareVersions("1.0.0-alpha", "1.0.0") >= 0 || CompareVersions("1.10.0", "1.9.0") <= 0 {
		t.Error("CompareVersions orders wrongly")
	}
}
