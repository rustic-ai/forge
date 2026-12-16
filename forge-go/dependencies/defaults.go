package dependencies

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/rustic-ai/forge/forge-go/forgepath"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/version"
)

// How a need's profile was found when nothing was chosen for it at launch
// (dependency-defaults.md, "Which default applies").
const (
	// MatchAgent is a binding of one agent's need, by its key: an agent
	// default (agent-and-personal-defaults.md).
	MatchAgent = "agent"
	// MatchKey is a binding of the need's key: a key default.
	MatchKey = "key"
	// MatchType is a binding of the need's type with no key: a type default.
	MatchType = "type"
	// MatchSystem is the system default for the need's type.
	MatchSystem = "system"
)

// LevelSystem is the level of a need bound to its type's system default.
const LevelSystem = "system"

// LevelPersonal is the level of a need bound to the launching person's own
// default for the app (agent-and-personal-defaults.md, "Personal
// defaults").
const LevelPersonal = "personal"

// Where a system default comes from.
const (
	SystemSourceConfig         = "config"
	SystemSourceImplementation = "implementation"
)

// HostDefaultsEnv names the file of Forge's dependency defaults; without it
// Forge reads FORGE_HOME/dependency-defaults.yaml.
const HostDefaultsEnv = "FORGE_DEPENDENCY_DEFAULTS"

// HostDefaultsFile is the name of the file in the Forge home.
const HostDefaultsFile = "dependency-defaults.yaml"

// HostDefault is one of Forge's configured defaults: for a provided type, a
// preset of an implementation, or an existing profile (a host names one it
// set up itself, as Studio does for its local models).
type HostDefault struct {
	Type           string `yaml:"type" json:"type"`
	Implementation string `yaml:"implementation,omitempty" json:"implementation,omitempty"`
	// Preset is the preset's profile id; empty takes the implementation's
	// preset marked default.
	Preset  string `yaml:"preset,omitempty" json:"preset,omitempty"`
	Profile string `yaml:"profile,omitempty" json:"profile,omitempty"`
}

type hostDefaultsDocument struct {
	Defaults []HostDefault `yaml:"defaults"`
}

var (
	hostDefaultsMu sync.RWMutex
	hostDefaults   = map[string]HostDefault{}
	// hostDefaultsPath is the file the defaults are read from, re-read when
	// it changes (UseHostDefaultsFile); empty when they were set directly.
	hostDefaultsPath    string
	hostDefaultsModTime time.Time
	hostDefaultsSize    int64
)

// ParseHostDefaults reads a dependency defaults file.
func ParseHostDefaults(data []byte, source string) ([]HostDefault, error) {
	var doc hostDefaultsDocument
	decoder := yaml.NewDecoder(strings.NewReader(string(data)))
	decoder.KnownFields(true)
	if err := decoder.Decode(&doc); err != nil && err.Error() != "EOF" {
		return nil, fmt.Errorf("parse %s: %w", source, err)
	}
	if err := validateHostDefaults(doc.Defaults); err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}
	return doc.Defaults, nil
}

func validateHostDefaults(entries []HostDefault) error {
	var problems []string
	seen := map[string]bool{}
	for i, entry := range entries {
		if strings.TrimSpace(entry.Type) == "" {
			problems = append(problems, fmt.Sprintf("defaults[%d] names no type", i))
			continue
		}
		if seen[entry.Type] {
			problems = append(problems, fmt.Sprintf("type %s has more than one default", entry.Type))
		}
		seen[entry.Type] = true
		if (entry.Implementation == "") == (entry.Profile == "") {
			problems = append(problems, fmt.Sprintf("the default for %s must name an implementation or a profile, not both", entry.Type))
		}
		if entry.Profile != "" && entry.Preset != "" {
			problems = append(problems, fmt.Sprintf("the default for %s names a profile and a preset", entry.Type))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("%s", strings.Join(problems, "; "))
	}
	return nil
}

// HostDefaultsPath is the file of Forge's dependency defaults: the one
// FORGE_DEPENDENCY_DEFAULTS names, else FORGE_HOME/dependency-defaults.yaml.
func HostDefaultsPath() string {
	if path := strings.TrimSpace(os.Getenv(HostDefaultsEnv)); path != "" {
		return filepath.Clean(path)
	}
	return filepath.Clean(forgepath.Resolve(HostDefaultsFile))
}

// LoadHostDefaults reads Forge's dependency defaults file (HostDefaultsPath).
// A missing file has none.
func LoadHostDefaults() ([]HostDefault, error) {
	return readHostDefaults(HostDefaultsPath())
}

func readHostDefaults(path string) ([]HostDefault, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	return ParseHostDefaults(data, path)
}

// SetHostDefaults makes entries Forge's configured defaults. Every node of a
// Forge must be given the same ones.
func SetHostDefaults(entries []HostDefault) error {
	if err := validateHostDefaults(entries); err != nil {
		return err
	}
	hostDefaultsMu.Lock()
	hostDefaults = hostDefaultsByType(entries)
	hostDefaultsPath = ""
	hostDefaultsMu.Unlock()
	return nil
}

// UseHostDefaultsFile reads Forge's dependency defaults from their file
// (HostDefaultsPath) and keeps them in step with it: a change is read at the
// next resolution, so a host may write the file after Forge
// starts (Studio names its local models' profiles once Forge has stored
// them, then removes the bindings they replace, whose check must see them).
// Each resolution looks at the file's time and size, which costs a stat. A file that later fails to parse leaves the defaults as they were,
// with a warning. It returns the defaults read now.
func UseHostDefaultsFile() ([]HostDefault, error) {
	path := HostDefaultsPath()
	info, statErr := os.Stat(path)
	entries, err := readHostDefaults(path)
	if err != nil {
		return nil, err
	}
	hostDefaultsMu.Lock()
	defer hostDefaultsMu.Unlock()
	hostDefaults = hostDefaultsByType(entries)
	hostDefaultsPath = path
	hostDefaultsModTime, hostDefaultsSize = time.Time{}, -1
	if statErr == nil {
		hostDefaultsModTime, hostDefaultsSize = info.ModTime(), info.Size()
	}
	return entries, nil
}

func hostDefaultsByType(entries []HostDefault) map[string]HostDefault {
	out := make(map[string]HostDefault, len(entries))
	for _, entry := range entries {
		out[entry.Type] = entry
	}
	return out
}

func currentHostDefaults() map[string]HostDefault {
	hostDefaultsMu.Lock()
	defer hostDefaultsMu.Unlock()
	path := hostDefaultsPath
	if path == "" {
		return hostDefaults
	}
	modTime, size := time.Time{}, int64(-1)
	if info, err := os.Stat(path); err == nil {
		modTime, size = info.ModTime(), info.Size()
	}
	if modTime.Equal(hostDefaultsModTime) && size == hostDefaultsSize {
		return hostDefaults
	}
	entries, err := readHostDefaults(path)
	if err != nil {
		slog.Warn("dependency defaults file changed but can't be read; keeping the previous defaults", "path", path, "error", err)
		return hostDefaults
	}
	hostDefaults = hostDefaultsByType(entries)
	hostDefaultsModTime, hostDefaultsSize = modTime, size
	slog.Info("reloaded dependency defaults", "path", path, "count", len(entries))
	return hostDefaults
}

// SystemDefault is the default a type gets when no binding names a profile
// for a need of it.
type SystemDefault struct {
	Type string `json:"type"`
	// ProfileID is the profile it gives, a stored one or a virtual one
	// (Catalog.Virtual); empty when Problem says why it can't be used.
	ProfileID        string `json:"profile_id,omitempty"`
	Source           string `json:"source"`
	ImplementationID string `json:"implementation_id,omitempty"`
	Preset           string `json:"preset,omitempty"`
	Problem          string `json:"problem,omitempty"`
	// namedProfile is the profile Forge's configuration names for the type,
	// stored or not.
	namedProfile string
}

// NamedBySystemDefault says whether a system default gives or names the
// profile id: a virtual profile, a stored one it uses, or one Forge's
// configuration names that the organization hasn't created. Whoever creates
// such a profile sets what every launch falling to the default gets.
func (c *Catalog) NamedBySystemDefault(id string) bool {
	if _, ok := c.Virtual[id]; ok {
		return true
	}
	for _, def := range c.System {
		if def.ProfileID == id || def.namedProfile == id {
			return true
		}
	}
	return false
}

// computeSystemDefaults works out every type's system default: Forge's
// configuration, else the preset an implementation marks default. A built-in
// implementation's mark wins; a store implementation's counts only for a type
// no built-in implementation provides; between marks of one rank the lowest
// implementation id wins.
// SystemDefaultsChangedIn names the provided types whose system default
// differs in next: another profile, or one gained or lost. Anything that
// changes one sets a default for everyone, which only an organization admin
// may do (dependency-defaults.md, "Who writes defaults").
func (c *Catalog) SystemDefaultsChangedIn(next *Catalog) []string {
	var changed []string
	seen := map[string]bool{}
	for _, types := range []map[string]*SystemDefault{c.System, next.System} {
		for providedType := range types {
			if seen[providedType] {
				continue
			}
			seen[providedType] = true
			before, after := c.System[providedType], next.System[providedType]
			if (before == nil) != (after == nil) || (before != nil && !c.sameSystemDefault(before, next, after)) {
				changed = append(changed, providedType)
			}
		}
	}
	sort.Strings(changed)
	return changed
}

// sameSystemDefault says whether two system defaults give a launch the
// same thing: the same profile from the same implementation and, for a
// virtual profile (a preset not yet stored), the same version, settings,
// requirements and capabilities. A preset of the same id from another
// implementation, or from a newer version with other settings, is another
// default.
func (c *Catalog) sameSystemDefault(before *SystemDefault, next *Catalog, after *SystemDefault) bool {
	if before.ProfileID != after.ProfileID || before.ImplementationID != after.ImplementationID ||
		before.Preset != after.Preset || before.Problem != after.Problem {
		return false
	}
	left, right := c.virtualRows[before.ProfileID], next.virtualRows[after.ProfileID]
	if (left == nil) != (right == nil) {
		return false
	}
	if left == nil {
		return true
	}
	return left.ImplementationID == right.ImplementationID &&
		left.ImplementationVersion == right.ImplementationVersion &&
		sameJSON(left.Properties, right.Properties) &&
		sameJSON(left.Requirements, right.Requirements) &&
		sameStrings(left.Capabilities, right.Capabilities)
}

func sameJSON(left, right store.RawJSON) bool {
	var a, b interface{}
	_ = json.Unmarshal(left, &a)
	_ = json.Unmarshal(right, &b)
	return reflect.DeepEqual(a, b)
}

func sameStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

// RefreshSystemDefaults works the system defaults out again, after a change
// to the catalog's profiles: a profile a default names may be gone or new.
func (c *Catalog) RefreshSystemDefaults() { c.computeSystemDefaults() }

func (c *Catalog) computeSystemDefaults() {
	c.System = map[string]*SystemDefault{}
	c.Virtual = map[string]*Profile{}
	c.virtualRows = map[string]*store.DependencyProfile{}
	newest := map[string]*Implementation{}
	for _, impl := range c.Implementations {
		if have := newest[impl.ID]; have == nil || version.CompareVersions(impl.Version, have.Version) > 0 {
			newest[impl.ID] = impl
		}
	}
	host := currentHostDefaults()
	types := map[string]bool{}
	for t := range host {
		types[t] = true
	}
	for _, impl := range newest {
		if impl.DefaultPreset() != nil {
			types[impl.ProvidedType] = true
		}
	}
	for t := range types {
		var def *SystemDefault
		if entry, ok := host[t]; ok {
			def = c.hostSystemDefault(entry, newest)
		} else {
			def = c.markedSystemDefault(t, newest)
		}
		if def != nil {
			c.System[t] = def
		}
	}
}

func (c *Catalog) hostSystemDefault(entry HostDefault, newest map[string]*Implementation) *SystemDefault {
	def := &SystemDefault{Type: entry.Type, Source: SystemSourceConfig, ImplementationID: entry.Implementation, Preset: entry.Preset}
	def.namedProfile = entry.Profile
	if entry.Profile != "" {
		profile := c.Profiles[entry.Profile]
		switch {
		case profile == nil:
			def.Problem = fmt.Sprintf("profile %q, which Forge's configuration names for %s, doesn't exist", entry.Profile, entry.Type)
		case profile.ProvidedType != entry.Type:
			def.Problem = fmt.Sprintf("profile %q, which Forge's configuration names for %s, provides %s", entry.Profile, entry.Type, profile.ProvidedType)
		default:
			def.ProfileID, def.ImplementationID = profile.ID, profile.ImplementationID
		}
		return def
	}
	impl := newest[entry.Implementation]
	if impl == nil {
		def.Problem = fmt.Sprintf("implementation %s, which Forge's configuration names for %s, isn't installed", entry.Implementation, entry.Type)
		return def
	}
	if impl.ProvidedType != entry.Type {
		def.Problem = fmt.Sprintf("implementation %s, which Forge's configuration names for %s, provides %s", impl.ID, entry.Type, impl.ProvidedType)
		return def
	}
	preset := impl.DefaultPreset()
	if entry.Preset != "" {
		preset = impl.Preset(entry.Preset)
	}
	if preset == nil {
		def.Problem = fmt.Sprintf("implementation %s has no preset %q, which Forge's configuration names for %s", impl.ID, entry.Preset, entry.Type)
		return def
	}
	def.Preset = preset.ProfileID(impl.ID)
	def.ProfileID, def.Problem = c.presetProfile(impl, preset)
	return def
}

func (c *Catalog) markedSystemDefault(providedType string, newest map[string]*Implementation) *SystemDefault {
	builtinProvides := false
	for _, impl := range newest {
		if impl.ProvidedType == providedType && c.builtin[impl.ID] {
			builtinProvides = true
			break
		}
	}
	var ids []string
	for id, impl := range newest {
		if impl.ProvidedType != providedType || impl.DefaultPreset() == nil {
			continue
		}
		if builtinProvides && !c.builtin[id] {
			continue
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil
	}
	sort.Strings(ids)
	impl := newest[ids[0]]
	preset := impl.DefaultPreset()
	def := &SystemDefault{Type: providedType, Source: SystemSourceImplementation, ImplementationID: impl.ID, Preset: preset.ProfileID(impl.ID)}
	def.ProfileID, def.Problem = c.presetProfile(impl, preset)
	return def
}

// presetProfile is the profile a system default's preset gives: the
// organization's profile of that id when it is of the same implementation,
// else a virtual profile, created when a launch uses it. A profile of that id
// from another implementation keeps the system default from applying.
func (c *Catalog) presetProfile(impl *Implementation, preset *Preset) (string, string) {
	id := preset.ProfileID(impl.ID)
	if profile := c.Profiles[id]; profile != nil {
		if profile.ImplementationID == impl.ID {
			return id, ""
		}
		return "", fmt.Sprintf("a profile named %q already exists, of implementation %s, not %s", id, profile.ImplementationID, impl.ID)
	}
	if problem, ok := c.Problems[id]; ok {
		return "", problem
	}
	if c.Virtual[id] != nil {
		return id, ""
	}
	row, err := PresetProfileRow(c.OrgID, impl, preset)
	if err != nil {
		return "", err.Error()
	}
	profile, err := BuildProfile(row, impl)
	if err == nil {
		err = impl.ValidateProperties(profile.Properties)
	}
	if err != nil {
		return "", fmt.Sprintf("preset %q of %s: %v", id, impl.ID, err)
	}
	profile.Virtual = true
	c.Virtual[id] = profile
	c.virtualRows[id] = row
	return id, ""
}

// PresetProfileRow is the profile row a preset sets up, as saving a profile
// from the preset with nothing else filled in does.
func PresetProfileRow(orgID string, impl *Implementation, preset *Preset) (*store.DependencyProfile, error) {
	properties, err := json.Marshal(nonNilMap(preset.Properties))
	if err != nil {
		return nil, err
	}
	requirements, err := json.Marshal(preset.Requirements)
	if err != nil {
		return nil, err
	}
	capabilities := append([]string{}, impl.Capabilities...)
	for _, capability := range preset.Capabilities {
		if !registry.HasCapabilities(capabilities, []string{capability}) {
			capabilities = append(capabilities, capability)
		}
	}
	return &store.DependencyProfile{
		OrgID: orgID, ID: preset.ProfileID(impl.ID), DisplayName: preset.DisplayName, Description: preset.Description,
		Provider: preset.Provider, ImplementationID: impl.ID, ImplementationVersion: impl.Version,
		Properties: store.RawJSON(properties), Requirements: store.RawJSON(requirements),
		Aliases:      store.JSONBStringList(append([]string{}, preset.Aliases...)),
		Capabilities: store.JSONBStringList(capabilities),
	}, nil
}

func nonNilMap(m map[string]interface{}) map[string]interface{} {
	if m == nil {
		return map[string]interface{}{}
	}
	return m
}

// VirtualRow is the row to store for a virtual profile, or nil when id isn't
// one.
func (c *Catalog) VirtualRow(id string) *store.DependencyProfile {
	row := c.virtualRows[id]
	if row == nil {
		return nil
	}
	copied := *row
	return &copied
}

// Lookup finds a stored or virtual profile.
func (c *Catalog) Lookup(id string) *Profile {
	if profile := c.Profiles[id]; profile != nil {
		return profile
	}
	return c.Virtual[id]
}

// bindingsAt are the bindings of one level that can serve an app's needs:
// the organization's, the app's, or the launching person's own for the app.
// A person's own defaults are bindings of level personal, so they match a
// need by the same rules as everyone's (agent-and-personal-defaults.md,
// "Which default applies").
func (c *Catalog) bindingsAt(level, appID string) []store.DependencyBinding {
	var out []store.DependencyBinding
	if level == LevelPersonal {
		if appID == "" {
			return nil
		}
		for _, row := range c.Personal {
			if row.AppID == appID {
				out = append(out, store.DependencyBinding{
					OrgID: row.OrgID, Level: LevelPersonal, AppID: row.AppID, AgentID: row.AgentID,
					Key: row.Key, Type: row.Type, ProfileID: row.ProfileID,
				})
			}
		}
		return out
	}
	for _, binding := range c.Bindings {
		if binding.Level == level && (level != LevelApp || binding.AppID == appID) {
			out = append(out, binding)
		}
	}
	return out
}

// typeBindingFor is the profile a level's type default gives a typed need.
func (c *Catalog) typeBindingFor(level, appID string, need registry.Need) string {
	if need.Type == "" {
		return ""
	}
	for _, binding := range c.bindingsAt(level, appID) {
		if binding.AgentID == "" && binding.Key == "" && binding.Type == need.Type {
			return binding.ProfileID
		}
	}
	return ""
}

// agentBindingFor is the profile a level's agent default gives one agent's
// need: the app's, or the person's own for the app, for the agent and the
// need's key, of the need's type.
func (c *Catalog) agentBindingFor(level, appID, agentID string, need registry.Need) string {
	if appID == "" || agentID == "" {
		return ""
	}
	for _, binding := range c.bindingsAt(level, appID) {
		if binding.AgentID == agentID && binding.Key == need.Key && (need.Type == "" || binding.Type == need.Type) {
			return binding.ProfileID
		}
	}
	return ""
}

// WithPersonal is the catalog with one person's own defaults, which a
// launch of theirs reads; the catalog it came from keeps everyone's only.
func (c *Catalog) WithPersonal(rows []store.DependencyPersonalDefault) *Catalog {
	out := *c
	out.Personal = rows
	return &out
}

// perKey reports whether the profile's implementation keeps its storage by
// agent rather than by key.
func (c *Catalog) perKey(profile *Profile) bool {
	impl := c.Implementations[implementationKey(profile.ImplementationID, profile.ImplementationVersion)]
	return impl != nil && impl.PerKey
}

// StoreVirtualProfiles stores the virtual profiles a resolution binds, each
// only if no profile of its id exists yet. A launch calls it, on the leader,
// before it stores the guild spec; reads never do.
func StoreVirtualProfiles(db store.DependencyStore, orgID string, res *Resolution) error {
	ids := make([]string, 0, len(res.VirtualRows))
	for id := range res.VirtualRows {
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil
	}
	sort.Strings(ids)
	// A stored system default is the profile the catalog already gave as a
	// virtual one, so storing it changes nothing a write's checks read: it
	// takes no lock and doesn't count as a write (a count would make an
	// admin's save checked meanwhile fail for nothing). A profile of the id
	// someone stored first is kept, so it is read back after the insert, which
	// does nothing on a conflict, and one from another implementation fails
	// the launch.
	for _, id := range ids {
		row := res.VirtualRows[id]
		if row == nil {
			continue
		}
		copied := *row
		copied.OrgID = orgID
		if err := db.CreateDependencyProfile(&copied); err != nil {
			return fmt.Errorf("set up profile %s, a system default: %w", copied.ID, err)
		}
		stored, err := db.GetDependencyProfile(orgID, copied.ID)
		if err != nil {
			return fmt.Errorf("read profile %s, a system default: %w", copied.ID, err)
		}
		if stored.ImplementationID != copied.ImplementationID {
			return SpecErrorf("a profile named %q was set up from implementation %s while this launch was prepared; launch again", copied.ID, stored.ImplementationID)
		}
	}
	return nil
}

func isNotFound(err error) bool { return errors.Is(err, store.ErrNotFound) }
