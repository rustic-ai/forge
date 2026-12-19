package app

import (
	"fmt"
	"strings"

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
		if registry.IsPlatformClass(entry.ClassName) {
			// The host owns platform classes; an app can't replace them.
			report.Conflicts = append(report.Conflicts, Conflict{Kind: "agent", Name: entry.ClassName, With: "the platform"})
		}
	}
	problems, notes := resolverPackageProblems(pkg, entries, host)
	report.Errors = append(report.Errors, problems...)
	report.Warnings = append(report.Warnings, notes...)

	if len(pkg.File(ProfilesFile)) > 0 {
		report.Errors = append(report.Errors, fmt.Sprintf("%s is no longer packaged: dependency profiles are set up in the host, and an app states what it needs (needs: and preferred_implementation in %s)", ProfilesFile, SourceManifestFile))
	}
	if depMap, _ := pkg.Blueprint.Spec["dependency_map"].(map[string]interface{}); len(depMap) > 0 {
		report.Errors = append(report.Errors, "the blueprint binds dependencies (dependency_map); bindings are made in the host, so name a preferred_implementation in "+SourceManifestFile+" instead")
	}
	if problem := forgeOnlyPropertyProblem(pkg.Blueprint.Spec); problem != "" {
		report.Errors = append(report.Errors, problem)
	}
	for _, agent := range specAgents(pkg.Blueprint.Spec) {
		if agent.dependencyMap {
			report.Errors = append(report.Errors, fmt.Sprintf("agent %s binds dependencies (dependency_map); bindings are made in the host, so name a preferred_implementation in %s instead", agent.name, SourceManifestFile))
		}
	}

	if _, err := pkg.CatalogAgents(); err != nil {
		report.Errors = append(report.Errors, err.Error())
	}

	builder := newRequirementsBuilder()
	if host.Registry == nil {
		report.Warnings = append(report.Warnings, "agent classes were checked only against the app's own registry entries; no host registry was given")
	}
	for _, className := range specAgentClasses(pkg.Blueprint.Spec) {
		entry, ok := appEntries[className]
		if !ok && registry.IsPlatformClass(className) {
			entry, ok = host.Registry[className]
			if !ok && host.Registry == nil {
				continue
			}
		}
		if !ok {
			if registry.IsPlatformClass(className) {
				report.Errors = append(report.Errors, fmt.Sprintf("platform agent class %s is not in the host registry", className))
			} else {
				report.Errors = append(report.Errors, fmt.Sprintf("agent class %s has no entry in the app's %s; an app ships an entry for every agent class it uses", className, RegistryFile))
			}
			continue
		}
		builder.add(entry.Requirements)
	}

	report.Requirements = builder.build()
	return report
}

// ResolverPackageProblems refuses the app entries that ship a resolver for a
// need of their class (see entryPackageProblems). Pack runs it again once it
// has read the classes' needs: before that, a source folder's entries list
// only the needs written by hand, and rustic-app.yaml's needs: only types
// them, so the check can't see what a class needs.
func ResolverPackageProblems(pkg *Package, host *Host) (problems, notes []string, err error) {
	entries, err := pkg.RegistryEntries()
	if err != nil {
		return nil, nil, err
	}
	if host == nil {
		host = &Host{}
	}
	problems, notes = resolverPackageProblems(pkg, entries, host)
	return problems, notes, nil
}

func resolverPackageProblems(pkg *Package, entries []registry.AgentRegistryEntry, host *Host) (problems, notes []string) {
	needTypes := classNeedTypes(pkg)
	for _, entry := range entries {
		if registry.IsPlatformClass(entry.ClassName) {
			continue
		}
		for _, need := range entry.Needs {
			if need.Type != "" {
				needTypes[entry.ClassName] = append(needTypes[entry.ClassName], need.Type)
			}
		}
		entryProblems, entryNotes := entryPackageProblems(entry, needTypes[entry.ClassName], host.Resolvers)
		problems = append(problems, entryProblems...)
		notes = append(notes, entryNotes...)
	}
	return problems, notes
}

// classNeedTypes lists, per agent class, the types of the plugin needs the
// manifest records for the blueprint agents of that class.
func classNeedTypes(pkg *Package) map[string][]string {
	out := map[string][]string{}
	for _, agent := range specAgents(pkg.Blueprint.Spec) {
		for _, need := range pkg.Manifest.AgentNeeds[agent.name] {
			if need.Type != "" {
				out[agent.className] = append(out[agent.className], need.Type)
			}
		}
	}
	return out
}

// entryPackageProblems refuses an app entry that installs a platform package,
// which the host provides, or that lists in with_dependencies the package of
// a dependency implementation providing a type the class needs: the app
// would supply its own resolver for the need, which the host binds. A
// resolver package the class lists for another reason (its plugins import
// it) is allowed, with a note. An agent's own package is not checked
// against resolvers, since one package can hold an agent as well as a
// resolver.
func entryPackageProblems(entry registry.AgentRegistryEntry, needTypes []string, resolvers map[string][]HostResolver) (problems, notes []string) {
	requirements := append([]string{entry.Package}, entry.WithDependencies...)
	for i, requirement := range requirements {
		if strings.TrimSpace(requirement) == "" {
			continue
		}
		name := registry.RequirementName(requirement)
		if registry.IsPlatformPackage(requirement) {
			problems = append(problems, fmt.Sprintf("%s installs %s, a platform package the host provides", entry.ClassName, name))
			continue
		}
		if i == 0 || len(resolvers[name]) == 0 {
			continue
		}
		if impl, ok := resolverForNeed(resolvers[name], needTypes); ok {
			problems = append(problems, fmt.Sprintf("%s lists %s in with_dependencies, the package of dependency implementation %s, which provides %s that it needs; remove it: the host installs the resolver bound to the need", entry.ClassName, name, impl.ID, impl.ProvidedType))
			continue
		}
		notes = append(notes, fmt.Sprintf("%s lists %s in with_dependencies, which also holds dependency implementation %s; it provides nothing the class needs, so it is installed as an ordinary package", entry.ClassName, name, resolvers[name][0].ID))
	}
	return problems, notes
}

func resolverForNeed(impls []HostResolver, needTypes []string) (HostResolver, bool) {
	for _, impl := range impls {
		for _, needType := range needTypes {
			if impl.ProvidedType == needType {
				return impl, true
			}
		}
	}
	return HostResolver{}, false
}
