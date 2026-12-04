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

func TestCheckFindsConflictsAndLiteralSecrets(t *testing.T) {
	manifest := Manifest{Schema: SchemaVersion, ID: "com.example.check", Version: "1.0.0", Listing: Listing{Name: "Check"}}
	blueprint := BlueprintDoc{Name: "Check", Spec: map[string]interface{}{
		"agents": []interface{}{map[string]interface{}{"class_name": "x.Agent"}},
	}}
	pkg, err := NewPackage(manifest, blueprint, map[string][]byte{
		RegistryFile: []byte("entries:\n  - id: A\n    class_name: x.Agent\n    runtime: uvx\n    package: mine\n"),
		ProfilesFile: []byte("llm_x:\n  class_name: r.Resolver\n  provided_type: r.LLM\n  properties:\n    api_key: sk-abcdefghijklmnopqrstuvwxyz\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	host, _ := LoadHost("")
	host.Registry = map[string]registry.AgentRegistryEntry{"x.Agent": {ID: "A", ClassName: "x.Agent", Runtime: "uvx", Package: "theirs"}}
	report := Check(pkg, host)
	if len(report.Conflicts) != 1 || report.Conflicts[0].Name != "x.Agent" {
		t.Fatalf("expected an agent conflict: %+v", report.Conflicts)
	}
	if len(report.Errors) == 0 || !strings.Contains(strings.Join(report.Errors, " "), "api_key") {
		t.Fatalf("expected a literal secret error: %+v", report.Errors)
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
