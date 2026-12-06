package registry

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/applayers"

	"github.com/rustic-ai/forge/forge-go/version"

	"github.com/rustic-ai/forge/forge-go/oauth"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"gopkg.in/yaml.v3"
)

type RuntimeType string

const (
	RuntimeUVX    RuntimeType = "uvx"
	RuntimeDocker RuntimeType = "docker"
	RuntimeBinary RuntimeType = "binary"
)

// FilesystemPermission specifies host-to-container bind mounts
type FilesystemPermission struct {
	Path string `yaml:"path" json:"path"`
	Mode string `yaml:"mode" json:"mode"` // e.g., "ro" or "rw"
}

// AgentRegistryEntry represents a single verifiable agent template in the registry
type AgentRegistryEntry struct {
	ID               string                          `yaml:"id"`
	ClassName        string                          `yaml:"class_name"`
	Description      string                          `yaml:"description,omitempty"`
	Runtime          RuntimeType                     `yaml:"runtime"`
	Package          string                          `yaml:"package,omitempty"`           // For uvx base package
	WithDependencies []string                        `yaml:"with_dependencies,omitempty"` // For uvx additional dependencies (e.g., local paths)
	Image            string                          `yaml:"image,omitempty"`             // For docker
	Executable       string                          `yaml:"executable,omitempty"`        // For binary
	Args             []string                        `yaml:"args,omitempty"`              // Additional args
	Requirements     protocol.CredentialRequirements `yaml:"requirements,omitempty"`
	Network          []string                        `yaml:"network,omitempty"`    // Authorized egress hosts/networks
	Filesystem       []FilesystemPermission          `yaml:"filesystem,omitempty"` // Host bind mounts

	// SourceApp is the installed app that added this entry, or empty for the
	// host registry file. It is not part of the YAML.
	SourceApp string `yaml:"-"`
}

// SameDefinition reports whether two entries launch the same agent the same
// way. It ignores SourceApp and runtime injections.
func SameDefinition(a, b AgentRegistryEntry) bool {
	a.SourceApp, b.SourceApp = "", ""
	left, errLeft := yaml.Marshal(a)
	right, errRight := yaml.Marshal(b)
	return errLeft == nil && errRight == nil && bytes.Equal(left, right)
}

// RegistryConfig maps the root yaml structure
type RegistryConfig struct {
	Entries []AgentRegistryEntry `yaml:"entries"`
}

type injection struct {
	className  string
	filesystem *FilesystemPermission
	network    []string
}

// Registry manages the collection of known agent types. The host registry
// file comes first; installed apps (FORGE_HOME/apps) add entries below it.
// It is safe for concurrent use.
type Registry struct {
	mu      sync.RWMutex
	entries map[string]AgentRegistryEntry
	// versions holds every installed app version's own entries, keyed by
	// "<app id>@<version>" and class name, so an agent pinned to a version
	// finds that version's definition even when a newer one is installed.
	versions   map[string]map[string]AgentRegistryEntry
	path       string
	oauthMgr   *oauth.Manager
	injections []injection
	lastMiss   map[string]time.Time
}

// missReloadInterval limits how often a lookup miss rescans installed apps.
const missReloadInterval = time.Second

// ParseEntries strictly parses registry YAML and validates each entry, as Load
// does for the host file. source names the file in errors.
func ParseEntries(data []byte, source string) ([]AgentRegistryEntry, error) {
	var config RegistryConfig
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&config); err != nil && err != io.EOF {
		return nil, fmt.Errorf("failed to parse registry YAML %s: %w", source, err)
	}
	for i := range config.Entries {
		entry := &config.Entries[i]
		if entry.ClassName == "" {
			return nil, fmt.Errorf("invalid registry entry %s in %s: class_name is required", entry.ID, source)
		}
		if entry.Runtime == "" {
			return nil, fmt.Errorf("invalid registry entry %s in %s: runtime is required", entry.ID, source)
		}
		entry.Requirements.Normalize()
		if err := entry.Requirements.Validate(); err != nil {
			return nil, fmt.Errorf("invalid registry entry %s in %s requirements: %w", entry.ID, source, err)
		}
	}
	return config.Entries, nil
}

// Load reads and strictly parses an agent registry YAML file and validates
// credential declarations. When oauthMgr is non-nil, every OAuth provider and
// requested scope must also exist in the configured provider catalog.
// Entries from installed apps are added after the host file's.
func Load(path string, oauthMgr *oauth.Manager) (*Registry, error) {
	if path == "" {
		path = os.Getenv("FORGE_AGENT_REGISTRY")
		if path == "" {
			path = "conf/forge-agent-registry.yaml" // Default fallback
		}
	}
	r := &Registry{path: path, oauthMgr: oauthMgr, lastMiss: map[string]time.Time{}}
	entries, versions, err := r.build()
	if err != nil {
		return nil, err
	}
	r.entries, r.versions = entries, versions
	return r, nil
}

// build reads the host file and the installed app layers into a new map,
// and each installed app version's own entries.
func (r *Registry) build() (map[string]AgentRegistryEntry, map[string]map[string]AgentRegistryEntry, error) {
	data, err := os.ReadFile(r.path)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read registry file %s: %w", r.path, err)
	}
	hostEntries, err := ParseEntries(data, r.path)
	if err != nil {
		return nil, nil, err
	}
	entries := make(map[string]AgentRegistryEntry, len(hostEntries))
	for _, entry := range hostEntries {
		entries[entry.ClassName] = entry
	}
	if err := validateOAuth(entries, r.oauthMgr); err != nil {
		return nil, nil, err
	}
	versions := map[string]map[string]AgentRegistryEntry{}

	// App layers never replace an entry. A conflicting one is skipped with a
	// warning, so one bad install can't stop Forge from starting; installs
	// refuse conflicts before they reach disk.
	for _, file := range applayers.Files(applayers.RegistryFile) {
		appID := file.Layer.AppID + "@" + file.Layer.Version
		data, err := os.ReadFile(file.Path)
		if err != nil {
			slog.Warn("skipping app registry layer", "app", appID, "error", err)
			continue
		}
		appEntries, err := ParseEntries(data, file.Path)
		if err == nil {
			appMap := map[string]AgentRegistryEntry{}
			for _, entry := range appEntries {
				appMap[entry.ClassName] = entry
			}
			err = validateOAuth(appMap, r.oauthMgr)
		}
		if err != nil {
			slog.Warn("skipping app registry layer", "app", appID, "error", err)
			continue
		}
		own := make(map[string]AgentRegistryEntry, len(appEntries))
		for _, entry := range appEntries {
			entry.SourceApp = appID
			own[entry.ClassName] = entry
		}
		versions[appID] = own
		for _, entry := range appEntries {
			if existing, ok := entries[entry.ClassName]; ok {
				if !SameDefinition(existing, entry) {
					slog.Warn("app registry entry conflicts with an existing entry; keeping the existing one",
						"app", appID, "class_name", entry.ClassName, "existing_source", sourceLabel(existing))
				}
				continue
			}
			entry.SourceApp = appID
			entries[entry.ClassName] = entry
		}
	}

	for _, inj := range r.injections {
		applyInjection(entries, inj)
		for _, own := range versions {
			applyInjection(own, inj)
		}
	}
	return entries, versions, nil
}

func sourceLabel(entry AgentRegistryEntry) string {
	if entry.SourceApp == "" {
		return "host registry"
	}
	return entry.SourceApp
}

// Reload rebuilds the registry from the host file and the installed apps,
// keeping runtime filesystem and network injections. On error the current
// entries stay in place.
func (r *Registry) Reload() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	entries, versions, err := r.build()
	if err != nil {
		return err
	}
	r.entries, r.versions = entries, versions
	return nil
}

// Lookup finds an agent registry entry by its fully qualified class name. A
// miss rescans the installed apps (at most once a second per class), so an app
// installed by another process is found without a restart.
func (r *Registry) Lookup(className string) (*AgentRegistryEntry, error) {
	return r.LookupFor(className, nil)
}

// LookupAgent finds the registry entry for an agent spec: its class, as the
// installed app version the agent belongs to defines it.
func (r *Registry) LookupAgent(spec *protocol.AgentSpec) (*AgentRegistryEntry, error) {
	return r.LookupFor(spec.ClassName, spec.App())
}

// LookupFor finds an agent class as the given installed app version sees it:
// the host registry first, then that version's own entries, then entries
// other apps add. Other versions of the same app are never used, so a guild
// pinned to a version keeps that version's definition when a newer one is
// installed. With app nil it is Lookup.
func (r *Registry) LookupFor(className string, app *protocol.AppRef) (*AgentRegistryEntry, error) {
	r.mu.RLock()
	entry, exists := r.find(className, app)
	r.mu.RUnlock()
	if exists {
		return &entry, nil
	}

	missKey := className
	if app != nil {
		missKey = className + "\x00" + app.ID + "@" + app.Version
	}
	r.mu.Lock()
	if entry, exists = r.find(className, app); !exists && r.path != "" && time.Since(r.lastMiss[missKey]) >= missReloadInterval {
		if r.lastMiss == nil {
			r.lastMiss = map[string]time.Time{}
		}
		r.lastMiss[missKey] = time.Now()
		if entries, versions, err := r.build(); err == nil {
			r.entries, r.versions = entries, versions
			entry, exists = r.find(className, app)
		}
	}
	r.mu.Unlock()
	if !exists {
		if app != nil {
			return nil, fmt.Errorf("agent class not found in registry for %s@%s: %s", app.ID, app.Version, className)
		}
		return nil, fmt.Errorf("agent class not found in registry: %s", className)
	}
	return &entry, nil
}

// find resolves a class for an app version. The caller holds r.mu.
func (r *Registry) find(className string, app *protocol.AppRef) (AgentRegistryEntry, bool) {
	entry, exists := r.entries[className]
	if app == nil || app.ID == "" {
		return entry, exists
	}
	if exists && entry.SourceApp == "" {
		return entry, true
	}
	if own, ok := r.versions[app.ID+"@"+app.Version][className]; ok {
		return own, true
	}
	if exists && !strings.HasPrefix(entry.SourceApp, app.ID+"@") {
		return entry, true
	}
	// The merged view picked another version of this app; another app may
	// still define the class.
	for key, own := range r.versions {
		if strings.HasPrefix(key, app.ID+"@") {
			continue
		}
		if candidate, ok := own[className]; ok {
			return candidate, true
		}
	}
	return AgentRegistryEntry{}, false
}

// Entries returns a copy of every entry, keyed by class name.
func (r *Registry) Entries() map[string]AgentRegistryEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]AgentRegistryEntry, len(r.entries))
	for k, v := range r.entries {
		out[k] = v
	}
	return out
}

func applyInjection(entries map[string]AgentRegistryEntry, inj injection) bool {
	entry, exists := entries[inj.className]
	if !exists {
		return false
	}
	if inj.filesystem != nil {
		entry.Filesystem = append(entry.Filesystem, *inj.filesystem)
	}
	if len(inj.network) > 0 {
		entry.Network = append(entry.Network, inj.network...)
	}
	entries[inj.className] = entry
	return true
}

// InjectFilesystem adds a host bind mount to the specified agent class dynamically
func (r *Registry) InjectFilesystem(className string, fs FilesystemPermission) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.inject(injection{className: className, filesystem: &fs})
}

// inject applies an injection to the merged entries and every app version's
// own entries. The caller holds r.mu.
func (r *Registry) inject(inj injection) error {
	found := applyInjection(r.entries, inj)
	for _, own := range r.versions {
		if applyInjection(own, inj) {
			found = true
		}
	}
	// Kept even when no entry has the class yet: an app installed later gets
	// it when the registry is rebuilt.
	r.injections = append(r.injections, inj)
	if !found {
		return fmt.Errorf("class not found: %s", inj.className)
	}
	return nil
}

// InjectNetwork appends authorized egress hosts/networks to the specified agent class dynamically
func (r *Registry) InjectNetwork(className string, networks []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.inject(injection{className: className, network: append([]string{}, networks...)})
}

// ClassNames returns all registered class names.
func (r *Registry) ClassNames() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	classNames := make([]string, 0, len(r.entries))
	for className := range r.entries {
		classNames = append(classNames, className)
	}
	return classNames
}

// ValidateOAuth checks every registry OAuth declaration against the configured
// provider catalog. Invalid declarations fail the complete registry load.
func (r *Registry) ValidateOAuth(oauthMgr *oauth.Manager) error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return validateOAuth(r.entries, oauthMgr)
}

func validateOAuth(entries map[string]AgentRegistryEntry, oauthMgr *oauth.Manager) error {
	if oauthMgr == nil {
		return nil
	}
	for className, entry := range entries {
		for _, need := range entry.Requirements.OAuth {
			if err := oauthMgr.ActivateProviderRequirements(need.Provider, need.Scopes); err != nil {
				return fmt.Errorf("registry agent %q (class %s) OAuth requirements: %w", entry.ID, className, err)
			}
		}
	}
	return nil
}

// ResolveCommand generates the OS exec slice strings required to launch the given agent entry.
//
// extraDeps holds additional Python packages requested by the agent's spec
// (AgentSpec.ForgeExtraDeps). They are installed only into this agent's uvx environment,
// unlike the guild-wide FORGE_EXTRA_DEPS environment variable, and use the same value
// format: each element may itself be a comma-separated list.
func ResolveCommand(entry *AgentRegistryEntry, extraDeps []string) []string {
	var cmd []string

	switch entry.Runtime {
	case RuntimeUVX:
		cmd = append(cmd, ResolveUVXCommand())
		if py := UVPython(); py != "" {
			cmd = append(cmd, "--python", py)
		}
		forgePkg := forgePythonPackage()
		cmd = append(cmd, "--with", forgePkg)

		for _, dep := range entry.WithDependencies {
			cmd = append(cmd, "--with", dep)
		}
		if envDeps := os.Getenv("FORGE_EXTRA_DEPS"); envDeps != "" {
			cmd = appendWithDeps(cmd, envDeps)
		}
		for _, dep := range extraDeps {
			cmd = appendWithDeps(cmd, dep)
		}
		if entry.Package != "" {
			for _, pkg := range strings.Split(entry.Package, ",") {
				cmd = append(cmd, "--with", strings.TrimSpace(pkg))
			}
		}
		cmd = append(cmd, "python", "-m", "rustic_ai.forge.agent_runner")

	case RuntimeDocker:
		cmd = append(cmd, "docker", "run", "--rm", entry.Image)

	case RuntimeBinary:
		if entry.Executable != "" {
			cmd = append(cmd, entry.Executable)
		}
		if len(entry.Args) > 0 {
			cmd = append(cmd, entry.Args...)
		}

	default:
		cmd = append(cmd, ResolveUVXCommand())
		if py := UVPython(); py != "" {
			cmd = append(cmd, "--python", py)
		}
		cmd = append(cmd, "python", "-m", "rustic_ai.forge.agent_runner")
	}

	return cmd
}

// DependencyRequirements returns the Python packages represented by the
// existing uvx command contract without changing that launch contract.
func DependencyRequirements(entry *AgentRegistryEntry, extraDeps []string) []string {
	requirements := PlatformRequirements()
	requirements = append(requirements, entry.WithDependencies...)
	if envDeps := os.Getenv("FORGE_EXTRA_DEPS"); envDeps != "" {
		requirements = appendDependencyValues(requirements, envDeps)
	}
	return appendAgentRequirements(requirements, entry, extraDeps)
}

// AddHostExtraDeps adds packages to this host's FORGE_EXTRA_DEPS, which every
// agent environment it prepares or launches includes. A package already
// listed is not added again.
func AddHostExtraDeps(packages ...string) {
	current := os.Getenv("FORGE_EXTRA_DEPS")
	listed := map[string]bool{}
	for _, dep := range strings.Split(current, ",") {
		if dep = strings.TrimSpace(dep); dep != "" {
			listed[dep] = true
		}
	}
	for _, pkg := range packages {
		if pkg = strings.TrimSpace(pkg); pkg == "" || listed[pkg] {
			continue
		}
		listed[pkg] = true
		if strings.TrimSpace(current) == "" {
			current = pkg
		} else {
			current += "," + pkg
		}
	}
	_ = os.Setenv("FORGE_EXTRA_DEPS", current)
}

// PlatformRequirements lists the Python packages the host provides to every
// agent: the Forge runner and rustic-ai core.
func PlatformRequirements() []string {
	return []string{forgePythonPackage(), "rusticai-core"}
}

// AgentRequirements lists what an agent's environment needs from its own
// definition: the platform packages, the registry entry's packages and the
// spec's extra dependencies. Unlike DependencyRequirements it leaves out the
// host's FORGE_EXTRA_DEPS, so it describes the agent, not this host.
func AgentRequirements(entry *AgentRegistryEntry, extraDeps []string) []string {
	requirements := PlatformRequirements()
	requirements = append(requirements, entry.WithDependencies...)
	return appendAgentRequirements(requirements, entry, extraDeps)
}

func appendAgentRequirements(requirements []string, entry *AgentRegistryEntry, extraDeps []string) []string {
	for _, dependency := range extraDeps {
		requirements = appendDependencyValues(requirements, dependency)
	}
	for _, pkg := range strings.Split(entry.Package, ",") {
		if pkg = strings.TrimSpace(pkg); pkg != "" {
			requirements = append(requirements, pkg)
		}
	}
	return requirements
}

func forgePythonPackage() string {
	if configured := strings.TrimSpace(os.Getenv("FORGE_PYTHON_PKG")); configured != "" {
		return configured
	}
	return "rusticai-forge==" + version.Version
}

func appendDependencyValues(requirements []string, value string) []string {
	for _, dependency := range strings.Split(value, ",") {
		if dependency = strings.TrimSpace(dependency); dependency != "" {
			requirements = append(requirements, dependency)
		}
	}
	return requirements
}

// appendWithDeps appends a `--with <dep>` pair for every non-empty, whitespace-trimmed
// entry in a comma-separated dependency list.
func appendWithDeps(cmd []string, deps string) []string {
	for _, dep := range strings.Split(deps, ",") {
		if dep = strings.TrimSpace(dep); dep != "" {
			cmd = append(cmd, "--with", dep)
		}
	}
	return cmd
}

// DefaultUVPython is the interpreter request used when FORGE_UV_PYTHON is not
// set. rusticai-forge and rusticai-core support Python 3.13 only; without a
// pin uv picks the newest Python it can download, and agents then fail to
// install (google-re2, a rusticai-core dependency, has no wheels for 3.15).
const DefaultUVPython = "3.13"

// UVPython returns the interpreter request used to pin uv/uvx when spawning
// Python agents (passed as `uvx --python <value> …`). The value is a uv Python
// request: a bare version like "3.13", a constraint like ">=3.13,<3.14", or an
// absolute interpreter path. It is sourced from FORGE_UV_PYTHON, which the
// server/client/CLI set from their --uv-python flags, and defaults to
// DefaultUVPython.
func UVPython() string {
	if py := strings.TrimSpace(os.Getenv("FORGE_UV_PYTHON")); py != "" {
		return py
	}
	return DefaultUVPython
}
