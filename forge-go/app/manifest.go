// Package app builds, reads and checks .rustic app packages.
//
// A package is a zip holding manifest.json, a resolved blueprint.json, the
// agent registry entries (registry.yaml), dependency profiles (profiles.yaml)
// and catalog agent entries (agents.json) the app adds, and its assets.
// Authors write a source folder with rustic-app.yaml and modular blueprint
// YAML; Build resolves it into a Package and Pack writes the zip.
package app

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// Extension is the file extension of app packages.
const Extension = ".rustic"

// SchemaVersion is the manifest schema this Forge reads and writes.
// Schema 2 packages carry an entry with typed needs for every non-platform
// agent class; schema 1 packages are refused.
const SchemaVersion = 2

// Names of the files inside a package.
const (
	ManifestFile  = "manifest.json"
	BlueprintFile = "blueprint.json"
	RegistryFile  = "registry.yaml"
	ProfilesFile  = "profiles.yaml"
	AgentsFile    = "agents.json"
	AssetsDir     = "assets/"
	// LocksDir holds one requirements file per agent environment, pinned
	// with hashes. SBOMFile is the CycloneDX SBOM generated from them.
	LocksDir = "locks/"
	SBOMFile = "sbom.cdx.json"
	// SignaturesDir holds signatures over manifest.json. They are the only
	// files the manifest does not list.
	SignaturesDir = "signatures/"
	// SourceManifestFile is the manifest in an app's source folder.
	SourceManifestFile = "rustic-app.yaml"
)

// Engine names accepted in Manifest.Engines.
const (
	EngineForge        = "forge"
	EngineStudio       = "studio"
	EngineUIComponents = "ui_components"
)

var appIDPattern = regexp.MustCompile(`^[a-z0-9]+(\.[a-z0-9][a-z0-9-]*)+$`)

// ValidAppID reports whether id is a reverse-DNS app id such as
// "com.example.app".
func ValidAppID(id string) bool { return appIDPattern.MatchString(id) }

// Manifest describes an app. In a source folder it is rustic-app.yaml; in a
// package it is manifest.json, with Requirements, Files and BuiltWith filled in.
type Manifest struct {
	Schema    int     `json:"schema"`
	ID        string  `json:"id"`
	Version   string  `json:"version"`
	Publisher string  `json:"publisher,omitempty"`
	License   string  `json:"license,omitempty"`
	Listing   Listing `json:"listing"`
	// Created is the day the app was first made, written once by its
	// author in rustic-app.yaml (created: 2026-03-10) and kept by every
	// version.
	Created *Date `json:"created,omitempty"`
	// UpdatedAt is when this version was packed: SOURCE_DATE_EPOCH, else
	// the time of the build. Written by Build.
	UpdatedAt *time.Time        `json:"updated_at,omitempty"`
	Engines   map[string]string `json:"engines,omitempty"`
	Blueprint BlueprintSection  `json:"blueprint"`
	Contents  Contents          `json:"contents,omitempty"`
	Requires  Requires          `json:"requires,omitempty"`

	// Needs states what pack can't read from a class: the type of a need
	// its class or plugin leaves untyped, the capabilities it needs, and
	// every need of a docker or binary class. Keyed by class or blueprint
	// agent name, then need key; a value is a type name or a mapping
	// {type, capabilities, scopes}. Read at pack.
	Needs NeedStatements `json:"needs,omitempty"`
	// PreferredImplementation maps a need key to the implementation id the
	// app suggests for it. A hint: first use offers it first.
	PreferredImplementation map[string]string `json:"preferred_implementation,omitempty"`
	// AgentNeeds lists each blueprint agent's plugin needs (its
	// additional_dependencies), typed, by agent name. Written by pack.
	AgentNeeds map[string][]registry.Need `json:"agent_needs,omitempty"`

	// Requirements rolls up the secrets and OAuth the app needs with its
	// default launch selections. Written by Build.
	Requirements *protocol.CredentialRequirements `json:"requirements,omitempty"`
	// Files maps every other file in the package to its SHA-256. Written by Build.
	Files map[string]string `json:"files,omitempty"`
	// BuiltWith is the Forge version that built the package.
	BuiltWith string `json:"built_with,omitempty"`
	// Locks names the lock file of each agent environment. Written by Build.
	Locks *LockSet `json:"locks,omitempty"`
	// SBOM is the package path of the CycloneDX SBOM. Written by Build.
	SBOM string `json:"sbom,omitempty"`
}

// LockSet records how the app's Python packages were locked.
type LockSet struct {
	// Python is the interpreter version the locks were resolved for.
	Python string `json:"python"`
	// Platform lists the host-provided requirements the locks were resolved
	// against (rusticai-forge, rusticai-core). Locks leave these packages
	// out: the host installs them.
	Platform []string `json:"platform"`
	// Environments maps an agent class name to its lock file under locks/,
	// for classes whose agents all share one environment.
	Environments map[string]string `json:"environments"`
	// Agents maps each locked blueprint agent, by agent name, to its lock
	// file under locks/. Names are required and unique in a guild and
	// survive launch; blueprint agent ids are optional and generated at
	// launch when absent. Launch looks agents up here first, then by class.
	Agents map[string]string `json:"agents,omitempty"`
}

// Validate checks that every lock the set names is a locks/ path present in
// files (a package's files by path).
func (l *LockSet) Validate(files map[string][]byte) error {
	if l == nil {
		return nil
	}
	check := func(kind, key, name string) error {
		if !strings.HasPrefix(name, LocksDir) || checkPackagePath(name) != nil {
			return fmt.Errorf("lock for %s %s has an invalid path %q", kind, key, name)
		}
		if _, ok := files[name]; !ok {
			return fmt.Errorf("package is missing %s", name)
		}
		return nil
	}
	for class, name := range l.Environments {
		if err := check("class", class, name); err != nil {
			return err
		}
	}
	for agent, name := range l.Agents {
		if err := check("agent", agent, name); err != nil {
			return err
		}
	}
	return nil
}

// Listing is what the install review, the catalog and the website show.
type Listing struct {
	Name             string   `json:"name"`
	Tagline          string   `json:"tagline,omitempty"`
	ShortDescription string   `json:"short_description,omitempty"`
	Description      string   `json:"description,omitempty"`
	GreatFor         []string `json:"great_for,omitempty"`
	Category         string   `json:"category,omitempty"`
	Tags             []string `json:"tags,omitempty"`
	// Icon and Screenshots are paths under assets/.
	Icon        string   `json:"icon,omitempty"`
	Screenshots []string `json:"screenshots,omitempty"`
	// ReleaseNotes says what changed in this version (Markdown). Studio
	// shows it when someone updates to this version.
	ReleaseNotes string `json:"release_notes,omitempty"`
}

// BlueprintSection points at the blueprint and holds its catalog fields.
type BlueprintSection struct {
	// Entry is the GuildSpec file in a source folder. Packages always use blueprint.json.
	Entry          string   `json:"entry,omitempty"`
	Exposure       string   `json:"exposure,omitempty"`
	Intro          string   `json:"intro,omitempty"`
	StarterPrompts []string `json:"starter_prompts,omitempty"`
	Commands       []string `json:"commands,omitempty"`
	// LaunchQuestion is the question the launch dialog asks over the presets
	// ("What would you like to do?"). Every preset title should finish it.
	LaunchQuestion string `json:"launch_question,omitempty"`
	// LaunchPresets are named sets of launch values offered as cards when a
	// chat starts.
	LaunchPresets []LaunchPreset `json:"launch_presets,omitempty"`
	// AgentIcons maps an agent name to an icon path under assets/.
	AgentIcons map[string]string `json:"agent_icons,omitempty"`
}

// Contents names the optional files an app adds, relative to its source folder.
type Contents struct {
	Registry string `json:"registry,omitempty"`
	Profiles string `json:"profiles,omitempty"`
	Agents   string `json:"agents,omitempty"`
	Assets   string `json:"assets,omitempty"`
}

// Requires lists what the app uses but does not ship.
type Requires struct {
	Models   []ModelRequirement `json:"models,omitempty"`
	Platform []string           `json:"platform,omitempty"`
	// Apps lists the apps whose services this app's guilds use
	// (guild-dependencies.md): each by id, with the range of its versions the
	// app was built against, and whether the app can't work without it.
	Apps []AppRequirement `json:"apps,omitempty"`
}

// AppRequirement is one app another app uses: a launch form field marked
// x-rustic-service binds a service of it.
type AppRequirement struct {
	ID string `json:"id"`
	// Version is a range in the engines syntax (">=2.1.0 <3.0.0").
	Version string `json:"version"`
	// Required means the app can't work without it: a guild doesn't launch
	// without a service of it, and it can't be removed while needed.
	Required bool `json:"required,omitempty"`
}

// RequiredApps returns the apps the app can't work without.
func (r Requires) RequiredApps() []AppRequirement {
	var out []AppRequirement
	for _, app := range r.Apps {
		if app.Required {
			out = append(out, app)
		}
	}
	return out
}

// App returns the requirement on appID, if the manifest lists one.
func (r Requires) App(appID string) (AppRequirement, bool) {
	for _, app := range r.Apps {
		if app.ID == appID {
			return app, true
		}
	}
	return AppRequirement{}, false
}

// ModelRequirement asks for a local model by capability, or a specific one by id.
type ModelRequirement struct {
	Capability string `json:"capability,omitempty"`
	ID         string `json:"id,omitempty"`
}

// Validate checks the fields every manifest needs.
func (m *Manifest) Validate() error {
	var problems []string
	if m.Schema != SchemaVersion {
		problems = append(problems, fmt.Sprintf("schema must be %d (packages of schema 1 are no longer read; pack the app again)", SchemaVersion))
	}
	for _, key := range slices.Sorted(maps.Keys(m.PreferredImplementation)) {
		id := m.PreferredImplementation[key]
		if strings.TrimSpace(key) == "" || !appIDPattern.MatchString(id) {
			problems = append(problems, fmt.Sprintf("preferred_implementation.%s must name an implementation id such as com.example.resolver", key))
		}
	}
	problems = append(problems, m.Needs.validate()...)
	for _, agent := range slices.Sorted(maps.Keys(m.AgentNeeds)) {
		for _, need := range m.AgentNeeds[agent] {
			if err := need.Validate(); err != nil {
				problems = append(problems, fmt.Sprintf("agent_needs.%s: %v", agent, err))
			}
		}
	}
	if !appIDPattern.MatchString(m.ID) {
		problems = append(problems, fmt.Sprintf("id %q must be reverse-DNS, such as com.example.my-app", m.ID))
	}
	if !ValidAppVersion(m.Version) {
		problems = append(problems, fmt.Sprintf("version %q must be a semantic version such as 1.0.0 or 1.0.0-beta.1, with no leading v or build metadata", m.Version))
	}
	if strings.TrimSpace(m.Listing.Name) == "" {
		problems = append(problems, "listing.name is required")
	}
	if m.Created != nil && m.UpdatedAt != nil && m.Created.After(*m.UpdatedAt) {
		problems = append(problems, fmt.Sprintf("created (%s) is after updated_at (%s)", m.Created, m.UpdatedAt.Format(time.RFC3339)))
	}
	for engine, constraint := range m.Engines {
		switch engine {
		case EngineForge, EngineStudio, EngineUIComponents:
		default:
			problems = append(problems, fmt.Sprintf("engines.%s is not a known engine (forge, studio, ui_components)", engine))
			continue
		}
		if err := validRange(constraint); err != nil {
			problems = append(problems, fmt.Sprintf("engines.%s: %v", engine, err))
		}
	}
	switch m.Blueprint.Exposure {
	case "", "private", "public", "shared", "organization", "organization_and_children":
	default:
		problems = append(problems, fmt.Sprintf("blueprint.exposure %q is not a catalog exposure (private, public, shared, organization, organization_and_children)", m.Blueprint.Exposure))
	}
	problems = append(problems, m.Blueprint.validateLaunchPresets()...)
	for _, req := range m.Requires.Models {
		if req.Capability == "" && req.ID == "" {
			problems = append(problems, "requires.models entries need a capability or an id")
		}
	}
	seenApps := map[string]bool{}
	for index, req := range m.Requires.Apps {
		if !appIDPattern.MatchString(req.ID) {
			problems = append(problems, fmt.Sprintf("requires.apps[%d].id %q must be an app id such as com.example.my-app", index, req.ID))
			continue
		}
		if req.ID == m.ID {
			problems = append(problems, fmt.Sprintf("requires.apps: %s can't require itself", req.ID))
		}
		if seenApps[req.ID] {
			problems = append(problems, fmt.Sprintf("requires.apps lists %s twice", req.ID))
		}
		seenApps[req.ID] = true
		if strings.TrimSpace(req.Version) == "" {
			problems = append(problems, fmt.Sprintf("requires.apps: %s needs a version range, such as \">=1.0.0 <2.0.0\"", req.ID))
		} else if err := validRange(req.Version); err != nil {
			problems = append(problems, fmt.Sprintf("requires.apps: %s: %v", req.ID, err))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("invalid manifest: %s", strings.Join(problems, "; "))
	}
	return nil
}

// PackageFileName is the conventional file name of the package.
func (m *Manifest) PackageFileName() string {
	return m.ID + "-" + strings.TrimPrefix(m.Version, "v") + Extension
}

// CheckEngine reports whether running (this Forge's version) satisfies the
// manifest's range for engine. A missing range, or a running version that
// can't be compared (a "dev" build), passes.
func (m *Manifest) CheckEngine(engine, running string) error {
	constraint := strings.TrimSpace(m.Engines[engine])
	satisfied, err := EngineSatisfied(constraint, running)
	if err != nil {
		return err
	}
	if !satisfied {
		return fmt.Errorf("%s needs %s %s, but this is %s", m.ID, engine, constraint, running)
	}
	return nil
}
