package dependencies

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"gopkg.in/yaml.v3"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/version"
)

// lenientEngines reads only the engines of an implementation or manifest
// document (YAML or JSON), ignoring every other field.
func lenientEngines(data []byte) map[string]string {
	var doc struct {
		Engines map[string]string `yaml:"engines" json:"engines"`
	}
	_ = yaml.Unmarshal(data, &doc)
	return doc.Engines
}

// needsNewerForge is the part of a decode error that names the Forge version a
// document needs, when its engines.forge excludes this Forge; "" otherwise.
func needsNewerForge(engines map[string]string) string {
	constraint := strings.TrimSpace(engines[EngineForge])
	if constraint == "" {
		return ""
	}
	if ok, err := version.EngineSatisfied(constraint, version.Version); err != nil || ok {
		return ""
	}
	return fmt.Sprintf(" (it needs Forge %s; this is %s)", constraint, version.Version)
}

// SourceBuiltin marks an implementation built into the host (loaded from
// --implementations-dir) rather than added from an app store.
const SourceBuiltin = "builtin"

// Implementation is a dependency implementation as published: what
// implementation.yaml holds in a .rdep package and what each file of
// --implementations-dir holds.
type Implementation struct {
	ID          string `yaml:"id" json:"id"`
	Version     string `yaml:"version" json:"version"`
	DisplayName string `yaml:"display_name" json:"display_name"`
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
	// Publisher is who publishes the implementation, as an app's manifest
	// names its publisher. A store shows it; trust still comes from the
	// signature.
	Publisher    string `yaml:"publisher,omitempty" json:"publisher,omitempty"`
	ClassName    string `yaml:"class_name" json:"class_name"`
	ProvidedType string `yaml:"provided_type" json:"provided_type"`
	// Package is the resolver's Python package, pinned exactly. Empty for a
	// resolver the platform provides (rusticai-core).
	Package      string   `yaml:"package,omitempty" json:"package,omitempty"`
	Capabilities []string `yaml:"capabilities,omitempty" json:"capabilities,omitempty"`
	// PropertiesSchema is the JSON schema of a profile's properties.
	PropertiesSchema map[string]interface{}          `yaml:"properties_schema,omitempty" json:"properties_schema,omitempty"`
	Requirements     protocol.CredentialRequirements `yaml:"requirements,omitempty" json:"requirements"`
	// CredentialSlots are the variables the resolver reads a credential from
	// (profile-schema.md, "Credential slots"). A profile's own keys and
	// sign-ins may use only these; an implementation that declares none
	// offers none. When declared, every need of the implementation and its
	// presets uses one. Introduced in Forge 0.11.0: an implementation that
	// uses the field sets engines.forge.
	CredentialSlots []CredentialSlot `yaml:"credential_slots,omitempty" json:"credential_slots,omitempty"`
	// Needs are the dependencies the resolver injects itself.
	Needs   []ImplementationNeed `yaml:"needs,omitempty" json:"needs"`
	Presets []Preset             `yaml:"presets,omitempty" json:"presets"`
	// Engines limits the Forge versions that list this version (engines.forge,
	// such as ">=0.12.0"), as an app's manifest does. Written only when the
	// implementation uses a field older Forges don't know
	// (compatibility-policy.md); a Forge whose version it doesn't accept leaves
	// the version out of its catalog.
	Engines map[string]string `yaml:"engines,omitempty" json:"engines,omitempty"`
	// Effects are what the resolver does outside the chat window
	// (effect-consent.md, "The declaration"). The id's newest version's
	// effects cover every version of it (NewestImplementation), and a new
	// version may not drop an effect an older one declares (DroppedEffects).
	Effects []registry.Effect `yaml:"effects,omitempty" json:"effects,omitempty"`
	// PerKey says the objects the resolver makes keep their storage by
	// organization, guild and agent, not by key, so two keys of one agent
	// must not share a profile. A type or system default then serves only
	// the first key of an agent of this type (dependency-defaults.md).
	PerKey bool `yaml:"per_key,omitempty" json:"per_key,omitempty"`
}

// CredentialSlot is a variable the resolver reads a credential from, and the
// label people see for it.
type CredentialSlot struct {
	Env   string `yaml:"env" json:"env"`
	Label string `yaml:"label" json:"label"`
}

// Slot is the declared slot for env, or nil.
func (impl *Implementation) Slot(env string) *CredentialSlot {
	for i := range impl.CredentialSlots {
		if impl.CredentialSlots[i].Env == env {
			return &impl.CredentialSlots[i]
		}
	}
	return nil
}

// validateSlots checks the declared slots, and that every need of the
// implementation and its presets uses one when any are declared.
func (impl *Implementation) validateSlots() []string {
	var problems []string
	seen := map[string]bool{}
	for i, slot := range impl.CredentialSlots {
		env := strings.TrimSpace(slot.Env)
		switch {
		case !protocol.ValidEnvName(env):
			problems = append(problems, fmt.Sprintf("credential_slots[%d].env %q is not a valid environment variable name", i, slot.Env))
		case protocol.PlatformEnv(env):
			problems = append(problems, fmt.Sprintf("credential_slots[%d]: %s is set by Forge and can't hold a credential", i, env))
		case seen[env]:
			problems = append(problems, fmt.Sprintf("credential_slots name %s more than once", env))
		}
		seen[env] = true
		if strings.TrimSpace(slot.Label) == "" {
			problems = append(problems, fmt.Sprintf("credential_slots[%d].label is required", i))
		}
	}
	if len(impl.CredentialSlots) == 0 {
		return problems
	}
	check := func(where string, requirements protocol.CredentialRequirements) {
		for _, need := range requirements.Secrets {
			if !seen[need.Env] {
				problems = append(problems, fmt.Sprintf("%s: secret %q uses %s, which isn't one of the credential_slots", where, need.Key, need.Env))
			}
		}
		for _, need := range requirements.OAuth {
			if !seen[need.Env] {
				problems = append(problems, fmt.Sprintf("%s: sign-in %q uses %s, which isn't one of the credential_slots", where, need.Provider, need.Env))
			}
		}
	}
	check("requirements", impl.Requirements)
	for i, preset := range impl.Presets {
		check(fmt.Sprintf("presets[%d].requirements", i), preset.Requirements)
	}
	return problems
}

// EngineForge is the one engine an implementation's engines may name.
const EngineForge = "forge"

// ForgeAccepts reports whether this Forge's version satisfies the
// implementation's engines.forge. An implementation without one, or a
// development build, is accepted; an unreadable range is not.
func (impl *Implementation) ForgeAccepts() bool {
	ok, err := version.EngineSatisfied(impl.Engines[EngineForge], version.Version)
	return err == nil && ok
}

// ImplementationNeed is a dependency a resolver injects: a fixed key, or
// the key one of the profile's properties names.
type ImplementationNeed struct {
	Key             string `yaml:"key,omitempty" json:"key,omitempty"`
	KeyFromProperty string `yaml:"key_from_property,omitempty" json:"key_from_property,omitempty"`
	Type            string `yaml:"type" json:"type"`
	// Optional needs are never bound for the resolver: it uses the key
	// when another need of the agent or guild binds it, and works without
	// it otherwise.
	Optional bool `yaml:"optional,omitempty" json:"optional,omitempty"`
	// DefaultKey is the default the implementation's properties schema
	// gives KeyFromProperty: the key the resolver uses when a profile
	// leaves the property unset. Filled in when a profile is built.
	DefaultKey string `yaml:"-" json:"default_key,omitempty"`
}

// PropertyDefault is the string default the properties schema gives a
// top-level property, or "" when it gives none.
func (impl *Implementation) PropertyDefault(name string) string {
	value, _ := impl.PropertyDefaultValue(name)
	text, _ := value.(string)
	return strings.TrimSpace(text)
}

// PropertyDefaultValue is the default the properties schema gives a
// top-level property, typed as the schema states it (a boolean, a number, a
// list), and whether it gives one.
func (impl *Implementation) PropertyDefaultValue(name string) (interface{}, bool) {
	return SchemaPropertyDefault(impl.PropertiesSchema, name)
}

// SchemaPropertyDefault is the default a JSON schema gives a top-level
// property, and whether it gives one. A property defined by a local
// reference ($ref "#/$defs/..." or "#/definitions/...", as pydantic writes
// them) is followed one level.
func SchemaPropertyDefault(schema map[string]interface{}, name string) (interface{}, bool) {
	properties, _ := schema["properties"].(map[string]interface{})
	property, _ := properties[name].(map[string]interface{})
	if property == nil {
		return nil, false
	}
	if value, ok := property["default"]; ok {
		return value, true
	}
	ref, _ := property["$ref"].(string)
	for _, prefix := range []string{"#/$defs/", "#/definitions/"} {
		if !strings.HasPrefix(ref, prefix) {
			continue
		}
		defs, _ := schema[strings.TrimSuffix(strings.TrimPrefix(prefix, "#/"), "/")].(map[string]interface{})
		def, _ := defs[strings.TrimPrefix(ref, prefix)].(map[string]interface{})
		if value, ok := def["default"]; ok {
			return value, true
		}
	}
	return nil, false
}

// Preset is a ready-made profile of an implementation.
type Preset struct {
	// ID names the profile a host creates from the preset; it defaults to
	// the implementation id.
	ID           string                          `yaml:"id,omitempty" json:"id,omitempty"`
	DisplayName  string                          `yaml:"display_name" json:"display_name"`
	Description  string                          `yaml:"description,omitempty" json:"description,omitempty"`
	Provider     string                          `yaml:"provider,omitempty" json:"provider,omitempty"`
	Capabilities []string                        `yaml:"capabilities,omitempty" json:"capabilities,omitempty"`
	Aliases      []string                        `yaml:"aliases,omitempty" json:"aliases,omitempty"`
	Properties   map[string]interface{}          `yaml:"properties,omitempty" json:"properties,omitempty"`
	Requirements protocol.CredentialRequirements `yaml:"requirements,omitempty" json:"requirements"`
	// Default marks the preset as the system default for the
	// implementation's provided type (dependency-defaults.md, "System
	// defaults"). One preset of an implementation may carry it.
	Default bool `yaml:"default,omitempty" json:"default,omitempty"`
}

var implementationIDPattern = regexp.MustCompile(`^[a-z0-9]+(\.[a-z0-9][a-z0-9-]*)+$`)

// ValidImplementationID reports whether id is reverse-DNS, as app ids are.
func ValidImplementationID(id string) bool { return implementationIDPattern.MatchString(id) }

// ParseImplementation strictly parses implementation YAML and validates it.
// When the strict decode fails and the implementation's engines.forge isn't
// met, the error names the Forge version it needs (compatibility-policy.md,
// "A readable refusal").
func ParseImplementation(data []byte, source string) (*Implementation, error) {
	var impl Implementation
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&impl); err != nil && err != io.EOF {
		return nil, fmt.Errorf("parse implementation %s: %w%s", source, err, needsNewerForge(lenientEngines(data)))
	}
	if err := impl.Validate(); err != nil {
		return nil, fmt.Errorf("implementation %s: %w", source, err)
	}
	return &impl, nil
}

// Validate checks an implementation's fields.
func (impl *Implementation) Validate() error {
	var problems []string
	if !ValidImplementationID(impl.ID) {
		problems = append(problems, fmt.Sprintf("id %q must be reverse-DNS, such as com.example.resolver", impl.ID))
	}
	if strings.TrimSpace(impl.Version) == "" {
		problems = append(problems, "version is required")
	}
	if strings.TrimSpace(impl.ClassName) == "" {
		problems = append(problems, "class_name is required")
	}
	if strings.TrimSpace(impl.ProvidedType) == "" {
		problems = append(problems, "provided_type is required")
	}
	problems = append(problems, registry.ValidateEffects(impl.Effects)...)
	for engine, constraint := range impl.Engines {
		if engine != EngineForge {
			problems = append(problems, fmt.Sprintf("engines.%s is not a known engine (forge)", engine))
			continue
		}
		if err := version.ValidRange(constraint); err != nil {
			problems = append(problems, fmt.Sprintf("engines.%s: %v", engine, err))
		}
	}
	if pkg := strings.TrimSpace(impl.Package); pkg != "" {
		if !strings.Contains(pkg, "==") || strings.ContainsAny(pkg, ",;") {
			problems = append(problems, fmt.Sprintf("package %q must be pinned exactly (name==version)", pkg))
		}
		if registry.IsPlatformPackage(pkg) {
			problems = append(problems, fmt.Sprintf("package %q is a platform package; leave package empty for a platform resolver", pkg))
		}
	}
	impl.Requirements.Normalize()
	if err := impl.Requirements.Validate(); err != nil {
		problems = append(problems, fmt.Sprintf("requirements: %v", err))
	}
	for _, need := range impl.Needs {
		if (need.Key == "") == (need.KeyFromProperty == "") {
			problems = append(problems, "each need has a key or a key_from_property")
		}
		if strings.TrimSpace(need.Type) == "" {
			problems = append(problems, "each need has a type")
		}
	}
	presetIDs := map[string]bool{}
	defaults := 0
	for i := range impl.Presets {
		preset := &impl.Presets[i]
		if strings.TrimSpace(preset.DisplayName) == "" {
			problems = append(problems, fmt.Sprintf("presets[%d].display_name is required", i))
		}
		id := preset.ProfileID(impl.ID)
		if presetIDs[id] {
			problems = append(problems, fmt.Sprintf("presets name profile %q more than once", id))
		}
		presetIDs[id] = true
		if preset.Default {
			defaults++
		}
		preset.Requirements.Normalize()
		if err := preset.Requirements.Validate(); err != nil {
			problems = append(problems, fmt.Sprintf("presets[%d].requirements: %v", i, err))
		}
	}
	if defaults > 1 {
		problems = append(problems, "only one preset may be the default")
	}
	problems = append(problems, impl.validateSlots()...)
	if len(problems) > 0 {
		return fmt.Errorf("%s", strings.Join(problems, "; "))
	}
	return nil
}

// DefaultPreset is the preset marked default, or nil.
func (impl *Implementation) DefaultPreset() *Preset {
	for i := range impl.Presets {
		if impl.Presets[i].Default {
			return &impl.Presets[i]
		}
	}
	return nil
}

// Preset returns the preset that creates profile id, or nil.
func (impl *Implementation) Preset(id string) *Preset {
	for i := range impl.Presets {
		if impl.Presets[i].ProfileID(impl.ID) == id {
			return &impl.Presets[i]
		}
	}
	return nil
}

// ProfileID is the id of the profile a host creates from the preset.
func (p Preset) ProfileID(implementationID string) string {
	if strings.TrimSpace(p.ID) != "" {
		return strings.TrimSpace(p.ID)
	}
	return implementationID
}

// PackageName is the distribution name of the implementation's package.
func (impl *Implementation) PackageName() string {
	if impl.Package == "" {
		return ""
	}
	return registry.RequirementName(impl.Package)
}

// LoadDir reads every *.yaml and *.yml file of dir as an implementation.
// A missing folder has none.
func LoadDir(dir string) ([]*Implementation, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []*Implementation
	seen := map[string]string{}
	for _, entry := range entries {
		name := entry.Name()
		ext := strings.ToLower(filepath.Ext(name))
		if entry.IsDir() || strings.HasPrefix(name, ".") || (ext != ".yaml" && ext != ".yml") {
			continue
		}
		path := filepath.Join(dir, name)
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		impl, err := ParseImplementation(data, path)
		if err != nil {
			return nil, err
		}
		key := impl.ID + "@" + impl.Version
		if other, dup := seen[key]; dup {
			return nil, fmt.Errorf("%s and %s both define %s", other, path, key)
		}
		seen[key] = path
		out = append(out, impl)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ID != out[j].ID {
			return out[i].ID < out[j].ID
		}
		return out[i].Version < out[j].Version
	})
	return out, nil
}

// Record converts an implementation into its database row.
func (impl *Implementation) Record(source, signer, publisher string) (*store.DependencyImplementation, error) {
	encode := func(value interface{}) (store.RawJSON, error) {
		data, err := json.Marshal(value)
		return store.RawJSON(data), err
	}
	schema, err := encode(impl.PropertiesSchema)
	if err != nil {
		return nil, err
	}
	requirements, err := encode(impl.Requirements)
	if err != nil {
		return nil, err
	}
	needs := impl.Needs
	if needs == nil {
		needs = []ImplementationNeed{}
	}
	needsJSON, err := encode(needs)
	if err != nil {
		return nil, err
	}
	presets := impl.Presets
	if presets == nil {
		presets = []Preset{}
	}
	presetsJSON, err := encode(presets)
	if err != nil {
		return nil, err
	}
	var enginesJSON store.RawJSON
	if len(impl.Engines) > 0 {
		if enginesJSON, err = encode(impl.Engines); err != nil {
			return nil, err
		}
	}
	var slotsJSON store.RawJSON
	if len(impl.CredentialSlots) > 0 {
		if slotsJSON, err = encode(impl.CredentialSlots); err != nil {
			return nil, err
		}
	}
	var effectsJSON store.RawJSON
	if len(impl.Effects) > 0 {
		if effectsJSON, err = encode(impl.Effects); err != nil {
			return nil, err
		}
	}
	return &store.DependencyImplementation{
		ID: impl.ID, Version: impl.Version, DisplayName: impl.DisplayName, Description: impl.Description,
		ProvidedType: impl.ProvidedType, ClassName: impl.ClassName, Package: impl.Package,
		Capabilities: store.JSONBStringList(append([]string{}, impl.Capabilities...)), PropertiesSchema: schema,
		Requirements: requirements, Needs: needsJSON, Presets: presetsJSON, Engines: enginesJSON, Effects: effectsJSON,
		CredentialSlots: slotsJSON, PerKey: impl.PerKey, Source: source, Signer: signer, Publisher: publisher,
	}, nil
}

// FromRecord converts a database row back into an implementation.
func FromRecord(row *store.DependencyImplementation) (*Implementation, error) {
	impl := &Implementation{
		ID: row.ID, Version: row.Version, DisplayName: row.DisplayName, Description: row.Description,
		ClassName: row.ClassName, ProvidedType: row.ProvidedType, Package: row.Package,
		Capabilities: append([]string{}, row.Capabilities...), PerKey: row.PerKey,
	}
	decode := func(raw store.RawJSON, out interface{}) error {
		if len(raw) == 0 || string(raw) == "null" {
			return nil
		}
		return json.Unmarshal(raw, out)
	}
	if err := decode(row.PropertiesSchema, &impl.PropertiesSchema); err != nil {
		return nil, fmt.Errorf("implementation %s %s properties_schema: %w", row.ID, row.Version, err)
	}
	if err := decode(row.Requirements, &impl.Requirements); err != nil {
		return nil, fmt.Errorf("implementation %s %s requirements: %w", row.ID, row.Version, err)
	}
	if err := decode(row.Needs, &impl.Needs); err != nil {
		return nil, fmt.Errorf("implementation %s %s needs: %w", row.ID, row.Version, err)
	}
	if err := decode(row.Presets, &impl.Presets); err != nil {
		return nil, fmt.Errorf("implementation %s %s presets: %w", row.ID, row.Version, err)
	}
	if err := decode(row.Engines, &impl.Engines); err != nil {
		return nil, fmt.Errorf("implementation %s %s engines: %w", row.ID, row.Version, err)
	}
	if err := decode(row.Effects, &impl.Effects); err != nil {
		return nil, fmt.Errorf("implementation %s %s effects: %w", row.ID, row.Version, err)
	}
	if err := decode(row.CredentialSlots, &impl.CredentialSlots); err != nil {
		return nil, fmt.Errorf("implementation %s %s credential_slots: %w", row.ID, row.Version, err)
	}
	impl.Requirements.Normalize()
	if impl.Needs == nil {
		impl.Needs = []ImplementationNeed{}
	}
	if impl.Presets == nil {
		impl.Presets = []Preset{}
	}
	return impl, nil
}

// SyncBuiltins stores the implementations of dir as built-in ones. A new
// version is added and an unchanged one left as it is. A stored version with
// other content is kept, with a warning: profiles pin a version, so a change
// needs a new version. A new version that drops an effect an older stored
// version declares is refused, with an error naming the effect: an effect is
// retired by a Forge release, not by a version that omits it. Nothing is
// removed, since profiles may pin any version.
func SyncBuiltins(db store.DependencyStore, dir string) (int, error) {
	impls, err := LoadDir(dir)
	if err != nil {
		return 0, err
	}
	for _, impl := range impls {
		row, err := impl.Record(SourceBuiltin, "", "")
		if err != nil {
			return 0, err
		}
		existing, err := db.GetOrgDependencyImplementation("", impl.ID, impl.Version)
		switch {
		case err == nil && existing.SameContent(row):
			continue
		case err == nil:
			slog.Warn("a built-in dependency implementation changed without a new version; keeping the stored one",
				"id", impl.ID, "version", impl.Version, "dir", dir)
			continue
		case !errors.Is(err, store.ErrNotFound):
			return 0, fmt.Errorf("read implementation %s %s: %w", impl.ID, impl.Version, err)
		}
		if err := CheckEffectsKept(db, "", impl); err != nil {
			slog.Error("refusing a built-in dependency implementation", "id", impl.ID, "version", impl.Version, "dir", dir, "error", err)
			continue
		}
		if err := db.SaveDependencyImplementation(row); err != nil {
			return 0, fmt.Errorf("store implementation %s %s: %w", impl.ID, impl.Version, err)
		}
	}
	return len(impls), nil
}

// ValidateProperties checks a profile's properties against the
// implementation's properties schema. An implementation without one takes
// any properties.
func (impl *Implementation) ValidateProperties(properties map[string]interface{}) error {
	if len(impl.PropertiesSchema) == 0 {
		return nil
	}
	load := func(value interface{}) (interface{}, error) {
		data, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		return jsonschema.UnmarshalJSON(bytes.NewReader(data))
	}
	schemaDoc, err := load(impl.PropertiesSchema)
	if err != nil {
		return fmt.Errorf("properties schema of %s: %w", impl.ID, err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("properties.json", schemaDoc); err != nil {
		return fmt.Errorf("properties schema of %s: %w", impl.ID, err)
	}
	schema, err := compiler.Compile("properties.json")
	if err != nil {
		return fmt.Errorf("properties schema of %s: %w", impl.ID, err)
	}
	if properties == nil {
		properties = map[string]interface{}{}
	}
	instance, err := load(properties)
	if err != nil {
		return err
	}
	if err := schema.Validate(instance); err != nil {
		return fmt.Errorf("properties don't fit %s %s: %w", impl.ID, impl.Version, err)
	}
	return nil
}
