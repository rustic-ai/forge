package app

import (
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/protocol"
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
	if err := raiseForgeFloor(&plain, nil, nil); err != nil {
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
	if err := raiseForgeFloor(&withNeeds, registryYAML, nil); err != nil {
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

func TestBlueprintForgeFloorFromRoutes(t *testing.T) {
	spec := func(steps ...map[string]interface{}) map[string]interface{} {
		list := make([]interface{}, len(steps))
		for i, step := range steps {
			list[i] = step
		}
		return map[string]interface{}{"routes": map[string]interface{}{"steps": list}}
	}
	plain := map[string]interface{}{"agent": map[string]interface{}{"id": "a"}, "process_status": "completed"}
	router := map[string]interface{}{"transformer": map[string]interface{}{
		"style": "content_based_router", "handler": `({"format": "x.Text", "payload": $.payload, "representation": 1})`,
	}}
	if floor, fields := BlueprintForgeFloor(spec(plain, router)); floor != "" {
		t.Fatalf("routes setting no floored field need %q (%v)", floor, fields)
	}
	if floor, _ := BlueprintForgeFloor(nil); floor != "" {
		t.Fatalf("a spec without routes needs %q", floor)
	}

	step := map[string]interface{}{"agent": map[string]interface{}{"id": "a"}, "presentation": "step"}
	floor, fields := BlueprintForgeFloor(spec(plain, step))
	if floor != "0.11.0" || !reflect.DeepEqual(fields, []string{"routes.steps[].presentation"}) {
		t.Fatalf("a route setting presentation: floor %q from %v", floor, fields)
	}

	perBranch := map[string]interface{}{"transformer": map[string]interface{}{
		"style": "content_based_router", "handler": `($.payload.done ? {"payload": $.payload} : {"payload": $.payload, "presentation": "step"})`,
	}}
	floor, fields = BlueprintForgeFloor(spec(plain, perBranch))
	if floor != "0.11.0" || !reflect.DeepEqual(fields, []string{"routes.steps[].transformer"}) {
		t.Fatalf("a transformer setting presentation: floor %q from %v", floor, fields)
	}
}

func TestRouteFieldFloorsNameCoreFields(t *testing.T) {
	for field, floor := range RouteFieldFloors {
		if _, ok := protocol.CoreFieldFloors["RoutingRule."+field]; !ok {
			t.Errorf("%s is not a RoutingRule field in protocol.CoreFieldFloors", field)
		}
		if !version.ValidVersion(floor) || version.CompareVersions(floor, version.Version) > 0 {
			t.Errorf("%s: floor %q is not a released Forge version", field, floor)
		}
	}
}

// Pack raises engines.forge for an app whose routes or transformer handlers
// set presentation, and not for one that sets neither.
func TestBuildRaisesForgeFloorFromRoutes(t *testing.T) {
	build := func(edit func(dir string)) string {
		t.Helper()
		dir := initTemplate(t)
		manifestPath := filepath.Join(dir, SourceManifestFile)
		data, err := os.ReadFile(manifestPath)
		if err != nil {
			t.Fatal(err)
		}
		lowered := strings.Replace(string(data), `forge: ">=0.12.0"`, `forge: ">=0.5.0"`, 1)
		if lowered == string(data) {
			t.Fatal("the template's engines.forge changed; update this test")
		}
		if err := os.WriteFile(manifestPath, []byte(lowered), 0o644); err != nil {
			t.Fatal(err)
		}
		if edit != nil {
			edit(dir)
		}
		return buildTemplate(t, dir).Manifest.Engines[EngineForge]
	}
	appendTo := func(dir, file, old, replacement string) {
		t.Helper()
		path := filepath.Join(dir, "blueprint", file)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		changed := strings.Replace(string(data), old, replacement, 1)
		if changed == string(data) {
			t.Fatalf("%s has no %q", file, old)
		}
		if err := os.WriteFile(path, []byte(changed), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if got := build(nil); version.RangeRequires(got, "0.11.0") {
		t.Fatalf("an app that sets no presentation got engines.forge %q", got)
	}
	routeStep := build(func(dir string) {
		appendTo(dir, "routes.yaml", "    process_status: completed\n", "    process_status: completed\n    presentation: step\n")
	})
	if !version.RangeRequires(routeStep, "0.11.0") {
		t.Fatalf("a route setting presentation got engines.forge %q", routeStep)
	}
	handlerStep := build(func(dir string) {
		appendTo(dir, "routes/model-error.jsonata", `"format":`, `"presentation": "step",`+"\n  \"format\":")
	})
	if !version.RangeRequires(handlerStep, "0.11.0") {
		t.Fatalf("a transformer setting presentation got engines.forge %q", handlerStep)
	}
}
