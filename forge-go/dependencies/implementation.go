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
)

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
	// Needs are the dependencies the resolver injects itself.
	Needs   []ImplementationNeed `yaml:"needs,omitempty" json:"needs"`
	Presets []Preset             `yaml:"presets,omitempty" json:"presets"`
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
	properties, _ := impl.PropertiesSchema["properties"].(map[string]interface{})
	property, _ := properties[name].(map[string]interface{})
	value, _ := property["default"].(string)
	return strings.TrimSpace(value)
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
}

var implementationIDPattern = regexp.MustCompile(`^[a-z0-9]+(\.[a-z0-9][a-z0-9-]*)+$`)

// ValidImplementationID reports whether id is reverse-DNS, as app ids are.
func ValidImplementationID(id string) bool { return implementationIDPattern.MatchString(id) }

// ParseImplementation strictly parses implementation YAML and validates it.
func ParseImplementation(data []byte, source string) (*Implementation, error) {
	var impl Implementation
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&impl); err != nil && err != io.EOF {
		return nil, fmt.Errorf("parse implementation %s: %w", source, err)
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
		preset.Requirements.Normalize()
		if err := preset.Requirements.Validate(); err != nil {
			problems = append(problems, fmt.Sprintf("presets[%d].requirements: %v", i, err))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("%s", strings.Join(problems, "; "))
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
	return &store.DependencyImplementation{
		ID: impl.ID, Version: impl.Version, DisplayName: impl.DisplayName, Description: impl.Description,
		ProvidedType: impl.ProvidedType, ClassName: impl.ClassName, Package: impl.Package,
		Capabilities: store.JSONBStringList(append([]string{}, impl.Capabilities...)), PropertiesSchema: schema,
		Requirements: requirements, Needs: needsJSON, Presets: presetsJSON,
		Source: source, Signer: signer, Publisher: publisher,
	}, nil
}

// FromRecord converts a database row back into an implementation.
func FromRecord(row *store.DependencyImplementation) (*Implementation, error) {
	impl := &Implementation{
		ID: row.ID, Version: row.Version, DisplayName: row.DisplayName, Description: row.Description,
		ClassName: row.ClassName, ProvidedType: row.ProvidedType, Package: row.Package,
		Capabilities: append([]string{}, row.Capabilities...),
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
// needs a new version. Nothing is removed, since profiles may pin any version.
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
