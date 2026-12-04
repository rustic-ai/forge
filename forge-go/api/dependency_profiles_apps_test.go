package api

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAppProfilesHaveLowestPriority(t *testing.T) {
	home := t.TempDir()
	appsDir := filepath.Join(home, "apps")
	t.Setenv("FORGE_APPS_DIR", appsDir)
	hostPath := filepath.Join(home, "agent-dependencies.yaml")
	if err := os.WriteFile(hostPath, []byte(`
llm:
  class_name: host.Resolver
  provided_type: host.LLM
`), 0o600); err != nil {
		t.Fatal(err)
	}
	appDir := filepath.Join(appsDir, "com.example.app", "1.0.0")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "profiles.yaml"), []byte(`
llm:
  class_name: app.Resolver
  provided_type: app.LLM
app_search:
  class_name: app.Search
  provided_type: app.SearchTool
`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Without the installed marker the layer is inactive.
	profiles, err := loadConfiguredDependencyProfiles(hostPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := profiles["app_search"]; ok {
		t.Fatal("an app without the installed marker added profiles")
	}

	if err := os.WriteFile(filepath.Join(appDir, "installed.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	profiles, err = loadConfiguredDependencyProfiles(hostPath)
	if err != nil {
		t.Fatal(err)
	}
	if profiles["llm"].ClassName != "host.Resolver" {
		t.Fatalf("an app profile replaced a host profile: %+v", profiles["llm"])
	}
	if profiles["app_search"].ClassName != "app.Search" {
		t.Fatalf("app profile missing: %+v", profiles)
	}

	// A missing host file still gives the app profiles.
	profiles, err = loadConfiguredDependencyProfiles(filepath.Join(home, "missing.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if profiles["llm"].ClassName != "app.Resolver" {
		t.Fatalf("expected the app profile when the host has none: %+v", profiles["llm"])
	}
}
