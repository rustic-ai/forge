package registry

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rustic-ai/forge/forge-go/protocol"
)

func TestLookupForUsesTheAppVersion(t *testing.T) {
	hostPath, appsDir := layeredRegistry(t)
	writeLayer(t, appsDir, "com.a", "1.0.0",
		"entries:\n  - id: A\n    class_name: app.Agent\n    runtime: uvx\n    package: a-1\n"+
			"  - id: Old\n    class_name: old.Agent\n    runtime: uvx\n    package: old-1\n", true)
	writeLayer(t, appsDir, "com.a", "2.0.0",
		"entries:\n  - id: A\n    class_name: app.Agent\n    runtime: uvx\n    package: a-2\n"+
			"  - id: New\n    class_name: new.Agent\n    runtime: uvx\n    package: new-2\n"+
			"  - id: Host\n    class_name: host.Agent\n    runtime: uvx\n    package: not-host\n", true)
	writeLayer(t, appsDir, "com.b", "1.0.0",
		"entries:\n  - id: B\n    class_name: b.Agent\n    runtime: uvx\n    package: b-1\n", true)

	if err := WriteOverrides(OverridesPath(), Overrides{Global: []AgentRegistryEntry{
		{ID: "Host", ClassName: "host.Agent", Runtime: RuntimeUVX, Package: "host-pkg"},
	}}); err != nil {
		t.Fatal(err)
	}
	reg, err := Load(hostPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	v1 := &protocol.AppRef{ID: "com.a", Version: "1.0.0"}
	v2 := &protocol.AppRef{ID: "com.a", Version: "2.0.0"}

	if _, err := reg.Lookup("app.Agent"); err == nil {
		t.Fatal("an agent of no app found an app's class")
	}
	if entry, err := reg.LookupFor("app.Agent", v1); err != nil || entry.Package != "a-1" || entry.SourceApp != "com.a@1.0.0" {
		t.Fatalf("pinned to 1.0.0: %+v %v", entry, err)
	}
	if entry, err := reg.LookupFor("app.Agent", v2); err != nil || entry.Package != "a-2" {
		t.Fatalf("pinned to 2.0.0: %+v %v", entry, err)
	}
	// A global override replaces an app's own entry, and the lock no
	// longer describes the agent.
	if entry, err := reg.LookupFor("host.Agent", v2); err != nil || entry.Package != "host-pkg" || entry.Override != "global" || !entry.LockDropped {
		t.Fatalf("host entry: %+v %v", entry, err)
	}
	// An app never borrows another app's entry; another version's own class
	// doesn't resolve either.
	if _, err := reg.LookupFor("b.Agent", v1); err == nil {
		t.Fatal("an app borrowed another app's entry")
	}
	if _, err := reg.LookupFor("new.Agent", v1); err == nil {
		t.Fatal("a 1.0.0 agent found a class only 2.0.0 defines")
	}
	// A class only the older version defines still resolves for it.
	if entry, err := reg.LookupFor("old.Agent", v1); err != nil || entry.Package != "old-1" {
		t.Fatalf("old class: %+v %v", entry, err)
	}
	if entry, err := reg.LookupAgent(&protocol.AgentSpec{ClassName: "app.Agent", ForgeLock: &protocol.AgentLock{App: "com.a", Version: "1.0.0"}}); err != nil || entry.Package != "a-1" {
		t.Fatalf("lock implies the version: %+v %v", entry, err)
	}
}

func TestLookupForAppliesInjectionsToAppClasses(t *testing.T) {
	hostPath, appsDir := layeredRegistry(t)
	writeLayer(t, appsDir, "com.a", "1.0.0", "entries:\n  - id: A\n    class_name: app.Agent\n    runtime: uvx\n    package: a-1\n", true)
	writeLayer(t, appsDir, "com.a", "2.0.0", "entries:\n  - id: A\n    class_name: app.Agent\n    runtime: uvx\n    package: a-2\n", true)
	reg, err := Load(hostPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.InjectNetwork("app.Agent", []string{"example.com"}); err != nil {
		t.Fatal(err)
	}
	// Classes an app installed later get injections recorded before.
	if err := reg.InjectNetwork("later.Agent", []string{"later.example.com"}); err == nil {
		t.Fatal("injecting an unknown class should report it")
	}
	writeLayer(t, appsDir, "com.c", "1.0.0", "entries:\n  - id: L\n    class_name: later.Agent\n    runtime: uvx\n    package: l\n", true)
	if err := reg.Reload(); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []*protocol.AppRef{{ID: "com.a", Version: "1.0.0"}, {ID: "com.a", Version: "2.0.0"}} {
		entry, err := reg.LookupFor("app.Agent", ref)
		if err != nil || len(entry.Network) != 1 || entry.Network[0] != "example.com" {
			t.Fatalf("%s: %+v %v", ref.Version, entry, err)
		}
	}
	if entry, err := reg.LookupFor("later.Agent", &protocol.AppRef{ID: "com.c", Version: "1.0.0"}); err != nil || len(entry.Network) != 1 {
		t.Fatalf("later class: %+v %v", entry, err)
	}
}

func TestLookupForFindsAVersionInstalledLater(t *testing.T) {
	hostPath, appsDir := layeredRegistry(t)
	writeLayer(t, appsDir, "com.a", "1.0.0", "entries:\n  - id: A\n    class_name: app.Agent\n    runtime: uvx\n    package: a-1\n", true)
	reg, err := Load(hostPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeLayer(t, appsDir, "com.a", "2.0.0", "entries:\n  - id: A\n    class_name: app.Agent\n    runtime: uvx\n    package: a-2\n", true)
	entry, err := reg.LookupFor("app.Agent", &protocol.AppRef{ID: "com.a", Version: "2.0.0"})
	if err != nil || entry.Package != "a-2" {
		t.Fatalf("version installed by another process: %+v %v", entry, err)
	}
}

func TestLookupForResolutionOrder(t *testing.T) {
	hostPath, appsDir := layeredRegistry(t)
	platform := "entries:\n  - id: P\n    class_name: rustic_ai.core.agents.P\n    runtime: uvx\n    package: rusticai-core\n"
	if err := os.WriteFile(hostPath, []byte(platform), 0o644); err != nil {
		t.Fatal(err)
	}
	writeLayer(t, appsDir, "com.a", "1.0.0",
		"entries:\n  - id: A\n    class_name: app.Agent\n    runtime: uvx\n    package: a-1\n    needs:\n      - key: llm\n        type: x.LLM\n        scopes: [agent]\n"+
			"  - id: G\n    class_name: global.Agent\n    runtime: uvx\n    package: g-1\n", true)
	overrides := filepath.Join(t.TempDir(), "overrides.yaml")
	t.Setenv(OverridesEnv, overrides)
	if err := WriteOverrides(overrides, Overrides{
		Global: []AgentRegistryEntry{
			{ID: "A", ClassName: "app.Agent", Runtime: RuntimeUVX, Package: "a-global"},
			{ID: "G", ClassName: "global.Agent", Runtime: RuntimeUVX, Package: "g-1"},
		},
		Orgs: map[string]map[string][]AgentRegistryEntry{
			"org-a": {"com.a": {{ID: "A", ClassName: "app.Agent", Runtime: RuntimeDocker, Image: "a:app"}}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	reg, err := Load(hostPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	ref := &protocol.AppRef{ID: "com.a", Version: "1.0.0", Org: "org-a"}
	if entry, err := reg.LookupFor("rustic_ai.core.agents.P", ref); err != nil || entry.Package != "rusticai-core" {
		t.Fatalf("platform: %+v %v", entry, err)
	}
	entry, err := reg.LookupFor("app.Agent", ref)
	if err != nil || entry.Image != "a:app" || entry.Override != "app" || !entry.LockDropped {
		t.Fatalf("per-app override: %+v %v", entry, err)
	}
	if len(entry.Needs) != 1 || entry.Needs[0].Key != "llm" {
		t.Fatalf("an override keeps the class's needs: %+v", entry.Needs)
	}
	if entry, err := reg.LookupFor("app.Agent", &protocol.AppRef{ID: "com.b", Version: "1.0.0"}); err != nil || entry.Package != "a-global" {
		t.Fatalf("global override for another app: %+v %v", entry, err)
	}
	// Another organization's chat of the same app doesn't run org-a's
	// override, nor does a lookup that names no organization.
	for _, other := range []*protocol.AppRef{{ID: "com.a", Version: "1.0.0", Org: "org-b"}, {ID: "com.a", Version: "1.0.0"}} {
		if entry, err := reg.LookupFor("app.Agent", other); err != nil || entry.Package != "a-global" || entry.Override != "global" {
			t.Fatalf("org %q ran another organization's override: %+v %v", other.Org, entry, err)
		}
	}
	if entry, err := reg.LookupFor("global.Agent", ref); err != nil || entry.Override != "global" || entry.LockDropped {
		t.Fatalf("an override with the same packages keeps the lock: %+v %v", entry, err)
	}
	if _, err := reg.LookupFor("none.Agent", ref); err == nil {
		t.Fatal("a class none defines resolved")
	}
}

func TestLookupSeesOverridesSavedAfterLoad(t *testing.T) {
	hostPath, appsDir := layeredRegistry(t)
	writeLayer(t, appsDir, "com.a", "1.0.0", "entries:\n  - id: A\n    class_name: app.Agent\n    runtime: uvx\n    package: a-1\n", true)
	reg, err := Load(hostPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	ref := &protocol.AppRef{ID: "com.a", Version: "1.0.0", Org: "org-a"}
	if entry, err := reg.LookupFor("app.Agent", ref); err != nil || entry.Override != "" {
		t.Fatalf("before the override: %+v %v", entry, err)
	}
	if err := WriteOverrides(OverridesPath(), Overrides{Orgs: map[string]map[string][]AgentRegistryEntry{
		"org-a": {"com.a": {{ID: "A", ClassName: "app.Agent", Runtime: RuntimeUVX, Package: "a-pinned"}}},
	}}); err != nil {
		t.Fatal(err)
	}
	// A lookup checks the files at most once per staleCheckInterval.
	reg.checkMu.Lock()
	reg.lastCheck = time.Time{}
	reg.checkMu.Unlock()
	entry, err := reg.LookupFor("app.Agent", ref)
	if err != nil || entry.Package != "a-pinned" || entry.Override != "app" {
		t.Fatalf("a saved override wasn't picked up: %+v %v", entry, err)
	}
}
