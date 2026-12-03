package app

import (
	"fmt"

	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// Conflict is an agent registry entry or dependency profile the app defines
// differently from one already available.
type Conflict struct {
	Kind string `json:"kind"` // "agent" or "profile"
	Name string `json:"name"` // class name or profile key
	With string `json:"with"` // where the existing definition comes from
}

// Report is the result of checking a package against a host.
type Report struct {
	// Requirements are the secrets and OAuth the app needs with its default
	// launch selections.
	Requirements protocol.CredentialRequirements `json:"requirements"`
	// Errors block packing and installing.
	Errors []string `json:"errors"`
	// Warnings don't block, but say what couldn't be checked.
	Warnings  []string   `json:"warnings"`
	Conflicts []Conflict `json:"conflicts"`
	// SharedAgents and SharedProfiles are app entries identical to ones the
	// host already has.
	SharedAgents   []string `json:"shared_agents"`
	SharedProfiles []string `json:"shared_profiles"`
}

// OK reports whether nothing blocks the package.
func (r Report) OK() bool {
	return len(r.Errors) == 0 && len(r.Conflicts) == 0
}

// Check checks a package against a host: every agent class and default
// profile must resolve, nothing may conflict with the host, and profiles may
// not carry literal secrets. It also rolls up the credential requirements.
func Check(pkg *Package, host *Host) Report {
	report := Report{Requirements: protocol.NewCredentialRequirements(), Errors: []string{}, Warnings: []string{}, Conflicts: []Conflict{}, SharedAgents: []string{}, SharedProfiles: []string{}}
	if host == nil {
		host = &Host{}
	}

	appEntries := map[string]registry.AgentRegistryEntry{}
	entries, err := pkg.RegistryEntries()
	if err != nil {
		report.Errors = append(report.Errors, err.Error())
	}
	for _, entry := range entries {
		appEntries[entry.ClassName] = entry
		if existing, ok := host.Registry[entry.ClassName]; ok {
			if registry.SameDefinition(existing, entry) {
				report.SharedAgents = append(report.SharedAgents, entry.ClassName)
			} else {
				report.Conflicts = append(report.Conflicts, Conflict{Kind: "agent", Name: entry.ClassName, With: entrySource(existing)})
			}
		}
	}

	appProfiles, err := pkg.Profiles()
	if err != nil {
		report.Errors = append(report.Errors, err.Error())
	}
	for _, key := range sortedProfileKeys(appProfiles) {
		if existing, ok := host.Profiles[key]; ok {
			if SameProfile(existing, appProfiles[key]) {
				report.SharedProfiles = append(report.SharedProfiles, key)
			} else {
				report.Conflicts = append(report.Conflicts, Conflict{Kind: "profile", Name: key, With: "existing dependency config"})
			}
		}
	}
	report.Errors = append(report.Errors, credentialProblems(appProfiles)...)

	if _, err := pkg.CatalogAgents(); err != nil {
		report.Errors = append(report.Errors, err.Error())
	}

	builder := newRequirementsBuilder()
	if host.Registry == nil {
		report.Warnings = append(report.Warnings, "agent classes were checked only against the app's own registry entries; no host registry was given")
	}
	for _, className := range specAgentClasses(pkg.Blueprint.Spec) {
		entry, ok := appEntries[className]
		if !ok {
			entry, ok = host.Registry[className]
		}
		if !ok {
			if host.Registry != nil {
				report.Errors = append(report.Errors, fmt.Sprintf("agent class %s is not in the app's registry.yaml or the host registry", className))
			}
			continue
		}
		builder.add(entry.Requirements)
	}

	if host.Profiles == nil {
		report.Warnings = append(report.Warnings, "launch-form profile defaults were checked only against the app's own profiles; no host dependency config was given")
	}
	for _, key := range defaultProfileSelections(pkg.Blueprint.Spec) {
		profile, ok := appProfiles[key]
		if !ok {
			profile, ok = host.Profiles[key]
		}
		if !ok {
			// Hosts generate some profiles at runtime (Studio's local "llm"),
			// and the launch form lets the user pick another, so this only warns.
			if host.Profiles != nil {
				report.Warnings = append(report.Warnings, fmt.Sprintf("launch-form default profile %q is not in the app's profiles.yaml or the given dependency config; its requirements aren't counted", key))
			}
			continue
		}
		builder.add(profile.Requirements)
	}
	report.Requirements = builder.build()
	return report
}

func entrySource(entry registry.AgentRegistryEntry) string {
	if entry.SourceApp != "" {
		return "app " + entry.SourceApp
	}
	return "host registry"
}
