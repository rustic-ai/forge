package registry

import (
	"testing"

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

	reg, err := Load(hostPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	v1 := &protocol.AppRef{ID: "com.a", Version: "1.0.0"}
	v2 := &protocol.AppRef{ID: "com.a", Version: "2.0.0"}

	if entry, err := reg.Lookup("app.Agent"); err != nil || entry.Package != "a-2" {
		t.Fatalf("unpinned lookup should use the newest version: %+v %v", entry, err)
	}
	if entry, err := reg.LookupFor("app.Agent", v1); err != nil || entry.Package != "a-1" || entry.SourceApp != "com.a@1.0.0" {
		t.Fatalf("pinned to 1.0.0: %+v %v", entry, err)
	}
	if entry, err := reg.LookupFor("app.Agent", v2); err != nil || entry.Package != "a-2" {
		t.Fatalf("pinned to 2.0.0: %+v %v", entry, err)
	}
	// Host entries win over an app's own.
	if entry, err := reg.LookupFor("host.Agent", v2); err != nil || entry.Package != "host-pkg" {
		t.Fatalf("host entry: %+v %v", entry, err)
	}
	// Other apps' classes resolve; another version's own class doesn't.
	if entry, err := reg.LookupFor("b.Agent", v1); err != nil || entry.Package != "b-1" {
		t.Fatalf("other app's class: %+v %v", entry, err)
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
	if entry, err := reg.Lookup("later.Agent"); err != nil || len(entry.Network) != 1 {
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
