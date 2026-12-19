package registry

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/applayers"
	"github.com/rustic-ai/forge/forge-go/forgepath"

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
	// Needs are the dependencies the class needs to start, with the type and
	// every scope it uses each at. forge app pack writes them from the class.
	Needs []Need `yaml:"needs,omitempty"`
	// Effects are what the class does outside the chat window
	// (effect-consent.md): read from its rustic_effects at pack. An override
	// never changes them (EffectsFor).
	Effects []Effect `yaml:"effects,omitempty"`

	// SourceApp is the installed app that added this entry, or empty for the
	// host registry file. It is not part of the YAML.
	SourceApp string `yaml:"-"`
	// Override says which override supplied the entry: "app" (for one
	// installed app), "global", or empty when none did. Not part of the YAML.
	Override string `yaml:"-"`
	// LockDropped is set when an override changes the packages of a class
	// the app version defines itself: the app's lock no longer describes it,
	// so the agent is resolved from the override instead. Not part of the YAML.
	LockDropped bool `yaml:"-"`
}

// RegistryConfig maps the root yaml structure
type RegistryConfig struct {
	Entries []AgentRegistryEntry `yaml:"entries"`
}

// hostConfig is the host registry file: the platform's entries and the
// effects of known app-packaged classes (class_effects), which an app's
// package can't carry.
type hostConfig struct {
	Entries []AgentRegistryEntry `yaml:"entries"`
	// ClassEffects lists, by class, the effects of app-packaged classes whose
	// installed packages predate rustic_effects (effect-consent.md, "Installed
	// packages that predate rustic_effects"). An app's entry for the class
	// that carries no effects gets these.
	ClassEffects map[string][]Effect `yaml:"class_effects,omitempty"`
}

type injection struct {
	className  string
	filesystem *FilesystemPermission
	network    []string
}

// Registry manages the collection of known agent types. A class resolves to
// the first of: a platform entry from the host registry file; Studio's
// override for the agent's installed app, set by the organization whose chat
// runs it (AppRef.Org); Studio's global override; the
// agent's installed app version's own entry. An app never borrows another
// app's entry. It is safe for concurrent use.
type Registry struct {
	mu sync.RWMutex
	// host holds the host registry file's entries, which are platform
	// classes only.
	host map[string]AgentRegistryEntry
	// versions holds every installed app version's own entries, keyed by
	// "<app id>@<version>" and class name, so an agent pinned to a version
	// finds that version's definition even when a newer one is installed.
	versions map[string]map[string]AgentRegistryEntry
	// global and apps hold Studio's overrides: for every app, and per
	// organization and app (appOverrideKey).
	global map[string]AgentRegistryEntry
	apps   map[string]map[string]AgentRegistryEntry
	// classEffects is the host file's class_effects.
	classEffects map[string][]Effect
	path         string
	oauthMgr     *oauth.Manager
	injections   []injection
	lastMiss     map[string]time.Time
	// files are the host and overrides files as last built from; a lookup
	// rebuilds when either changed (checked at most once per
	// staleCheckInterval), so an override saved by another process takes
	// effect without a restart.
	files     filesStamp
	checkMu   sync.Mutex
	lastCheck time.Time
}

// missReloadInterval limits how often a lookup miss rescans installed apps.
const missReloadInterval = time.Second

// staleCheckInterval limits how often a lookup checks whether the host or
// overrides file changed.
const staleCheckInterval = time.Second

// filesStamp identifies the versions of the files a registry was built from.
type filesStamp struct {
	host, overrides string
}

func fileStamp(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d:%d", info.ModTime().UnixNano(), info.Size())
}

func (r *Registry) currentFiles() filesStamp {
	return filesStamp{host: fileStamp(r.path), overrides: fileStamp(OverridesPath())}
}

// DefaultPath is the host registry file Load reads when given no path:
// FORGE_AGENT_REGISTRY, else conf/forge-agent-registry.yaml.
func DefaultPath() string {
	if path := os.Getenv("FORGE_AGENT_REGISTRY"); path != "" {
		return path
	}
	return "conf/forge-agent-registry.yaml"
}

var shared struct {
	sync.Mutex
	key string
	reg *Registry
}

// Shared returns the registry at DefaultPath, loaded once per host file,
// overrides file and apps folder, and kept current: a lookup miss rescans
// installed apps, and a change to the host or overrides file rebuilds it.
// Use it instead of Load where a request only reads the registry.
func Shared() (*Registry, error) {
	key := DefaultPath() + "\x00" + OverridesPath() + "\x00" + applayers.Root()
	shared.Lock()
	defer shared.Unlock()
	if shared.reg != nil && shared.key == key {
		return shared.reg, nil
	}
	reg, err := Load("", nil)
	if err != nil {
		return nil, err
	}
	shared.key, shared.reg = key, reg
	return reg, nil
}

// ReloadShared rebuilds the shared registry, if one was loaded, so a change
// Forge just made (an installed app, a saved override) is seen at once.
func ReloadShared() {
	shared.Lock()
	reg := shared.reg
	shared.Unlock()
	if reg == nil {
		return
	}
	if err := reg.Reload(); err != nil {
		slog.Warn("reload agent registry", "error", err)
	}
}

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
		if err := validateEntry(&config.Entries[i], source); err != nil {
			return nil, err
		}
	}
	return config.Entries, nil
}

func validateEntry(entry *AgentRegistryEntry, source string) error {
	if entry.ClassName == "" {
		return fmt.Errorf("invalid registry entry %s in %s: class_name is required", entry.ID, source)
	}
	if entry.Runtime == "" {
		return fmt.Errorf("invalid registry entry %s in %s: runtime is required", entry.ID, source)
	}
	entry.Requirements.Normalize()
	if err := entry.Requirements.Validate(); err != nil {
		return fmt.Errorf("invalid registry entry %s in %s requirements: %w", entry.ID, source, err)
	}
	for _, need := range entry.Needs {
		if err := need.Validate(); err != nil {
			return fmt.Errorf("invalid registry entry %s in %s: %w", entry.ID, source, err)
		}
	}
	if problems := ValidateEffects(entry.Effects); len(problems) > 0 {
		return fmt.Errorf("invalid registry entry %s in %s: %s", entry.ID, source, strings.Join(problems, "; "))
	}
	return nil
}

// ParseHostFile strictly parses the host registry file: its entries, each
// validated, and its class_effects.
func ParseHostFile(data []byte, source string) ([]AgentRegistryEntry, map[string][]Effect, error) {
	var config hostConfig
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&config); err != nil && err != io.EOF {
		return nil, nil, fmt.Errorf("failed to parse registry YAML %s: %w", source, err)
	}
	for i := range config.Entries {
		if err := validateEntry(&config.Entries[i], source); err != nil {
			return nil, nil, err
		}
	}
	for className, effects := range config.ClassEffects {
		if problems := ValidateEffects(effects); len(problems) > 0 {
			return nil, nil, fmt.Errorf("invalid class_effects for %s in %s: %s", className, source, strings.Join(problems, "; "))
		}
	}
	return config.Entries, config.ClassEffects, nil
}

// OverridesEnv names the file holding Studio's agent overrides; the default
// is FORGE_HOME/agent-overrides.yaml. Forge writes it from its database.
const OverridesEnv = "FORGE_AGENT_OVERRIDES"

// OverridesPath is where Studio's agent overrides are kept on disk.
func OverridesPath() string {
	if path := strings.TrimSpace(os.Getenv(OverridesEnv)); path != "" {
		return path
	}
	return forgepath.Resolve("agent-overrides.yaml")
}

// Overrides are Studio's agent overrides: each replaces a whole entry, for
// every app (Global) or for one organization's installed app (Orgs, by
// organization id, then app id). An organization's override applies only to
// its own chats, never to another organization's chats of the same app.
type Overrides struct {
	Global []AgentRegistryEntry                       `yaml:"global,omitempty"`
	Orgs   map[string]map[string][]AgentRegistryEntry `yaml:"orgs,omitempty"`
}

// appOverrideKey keys an organization's overrides for one app.
func appOverrideKey(orgID, appID string) string {
	return orgID + "\x00" + appID
}

// ReadOverrides reads an overrides file. A missing file has none.
func ReadOverrides(path string) (Overrides, error) {
	var overrides Overrides
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return overrides, nil
		}
		return overrides, err
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&overrides); err != nil && err != io.EOF {
		return overrides, fmt.Errorf("parse agent overrides %s: %w", path, err)
	}
	check := func(entries []AgentRegistryEntry) error {
		for i := range entries {
			if err := validateEntry(&entries[i], path); err != nil {
				return err
			}
			if IsPlatformClass(entries[i].ClassName) {
				return fmt.Errorf("agent overrides %s: %s is a platform class", path, entries[i].ClassName)
			}
		}
		return nil
	}
	if err := check(overrides.Global); err != nil {
		return overrides, err
	}
	for _, apps := range overrides.Orgs {
		for _, entries := range apps {
			if err := check(entries); err != nil {
				return overrides, err
			}
		}
	}
	return overrides, nil
}

// WriteOverrides writes an overrides file atomically.
func WriteOverrides(path string, overrides Overrides) error {
	data, err := yaml.Marshal(overrides)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".agent-overrides-*.yaml")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	return os.Rename(name, path)
}

// Load reads and strictly parses an agent registry YAML file and validates
// credential declarations. When oauthMgr is non-nil, every OAuth provider and
// requested scope must also exist in the configured provider catalog.
// Installed apps' own entries and Studio's overrides are read with it.
func Load(path string, oauthMgr *oauth.Manager) (*Registry, error) {
	if path == "" {
		path = DefaultPath()
	}
	r := &Registry{path: path, oauthMgr: oauthMgr, lastMiss: map[string]time.Time{}, lastCheck: time.Now()}
	r.files = r.currentFiles()
	built, err := r.build()
	if err != nil {
		return nil, err
	}
	r.set(built)
	return r, nil
}

type builtRegistry struct {
	host         map[string]AgentRegistryEntry
	versions     map[string]map[string]AgentRegistryEntry
	global       map[string]AgentRegistryEntry
	apps         map[string]map[string]AgentRegistryEntry
	classEffects map[string][]Effect
}

func (r *Registry) set(b builtRegistry) {
	r.host, r.versions, r.global, r.apps, r.classEffects = b.host, b.versions, b.global, b.apps, b.classEffects
}

// build reads the host file, the installed app layers and the overrides.
func (r *Registry) build() (builtRegistry, error) {
	data, err := os.ReadFile(r.path)
	if err != nil {
		return builtRegistry{}, fmt.Errorf("failed to read registry file %s: %w", r.path, err)
	}
	hostEntries, classEffects, err := ParseHostFile(data, r.path)
	if err != nil {
		return builtRegistry{}, err
	}
	b := builtRegistry{
		classEffects: classEffects,
		host:         make(map[string]AgentRegistryEntry, len(hostEntries)),
		versions:     map[string]map[string]AgentRegistryEntry{},
		global:       map[string]AgentRegistryEntry{},
		apps:         map[string]map[string]AgentRegistryEntry{},
	}
	if err := checkHostEntries(hostEntries, r.path); err != nil {
		return builtRegistry{}, err
	}
	for _, entry := range hostEntries {
		if _, exists := b.host[entry.ClassName]; !exists {
			b.host[entry.ClassName] = entry
		}
	}
	// A platform agent whose OAuth the host file refuses no longer stops
	// Forge (oauth-providers.md §4): its launches are refused at preflight.
	if err := validateOAuth(b.host, r.oauthMgr); err != nil {
		slog.Warn("a platform agent's OAuth requirements name a scope its provider doesn't allow; its launches are refused", "error", err)
	}

	// A broken app layer or overrides file is skipped with a warning, so it
	// can't stop Forge from starting.
	for _, file := range applayers.Files(applayers.RegistryFile) {
		appID := file.Layer.AppID + "@" + file.Layer.Version
		data, err := os.ReadFile(file.Path)
		if err != nil {
			slog.Warn("skipping app registry layer", "app", appID, "error", err)
			continue
		}
		appEntries, err := ParseEntries(data, file.Path)
		own := make(map[string]AgentRegistryEntry, len(appEntries))
		if err == nil {
			for _, entry := range appEntries {
				if IsPlatformClass(entry.ClassName) {
					err = fmt.Errorf("%s defines platform class %s", file.Path, entry.ClassName)
					break
				}
				entry.SourceApp = appID
				own[entry.ClassName] = entry
			}
		}
		if err == nil {
			err = validateOAuth(own, r.oauthMgr)
		}
		if err != nil {
			slog.Warn("skipping app registry layer", "app", appID, "error", err)
			continue
		}
		b.versions[appID] = own
	}

	r.readOverrides(&b)

	for _, inj := range r.injections {
		applyInjection(b.host, inj)
		applyInjection(b.global, inj)
		for _, own := range b.versions {
			applyInjection(own, inj)
		}
		for _, own := range b.apps {
			applyInjection(own, inj)
		}
	}
	return b, nil
}

// checkHostEntries refuses a host registry entry for a class outside the
// platform: the host file holds platform entries only. App agents come from
// their packages, and Studio changes how one runs with an override.
func checkHostEntries(entries []AgentRegistryEntry, path string) error {
	var outside []string
	for _, entry := range entries {
		if !IsPlatformClass(entry.ClassName) {
			outside = append(outside, entry.ClassName)
		}
	}
	if len(outside) == 0 {
		return nil
	}
	return fmt.Errorf("registry file %s holds platform entries only (classes under %s), but lists %s; "+
		"an app package defines its own agents, and an agent override (%s) changes how one runs",
		path, strings.Join(platformClassPrefixes, " or "), strings.Join(outside, ", "), OverridesPath())
}

// readOverrides adds Studio's overrides to b. An overrides file that can't be
// read, or a set of overrides whose OAuth isn't configured, is skipped with a
// warning, so it can't stop Forge from starting.
func (r *Registry) readOverrides(b *builtRegistry) {
	overrides, err := ReadOverrides(OverridesPath())
	if err != nil {
		slog.Warn("skipping agent overrides", "error", err)
		return
	}
	global := overrideEntries(overrides.Global, "global")
	if err := validateOAuth(global, r.oauthMgr); err != nil {
		slog.Warn("skipping global agent overrides", "error", err)
	} else {
		b.global = global
	}
	for orgID, apps := range overrides.Orgs {
		for appID, entries := range apps {
			own := overrideEntries(entries, "app")
			if err := validateOAuth(own, r.oauthMgr); err != nil {
				slog.Warn("skipping agent overrides for app", "org", orgID, "app", appID, "error", err)
				continue
			}
			b.apps[appOverrideKey(orgID, appID)] = own
		}
	}
}

func overrideEntries(entries []AgentRegistryEntry, kind string) map[string]AgentRegistryEntry {
	out := make(map[string]AgentRegistryEntry, len(entries))
	for _, entry := range entries {
		entry.Override = kind
		out[entry.ClassName] = entry
	}
	return out
}

// Reload rebuilds the registry from the host file, the installed apps and
// the overrides, keeping runtime filesystem and network injections. On error
// the current entries stay in place.
func (r *Registry) Reload() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	files := r.currentFiles()
	built, err := r.build()
	if err != nil {
		return err
	}
	r.set(built)
	r.files = files
	r.lastMiss = map[string]time.Time{}
	return nil
}

// Lookup finds an agent registry entry by its fully qualified class name,
// for an agent of no installed app: a platform entry or a global override.
func (r *Registry) Lookup(className string) (*AgentRegistryEntry, error) {
	return r.LookupFor(className, nil)
}

// ErrAppNotInstalled is a lookup for an app version this machine has no copy of: its files aren't
// in the apps folder (FORGE_APPS_DIR), as on a standalone node that doesn't share the server's.
var ErrAppNotInstalled = errors.New("app version not installed on this machine")

// ErrAgentClassNotFound is a lookup miss: no installed app version, override or
// host entry defines the agent class. AppNotInstalledError matches it too.
var ErrAgentClassNotFound = errors.New("agent class not found in registry")

// AppNotInstalledError is ErrAppNotInstalled for one app version. Its text is the lookup miss's.
type AppNotInstalledError struct {
	App, Version, Class string
}

func (e *AppNotInstalledError) Error() string {
	return fmt.Sprintf("agent class not found in registry for %s@%s: %s", e.App, e.Version, e.Class)
}

func (e *AppNotInstalledError) Is(target error) bool {
	return target == ErrAppNotInstalled || target == ErrAgentClassNotFound
}

// LookupAgent finds the registry entry for an agent spec: its class, as the
// installed app version the agent belongs to sees it.
func (r *Registry) LookupAgent(spec *protocol.AgentSpec) (*AgentRegistryEntry, error) {
	return r.LookupFor(spec.ClassName, spec.App())
}

// LookupFor finds an agent class as the given installed app version sees it,
// in the order the Registry documents. app.Org is the organization whose
// chat runs the agent: only its overrides for the app apply, and with none
// only global ones do. Other versions of the same app and
// other apps are never used, so a guild pinned to a version keeps that
// version's definition when a newer one is installed. A miss rescans the
// installed apps (at most once a second per class and version), so an app
// installed by another process is found without a restart.
func (r *Registry) LookupFor(className string, app *protocol.AppRef) (*AgentRegistryEntry, error) {
	r.reloadIfStale()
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
		if built, err := r.build(); err == nil {
			r.set(built)
			entry, exists = r.find(className, app)
		}
	}
	r.mu.Unlock()
	if !exists {
		if app != nil && app.ID != "" {
			r.mu.RLock()
			_, installed := r.versions[app.ID+"@"+app.Version]
			r.mu.RUnlock()
			if !installed {
				return nil, &AppNotInstalledError{App: app.ID, Version: app.Version, Class: className}
			}
			return nil, fmt.Errorf("%w for %s@%s: %s", ErrAgentClassNotFound, app.ID, app.Version, className)
		}
		return nil, fmt.Errorf("%w: %s", ErrAgentClassNotFound, className)
	}
	return &entry, nil
}

// reloadIfStale rebuilds the registry when its host or overrides file
// changed since it was built. A failed rebuild keeps the current entries.
func (r *Registry) reloadIfStale() {
	if r.path == "" {
		return
	}
	r.checkMu.Lock()
	if time.Since(r.lastCheck) < staleCheckInterval {
		r.checkMu.Unlock()
		return
	}
	r.lastCheck = time.Now()
	r.checkMu.Unlock()

	current := r.currentFiles()
	r.mu.RLock()
	changed := current != r.files
	r.mu.RUnlock()
	if !changed {
		return
	}
	if err := r.Reload(); err != nil {
		slog.Warn("agent registry changed but could not be reloaded; keeping the current entries", "error", err)
	}
}

// find resolves a class for an app version. The caller holds r.mu.
func (r *Registry) find(className string, app *protocol.AppRef) (AgentRegistryEntry, bool) {
	if entry, ok := r.host[className]; ok && IsPlatformClass(className) {
		return entry, true
	}
	var own AgentRegistryEntry
	hasOwn := false
	if app != nil && app.ID != "" {
		own, hasOwn = r.versions[app.ID+"@"+app.Version][className]
	}
	override, overridden := AgentRegistryEntry{}, false
	if app != nil && app.ID != "" && app.Org != "" {
		// Only the organization whose chat runs the agent: an app shared
		// with other organizations runs their overrides in their chats.
		override, overridden = r.apps[appOverrideKey(app.Org, app.ID)][className]
	}
	if !overridden {
		override, overridden = r.global[className]
	}
	if overridden {
		if hasOwn && !samePackages(own, override) {
			override.LockDropped = true
		}
		if hasOwn && len(override.Needs) == 0 {
			// An override changes how a class runs, not what it needs.
			override.Needs = own.Needs
		}
		return override, true
	}
	return own, hasOwn
}

// samePackages reports whether two entries install the same Python packages.
func samePackages(a, b AgentRegistryEntry) bool {
	if a.Runtime != b.Runtime || strings.TrimSpace(a.Package) != strings.TrimSpace(b.Package) {
		return false
	}
	if len(a.WithDependencies) != len(b.WithDependencies) {
		return false
	}
	for i := range a.WithDependencies {
		if strings.TrimSpace(a.WithDependencies[i]) != strings.TrimSpace(b.WithDependencies[i]) {
			return false
		}
	}
	return true
}

// AppEntries returns a copy of an installed app version's own entries, keyed
// by class name, or nil when the version isn't installed.
func (r *Registry) AppEntries(app protocol.AppRef) map[string]AgentRegistryEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	own, ok := r.versions[app.ID+"@"+app.Version]
	if !ok {
		return nil
	}
	out := make(map[string]AgentRegistryEntry, len(own))
	for k, v := range own {
		out[k] = v
	}
	return out
}

// PlatformEntries returns a copy of the host registry file's entries, which
// are the platform's, keyed by class name.
func (r *Registry) PlatformEntries() map[string]AgentRegistryEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]AgentRegistryEntry, len(r.host))
	for k, v := range r.host {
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
	found := applyInjection(r.host, inj)
	if applyInjection(r.global, inj) {
		found = true
	}
	for _, own := range r.versions {
		if applyInjection(own, inj) {
			found = true
		}
	}
	for _, own := range r.apps {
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
	classNames := make([]string, 0, len(r.host))
	for className := range r.host {
		classNames = append(classNames, className)
	}
	return classNames
}

// ValidateOAuth checks every registry OAuth declaration against the configured
// provider catalog. Invalid declarations fail the complete registry load.
func (r *Registry) ValidateOAuth(oauthMgr *oauth.Manager) error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if err := validateOAuth(r.host, oauthMgr); err != nil {
		return err
	}
	if err := validateOAuth(r.global, oauthMgr); err != nil {
		return err
	}
	for _, own := range r.apps {
		if err := validateOAuth(own, oauthMgr); err != nil {
			return err
		}
	}
	return nil
}

// validateOAuth activates every OAuth need the entries name whose provider
// allows its scopes, and returns every need that fails, joined, so one bad
// need never hides another's provider (oauth-providers.md §4). A provider
// the host file doesn't define may be one an organization added: launches
// check it for their organization at preflight.
func validateOAuth(entries map[string]AgentRegistryEntry, oauthMgr *oauth.Manager) error {
	if oauthMgr == nil {
		return nil
	}
	var errs []error
	for _, className := range slices.Sorted(maps.Keys(entries)) {
		entry := entries[className]
		for _, need := range entry.Requirements.OAuth {
			err := oauthMgr.ActivateProviderRequirements("", need.Provider, need.Scopes)
			if err != nil && !errors.Is(err, oauth.ErrUnknownProvider) {
				errs = append(errs, fmt.Errorf("registry agent %q (class %s) OAuth requirements: %w", entry.ID, className, err))
			}
		}
	}
	return errors.Join(errs...)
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
// agent: the Forge runner and rustic-ai core, at least the core that reads
// every message and spec field Forge writes (protocol.CoreFieldFloors).
func PlatformRequirements() []string {
	return []string{forgePythonPackage(), CoreRequirement()}
}

// CoreRequirement is the rusticai-core requirement every agent environment
// gets. forge-python's pyproject.toml carries the same floor.
func CoreRequirement() string {
	return "rusticai-core>=" + protocol.MaxCoreFieldFloor()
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
