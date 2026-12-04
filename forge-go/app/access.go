package app

import "github.com/rustic-ai/forge/forge-go/registry"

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
