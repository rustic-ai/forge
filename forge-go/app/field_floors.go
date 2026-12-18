package app

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/version"
)

// Field floors (compatibility-policy.md, "Package and catalog fields").
//
// Forge decodes manifests, registry entries, implementation entries and .rdep
// manifests strictly, so an older Forge refuses a document carrying a field it
// doesn't know. Every new field is optional and omitted when empty, and the
// table below names the Forge version that introduced it. Pack raises an app's
// engines.forge from it when the app uses a field, and `forge dep pack` refuses
// an implementation whose engines.forge doesn't require the fields it uses.
// TestFrozenPackageFields fails when a field is added to one of these
// documents without an entry here.

// Documents a field path belongs to. A path is "<document>:<field>", with
// fields joined by "." and "[]" after a list, "{}" after a map.
const (
	FieldDocManifest       = "manifest"
	FieldDocRegistryEntry  = "registry_entry"
	FieldDocImplementation = "implementation"
	FieldDocDepManifest    = "rdep_manifest"
)

// PackageFieldFloors maps a package field to the Forge version that
// introduced it. Fields that every Forge reading packages knows have no
// entry. A field's children need no entry of their own: the field names them.
var PackageFieldFloors = map[string]string{
	FieldDocManifest + ":listing.release_notes":     "0.9.0",
	FieldDocManifest + ":created":                   "0.10.0",
	FieldDocManifest + ":updated_at":                "0.10.0",
	FieldDocManifest + ":needs":                     "0.10.0",
	FieldDocManifest + ":preferred_implementation":  "0.10.0",
	FieldDocManifest + ":agent_needs":               "0.10.0",
	FieldDocManifest + ":blueprint.launch_question": "0.10.1",
	FieldDocManifest + ":blueprint.launch_presets":  "0.10.1",
	FieldDocManifest + ":requires.apps":             "0.11.0",
	FieldDocRegistryEntry + ":needs":                "0.10.0",
	FieldDocRegistryEntry + ":effects":              "0.11.0",
	FieldDocImplementation + ":effects":             "0.11.0",
	FieldDocImplementation + ":engines":             "0.11.0",
	FieldDocImplementation + ":per_key":             "0.11.0",
	FieldDocImplementation + ":credential_slots":    "0.11.0",
	FieldDocImplementation + ":presets[].default":   "0.11.0",
	FieldDocDepManifest + ":engines":                "0.11.0",
}

// fieldDocument describes how one document's fields are named.
type fieldDocument struct {
	name string
	tag  string // "json" or "yaml"
	typ  reflect.Type
}

func packageDocuments() []fieldDocument {
	return []fieldDocument{
		{FieldDocManifest, "json", reflect.TypeOf(Manifest{})},
		{FieldDocRegistryEntry, "yaml", reflect.TypeOf(registry.AgentRegistryEntry{})},
		{FieldDocImplementation, "yaml", reflect.TypeOf(dependencies.Implementation{})},
		{FieldDocDepManifest, "json", reflect.TypeOf(dependencies.DepManifest{})},
	}
}

// PackageFields lists every field path of the package documents, sorted. The
// frozen-field test compares it with its frozen list.
func PackageFields() []string {
	var out []string
	for _, doc := range packageDocuments() {
		walkFieldTypes(doc.typ, doc.tag, doc.name+":", map[reflect.Type]bool{}, &out)
	}
	sort.Strings(out)
	return out
}

var (
	timeType = reflect.TypeOf(time.Time{})
	dateType = reflect.TypeOf(Date{})
)

// leafType reports whether t is decoded as one value: a time, a scalar, an
// interface or a map of anything but structs.
func leafType(t reflect.Type) bool {
	return t == timeType || t == dateType || t.Kind() == reflect.Interface
}

// fieldName is the document name of a struct field, or "" when the document
// doesn't carry it. inline reports an embedded struct whose fields are the
// parent's.
func fieldName(field reflect.StructField, tag string) (name string, inline bool) {
	if !field.IsExported() {
		return "", false
	}
	raw, ok := field.Tag.Lookup(tag)
	parts := strings.Split(raw, ",")
	if raw == "-" {
		return "", false
	}
	if field.Anonymous && (!ok || parts[0] == "") {
		return "", true
	}
	for _, option := range parts[1:] {
		if option == "inline" {
			return "", true
		}
	}
	if ok && parts[0] != "" {
		return parts[0], false
	}
	if tag == "yaml" {
		return strings.ToLower(field.Name), false
	}
	return field.Name, false
}

func walkFieldTypes(t reflect.Type, tag, prefix string, seen map[reflect.Type]bool, out *[]string) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch {
	case leafType(t):
		return
	case t.Kind() == reflect.Slice || t.Kind() == reflect.Array:
		walkFieldTypes(t.Elem(), tag, prefix+"[]", seen, out)
		return
	case t.Kind() == reflect.Map:
		walkFieldTypes(t.Elem(), tag, prefix+"{}", seen, out)
		return
	case t.Kind() != reflect.Struct:
		return
	}
	if seen[t] {
		return
	}
	seen[t] = true
	defer delete(seen, t)
	sep := "."
	if strings.HasSuffix(prefix, ":") {
		sep = ""
	}
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		name, inline := fieldName(field, tag)
		if inline {
			walkFieldTypes(field.Type, tag, prefix, seen, out)
			continue
		}
		if name == "" {
			continue
		}
		path := prefix + sep + name
		*out = append(*out, path)
		walkFieldTypes(field.Type, tag, path, seen, out)
	}
}

// usedFields lists the field paths a document value sets: a field is used
// when it isn't empty, which for an optional field omitted when empty is when
// it would be written.
func usedFields(v reflect.Value, tag, prefix string, out map[string]bool) {
	for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return
		}
		v = v.Elem()
	}
	t := v.Type()
	switch {
	case leafType(t):
		return
	case t.Kind() == reflect.Slice || t.Kind() == reflect.Array:
		for i := 0; i < v.Len(); i++ {
			usedFields(v.Index(i), tag, prefix+"[]", out)
		}
		return
	case t.Kind() == reflect.Map:
		iter := v.MapRange()
		for iter.Next() {
			usedFields(iter.Value(), tag, prefix+"{}", out)
		}
		return
	case t.Kind() != reflect.Struct:
		return
	}
	sep := "."
	if strings.HasSuffix(prefix, ":") {
		sep = ""
	}
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		name, inline := fieldName(field, tag)
		if inline {
			usedFields(v.Field(i), tag, prefix, out)
			continue
		}
		if name == "" {
			continue
		}
		value := v.Field(i)
		if value.IsZero() || ((value.Kind() == reflect.Map || value.Kind() == reflect.Slice) && value.Len() == 0) {
			continue
		}
		path := prefix + sep + name
		out[path] = true
		usedFields(value, tag, path, out)
	}
}

// fieldFloor returns the highest floor among used, and the fields that need
// it.
func fieldFloor(used map[string]bool) (string, []string) {
	floor := ""
	var fields []string
	for path := range used {
		need, ok := PackageFieldFloors[path]
		if !ok {
			continue
		}
		switch c := version.CompareVersions(need, floor); {
		case floor == "" || c > 0:
			floor, fields = need, []string{path}
		case c == 0:
			fields = append(fields, path)
		}
	}
	sort.Strings(fields)
	return floor, fields
}

// PackageForgeFloor returns the Forge version an app's manifest and registry
// entries need, from the fields they use, and those fields. It is "" when they
// use no field with a floor.
func PackageForgeFloor(manifest *Manifest, entries []registry.AgentRegistryEntry) (string, []string) {
	used := map[string]bool{}
	usedFields(reflect.ValueOf(manifest), "json", FieldDocManifest+":", used)
	for i := range entries {
		usedFields(reflect.ValueOf(&entries[i]), "yaml", FieldDocRegistryEntry+":", used)
	}
	return fieldFloor(used)
}

// RouteFieldFloors maps a routing-rule field to the Forge version that
// carries it. A blueprint route that sets one, or a transformer whose source
// names it, needs that Forge: an older one's strict message decode skips the
// messages the route produces. Each key is a RoutingRule field in
// protocol.CoreFieldFloors.
var RouteFieldFloors = map[string]string{
	"presentation": "0.11.0",
}

// BlueprintForgeFloor returns the Forge version a blueprint's routes need, and
// the fields that need it ("routes.steps[].<field>", or
// "routes.steps[].transformer" for a transformer that sets a field). It is ""
// when they use none.
func BlueprintForgeFloor(spec map[string]interface{}) (string, []string) {
	used := map[string]string{}
	note := func(path, floor string) {
		if have, ok := used[path]; !ok || version.CompareVersions(floor, have) > 0 {
			used[path] = floor
		}
	}
	routes, _ := spec["routes"].(map[string]interface{})
	steps, _ := routes["steps"].([]interface{})
	for _, raw := range steps {
		step, _ := raw.(map[string]interface{})
		for field, floor := range RouteFieldFloors {
			if value, ok := step[field]; ok && value != nil {
				note("routes.steps[]."+field, floor)
			}
			if transformer := step["transformer"]; transformer != nil {
				text, _ := json.Marshal(transformer)
				if regexp.MustCompile(`\b` + regexp.QuoteMeta(field) + `\b`).Match(text) {
					note("routes.steps[].transformer", floor)
				}
			}
		}
	}
	floor := ""
	var fields []string
	for path, need := range used {
		switch c := version.CompareVersions(need, floor); {
		case floor == "" || c > 0:
			floor, fields = need, []string{path}
		case c == 0:
			fields = append(fields, path)
		}
	}
	sort.Strings(fields)
	return floor, fields
}

// raiseForgeFloor raises the manifest's engines.forge to what the fields it,
// the registry entries and the blueprint's routes use need
// (compatibility-policy.md). A range that already requires it is kept; a
// lower bound below it is replaced, and an upper bound is kept.
func raiseForgeFloor(manifest *Manifest, registryYAML []byte, spec map[string]interface{}) error {
	var entries []registry.AgentRegistryEntry
	if len(registryYAML) > 0 {
		var cfg registry.RegistryConfig
		if err := yaml.Unmarshal(registryYAML, &cfg); err != nil {
			return fmt.Errorf("%s: %w", RegistryFile, err)
		}
		entries = cfg.Entries
	}
	floor, _ := PackageForgeFloor(manifest, entries)
	if routeFloor, _ := BlueprintForgeFloor(spec); routeFloor != "" && (floor == "" || version.CompareVersions(routeFloor, floor) > 0) {
		floor = routeFloor
	}
	if floor == "" {
		return nil
	}
	if manifest.Engines == nil {
		manifest.Engines = map[string]string{}
	}
	manifest.Engines[EngineForge] = version.RaiseFloor(manifest.Engines[EngineForge], floor)
	return nil
}

// ImplementationForgeFloor returns the Forge version an implementation entry
// needs, from the fields it uses, and those fields.
func ImplementationForgeFloor(impl *dependencies.Implementation) (string, []string) {
	used := map[string]bool{}
	usedFields(reflect.ValueOf(impl), "yaml", FieldDocImplementation+":", used)
	return fieldFloor(used)
}

// CheckImplementationFloor refuses an implementation that uses a field its
// engines.forge doesn't require a Forge to know: an older Forge would list it
// and then fail on the field. The error names the fields and the range to set.
// Implementation entries are signed as written, so this is checked, not
// rewritten, when one is packed.
func CheckImplementationFloor(impl *dependencies.Implementation) error {
	floor, fields := ImplementationForgeFloor(impl)
	if floor == "" {
		return nil
	}
	constraint := strings.TrimSpace(impl.Engines[EngineForge])
	if version.RangeRequires(constraint, floor) {
		return nil
	}
	names := make([]string, len(fields))
	for i, field := range fields {
		names[i] = strings.TrimPrefix(field, FieldDocImplementation+":")
	}
	return fmt.Errorf("implementation %s %s uses %s, which Forge %s introduced; set engines.forge to %q",
		impl.ID, impl.Version, strings.Join(names, ", "), floor, version.RaiseFloor(constraint, floor))
}

// MaxPackageFieldFloor is the highest floor in the table: no Forge older than
// it knows every package field.
func MaxPackageFieldFloor() string {
	floor := ""
	for _, need := range PackageFieldFloors {
		if floor == "" || version.CompareVersions(need, floor) > 0 {
			floor = need
		}
	}
	return floor
}
