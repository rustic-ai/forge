package guild

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"sort"
	"strings"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/lockedenv"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// LoadRegistry returns the agent registry guild creation reads needs from:
// the process's shared registry, which follows installs and overrides.
// Tests replace it.
var LoadRegistry = registry.Shared

// AppNeeds is what an installed app version's manifest says about needs:
// each blueprint agent's plugin needs, and the implementation it prefers per
// need key.
type AppNeeds struct {
	Agents    map[string][]registry.Need `json:"agent_needs,omitempty"`
	Preferred map[string]string          `json:"preferred_implementation,omitempty"`
}

// LoadAppNeeds reads the needs an installed app version's manifest records.
func LoadAppNeeds(db store.Store, app *protocol.AppRef) AppNeeds {
	needs := AppNeeds{}
	if db == nil || app == nil || app.ID == "" {
		return needs
	}
	install, err := db.GetAppInstall(app.ID, app.Version)
	if err != nil {
		return needs
	}
	data, err := json.Marshal(install.Manifest)
	if err != nil {
		return needs
	}
	_ = json.Unmarshal(data, &needs)
	return needs
}

// AgentNeeds lists an agent's needs: its class's, as the resolved registry
// entry declares them, its plugins', from the app's manifest, and any other
// additional_dependencies, untyped.
func AgentNeeds(entry *registry.AgentRegistryEntry, agent *protocol.AgentSpec, appNeeds AppNeeds) ([]registry.Need, error) {
	plugin := appNeeds.Agents[agent.Name]
	var extra []registry.Need
	for _, ref := range agent.AdditionalDependencies {
		key, scope := registry.ParseDependencyRef(ref)
		if key == "" {
			continue
		}
		extra = append(extra, registry.Need{Key: key, Scopes: []string{scope}})
	}
	return registry.MergeNeeds(entry.Needs, plugin, extra)
}

// BindingPlan resolves a guild's needs without changing it. launchProfiles
// maps an agent id to the profiles chosen for it at launch; each is matched
// to the key of the agent's dependency_map that holds it.
func BindingPlan(spec *protocol.GuildSpec, db store.Store, orgID string, launchProfiles map[string][]string) (*dependencies.Resolution, error) {
	catalog, err := dependencies.LoadCatalog(db, orgID)
	if err != nil {
		return nil, fmt.Errorf("load dependency profiles: %w", err)
	}
	return BindingPlanWith(catalog, spec, db, launchProfiles)
}

// BindingPlanWith is BindingPlan against an organization's catalog the
// caller already loaded.
func BindingPlanWith(catalog *dependencies.Catalog, spec *protocol.GuildSpec, db store.Store, launchProfiles map[string][]string) (*dependencies.Resolution, error) {
	reg, err := LoadRegistry()
	if err != nil {
		return nil, fmt.Errorf("load agent registry: %w", err)
	}
	if catalog, err = withPersonalDefaults(catalog, spec, db); err != nil {
		return nil, err
	}
	app := spec.App()
	appNeeds := LoadAppNeeds(db, app)
	input := dependencies.Input{App: app, GuildExplicit: spec.DependencyMap, Preferred: appNeeds.Preferred, Choices: dependencyChoices(spec)}
	limits := dependencyLimits(spec)
	defaultsIDs := appAgentIDs(spec)
	for i := range spec.Agents {
		agent := &spec.Agents[i]
		agentInput, err := bindingInput(reg, catalog, agent, appNeeds, launchProfiles[agent.ID], spec.DependencyMap)
		if err != nil {
			return nil, err
		}
		agentInput.Limits = limits[agent.ID]
		agentInput.DefaultsID = defaultsIDs[agent.ID]
		input.Agents = append(input.Agents, agentInput)
	}
	if err := TypeUntypedNeeds(catalog, &input); err != nil {
		return nil, err
	}
	return dependencies.Resolve(catalog, input)
}

// TypeUntypedNeeds gives each untyped need (an additional_dependencies key
// the app's manifest doesn't list) the type of what binds it explicitly: the
// profile chosen for it at launch, or the spec the agent's or the guild's
// dependency_map already holds for its key. A need nothing gives a type is
// refused: Forge can't choose a binding for it.
func TypeUntypedNeeds(catalog *dependencies.Catalog, input *dependencies.Input) error {
	var problems []string
	for i := range input.Agents {
		agent := &input.Agents[i]
		for j := range agent.Needs {
			need := &agent.Needs[j]
			if need.Type != "" {
				continue
			}
			if profileID, ok := agent.LaunchProfiles[need.Key]; ok {
				if profile := catalog.Profiles[profileID]; profile != nil {
					need.Type = profile.ProvidedType
					continue
				}
			}
			if spec, ok := agent.Explicit[need.Key]; ok {
				need.Type = spec.ProvidedType
				continue
			}
			if spec, ok := input.GuildExplicit[need.Key]; ok {
				need.Type = spec.ProvidedType
				continue
			}
			problems = append(problems, fmt.Sprintf("agent %q lists %q in additional_dependencies, but its app doesn't say what type it is", agent.Name, need.Key))
		}
	}
	if len(problems) > 0 {
		return dependencies.SpecErrorf("%s; state the type in the app's rustic-app.yaml needs: and pack it again, or bind the key at launch", strings.Join(problems, "; "))
	}
	return nil
}

// AgentBindingPlan resolves the needs of one agent added to a running guild.
// launchProfiles are the profiles chosen for it; guildMap is the guild's
// dependency_map, whose keys count as bound. The agent's dependency_map
// comes from the caller, so only the entries that are a launch profile's
// spec are kept (the launch-profile rule of bindingInput); the others are
// dropped, and their keys bound as any need is.
func AgentBindingPlan(agent *protocol.AgentSpec, guildSpec *protocol.GuildSpec, db store.Store, orgID string, launchProfiles []string) (*dependencies.Resolution, error) {
	reg, err := LoadRegistry()
	if err != nil {
		return nil, fmt.Errorf("load agent registry: %w", err)
	}
	catalog, err := dependencies.LoadCatalog(db, orgID)
	if err != nil {
		return nil, fmt.Errorf("load dependency profiles: %w", err)
	}
	// An added agent reads the chat owner's own defaults, as its launch did.
	if catalog, err = withPersonalDefaults(catalog, guildSpec, db); err != nil {
		return nil, err
	}
	for key, dep := range agent.DependencyMap {
		if matchingProfile(dep, launchProfiles, catalog) == "" {
			delete(agent.DependencyMap, key)
		}
	}
	app := agent.App()
	appNeeds := LoadAppNeeds(db, app)
	guildMap := typedGuildMap(guildSpec.DependencyMap, catalog)
	agentInput, err := bindingInput(reg, catalog, agent, appNeeds, launchProfiles, guildMap)
	if err != nil {
		return nil, err
	}
	agentInput.DefaultsID = appAgentIDs(guildSpec)[agent.ID]
	// The chat's choices for its launch serve an added agent's need too,
	// as they served every agent the launch resolved.
	input := dependencies.Input{
		App: app, Agents: []dependencies.AgentInput{agentInput}, GuildExplicit: guildMap, Preferred: appNeeds.Preferred,
		Choices: dependencyChoices(guildSpec),
	}
	if err := TypeUntypedNeeds(catalog, &input); err != nil {
		return nil, err
	}
	return dependencies.Resolve(catalog, input)
}

// typedGuildMap is a running guild's dependency map with each entry's type
// filled in from the profiles of its resolver class. A stored spec keeps no
// types, and without one a guild binding of a key would serve an added
// agent's need of the same key whatever its type. An entry whose class
// several types share, or no profile has, stays untyped.
func typedGuildMap(guildMap map[string]protocol.DependencySpec, catalog *dependencies.Catalog) map[string]protocol.DependencySpec {
	types := map[string]map[string]bool{}
	for _, profile := range catalog.Profiles {
		if types[profile.ClassName] == nil {
			types[profile.ClassName] = map[string]bool{}
		}
		types[profile.ClassName][profile.ProvidedType] = true
	}
	out := make(map[string]protocol.DependencySpec, len(guildMap))
	for key, spec := range guildMap {
		if spec.ProvidedType == "" && spec.ImplementationVersion != "" {
			// A binding Forge recorded at a version: its profile at that
			// version says the type.
			if profile := profileForSpec(spec, catalog); profile != nil {
				spec.ProvidedType = profile.ProvidedType
			}
		}
		if spec.ProvidedType == "" && len(types[spec.ClassName]) == 1 {
			for providedType := range types[spec.ClassName] {
				spec.ProvidedType = providedType
			}
		}
		out[key] = spec
	}
	return out
}

func bindingInput(reg *registry.Registry, catalog *dependencies.Catalog, agent *protocol.AgentSpec, appNeeds AppNeeds, launchProfiles []string, guildMap map[string]protocol.DependencySpec) (dependencies.AgentInput, error) {
	// As the organization's chat runs the class: with its overrides.
	entry, err := reg.LookupFor(agent.ClassName, agent.AppFor(catalog.OrgID))
	if err != nil {
		return dependencies.AgentInput{}, &dependencies.SpecError{Err: fmt.Errorf("agent %q: %w", agentLabel(agent), err)}
	}
	needs, err := AgentNeeds(entry, agent, appNeeds)
	if err != nil {
		return dependencies.AgentInput{}, &dependencies.SpecError{Err: fmt.Errorf("agent %q: %w", agentLabel(agent), err)}
	}
	input := dependencies.AgentInput{
		ID: agent.ID, Name: agentLabel(agent), ClassName: agent.ClassName, Needs: needs,
		Explicit: map[string]protocol.DependencySpec{}, LaunchProfiles: map[string]string{}, LaunchVersions: map[string]string{},
	}
	for key, dep := range agent.DependencyMap {
		if profileID := matchingProfile(dep, launchProfiles, catalog); profileID != "" {
			input.LaunchProfiles[key] = profileID
			if dep.ImplementationVersion != "" {
				input.LaunchVersions[key] = dep.ImplementationVersion
			}
			continue
		}
		if !isProfileSpec(dep, catalog) {
			return dependencies.AgentInput{}, dependencies.SpecErrorf("agent %q binds %q to %s itself; dependencies are bound in Forge (a launch choice, the app's binding or the organization's default), never by an agent's spec", agentLabel(agent), key, dep.ClassName)
		}
		// A binding Forge resolved earlier, kept in a stored spec.
		input.Explicit[key] = dep
	}
	if needsBinding(input, guildMap) {
		lock, err := AgentLockPins(agent, entry)
		if err != nil {
			return dependencies.AgentInput{}, err
		}
		input.Lock = lock
	}
	return input, nil
}

// needsBinding reports whether any of an agent's needs is bound from the
// catalog: chosen at launch, or bound neither by the agent's map nor by the
// guild's. Only such an agent's lock is read.
func needsBinding(input dependencies.AgentInput, guildMap map[string]protocol.DependencySpec) bool {
	for _, need := range input.Needs {
		if _, ok := input.LaunchProfiles[need.Key]; ok {
			return true
		}
		if _, ok := input.Explicit[need.Key]; ok {
			continue
		}
		if spec, ok := guildMap[need.Key]; ok && (spec.ProvidedType == "" || need.Type == "" || spec.ProvidedType == need.Type) {
			continue
		}
		return true
	}
	return false
}

// LockUnreadableError is a locked agent whose lock can't be read where its
// needs are resolved: the app version's files are missing from this
// machine's apps folder, don't match the installed package, or the lock
// isn't valid. The launch fails as a misconfiguration (cause
// forge_misconfigured); Forge never falls back to a profile's saved version
// for it (implementation-version-per-launch.md, "Where the choice is made").
type LockUnreadableError struct {
	Agent string
	Err   error
}

func (e *LockUnreadableError) Error() string {
	var appFiles *lockedenv.AppFilesError
	if errors.As(e.Err, &appFiles) {
		return appFiles.Message()
	}
	return e.Err.Error()
}

func (e *LockUnreadableError) Unwrap() error { return e.Err }

// IsLockUnreadable reports whether err, or an error it wraps, is a
// LockUnreadableError.
func IsLockUnreadable(err error) bool {
	var unreadable *LockUnreadableError
	return errors.As(err, &unreadable)
}

// AgentLockPins reads what an agent's lock pins, which the versions of its
// bindings must fit. An agent has no lock for this when it has no ForgeLock,
// when an override dropped its lock, or when it isn't run by uvx: it gets
// each profile's saved version (nil, nil). A lock that can't be read is a
// LockUnreadableError.
func AgentLockPins(agent *protocol.AgentSpec, entry *registry.AgentRegistryEntry) (*dependencies.LockPins, error) {
	if agent.ForgeLock == nil || entry == nil || entry.Runtime != registry.RuntimeUVX || entry.LockDropped {
		return nil, nil
	}
	_, requirements, err := lockedenv.ReadLock(agent.ForgeLock)
	if err != nil {
		return nil, &LockUnreadableError{Agent: agentLabel(agent), Err: err}
	}
	return dependencies.NewLockPins(agent.ForgeLock.App, agent.ForgeLock.Version, agent.ForgeLock.File, requirements), nil
}

// matchingProfile returns the launch profile whose spec dep is, at the
// version dep records, if any.
func matchingProfile(dep protocol.DependencySpec, launchProfiles []string, catalog *dependencies.Catalog) string {
	for _, profileID := range launchProfiles {
		if profile := catalog.ProfileAt(profileID, dep.ImplementationVersion); profile != nil && sameDependency(dep, profile.Spec()) {
			return profileID
		}
	}
	return ""
}

// isProfileSpec reports whether dep is the spec of one of the
// organization's profiles, at the version dep records: a binding Forge made,
// not one an agent brought.
func isProfileSpec(dep protocol.DependencySpec, catalog *dependencies.Catalog) bool {
	return profileForSpec(dep, catalog) != nil
}

// profileForSpec is the organization's profile whose spec dep is, built at
// the version dep records (its saved version when dep records none), or nil.
func profileForSpec(dep protocol.DependencySpec, catalog *dependencies.Catalog) *dependencies.Profile {
	for _, profile := range catalog.ProfilesForSpec(dep) {
		if sameDependency(dep, profile.Spec()) {
			return profile
		}
	}
	return nil
}

// RecordedVersions maps each profile an agent's stored bindings are made
// from to the implementation version they record: the agent's own map, then
// the guild's. A binding that records none is its profile's saved version.
func RecordedVersions(catalog *dependencies.Catalog, agentMap, guildMap map[string]protocol.DependencySpec) map[string]string {
	out := map[string]string{}
	for _, m := range []map[string]protocol.DependencySpec{agentMap, guildMap} {
		keys := make([]string, 0, len(m))
		for key := range m {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			profile := profileForSpec(m[key], catalog)
			if profile == nil {
				continue
			}
			if _, seen := out[profile.ID]; !seen {
				out[profile.ID] = profile.ImplementationVersion
			}
		}
	}
	return out
}

// AgentProfileVersions maps each agent of a guild to the implementation
// version of each profile it is bound to: what its stored bindings record,
// then what plan (nil for none) binds.
func AgentProfileVersions(catalog *dependencies.Catalog, spec *protocol.GuildSpec, plan *dependencies.Resolution) map[string]map[string]string {
	out := map[string]map[string]string{}
	planned := plan.VersionsByAgent()
	for i := range spec.Agents {
		agent := &spec.Agents[i]
		versions := RecordedVersions(catalog, agent.DependencyMap, spec.DependencyMap)
		for profileID, ver := range planned[agent.ID] {
			versions[profileID] = ver
		}
		out[agent.ID] = versions
	}
	return out
}

func sameDependency(a, b protocol.DependencySpec) bool {
	a.ProvidedType, b.ProvidedType = "", ""
	a.ImplementationVersion, b.ImplementationVersion = "", ""
	if a.Properties == nil {
		a.Properties = map[string]interface{}{}
	}
	if b.Properties == nil {
		b.Properties = map[string]interface{}{}
	}
	left, errLeft := json.Marshal(a)
	right, errRight := json.Marshal(b)
	return errLeft == nil && errRight == nil && reflect.DeepEqual(left, right)
}

func agentLabel(agent *protocol.AgentSpec) string {
	if strings.TrimSpace(agent.Name) != "" {
		return agent.Name
	}
	return agent.ID
}

// bindDependencies resolves a new guild's needs and writes the bindings into
// its spec. It returns, per agent, the profiles bound to it (with those
// chosen at launch), which the agent's credentials and placement follow.
func bindDependencies(spec *protocol.GuildSpec, db store.Store, orgID string, launchProfiles map[string][]string) (map[string][]string, error) {
	plan, err := BindingPlan(spec, db, orgID, launchProfiles)
	if err != nil {
		return nil, err
	}
	if err := plan.Error(); err != nil {
		return nil, err
	}
	// A system default's profile not yet stored is stored now, by the
	// launch, so the spec's binding names a profile that exists.
	if err := dependencies.StoreVirtualProfiles(db, orgID, plan); err != nil {
		return nil, err
	}
	plan.Apply(spec)
	plan.AddResolverPackages(spec)
	LogBoundVersions(spec.ID, plan)
	profiles := map[string][]string{}
	for id, keys := range launchProfiles {
		profiles[id] = append([]string(nil), keys...)
	}
	for id, bound := range plan.ProfilesByAgent() {
		for _, profileID := range bound {
			if !containsString(profiles[id], profileID) {
				profiles[id] = append(profiles[id], profileID)
			}
		}
		sort.Strings(profiles[id])
	}
	return profiles, nil
}

// LogBoundVersions logs the implementation version each need of a guild was
// bound to (implementation-version-per-launch.md, "Recording the version").
func LogBoundVersions(guildID string, plan *dependencies.Resolution) {
	for _, bound := range plan.Bound {
		slog.Info("dependency bound", "guild_id", guildID, "agent_id", bound.AgentID, "key", bound.Need.Key,
			"profile", bound.ProfileID, "implementation_version", bound.ImplementationVersion, "package", bound.Package, "level", bound.Level)
	}
}

func containsString(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}
