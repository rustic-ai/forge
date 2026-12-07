package app

import (
	"fmt"
	"sort"
	"strings"

	"github.com/rustic-ai/forge/forge-go/registry"
)

// AgentAccess is an agent class an app launches, where its definition comes
// from, and what it may reach.
type AgentAccess struct {
	ClassName string `json:"class_name"`
	Source    string `json:"source"` // "app", "host" or "shared"
	Runtime   string `json:"runtime,omitempty"`
	Package   string `json:"package,omitempty"`
	Image     string `json:"image,omitempty"`
	// Executable and Args are what a binary agent runs.
	Executable string   `json:"executable,omitempty"`
	Args       []string `json:"args,omitempty"`
	// WithDependencies are extra packages a uvx agent installs (they can be
	// URLs or paths).
	WithDependencies []string                        `json:"with_dependencies,omitempty"`
	Network          []string                        `json:"network"`
	Filesystem       []registry.FilesystemPermission `json:"filesystem"`
}

// AgentAccesses lists the agent classes pkg's blueprint launches. A class the
// package defines comes from the package ("shared" when the host has an
// identical entry, as Check reports in sharedClasses); any other class comes
// from host, which may be nil when no host configuration is available.
func AgentAccesses(pkg *Package, host *Host, sharedClasses []string) []AgentAccess {
	appEntries := map[string]registry.AgentRegistryEntry{}
	if entries, err := pkg.RegistryEntries(); err == nil {
		for _, entry := range entries {
			appEntries[entry.ClassName] = entry
		}
	}
	shared := map[string]bool{}
	for _, className := range sharedClasses {
		shared[className] = true
	}
	accesses := []AgentAccess{}
	for _, className := range SpecAgentClasses(pkg.Blueprint.Spec) {
		info := AgentAccess{ClassName: className, Network: []string{}, Filesystem: []registry.FilesystemPermission{}}
		entry, fromApp := appEntries[className]
		switch {
		case fromApp && shared[className]:
			info.Source = "shared"
		case fromApp:
			info.Source = "app"
		default:
			info.Source = "host"
			if host != nil {
				entry = host.Registry[className]
			}
		}
		info.Runtime = string(entry.Runtime)
		info.Package = entry.Package
		info.Image = entry.Image
		info.Executable = entry.Executable
		info.Args = entry.Args
		info.WithDependencies = entry.WithDependencies
		if entry.Network != nil {
			info.Network = entry.Network
		}
		if entry.Filesystem != nil {
			info.Filesystem = entry.Filesystem
		}
		accesses = append(accesses, info)
	}
	return accesses
}

// AccessBeyond lists, in words, the access current asks for that approved
// doesn't grant: classes that weren't approved, a class that runs from
// another runtime, package, image or executable, extra packages, network
// hosts and folders. An upgrade asks again for exactly these.
func AccessBeyond(approved, current []AgentAccess) []string {
	byClass := make(map[string]AgentAccess, len(approved))
	for _, access := range approved {
		byClass[access.ClassName] = access
	}
	var out []string
	for _, access := range current {
		old, ok := byClass[access.ClassName]
		if !ok {
			out = append(out, fmt.Sprintf("%s runs as %s", access.ClassName, describeRunner(access)))
			continue
		}
		if describeRunner(old) != describeRunner(access) {
			out = append(out, fmt.Sprintf("%s runs as %s instead of %s", access.ClassName, describeRunner(access), describeRunner(old)))
		}
		for _, dep := range missing(old.WithDependencies, access.WithDependencies) {
			out = append(out, fmt.Sprintf("%s installs %s", access.ClassName, dep))
		}
		for _, host := range missing(old.Network, access.Network) {
			out = append(out, fmt.Sprintf("%s reaches %s", access.ClassName, host))
		}
		for _, folder := range missing(folders(old.Filesystem), folders(access.Filesystem)) {
			out = append(out, fmt.Sprintf("%s uses folder %s", access.ClassName, folder))
		}
	}
	sort.Strings(out)
	return out
}

func describeRunner(access AgentAccess) string {
	switch access.Runtime {
	case string(registry.RuntimeDocker):
		return "docker image " + access.Image
	case string(registry.RuntimeBinary):
		return strings.TrimSpace("executable " + access.Executable + " " + strings.Join(access.Args, " "))
	}
	return strings.TrimSpace(access.Runtime + " " + access.Package)
}

func folders(permissions []registry.FilesystemPermission) []string {
	out := make([]string, 0, len(permissions))
	for _, fs := range permissions {
		out = append(out, fs.Path+" ("+fs.Mode+")")
	}
	return out
}

// missing lists the values of want that have doesn't hold.
func missing(have, want []string) []string {
	held := make(map[string]bool, len(have))
	for _, value := range have {
		held[strings.TrimSpace(value)] = true
	}
	var out []string
	for _, value := range want {
		if value = strings.TrimSpace(value); value != "" && !held[value] {
			out = append(out, value)
		}
	}
	return out
}
