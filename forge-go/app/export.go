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
	// Agents holds the entries of the app version the blueprint's agents
	// belong to, by class name. The entry of every non-platform class the
	// blueprint uses is copied into the package.
	Agents map[string]registry.AgentRegistryEntry
	// Platform holds the host's platform entries, which the package is
	// checked against.
	Platform map[string]registry.AgentRegistryEntry
	// CatalogAgents holds catalog agent entries by class name, in the
	// agents.json format, for the classes copied into the package.
	CatalogAgents map[string]json.RawMessage
}

// Export builds a package from a catalog blueprint. The package carries an
// entry for every non-platform class the blueprint uses, so it installs on a
// host that has only the platform.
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
	var missing []string
	for _, className := range specAgentClasses(blueprint.Spec) {
		if registry.IsPlatformClass(className) {
			continue
		}
		entry, ok := in.Agents[className]
		if !ok {
			missing = append(missing, className)
			continue
		}
		entry.SourceApp, entry.Override, entry.LockDropped = "", "", false
		entries = append(entries, entry)
		if raw, ok := in.CatalogAgents[className]; ok {
			agents[className] = raw
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("no installed app version defines %s, so the blueprint can't be exported", strings.Join(missing, ", "))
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
	pkg, err := NewPackage(manifest, blueprint, extra)
	if err != nil {
		return nil, err
	}
	report := Check(pkg, &Host{Registry: in.Platform})
	pkg.Manifest.Requirements = &report.Requirements
	return pkg, nil
}
