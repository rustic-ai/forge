package dependencies

import (
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/version"
)

func TestImplementationNeedingNewerForgeIsRefusedNamingFieldAndVersion(t *testing.T) {
	data := testImplementationYAML + "engines:\n  forge: \">=99.0.0\"\nsandboxes: []\n"
	_, err := ParseImplementation([]byte(data), "future.yaml")
	if err == nil {
		t.Fatal("an implementation with an unknown field was parsed")
	}
	for _, want := range []string{"sandboxes", ">=99.0.0", version.Version} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q doesn't name %s", err, want)
		}
	}
	// Known fields with an unmet range parse: the catalog leaves the version out.
	impl, err := ParseImplementation([]byte(testImplementationYAML+"engines:\n  forge: \">=99.0.0\"\n"), "future.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if impl.ForgeAccepts() {
		t.Fatal("a version needing Forge 99 is accepted")
	}
	if _, err := ParseImplementation([]byte(testImplementationYAML+"engines:\n  studio: \">=1.0.0\"\n"), "x.yaml"); err == nil {
		t.Fatal("an unknown engine was accepted")
	}
	if _, err := ParseImplementation([]byte(testImplementationYAML+"engines:\n  forge: \"soon\"\n"), "x.yaml"); err == nil {
		t.Fatal("an unreadable range was accepted")
	}
}

func TestCatalogLeavesOutImplementationsWhoseEnginesAreNotMet(t *testing.T) {
	db := newTestStore(t)
	for _, impl := range []Implementation{
		{ID: "com.example.search", Version: "1.0.0", DisplayName: "Search", ClassName: "s.R", ProvidedType: "s.T"},
		{ID: "com.example.search", Version: "2.0.0", DisplayName: "Search", ClassName: "s.R", ProvidedType: "s.T", Engines: map[string]string{EngineForge: ">=99.0.0"}},
	} {
		row, err := impl.Record(SourceBuiltin, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := db.SaveDependencyImplementation(row); err != nil {
			t.Fatal(err)
		}
	}
	impls, _, _, _, _, err := loadImplementations(db, "org")
	if err != nil {
		t.Fatal(err)
	}
	if impls[implementationKey("com.example.search", "1.0.0")] == nil {
		t.Fatal("the version this Forge meets is missing")
	}
	if impls[implementationKey("com.example.search", "2.0.0")] != nil {
		t.Fatal("the version needing Forge 99 is in the catalog")
	}
	for _, version := range []string{"1.0.0", "2.0.0"} {
		if err := db.SaveDependencyProfile(&store.DependencyProfile{OrgID: "org", ID: "p" + version, DisplayName: "p", ImplementationID: "com.example.search", ImplementationVersion: version}); err != nil {
			t.Fatal(err)
		}
	}
	catalog, err := LoadCatalog(db, "org")
	if err != nil {
		t.Fatal(err)
	}
	if catalog.Profiles["p1.0.0"] == nil || catalog.Profiles["p2.0.0"] != nil {
		t.Fatalf("profiles = %v, problems = %v", catalog.Profiles, catalog.Problems)
	}
}

func TestEnginesArePartOfAVersionsContent(t *testing.T) {
	impl := Implementation{ID: "com.example.x", Version: "1.0.0", DisplayName: "X", ClassName: "x.R", ProvidedType: "x.T"}
	plain, err := impl.Record(SourceBuiltin, "", "")
	if err != nil {
		t.Fatal(err)
	}
	impl.Engines = map[string]string{EngineForge: ">=0.11.0"}
	withEngines, err := impl.Record(SourceBuiltin, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if plain.SameContent(withEngines) {
		t.Fatal("a changed engines range is the same content")
	}
	back, err := FromRecord(withEngines)
	if err != nil || back.Engines[EngineForge] != ">=0.11.0" {
		t.Fatalf("engines didn't round trip: %v %v", back, err)
	}
}

func TestDepPackageCarriesEnginesInItsManifest(t *testing.T) {
	data := testImplementationYAML + "engines:\n  forge: \">=0.11.0\"\n"
	pkg, err := NewDepPackage([]byte(data), "")
	if err != nil {
		t.Fatal(err)
	}
	if pkg.Manifest.Engines[EngineForge] != ">=0.11.0" {
		t.Fatalf("manifest engines = %v", pkg.Manifest.Engines)
	}
	packed, err := pkg.Pack()
	if err != nil {
		t.Fatal(err)
	}
	read, err := ReadDepPackage(packed)
	if err != nil {
		t.Fatal(err)
	}
	if read.Implementation.Engines[EngineForge] != ">=0.11.0" {
		t.Fatalf("engines = %v", read.Implementation.Engines)
	}
	plain, err := NewDepPackage([]byte(testImplementationYAML), "")
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := plain.ManifestJSON()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(manifest), "engines") {
		t.Fatalf("a package without engines writes them: %s", manifest)
	}
}
