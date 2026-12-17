package api

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/applayers"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// AppUpgradeInfo is what installing a newer version of an app changes,
// compared with the organization's highest installed version below it.
type AppUpgradeInfo struct {
	FromVersion  string `json:"from_version"`
	GuildCount   int64  `json:"guild_count"`
	ReleaseNotes string `json:"release_notes,omitempty"`
	// AccessToApprove lists the agent access this version asks for that
	// wasn't approved for the installed one. Installing it needs the
	// approval (approve_access).
	AccessToApprove []string `json:"access_to_approve"`
	// EffectsToAgree are the agents' effects of this version no agreement
	// covers yet for the reviewer: updating agrees to them, as AccessBeyond
	// shows access.
	EffectsToAgree []AppAgentEffect `json:"effects_to_agree"`
	AppVersionDiff
}

// AppVersionDiff compares two versions of an app.
type AppVersionDiff struct {
	Agents            AppAgentChanges    `json:"agents"`
	Software          AppSoftwareChanges `json:"software"`
	Access            AppAccessChanges   `json:"access"`
	RequirementsAdded []string           `json:"requirements_added"`
}

// AppAgentChanges compares blueprint agents by name.
type AppAgentChanges struct {
	Added   []string         `json:"added"`
	Removed []string         `json:"removed"`
	Changed []AppAgentChange `json:"changed"`
}

// AppAgentChange is one agent present in both versions that runs differently.
type AppAgentChange struct {
	Name    string   `json:"name"`
	Changes []string `json:"changes"`
}

// AppSoftwareChanges compares the packages the two versions' SBOMs list.
type AppSoftwareChanges struct {
	Added              []AppSoftwarePackage `json:"added"`
	Removed            []AppSoftwarePackage `json:"removed"`
	Changed            []AppSoftwareChange  `json:"changed"`
	NewVulnerabilities []app.Vulnerability  `json:"new_vulnerabilities"`
}

type AppSoftwarePackage struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type AppSoftwareChange struct {
	Name string `json:"name"`
	From string `json:"from"`
	To   string `json:"to"`
}

// AppAccessChanges lists network and folder access the new version adds or
// drops.
type AppAccessChanges struct {
	NetworkAdded      []string `json:"network_added"`
	NetworkRemoved    []string `json:"network_removed"`
	FilesystemAdded   []string `json:"filesystem_added"`
	FilesystemRemoved []string `json:"filesystem_removed"`
}

func emptyVersionDiff() AppVersionDiff {
	return AppVersionDiff{
		Agents:            AppAgentChanges{Added: []string{}, Removed: []string{}, Changed: []AppAgentChange{}},
		Software:          AppSoftwareChanges{Added: []AppSoftwarePackage{}, Removed: []AppSoftwarePackage{}, Changed: []AppSoftwareChange{}, NewVulnerabilities: []app.Vulnerability{}},
		Access:            AppAccessChanges{NetworkAdded: []string{}, NetworkRemoved: []string{}, FilesystemAdded: []string{}, FilesystemRemoved: []string{}},
		RequirementsAdded: []string{},
	}
}

// installedPackage reads an installed app version's package from disk.
func installedPackage(appID, appVersion string) (*app.Package, error) {
	return app.ReadDir(filepath.Join(applayers.Root(), appID, appVersion))
}

// packageAgent is a blueprint agent with the registry entry it runs as.
type packageAgent struct {
	ClassName string
	Entry     registry.AgentRegistryEntry
	Found     bool
}

// packageAgents maps a package's blueprint agents by name to how they run:
// the package's own registry entry, else the host's.
func packageAgents(pkg *app.Package, hostRegistry map[string]registry.AgentRegistryEntry) map[string]packageAgent {
	own := map[string]registry.AgentRegistryEntry{}
	if entries, err := pkg.RegistryEntries(); err == nil {
		for _, entry := range entries {
			own[entry.ClassName] = entry
		}
	}
	agents := map[string]packageAgent{}
	rawAgents, _ := pkg.Blueprint.Spec["agents"].([]interface{})
	for _, rawAgent := range rawAgents {
		agent, ok := rawAgent.(map[string]interface{})
		if !ok {
			continue
		}
		name, _ := agent["name"].(string)
		className, _ := agent["class_name"].(string)
		if name == "" {
			continue
		}
		info := packageAgent{ClassName: className}
		if entry, ok := own[className]; ok {
			info.Entry, info.Found = entry, true
		} else if entry, ok := hostRegistry[className]; ok {
			info.Entry, info.Found = entry, true
		}
		agents[name] = info
	}
	return agents
}

// diffAppPackages compares two versions of an app package.
func diffAppPackages(from, to *app.Package, hostRegistry map[string]registry.AgentRegistryEntry) AppVersionDiff {
	diff := emptyVersionDiff()
	before := packageAgents(from, hostRegistry)
	after := packageAgents(to, hostRegistry)
	for name, agent := range after {
		old, ok := before[name]
		if !ok {
			diff.Agents.Added = append(diff.Agents.Added, name)
			continue
		}
		if changes := agentChanges(old, agent); len(changes) > 0 {
			diff.Agents.Changed = append(diff.Agents.Changed, AppAgentChange{Name: name, Changes: changes})
		}
	}
	for name := range before {
		if _, ok := after[name]; !ok {
			diff.Agents.Removed = append(diff.Agents.Removed, name)
		}
	}
	sort.Strings(diff.Agents.Added)
	sort.Strings(diff.Agents.Removed)
	sort.Slice(diff.Agents.Changed, func(i, j int) bool { return diff.Agents.Changed[i].Name < diff.Agents.Changed[j].Name })

	diff.Access = accessChanges(before, after)
	diff.Software = softwareChanges(from, to)
	diff.RequirementsAdded = requirementsAdded(before, after)
	return diff
}

func agentChanges(old, agent packageAgent) []string {
	var changes []string
	if old.ClassName != agent.ClassName {
		changes = append(changes, fmt.Sprintf("class %s → %s", old.ClassName, agent.ClassName))
	}
	describe := func(label, from, to string) {
		if from != to {
			switch {
			case from == "":
				changes = append(changes, fmt.Sprintf("%s %s added", label, to))
			case to == "":
				changes = append(changes, fmt.Sprintf("%s %s removed", label, from))
			default:
				changes = append(changes, fmt.Sprintf("%s %s → %s", label, from, to))
			}
		}
	}
	describe("runtime", string(old.Entry.Runtime), string(agent.Entry.Runtime))
	describe("package", old.Entry.Package, agent.Entry.Package)
	describe("image", old.Entry.Image, agent.Entry.Image)
	describe("executable", old.Entry.Executable, agent.Entry.Executable)
	describe("extra packages", strings.Join(old.Entry.WithDependencies, ", "), strings.Join(agent.Entry.WithDependencies, ", "))
	return changes
}

func accessChanges(before, after map[string]packageAgent) AppAccessChanges {
	collect := func(agents map[string]packageAgent) (map[string]bool, map[string]bool) {
		network, folders := map[string]bool{}, map[string]bool{}
		for _, agent := range agents {
			for _, host := range agent.Entry.Network {
				network[host] = true
			}
			for _, fs := range agent.Entry.Filesystem {
				folders[fs.Path+" ("+fs.Mode+")"] = true
			}
		}
		return network, folders
	}
	oldNetwork, oldFolders := collect(before)
	newNetwork, newFolders := collect(after)
	access := AppAccessChanges{
		NetworkAdded:      setDifference(newNetwork, oldNetwork),
		NetworkRemoved:    setDifference(oldNetwork, newNetwork),
		FilesystemAdded:   setDifference(newFolders, oldFolders),
		FilesystemRemoved: setDifference(oldFolders, newFolders),
	}
	return access
}

func setDifference(a, b map[string]bool) []string {
	out := []string{}
	for key := range a {
		if !b[key] {
			out = append(out, key)
		}
	}
	sort.Strings(out)
	return out
}

func requirementsAdded(before, after map[string]packageAgent) []string {
	collect := func(agents map[string]packageAgent) map[string]string {
		needs := map[string]string{}
		for _, agent := range agents {
			for _, secret := range agent.Entry.Requirements.Secrets {
				needs["secret:"+secret.Key] = firstNonBlank(secret.Label, secret.Key)
			}
			for _, need := range agent.Entry.Requirements.OAuth {
				needs["oauth:"+need.Provider] = firstNonBlank(need.Label, need.Provider)
			}
		}
		return needs
	}
	old, current := collect(before), collect(after)
	out := []string{}
	for key, label := range current {
		if _, ok := old[key]; !ok {
			out = append(out, label)
		}
	}
	sort.Strings(out)
	return out
}

// sbomPackages lists the non-host packages a package's SBOM names, by name.
func sbomPackages(pkg *app.Package) map[string]string {
	packages := map[string]string{}
	bom, err := pkg.ReadSBOM()
	if err != nil || bom == nil {
		return packages
	}
	summary := app.SummarizeSBOM(bom)
	for _, agent := range summary.Agents {
		for _, p := range agent.Packages {
			if !p.FromHost {
				packages[p.Name] = p.Version
			}
		}
	}
	return packages
}

func softwareChanges(from, to *app.Package) AppSoftwareChanges {
	changes := AppSoftwareChanges{Added: []AppSoftwarePackage{}, Removed: []AppSoftwarePackage{}, Changed: []AppSoftwareChange{}, NewVulnerabilities: []app.Vulnerability{}}
	before, after := sbomPackages(from), sbomPackages(to)
	for name, version := range after {
		old, ok := before[name]
		switch {
		case !ok:
			changes.Added = append(changes.Added, AppSoftwarePackage{Name: name, Version: version})
		case old != version:
			changes.Changed = append(changes.Changed, AppSoftwareChange{Name: name, From: old, To: version})
		}
	}
	for name, version := range before {
		if _, ok := after[name]; !ok {
			changes.Removed = append(changes.Removed, AppSoftwarePackage{Name: name, Version: version})
		}
	}
	sort.Slice(changes.Added, func(i, j int) bool { return changes.Added[i].Name < changes.Added[j].Name })
	sort.Slice(changes.Removed, func(i, j int) bool { return changes.Removed[i].Name < changes.Removed[j].Name })
	sort.Slice(changes.Changed, func(i, j int) bool { return changes.Changed[i].Name < changes.Changed[j].Name })
	return changes
}

// newVulnerabilities keeps the advisories for packages the new version adds
// or changes.
func newVulnerabilities(software AppSoftwareChanges, report *app.VulnerabilityReport) []app.Vulnerability {
	out := []app.Vulnerability{}
	if report == nil {
		return out
	}
	touched := map[string]bool{}
	for _, p := range software.Added {
		touched[strings.ToLower(p.Name)] = true
	}
	for _, p := range software.Changed {
		touched[strings.ToLower(p.Name)] = true
	}
	for _, item := range report.Items {
		if touched[strings.ToLower(item.Package)] {
			out = append(out, item)
		}
	}
	return out
}

// appUpgradeInfo describes installing pkg over the organization's highest
// installed version of the app below it, or returns nil when the
// organization has none. access is the new version's agent access, which is
// compared with what was approved for the installed one.
func (s *Server) appUpgradeInfo(pkg *app.Package, orgID string, hostRegistry map[string]registry.AgentRegistryEntry, access []app.AgentAccess) (*AppUpgradeInfo, error) {
	versions, err := listOrgAppVersions(s.store)
	if err != nil {
		return nil, err
	}
	var from *orgAppVersion
	var guildCount int64
	for i := range versions {
		version := versions[i]
		if version.AppID != pkg.Manifest.ID || (orgID != "" && version.OrgID != orgID && version.OrgID != "") {
			continue
		}
		if app.CompareVersions(version.Version, pkg.Manifest.Version) >= 0 {
			continue
		}
		count, err := s.store.CountGuildsForBlueprint(version.BlueprintID)
		if err != nil {
			return nil, err
		}
		guildCount += count
		if from == nil || app.CompareVersions(version.Version, from.Version) > 0 {
			from = &version
		}
	}
	if from == nil {
		return nil, nil
	}
	info := &AppUpgradeInfo{FromVersion: from.Version, GuildCount: guildCount, ReleaseNotes: pkg.Manifest.Listing.ReleaseNotes}
	installed, err := installedPackage(from.AppID, from.Version)
	if err != nil {
		// The files are gone; still say it is an update, and ask again for
		// everything, since what was approved can't be shown.
		info.AppVersionDiff = emptyVersionDiff()
		info.AccessToApprove = nonNil(app.AccessBeyond(approvedAccess(&from.Install, nil, hostRegistry), access))
		return info, nil
	}
	info.AppVersionDiff = diffAppPackages(installed, pkg, hostRegistry)
	info.AccessToApprove = nonNil(app.AccessBeyond(approvedAccess(&from.Install, installed, hostRegistry), access))
	return info, nil
}

// approvedAccess is the agent access approved for an installed version: as
// recorded at install, else (an install recorded before approvals were)
// what its package asks for, which installing it approved.
func approvedAccess(install *store.AppInstall, installed *app.Package, hostRegistry map[string]registry.AgentRegistryEntry) []app.AgentAccess {
	var approved []app.AgentAccess
	// A JSON null is no record, as an empty column is.
	if len(install.ApprovedAccess) > 0 && json.Unmarshal(install.ApprovedAccess, &approved) == nil && approved != nil {
		return approved
	}
	if installed == nil {
		return nil
	}
	return app.AgentAccesses(installed, &app.Host{Registry: hostRegistry}, nil)
}

func nonNil(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}
