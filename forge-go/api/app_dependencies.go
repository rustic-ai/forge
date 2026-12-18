package api

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/guild/store"
)

// App dependencies at install and uninstall (guild-dependencies.md, "At
// install and uninstall"): an app that can't work without another installs
// only beside a version of it in its range, the organization's required
// dependencies never form a cycle, and the last version in a range an
// installed app requires can't be removed.

// installedVersion is one version of an app an organization has, with its
// manifest.
type installedVersion struct {
	appID    string
	version  string
	manifest app.Manifest
}

// orgInstalledVersions lists every app version the organization has: the ones
// it installed and the ones it added from another organization's install.
// Installs recorded before organizations were tracked count for everyone, as
// latestAppVersionForOrg counts them.
func orgInstalledVersions(s store.Store, orgID string) ([]installedVersion, error) {
	versions, err := listOrgAppVersions(s)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []installedVersion
	for _, v := range versions {
		if v.OrgID != orgID && v.OrgID != "" && orgID != "" {
			continue
		}
		key := v.AppID + "\x00" + v.Version
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, installedVersion{appID: v.AppID, version: v.Version, manifest: manifestFromJSONB(v.Install.Manifest)})
	}
	return out, nil
}

// manifestFromJSONB reads a stored manifest; a field it can't read is left
// empty, so an older install counts as requiring nothing.
func manifestFromJSONB(raw store.JSONB) app.Manifest {
	var manifest app.Manifest
	if data, err := json.Marshal(raw); err == nil {
		_ = json.Unmarshal(data, &manifest)
	}
	return manifest
}

// appDisplayName names an app by its listing name among the versions, or by
// its id when none is installed.
func appDisplayName(appID string, versions []installedVersion) string {
	for _, v := range versions {
		if v.appID == appID && strings.TrimSpace(v.manifest.Listing.Name) != "" {
			return v.manifest.Listing.Name
		}
	}
	return appID
}

// rangeInWords says a version range as the person reads it: ">=2.1.0 <3.0.0"
// is "version 2.1 or later, before 3.0" (guild-dependencies.md, "Copy").
func rangeInWords(constraint string) string {
	var lower, upper, exact string
	for _, field := range strings.Fields(constraint) {
		switch {
		case strings.HasPrefix(field, ">="):
			lower = shortVersion(strings.TrimPrefix(field, ">="))
		case strings.HasPrefix(field, ">"):
			lower = "after " + shortVersion(strings.TrimPrefix(field, ">"))
		case strings.HasPrefix(field, "<="):
			upper = "up to " + shortVersion(strings.TrimPrefix(field, "<="))
		case strings.HasPrefix(field, "<"):
			upper = "before " + shortVersion(strings.TrimPrefix(field, "<"))
		default:
			exact = strings.TrimPrefix(field, "=")
		}
	}
	if exact != "" {
		return "version " + exact
	}
	var parts []string
	if strings.HasPrefix(lower, "after ") {
		parts = append(parts, "a version "+lower)
	} else if lower != "" {
		parts = append(parts, "version "+lower+" or later")
	}
	if upper != "" {
		if len(parts) == 0 {
			parts = append(parts, "a version "+upper)
		} else {
			parts = append(parts, upper)
		}
	}
	if len(parts) == 0 {
		return "any version"
	}
	return strings.Join(parts, ", ")
}

// shortVersion drops a trailing ".0" patch number: 2.1.0 reads 2.1.
func shortVersion(v string) string {
	if parts := strings.Split(v, "."); len(parts) == 3 && parts[2] == "0" {
		return parts[0] + "." + parts[1]
	}
	return v
}

// inRange reports whether a version satisfies a dependency's range. A range
// that can't be read matches nothing.
func inRange(constraint, version string) bool {
	ok, err := app.AppVersionSatisfies(constraint, version)
	return err == nil && ok
}

// installDependencyProblem says why an organization can't install the
// manifest's app: a required app it doesn't have in range, or a cycle of
// required dependencies. "" when it can.
func installDependencyProblem(s store.Store, manifest app.Manifest, orgID string) (string, error) {
	versions, err := orgInstalledVersions(s, orgID)
	if err != nil {
		return "", err
	}
	name := firstNonBlank(manifest.Listing.Name, manifest.ID)
	var missing []string
	for _, req := range manifest.Requires.RequiredApps() {
		have := false
		for _, v := range versions {
			if v.appID == req.ID && inRange(req.Version, v.version) {
				have = true
				break
			}
		}
		if !have {
			missing = append(missing, appDisplayName(req.ID, versions)+" "+rangeInWords(req.Version))
		}
	}
	switch {
	case len(missing) == 1:
		return fmt.Sprintf("%s needs %s. Install that first.", name, missing[0]), nil
	case len(missing) > 1:
		return fmt.Sprintf("%s needs %s. Install them first.", name, joinNames(missing)), nil
	}
	if loop := requiredCycle(manifest, versions); len(loop) > 0 {
		return cycleText(manifest, loop, versions), nil
	}
	return "", nil
}

// requiredCycle returns the apps, in order, of a loop of required
// dependencies the manifest's app would close, starting at an app it requires
// and ending at an app that requires it; nil when there is none. The edges are
// the union over every installed version, other versions of the manifest's
// own app replaced by the new one.
func requiredCycle(manifest app.Manifest, versions []installedVersion) []string {
	edges := map[string]map[string]bool{}
	add := func(from string, reqs []app.AppRequirement) {
		for _, req := range reqs {
			if edges[from] == nil {
				edges[from] = map[string]bool{}
			}
			edges[from][req.ID] = true
		}
	}
	for _, v := range versions {
		if v.appID == manifest.ID {
			continue
		}
		add(v.appID, v.manifest.Requires.RequiredApps())
	}
	add(manifest.ID, manifest.Requires.RequiredApps())

	var path []string
	visited := map[string]bool{}
	var walk func(node string) bool
	walk = func(node string) bool {
		if node == manifest.ID {
			return true
		}
		if visited[node] {
			return false
		}
		visited[node] = true
		path = append(path, node)
		for _, next := range sortedDependencyKeys(edges[node]) {
			if walk(next) {
				return true
			}
		}
		path = path[:len(path)-1]
		return false
	}
	for _, first := range sortedDependencyKeys(edges[manifest.ID]) {
		path = nil
		if walk(first) {
			return path
		}
	}
	return nil
}

func sortedDependencyKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// cycleText words a refused cycle: "{App} can't be installed: it needs
// Scholar, which needs Index, which needs {App}."
func cycleText(manifest app.Manifest, loop []string, versions []installedVersion) string {
	name := firstNonBlank(manifest.Listing.Name, manifest.ID)
	if len(loop) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s can't be installed: it needs %s", name, appDisplayName(loop[0], versions))
	for _, next := range loop[1:] {
		fmt.Fprintf(&b, ", which needs %s", appDisplayName(next, versions))
	}
	fmt.Fprintf(&b, ", which needs %s.", name)
	return b.String()
}

// uninstallDependencyProblem says why an organization can't remove a version:
// it is the organization's last version, in the range, of an app an app it
// has installed can't work without. "" when it can.
func uninstallDependencyProblem(s store.Store, appID, appVersion, orgID string) (string, error) {
	versions, err := orgInstalledVersions(s, orgID)
	if err != nil {
		return "", err
	}
	var needing []string
	seen := map[string]bool{}
	for _, dependent := range versions {
		if dependent.appID == appID || seen[dependent.appID] {
			continue
		}
		req, ok := dependent.manifest.Requires.App(appID)
		if !ok || !req.Required || !inRange(req.Version, appVersion) {
			continue
		}
		another := false
		for _, v := range versions {
			if v.appID == appID && v.version != appVersion && inRange(req.Version, v.version) {
				another = true
				break
			}
		}
		if !another {
			seen[dependent.appID] = true
			needing = append(needing, firstNonBlank(dependent.manifest.Listing.Name, dependent.appID))
		}
	}
	switch {
	case len(needing) == 1:
		return fmt.Sprintf("%s %s can't be removed: %s needs it.", appDisplayName(appID, versions), appVersion, needing[0]), nil
	case len(needing) > 1:
		sort.Strings(needing)
		return fmt.Sprintf("%s %s can't be removed: %s need it.", appDisplayName(appID, versions), appVersion, joinNames(needing)), nil
	}
	return "", nil
}

// joinNames joins names as a sentence reads them: "A", "A and B",
// "A, B and C".
func joinNames(names []string) string {
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// versionInWords is a version as the copy says it, with its app: "Scholar
// 1.9" (guild-dependencies.md, "Copy").
func versionInWords(appName, version string) string {
	return appName + " " + shortVersion(version)
}
