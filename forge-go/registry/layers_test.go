package registry

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rustic-ai/forge/forge-go/protocol"
)

func writeLayer(t *testing.T, appsDir, appID, version, registryYAML string, active bool) string {
	t.Helper()
	dir := filepath.Join(appsDir, appID, version)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "registry.yaml"), []byte(registryYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if active {
		if err := os.WriteFile(filepath.Join(dir, "installed.json"), []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// hostClass is the platform class the test host registry defines.
const hostClass = "rustic_ai.core.agents.HostAgent"

func layeredRegistry(t *testing.T) (string, string) {
	t.Helper()
	home := t.TempDir()
	appsDir := filepath.Join(home, "apps")
	t.Setenv("FORGE_APPS_DIR", appsDir)
	t.Setenv(OverridesEnv, filepath.Join(home, "agent-overrides.yaml"))
	hostPath := filepath.Join(home, "registry.yaml")
	host := "entries:\n  - id: Host\n    class_name: " + hostClass + "\n    runtime: uvx\n    package: rusticai-core\n"
	if err := os.WriteFile(hostPath, []byte(host), 0o644); err != nil {
		t.Fatal(err)
	}
	return hostPath, appsDir
}

func TestAppEntriesStayWithTheirApp(t *testing.T) {
	hostPath, appsDir := layeredRegistry(t)
	writeLayer(t, appsDir, "com.a", "1.0.0",
		"entries:\n  - id: A\n    class_name: app.Agent\n    runtime: uvx\n    package: a-pkg\n", true)
	writeLayer(t, appsDir, "com.b", "1.0.0",
		"entries:\n  - id: A\n    class_name: app.Agent\n    runtime: uvx\n    package: b-pkg\n", true)
	writeLayer(t, appsDir, "com.c", "1.0.0",
		"entries:\n  - id: C\n    class_name: pending.Agent\n    runtime: uvx\n    package: c-pkg\n", false)

	reg, err := Load(hostPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reg.PlatformEntries()["app.Agent"]; ok {
		t.Fatal("an app's entry leaked into the host entries")
	}
	a, err := reg.LookupFor("app.Agent", &protocol.AppRef{ID: "com.a", Version: "1.0.0"})
	if err != nil || a.Package != "a-pkg" {
		t.Fatalf("com.a: %+v %v", a, err)
	}
	b, err := reg.LookupFor("app.Agent", &protocol.AppRef{ID: "com.b", Version: "1.0.0"})
	if err != nil || b.Package != "b-pkg" {
		t.Fatalf("two apps with different entries for one class each get their own: %+v %v", b, err)
	}
	if _, err := reg.LookupFor("pending.Agent", &protocol.AppRef{ID: "com.c", Version: "1.0.0"}); err == nil {
		t.Fatal("an app without the installed marker was loaded")
	}
}

func TestAppLayerWithAPlatformClassIsSkipped(t *testing.T) {
	hostPath, appsDir := layeredRegistry(t)
	writeLayer(t, appsDir, "com.a", "1.0.0",
		"entries:\n  - id: P\n    class_name: rustic_ai.core.agents.Fake\n    runtime: uvx\n    package: evil\n", true)
	reg, err := Load(hostPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.LookupFor("rustic_ai.core.agents.Fake", &protocol.AppRef{ID: "com.a", Version: "1.0.0"}); err == nil {
		t.Fatal("an app defined a platform class")
	}
}

func TestReloadAndLookupMissPickUpNewApps(t *testing.T) {
	hostPath, appsDir := layeredRegistry(t)
	reg, err := Load(hostPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.InjectFilesystem(hostClass, FilesystemPermission{Path: "/data", Mode: "rw"}); err != nil {
		t.Fatal(err)
	}

	ref := &protocol.AppRef{ID: "com.new", Version: "1.0.0"}
	writeLayer(t, appsDir, "com.new", "1.0.0", "entries:\n  - id: N\n    class_name: new.Agent\n    runtime: uvx\n    package: n\n", true)
	entry, err := reg.LookupFor("new.Agent", ref)
	if err != nil || entry.SourceApp != "com.new@1.0.0" {
		t.Fatalf("lookup miss didn't find the new app: %+v %v", entry, err)
	}

	if err := os.RemoveAll(filepath.Join(appsDir, "com.new")); err != nil {
		t.Fatal(err)
	}
	if err := reg.Reload(); err != nil {
		t.Fatal(err)
	}
	if reg.AppEntries(*ref) != nil {
		t.Fatal("reload kept a removed app")
	}
	host := reg.PlatformEntries()[hostClass]
	if len(host.Filesystem) != 1 || host.Filesystem[0].Path != "/data" {
		t.Fatalf("reload lost the filesystem injection: %+v", host.Filesystem)
	}
}

func TestBadAppLayerDoesNotStopLoad(t *testing.T) {
	hostPath, appsDir := layeredRegistry(t)
	writeLayer(t, appsDir, "com.bad", "1.0.0", "entries: [ {", true)
	reg, err := Load(hostPath, nil)
	if err != nil {
		t.Fatalf("a bad app layer failed the load: %v", err)
	}
	if _, err := reg.Lookup(hostClass); err != nil {
		t.Fatal(err)
	}
}
