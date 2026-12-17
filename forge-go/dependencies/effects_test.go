package dependencies

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/registry"
)

var testWindowEffect = registry.Effect{ID: registry.EffectOpensWindow, Where: registry.EffectWhereDesktop,
	When: map[string]interface{}{"headless": false}, Summary: "Opens a Chrome window on this computer."}

var testProfileEffect = registry.Effect{ID: registry.EffectBrowserProfile, Summary: "Keeps cookies between chats."}

func saveImplementation(t *testing.T, db store.DependencyStore, impl Implementation) {
	t.Helper()
	if impl.DisplayName == "" {
		impl.DisplayName = impl.ID
	}
	row, err := impl.Record(SourceBuiltin, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SaveDependencyImplementation(row); err != nil {
		t.Fatal(err)
	}
}

func TestImplementationEffectsAreValidated(t *testing.T) {
	data := testImplementationYAML + "engines:\n  forge: \">=0.11.0\"\neffects:\n  - id: reads-files\n    summary: Reads your files.\n"
	if _, err := ParseImplementation([]byte(data), "x.yaml"); err == nil || !strings.Contains(err.Error(), "reads-files") {
		t.Fatalf("an unknown effect kind was accepted: %v", err)
	}
	dup := testImplementationYAML + "engines:\n  forge: \">=0.11.0\"\neffects:\n  - id: browser-profile\n    summary: a\n  - id: browser-profile\n    summary: b\n"
	if _, err := ParseImplementation([]byte(dup), "x.yaml"); err == nil || !strings.Contains(err.Error(), "more than once") {
		t.Fatalf("an effect declared twice for the same where was accepted: %v", err)
	}
	good := testImplementationYAML + "engines:\n  forge: \">=0.11.0\"\neffects:\n  - id: browser-profile\n    where: desktop\n    summary: a\n  - id: browser-profile\n    where: hosted\n    summary: b\n"
	impl, err := ParseImplementation([]byte(good), "x.yaml")
	if err != nil || len(impl.Effects) != 2 {
		t.Fatalf("valid effects: %+v %v", impl, err)
	}
}

func TestEffectsRoundTripThroughTheStoreAndSameContent(t *testing.T) {
	impl := Implementation{ID: "com.example.browser", Version: "1.0.0", ClassName: "b.Resolver", ProvidedType: "t.Search",
		Effects: []registry.Effect{testWindowEffect}}
	row, err := impl.Record(SourceBuiltin, "", "")
	if err != nil {
		t.Fatal(err)
	}
	back, err := FromRecord(row)
	if err != nil || !registry.SameEffects(back.Effects, impl.Effects) {
		t.Fatalf("effects didn't round-trip: %+v %v", back, err)
	}
	other := impl
	other.Effects = []registry.Effect{testProfileEffect}
	otherRow, _ := other.Record(SourceBuiltin, "", "")
	if row.SameContent(otherRow) {
		t.Fatal("rows with different effects have the same content")
	}
}

func TestNewVersionMayNotDropAnEffect(t *testing.T) {
	db := newTestStore(t)
	saveImplementation(t, db, Implementation{ID: "com.example.browser", Version: "1.2.0", ClassName: "b.Resolver", ProvidedType: "t.Search",
		Effects: []registry.Effect{testWindowEffect, testProfileEffect}})

	dropping := &Implementation{ID: "com.example.browser", Version: "1.3.0", ClassName: "b.Resolver", ProvidedType: "t.Search",
		Effects: []registry.Effect{testProfileEffect}}
	err := CheckEffectsKept(db, "org-1", dropping)
	var drop *EffectDropError
	if !errors.As(err, &drop) || drop.Effects[0] != registry.EffectOpensWindow || !strings.Contains(err.Error(), "opens-window") {
		t.Fatalf("a version dropping an effect was accepted: %v", err)
	}
	// Changing an effect's wording keeps its id: allowed.
	reworded := *dropping
	window := testWindowEffect
	window.Summary = "Opens a window."
	reworded.Effects = []registry.Effect{window, testProfileEffect}
	if err := CheckEffectsKept(db, "org-1", &reworded); err != nil {
		t.Fatal(err)
	}
	// An older version than the stored one isn't checked against it.
	older := *dropping
	older.Version = "1.0.0"
	if err := CheckEffectsKept(db, "org-1", &older); err != nil {
		t.Fatal(err)
	}
}

func TestAVersionMayNotGoBeyondTheNewestsEffectsInEitherOrder(t *testing.T) {
	db := newTestStore(t)
	saveImplementation(t, db, Implementation{ID: "com.example.browser", Version: "1.3.0", ClassName: "b.Resolver", ProvidedType: "t.Search",
		Effects: []registry.Effect{testProfileEffect}})
	// An older version stored after the newest may not declare more.
	older := &Implementation{ID: "com.example.browser", Version: "1.1.3", ClassName: "b.Resolver", ProvidedType: "t.Search",
		Effects: []registry.Effect{testWindowEffect, testProfileEffect}}
	var drop *EffectDropError
	if err := CheckEffectsKept(db, "org-1", older); !errors.As(err, &drop) || drop.Version != "1.3.0" || drop.OlderVersion != "1.1.3" ||
		drop.Effects[0] != registry.EffectOpensWindow {
		t.Fatalf("an older version beyond the newest's effects was accepted: %v", err)
	}
	// Conditions count: the newest's effect must apply wherever and
	// whenever the other's does.
	narrowed := testProfileEffect
	narrowed.Where = registry.EffectWhereDesktop
	newer := &Implementation{ID: "com.example.browser", Version: "1.4.0", ClassName: "b.Resolver", ProvidedType: "t.Search",
		Effects: []registry.Effect{narrowed}}
	if err := CheckEffectsKept(db, "org-1", newer); !errors.As(err, &drop) || drop.Effects[0] != registry.EffectBrowserProfile {
		t.Fatalf("a newer version applying its effect in fewer places was accepted: %v", err)
	}
	when := testProfileEffect
	when.When = map[string]interface{}{"persist": true}
	newer.Effects = []registry.Effect{when}
	if err := CheckEffectsKept(db, "org-1", newer); !errors.As(err, &drop) {
		t.Fatalf("a newer version applying its effect under narrower conditions was accepted: %v", err)
	}
	// An older one under narrower conditions than the newest's is covered.
	older.Effects = []registry.Effect{when}
	if err := CheckEffectsKept(db, "org-1", older); err != nil {
		t.Fatal(err)
	}
}

func TestSyncBuiltinsSkipsAVersionDroppingAnEffect(t *testing.T) {
	db := newTestStore(t)
	dir := t.TempDir()
	write := func(name, version, effects string) {
		t.Helper()
		data := "id: com.example.browser\nversion: " + version + "\ndisplay_name: B\nclass_name: b.Resolver\nprovided_type: t.Search\nengines:\n  forge: \">=0.11.0\"\n" + effects
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("b1.yaml", "1.0.0", "effects:\n  - id: browser-profile\n    summary: Keeps cookies.\n")
	write("b2.yaml", "1.1.0", "")
	if _, err := SyncBuiltins(db, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetOrgDependencyImplementation("", "com.example.browser", "1.0.0"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetOrgDependencyImplementation("", "com.example.browser", "1.1.0"); err == nil {
		t.Fatal("a built-in version dropping an effect was stored")
	}
}

func TestCatalogNewestAndUnreadableRows(t *testing.T) {
	db := newTestStore(t)
	saveImplementation(t, db, Implementation{ID: "com.example.browser", Version: "1.1.3", ClassName: "b.Resolver", ProvidedType: "t.Search"})
	saveImplementation(t, db, Implementation{ID: "com.example.browser", Version: "1.2.0", ClassName: "b.Resolver", ProvidedType: "t.Search",
		Effects: []registry.Effect{testProfileEffect}})
	saveImplementation(t, db, Implementation{ID: "com.example.future", Version: "1.0.0", ClassName: "f.Resolver", ProvidedType: "t.Search",
		Engines: map[string]string{EngineForge: ">=99.0.0"}, Effects: []registry.Effect{testProfileEffect}})
	broken := &store.DependencyImplementation{ID: "com.example.broken", Version: "1.0.0", DisplayName: "Broken", ClassName: "x.BrokenResolver",
		ProvidedType: "t.Search", Source: SourceBuiltin, Effects: store.RawJSON(`{"not": "a list"}`)}
	if err := db.SaveDependencyImplementation(broken); err != nil {
		t.Fatal(err)
	}

	catalog, err := LoadCatalog(db, "org-1")
	if err != nil {
		t.Fatal(err)
	}
	if newest := catalog.Newest("com.example.browser"); newest == nil || newest.Version != "1.2.0" || len(newest.Effects) != 1 {
		t.Fatalf("newest: %+v", newest)
	}
	// A version this Forge can't run isn't the newest: it has none.
	if newest := catalog.Newest("com.example.future"); newest != nil {
		t.Fatalf("a version whose engines aren't met is the newest: %+v", newest)
	}
	if _, unreadable := catalog.Unreadable["com.example.broken"]; !unreadable {
		t.Fatalf("an undecodable row isn't listed unreadable: %+v", catalog.Unreadable)
	}
	if ids := catalog.ImplementationsWithClass("b.Resolver"); len(ids) != 1 || ids[0] != "com.example.browser" {
		t.Fatalf("by class: %v", ids)
	}
	// Another module path with the same class name could be the same class.
	if ids := catalog.ImplementationsNamedLike("other.module.Resolver"); len(ids) != 1 || ids[0] != "com.example.browser" {
		t.Fatalf("named like: %v", ids)
	}
	if ids := catalog.ImplementationsNamedLike("other.module.SomethingElse"); len(ids) != 0 {
		t.Fatalf("named like: %v", ids)
	}
}

func TestResolverAliasesNormalize(t *testing.T) {
	for alias, target := range ResolverClassAliases {
		if NormalizeResolverClass(alias) != target {
			t.Fatalf("%s doesn't normalize to %s", alias, target)
		}
		if NormalizeResolverClass(target) != target {
			t.Fatalf("%s changed", target)
		}
	}
	db := newTestStore(t)
	saveImplementation(t, db, Implementation{ID: "ai.rustic.filesystem", Version: "1.0.0",
		ClassName: "rustic_ai.core.guild.agent_ext.depends.filesystem.FileSystemResolver", ProvidedType: "t.FS"})
	catalog, err := LoadCatalog(db, "org-1")
	if err != nil {
		t.Fatal(err)
	}
	if ids := catalog.ImplementationsWithClass("rustic_ai.core.guild.agent_ext.depends.filesystem.filesystem.FileSystemResolver"); len(ids) != 1 {
		t.Fatalf("the alias didn't resolve to the catalog class: %v", ids)
	}
}
