// Package deptest seeds dependency implementations, profiles and bindings
// into a store for tests.
package deptest

import (
	"encoding/json"
	"testing"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"gopkg.in/yaml.v3"
)

// Implementation stores an implementation as a built-in one.
func Implementation(t testing.TB, db store.DependencyStore, impl dependencies.Implementation) {
	t.Helper()
	if impl.Version == "" {
		impl.Version = "1.0.0"
	}
	if impl.DisplayName == "" {
		impl.DisplayName = impl.ID
	}
	row, err := impl.Record(dependencies.SourceBuiltin, "", "")
	if err != nil {
		t.Fatalf("record implementation %s: %v", impl.ID, err)
	}
	if err := db.SaveDependencyImplementation(row); err != nil {
		t.Fatalf("save implementation %s: %v", impl.ID, err)
	}
}

// Profile stores an organization's profile of a stored implementation
// (version 1.0.0).
func Profile(t testing.TB, db store.DependencyStore, orgID, id, implementationID string, properties map[string]interface{}, requirements *protocol.CredentialRequirements) {
	t.Helper()
	row := &store.DependencyProfile{
		OrgID: orgID, ID: id, DisplayName: id, ImplementationID: implementationID, ImplementationVersion: "1.0.0",
	}
	if properties != nil {
		data, _ := json.Marshal(properties)
		row.Properties = store.RawJSON(data)
	}
	if requirements != nil {
		data, _ := json.Marshal(requirements)
		row.Requirements = store.RawJSON(data)
	}
	if err := db.SaveDependencyProfile(row); err != nil {
		t.Fatalf("save profile %s: %v", id, err)
	}
}

// OrgDefault binds a need key, of any type when providedType is empty, to a
// profile for every app of the organization.
func OrgDefault(t testing.TB, db store.DependencyStore, orgID, key, providedType, profileID string) {
	t.Helper()
	if err := db.SaveDependencyBinding(&store.DependencyBinding{
		OrgID: orgID, Level: store.BindingLevelOrg, Key: key, Type: providedType, ProfileID: profileID,
	}); err != nil {
		t.Fatalf("save binding %s: %v", key, err)
	}
}

// AppBinding binds a need key to a profile for one app.
func AppBinding(t testing.TB, db store.DependencyStore, orgID, appID, key, providedType, profileID string) {
	t.Helper()
	if err := db.SaveDependencyBinding(&store.DependencyBinding{
		OrgID: orgID, Level: store.BindingLevelApp, AppID: appID, Key: key, Type: providedType, ProfileID: profileID,
	}); err != nil {
		t.Fatalf("save binding %s: %v", key, err)
	}
}

// Bound sets up a profile named after key, of an implementation of
// className, and makes it the organization's default for key.
func Bound(t testing.TB, db store.DependencyStore, orgID, key, providedType, className string, properties map[string]interface{}) {
	t.Helper()
	implID := "test.dep." + sanitize(key)
	Implementation(t, db, dependencies.Implementation{ID: implID, ClassName: className, ProvidedType: providedType})
	Profile(t, db, orgID, key, implID, properties, nil)
	OrgDefault(t, db, orgID, key, "", key)
}

func sanitize(key string) string {
	out := make([]byte, 0, len(key))
	for i := 0; i < len(key); i++ {
		c := key[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			out = append(out, c)
		case c >= 'A' && c <= 'Z':
			out = append(out, c+'a'-'A')
		default:
			out = append(out, '-')
		}
	}
	return string(out)
}

// legacyProfile is one entry of the agent-dependencies.yaml format hosts
// used before profiles were stored.
type legacyProfile struct {
	ClassName    string                          `yaml:"class_name"`
	ProvidedType string                          `yaml:"provided_type"`
	Properties   map[string]interface{}          `yaml:"properties"`
	Requirements protocol.CredentialRequirements `yaml:"requirements,omitempty"`
	Catalog      struct {
		DisplayName  string   `yaml:"display_name"`
		Description  string   `yaml:"description"`
		Provider     string   `yaml:"provider"`
		Capabilities []string `yaml:"capabilities"`
		Aliases      []string `yaml:"aliases"`
	} `yaml:"catalog"`
}

// Legacy stores each entry of an agent-dependencies.yaml document as an
// implementation, a profile named after its key and that key's org default,
// for every organization given.
func Legacy(t testing.TB, db store.DependencyStore, document string, orgIDs ...string) {
	t.Helper()
	var entries map[string]legacyProfile
	if err := yaml.Unmarshal([]byte(document), &entries); err != nil {
		t.Fatalf("parse dependency fixtures: %v", err)
	}
	for key, entry := range entries {
		providedType := entry.ProvidedType
		if providedType == "" {
			providedType = "test.untyped." + sanitize(key)
		}
		implID := "test.dep." + sanitize(key)
		Implementation(t, db, dependencies.Implementation{
			ID: implID, DisplayName: entry.Catalog.DisplayName, Description: entry.Catalog.Description,
			ClassName: entry.ClassName, ProvidedType: providedType, Capabilities: entry.Catalog.Capabilities,
		})
		for _, orgID := range orgIDs {
			row := &store.DependencyProfile{
				OrgID: orgID, ID: key, DisplayName: entry.Catalog.DisplayName, Description: entry.Catalog.Description,
				Provider: entry.Catalog.Provider, ImplementationID: implID, ImplementationVersion: "1.0.0",
				Aliases: store.JSONBStringList(append([]string{}, entry.Catalog.Aliases...)),
			}
			if entry.Properties != nil {
				data, _ := json.Marshal(entry.Properties)
				row.Properties = store.RawJSON(data)
			}
			data, _ := json.Marshal(entry.Requirements)
			row.Requirements = store.RawJSON(data)
			if err := db.SaveDependencyProfile(row); err != nil {
				t.Fatalf("save profile %s: %v", key, err)
			}
			OrgDefault(t, db, orgID, key, "", key)
		}
	}
}

// Presets stores the implementations of dir and, for every organization
// given, a profile per preset with an org default for the preset's id: what
// a host sets up from its built-ins.
func Presets(t testing.TB, db store.DependencyStore, dir string, orgIDs ...string) {
	t.Helper()
	impls, err := dependencies.LoadDir(dir)
	if err != nil {
		t.Fatalf("load implementations: %v", err)
	}
	if _, err := dependencies.SyncBuiltins(db, dir); err != nil {
		t.Fatalf("store implementations: %v", err)
	}
	for _, impl := range impls {
		for _, preset := range impl.Presets {
			id := preset.ProfileID(impl.ID)
			for _, orgID := range orgIDs {
				row := &store.DependencyProfile{
					OrgID: orgID, ID: id, DisplayName: preset.DisplayName, Description: preset.Description,
					Provider: preset.Provider, ImplementationID: impl.ID, ImplementationVersion: impl.Version,
					Aliases:      store.JSONBStringList(append([]string{}, preset.Aliases...)),
					Capabilities: store.JSONBStringList(append([]string{}, preset.Capabilities...)),
				}
				properties, _ := json.Marshal(preset.Properties)
				row.Properties = store.RawJSON(properties)
				requirements, _ := json.Marshal(preset.Requirements)
				row.Requirements = store.RawJSON(requirements)
				if err := db.SaveDependencyProfile(row); err != nil {
					t.Fatalf("save profile %s: %v", id, err)
				}
				OrgDefault(t, db, orgID, id, "", id)
			}
		}
	}
}
