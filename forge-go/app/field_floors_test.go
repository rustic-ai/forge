package app

import (
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/version"
)

func frozenPackageFields(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile("testdata/frozen_package_fields.txt")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, line)
		}
	}
	return out
}

// frozenFieldProblems compares the documents' fields with the frozen list and
// the floor table: a field neither frozen nor under a floor entry, a frozen
// field that no longer exists, and a floor entry naming no field.
func frozenFieldProblems(fields, frozen []string, floors map[string]string) []string {
	have := map[string]bool{}
	for _, field := range fields {
		have[field] = true
	}
	isFrozen := map[string]bool{}
	for _, field := range frozen {
		isFrozen[field] = true
	}
	floored := func(field string) bool {
		for key := range floors {
			if field == key || strings.HasPrefix(field, key+".") || strings.HasPrefix(field, key+"[]") || strings.HasPrefix(field, key+"{}") {
				return true
			}
		}
		return false
	}
	var problems []string
	for _, field := range fields {
		if !isFrozen[field] && !floored(field) {
			problems = append(problems, "new field "+field+" has no entry in PackageFieldFloors")
		}
	}
	for _, field := range frozen {
		if !have[field] {
			problems = append(problems, "frozen field "+field+" changed or was removed")
		}
	}
	for key := range floors {
		if !have[key] {
			problems = append(problems, "floor entry "+key+" names no field")
		}
	}
	sort.Strings(problems)
	return problems
}

func TestFrozenPackageFields(t *testing.T) {
	for _, problem := range frozenFieldProblems(PackageFields(), frozenPackageFields(t), PackageFieldFloors) {
		t.Error(problem)
	}
}

func TestFrozenFieldTestCatchesChanges(t *testing.T) {
	frozen := []string{"manifest:id", "manifest:listing", "manifest:listing.name"}
	floors := map[string]string{"manifest:blueprint.launch_presets": "0.10.1"}
	fields := []string{"manifest:id", "manifest:listing", "manifest:listing.name", "manifest:blueprint.launch_presets", "manifest:blueprint.launch_presets[].ask"}
	if problems := frozenFieldProblems(fields, frozen, floors); len(problems) != 0 {
		t.Fatalf("unexpected problems: %v", problems)
	}
	// A field added without a floor entry.
	added := append(append([]string{}, fields...), "manifest:effects")
	if problems := frozenFieldProblems(added, frozen, floors); len(problems) != 1 || !strings.Contains(problems[0], "manifest:effects") {
		t.Fatalf("an added field was not caught: %v", problems)
	}
	// A frozen field renamed.
	renamed := []string{"manifest:id", "manifest:listing", "manifest:listing.title", "manifest:blueprint.launch_presets"}
	problems := frozenFieldProblems(renamed, frozen, floors)
	if len(problems) != 2 || !strings.Contains(strings.Join(problems, "|"), "frozen field manifest:listing.name changed") {
		t.Fatalf("a renamed frozen field was not caught: %v", problems)
	}
}

func TestFieldFloorsAreReleasedVersions(t *testing.T) {
	for field, floor := range PackageFieldFloors {
		if !version.ValidVersion(floor) {
			t.Errorf("%s: floor %q is not a version", field, floor)
		}
		if version.CompareVersions(floor, version.Version) > 0 {
			t.Errorf("%s: floor %s is above this Forge (%s)", field, floor, version.Version)
		}
	}
	if MaxPackageFieldFloor() == "" {
		t.Fatal("no floors")
	}
}

func TestPackRaisesForgeFloorOnlyForFieldsInTheTable(t *testing.T) {
	plain := Manifest{ID: "com.example.plain", Listing: Listing{Name: "Plain"}}
	if floor, _ := PackageForgeFloor(&plain, nil); floor != "" {
		t.Fatalf("a manifest using no floored field needs %q", floor)
	}
	if err := raiseForgeFloor(&plain, nil); err != nil {
		t.Fatal(err)
	}
	if len(plain.Engines) != 0 {
		t.Fatalf("pack added engines to an app using no new field: %v", plain.Engines)
	}

	presets := presetManifest(preset("a"))
	presets.Listing.ReleaseNotes = "notes"
	floor, fields := PackageForgeFloor(&presets, nil)
	if floor != "0.10.1" || !reflect.DeepEqual(fields, []string{"manifest:blueprint.launch_presets", "manifest:blueprint.launch_question"}) {
		t.Fatalf("floor %q from %v", floor, fields)
	}

	// A registry entry's field counts as the package's.
	withNeeds := Manifest{ID: "com.example.needs", Listing: Listing{Name: "Needs"}}
	registryYAML := []byte("entries:\n  - id: a\n    class_name: a.B\n    runtime: uvx\n    needs:\n      - key: llm\n        type: llm\n")
	if err := raiseForgeFloor(&withNeeds, registryYAML); err != nil {
		t.Fatal(err)
	}
	if got := withNeeds.Engines[EngineForge]; got != ">=0.10.0" {
		t.Fatalf("engines.forge = %q, want >=0.10.0 from registry needs", got)
	}
	if floor, _ := PackageForgeFloor(&Manifest{}, []registry.AgentRegistryEntry{{ClassName: "a.B"}}); floor != "" {
		t.Fatalf("an entry without needs needs %q", floor)
	}
}

func TestImplementationFloorCheck(t *testing.T) {
	plain := &dependencies.Implementation{ID: "com.example.plain", Version: "1.0.0"}
	if err := CheckImplementationFloor(plain); err != nil {
		t.Fatalf("a plain implementation was refused: %v", err)
	}
	withEngines := &dependencies.Implementation{ID: "com.example.new", Version: "1.0.0", Engines: map[string]string{"forge": ">=0.5.0"}}
	err := CheckImplementationFloor(withEngines)
	if err == nil || !strings.Contains(err.Error(), "engines") || !strings.Contains(err.Error(), ">=0.11.0") {
		t.Fatalf("an implementation using a field above its engines was not refused by name: %v", err)
	}
	withEngines.Engines["forge"] = ">=0.11.0"
	if err := CheckImplementationFloor(withEngines); err != nil {
		t.Fatalf("an implementation whose engines cover its fields was refused: %v", err)
	}
}

func TestPackageNeedingNewerForgeIsRefusedNamingFieldAndVersion(t *testing.T) {
	manifest := []byte(`{"schema":2,"id":"com.example.future","version":"1.0.0","listing":{"name":"F"},"engines":{"forge":">=99.0.0"},"effects":[],"blueprint":{}}`)
	_, err := fromFiles(map[string][]byte{ManifestFile: manifest})
	if err == nil {
		t.Fatal("a package with an unknown field was read")
	}
	for _, want := range []string{`"effects"`, ">=99.0.0", version.Version} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q doesn't name %s", err, want)
		}
	}
	// Without an engines range the refusal still names the field.
	manifest = []byte(`{"schema":2,"id":"com.example.future","version":"1.0.0","listing":{"name":"F"},"effects":[],"blueprint":{}}`)
	_, err = fromFiles(map[string][]byte{ManifestFile: manifest})
	if err == nil || !strings.Contains(err.Error(), `"effects"`) || strings.Contains(err.Error(), "needs Forge") {
		t.Fatalf("refusal = %v", err)
	}
}
