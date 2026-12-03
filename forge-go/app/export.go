package app

import (
	"encoding/json"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/version"
)

// ExportInput is a catalog blueprint and the host configuration it uses.
type ExportInput struct {
	// ID and Version name the package. An empty ID becomes local.<name>, and
	// a version that isn't semantic becomes 1.0.0.
	ID      string
	Version string
	Listing Listing
	// Blueprint holds the spec and catalog fields, with icons as data URIs.
	Blueprint BlueprintDoc
	// Registry is every agent registry entry the host has. Entries an
	// installed app added (SourceApp set) are copied into the package.
	Registry map[string]registry.AgentRegistryEntry
	// AppProfiles are the dependency profiles installed apps added. Ones the
	// launch form selects by default are copied into the package.
	AppProfiles map[string]Profile
	// CatalogAgents holds catalog agent entries by class name, in the
	// agents.json format, for the classes copied into the package.
	CatalogAgents map[string]json.RawMessage
}

// Export builds a package from a catalog blueprint. The package carries the
// registry entries and profiles that came from installed apps, so it installs
// on a host that has only the base configuration.
func Export(in ExportInput) (*Package, error) {
	manifest := Manifest{
		Schema:    SchemaVersion,
		ID:        in.ID,
		Version:   in.Version,
		Listing:   in.Listing,
		BuiltWith: version.Version,
		Blueprint: BlueprintSection{
			Exposure:       in.Blueprint.Exposure,
			Intro:          in.Blueprint.IntroMsg,
			StarterPrompts: in.Blueprint.StarterPrompts,
			Commands:       in.Blueprint.Commands,
		},
	}
	if manifest.ID == "" {
		slug := Slug(in.Listing.Name)
		if slug == "" {
			slug = "app"
		}
		if slug[0] == '-' || !appIDPattern.MatchString("local."+slug) {
			slug = "app-" + strings.Trim(slug, "-")
		}
		manifest.ID = "local." + slug
	}
	if !ValidAppVersion(manifest.Version) {
		manifest.Version = "1.0.0"
	}
	if manifest.Listing.Name == "" {
		manifest.Listing.Name = in.Blueprint.Name
	}
	blueprint := in.Blueprint
	blueprint.Version = manifest.Version

	extra := map[string][]byte{}
	var entries []registry.AgentRegistryEntry
	agents := map[string]json.RawMessage{}
	for _, className := range specAgentClasses(blueprint.Spec) {
		entry, ok := in.Registry[className]
		if !ok || entry.SourceApp == "" {
			continue
		}
		entries = append(entries, entry)
		if raw, ok := in.CatalogAgents[className]; ok {
			agents[className] = raw
		}
	}
	if len(entries) > 0 {
		data, err := yaml.Marshal(registry.RegistryConfig{Entries: entries})
		if err != nil {
			return nil, fmt.Errorf("encode registry entries: %w", err)
		}
		extra[RegistryFile] = data
	}
	if len(agents) > 0 {
		data, err := json.MarshalIndent(agents, "", "  ")
		if err != nil {
			return nil, fmt.Errorf("encode catalog agents: %w", err)
		}
		extra[AgentsFile] = append(data, '\n')
	}
	profiles := map[string]Profile{}
	for _, key := range defaultProfileSelections(blueprint.Spec) {
		if profile, ok := in.AppProfiles[key]; ok {
			profiles[key] = profile
		}
	}
	if len(profiles) > 0 {
		data, err := yaml.Marshal(profiles)
		if err != nil {
			return nil, fmt.Errorf("encode profiles: %w", err)
		}
		extra[ProfilesFile] = data
	}

	pkg, err := NewPackage(manifest, blueprint, extra)
	if err != nil {
		return nil, err
	}
	report := Check(pkg, &Host{Registry: in.Registry, Profiles: in.AppProfiles})
	pkg.Manifest.Requirements = &report.Requirements
	return pkg, nil
}
