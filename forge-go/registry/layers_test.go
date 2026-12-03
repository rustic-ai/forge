package registry

import (
	"os"
	"path/filepath"
	"testing"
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

func layeredRegistry(t *testing.T) (string, string) {
	t.Helper()
	home := t.TempDir()
	appsDir := filepath.Join(home, "apps")
	t.Setenv("FORGE_APPS_DIR", appsDir)
	hostPath := filepath.Join(home, "registry.yaml")
	host := "entries:\n  - id: Host\n    class_name: host.Agent\n    runtime: uvx\n    package: host-pkg\n"
	if err := os.WriteFile(hostPath, []byte(host), 0o644); err != nil {
		t.Fatal(err)
	}
	return hostPath, appsDir
}

func TestAppLayersAddEntriesButNeverReplace(t *testing.T) {
	hostPath, appsDir := layeredRegistry(t)
	writeLayer(t, appsDir, "com.a", "1.0.0",
		"entries:\n  - id: A\n    class_name: app.Agent\n    runtime: uvx\n    package: a-pkg\n"+
			"  - id: Host\n    class_name: host.Agent\n    runtime: uvx\n    package: other-pkg\n", true)
	writeLayer(t, appsDir, "com.b", "1.0.0",
		"entries:\n  - id: A\n    class_name: app.Agent\n    runtime: uvx\n    package: a-pkg\n", true)
	writeLayer(t, appsDir, "com.c", "1.0.0",
		"entries:\n  - id: C\n    class_name: pending.Agent\n    runtime: uvx\n    package: c-pkg\n", false)

	reg, err := Load(hostPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	entries := reg.Entries()
	if entries["host.Agent"].Package != "host-pkg" || entries["host.Agent"].SourceApp != "" {
		t.Fatalf("an app replaced a host entry: %+v", entries["host.Agent"])
	}
	if entries["app.Agent"].SourceApp != "com.a@1.0.0" {
		t.Fatalf("shared entry should come from the first app: %+v", entries["app.Agent"])
	}
	if _, ok := entries["pending.Agent"]; ok {
		t.Fatal("an app without the installed marker was loaded")
	}
}

func TestReloadAndLookupMissPickUpNewApps(t *testing.T) {
	hostPath, appsDir := layeredRegistry(t)
	reg, err := Load(hostPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.InjectFilesystem("host.Agent", FilesystemPermission{Path: "/data", Mode: "rw"}); err != nil {
		t.Fatal(err)
	}

	writeLayer(t, appsDir, "com.new", "1.0.0", "entries:\n  - id: N\n    class_name: new.Agent\n    runtime: uvx\n    package: n\n", true)
	entry, err := reg.Lookup("new.Agent")
	if err != nil || entry.SourceApp != "com.new@1.0.0" {
		t.Fatalf("lookup miss didn't find the new app: %+v %v", entry, err)
	}

	if err := os.RemoveAll(filepath.Join(appsDir, "com.new")); err != nil {
		t.Fatal(err)
	}
	if err := reg.Reload(); err != nil {
		t.Fatal(err)
	}
	if _, ok := reg.Entries()["new.Agent"]; ok {
		t.Fatal("reload kept a removed app")
	}
	host := reg.Entries()["host.Agent"]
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
	if _, err := reg.Lookup("host.Agent"); err != nil {
		t.Fatal(err)
	}
}
