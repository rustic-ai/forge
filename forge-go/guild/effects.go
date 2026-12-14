package guild

import (
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// Which effects a guild has (effect-consent.md, "Which effects a guild has").
//
// EffectsOf evaluates the guild's dependency map, every agent's dependency
// map and bound profiles, and every agent's class. A resolver finds its
// implementation from the profile whose spec it is, else from every visible
// implementation with its class (so a raw class_name spec can't hide an
// effect), else it is a platform resolver with none. It takes the id's newest
// declaration. A guild-map binding is evaluated once per guild, whichever
// agent uses it, and counts whatever agents are evaluated.

// Deployments, as Server.Deployment reports them.
const (
	DeploymentDesktop = registry.EffectWhereDesktop
	DeploymentHosted  = registry.EffectWhereHosted
)

// GuildEffect is one effect a guild's launch switches on: the declaration,
// who declares it (SourceKind, SourceID) and who uses it.
type GuildEffect struct {
	SourceKind string
	SourceID   string
	// SourceName is what Studio names the cause: the profile's display name,
	// or the agent's name.
	SourceName string
	Effect     registry.Effect
	// Declaration is the effect's DeclarationSHA256.
	Declaration string
	// ProfileID names the profile that causes it, when one does: Studio's
	// Change profile then rebinds the need.
	ProfileID string
	// ImplementationID and ImplementationVersion name the implementation
	// whose declaration this is (the id's newest), for an implementation's
	// effect.
	ImplementationID      string
	ImplementationVersion string
	// AgentClass and AppID name the class, and its app, for an agent's
	// effect.
	AgentClass string
	AppID      string
	// Guild is set for an effect of a binding in the guild's dependency map.
	Guild bool
	// AgentIDs and AgentNames are the agents that use it: the agent itself,
	// or those whose dependency maps or profiles bind it.
	AgentIDs   []string
	AgentNames []string
	// Unavailable is a desktop-only effect on hosted Forge: it has a desktop
	// declaration and no hosted one, so hosted Forge refuses it.
	Unavailable bool
	// UnknownResolver is set for a resolver class no implementation has, whose
	// class name an implementation that declares effects shares: it could
	// hide an effect, so it is refused. Effect is empty then, and SourceID is
	// the class.
	UnknownResolver bool
}

// Key identifies an effect declaration of a source: what an agreement names.
func (e GuildEffect) Key() string {
	return e.SourceKind + "\x00" + e.SourceID + "\x00" + e.Effect.ID + "\x00" + e.Declaration
}

// EffectCheckError is an effect evaluation that couldn't run: the catalog,
// the binding plan or the agreements couldn't be read, or an implementation
// row the guild uses can't be decoded. Effects fail closed on it, where every
// other requirement error lets a relaunch go on (effect-consent.md, "Failing
// closed, only for effects").
type EffectCheckError struct{ Err error }

func (e *EffectCheckError) Error() string { return "effects could not be checked: " + e.Err.Error() }
func (e *EffectCheckError) Unwrap() error { return e.Err }

// IsEffectCheckError reports whether err, or an error it wraps, is an
// EffectCheckError.
func IsEffectCheckError(err error) bool {
	var check *EffectCheckError
	return errors.As(err, &check)
}

// EffectsInput is what EffectsOf evaluates.
type EffectsInput struct {
	Spec    *protocol.GuildSpec
	Catalog *dependencies.Catalog
	// AgentProfiles maps an agent id to the profiles bound to it: those chosen
	// at launch and those the binding plan binds, which a new launch writes
	// into the dependency maps.
	AgentProfiles map[string][]string
	// AgentVersions maps an agent id to the implementation version each of
	// its profiles is bound at (the binding plan's choice, or a stored
	// spec's); a profile it doesn't list is taken at its saved version.
	AgentVersions map[string]map[string]string
	// AgentIDs limits the agents evaluated (a retry, an added agent); nil
	// evaluates every agent. The guild's map is evaluated either way.
	AgentIDs []string
	Registry *registry.Registry
	// Deployment is "desktop" or "hosted".
	Deployment string
	// AppFor returns the app version of an agent whose spec names none (a
	// stored agent from before rows carried it); nil when there is none.
	AppFor func(agentID string) *protocol.AppRef
	// AgentEntry reads an app version's own registry entry for a class when
	// this machine has no copy of the version (the database's); nil when it
	// has none.
	AgentEntry func(app *protocol.AppRef, className string) *registry.AgentRegistryEntry
	// PropsSchema returns the JSON schema of a class's properties as an app
	// version packs it, for the defaults when evaluates; nil when unknown.
	PropsSchema func(app *protocol.AppRef, className string) map[string]interface{}
}

// EffectsOf lists the effects a guild's launch switches on for the
// deployment, once per source and declaration, sorted. A desktop-only effect
// on hosted Forge is listed with Unavailable. It fails with an
// EffectCheckError when an implementation row the guild uses can't be
// decoded.
func EffectsOf(in EffectsInput) ([]GuildEffect, error) {
	if in.Spec == nil || in.Catalog == nil {
		return nil, &EffectCheckError{Err: fmt.Errorf("no guild spec or dependency catalog")}
	}
	e := &effectsWalk{in: in, found: map[string]*GuildEffect{}}
	wanted := map[string]bool{}
	for _, id := range in.AgentIDs {
		wanted[id] = true
	}
	for _, key := range sortedDependencyKeys(in.Spec.DependencyMap) {
		if err := e.dependency(in.Spec.DependencyMap[key], nil, true); err != nil {
			return nil, err
		}
	}
	for i := range in.Spec.Agents {
		agent := &in.Spec.Agents[i]
		if in.AgentIDs != nil && !wanted[agent.ID] {
			continue
		}
		for _, key := range sortedDependencyKeys(agent.DependencyMap) {
			if err := e.dependency(agent.DependencyMap[key], agent, false); err != nil {
				return nil, err
			}
		}
		for _, profileID := range in.AgentProfiles[agent.ID] {
			profile := in.Catalog.ProfileAt(profileID, in.AgentVersions[agent.ID][profileID])
			if profile == nil {
				profile = in.Catalog.Profiles[profileID]
			}
			if profile != nil {
				if err := e.profile(profile, agent, false); err != nil {
					return nil, err
				}
			}
		}
		e.agentClass(agent)
	}
	out := make([]GuildEffect, 0, len(e.found))
	for _, effect := range e.found {
		out = append(out, *effect)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key() < out[j].Key() })
	return out, nil
}

type effectsWalk struct {
	in    EffectsInput
	found map[string]*GuildEffect
}

func sortedDependencyKeys(m map[string]protocol.DependencySpec) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// dependency evaluates one resolver spec, of the guild's map (agent nil) or
// an agent's.
func (e *effectsWalk) dependency(dep protocol.DependencySpec, agent *protocol.AgentSpec, guildMap bool) error {
	if profile := e.profileOf(dep); profile != nil {
		return e.profile(profile, agent, guildMap)
	}
	ids := e.in.Catalog.ImplementationsWithClass(dep.ClassName)
	if len(ids) > 0 {
		// A raw class_name spec: the union of every implementation with the
		// class, each by its newest declaration, on the spec's properties.
		for _, id := range ids {
			if err := e.implementation(id, "", dep.Properties, nil, agent, guildMap); err != nil {
				return err
			}
		}
		return nil
	}
	if registry.IsPlatformClass(dep.ClassName) {
		return nil
	}
	// An unknown resolver is refused only when it could hide an effect:
	// when an implementation that declares effects has its class name.
	for _, id := range e.in.Catalog.ImplementationsNamedLike(dep.ClassName) {
		if reason, unreadable := e.in.Catalog.Unreadable[id]; unreadable {
			return &EffectCheckError{Err: fmt.Errorf("implementation %s can't be read: %s", id, reason)}
		}
		if newest := e.in.Catalog.Newest(id); newest != nil && len(newest.Effects) > 0 {
			e.add(GuildEffect{
				SourceKind: registry.EffectSourceImplementation, SourceID: dep.ClassName, SourceName: dep.ClassName,
				UnknownResolver: true, Guild: guildMap,
			}, agent)
			return nil
		}
	}
	slog.Info("a resolver class matches no dependency implementation; no effect concerns it", "class", dep.ClassName)
	return nil
}

// profileOf finds the organization's profile whose spec dep is, built at the
// implementation version dep records (its saved version when it records
// none).
func (e *effectsWalk) profileOf(dep protocol.DependencySpec) *dependencies.Profile {
	normal := dep
	normal.ClassName = dependencies.NormalizeResolverClass(dep.ClassName)
	for _, profile := range e.in.Catalog.ProfilesForSpec(normal) {
		if sameDependency(normal, profile.Spec()) {
			return profile
		}
	}
	return nil
}

// profile evaluates a profile: its implementation id's newest declaration, on
// the profile's properties with the schema defaults of the version it is
// bound at (implementation-version-per-launch.md, "Effects and consent").
func (e *effectsWalk) profile(profile *dependencies.Profile, agent *protocol.AgentSpec, guildMap bool) error {
	pinned := e.in.Catalog.Version(profile.ImplementationID, profile.ImplementationVersion)
	return e.implementation(profile.ImplementationID, profile.ID, profile.Properties, pinned, agent, guildMap)
}

// implementation evaluates an implementation id's newest declaration on
// properties. defaults is the version whose schema gives the defaults (the
// pinned one); nil takes the newest's.
func (e *effectsWalk) implementation(id, profileID string, properties map[string]interface{}, defaults *dependencies.Implementation, agent *protocol.AgentSpec, guildMap bool) error {
	if reason, unreadable := e.in.Catalog.Unreadable[id]; unreadable {
		return &EffectCheckError{Err: fmt.Errorf("implementation %s can't be read: %s", id, reason)}
	}
	newest := e.in.Catalog.Newest(id)
	if newest == nil {
		return nil
	}
	if defaults == nil {
		defaults = newest
	}
	name := newest.DisplayName
	if profile := e.in.Catalog.Profiles[profileID]; profile != nil && profile.DisplayName != "" {
		name = profile.DisplayName
	}
	if name == "" {
		name = id
	}
	for _, effect := range e.forDeployment(newest.Effects, properties, defaults.PropertyDefaultValue) {
		e.add(GuildEffect{
			SourceKind: registry.EffectSourceImplementation, SourceID: id, SourceName: name,
			Effect: effect.Effect, Declaration: effect.DeclarationSHA256(), Unavailable: effect.Unavailable,
			ProfileID: profileID, ImplementationID: newest.ID, ImplementationVersion: newest.Version, Guild: guildMap,
		}, agent)
	}
	return nil
}

// agentClass evaluates an agent's class: its registry entry's effects (the
// app package's, else the platform's class_effects, never an override's), on
// the agent's properties with its props schema's defaults.
func (e *effectsWalk) agentClass(agent *protocol.AgentSpec) {
	if e.in.Registry == nil {
		return
	}
	app := agent.App()
	if app == nil && e.in.AppFor != nil {
		app = e.in.AppFor(agent.ID)
	}
	effects, sourceID, installed := e.in.Registry.EffectsFor(agent.ClassName, app)
	if !installed {
		var entry *registry.AgentRegistryEntry
		if e.in.AgentEntry != nil {
			entry = e.in.AgentEntry(app, agent.ClassName)
		}
		effects, sourceID = e.in.Registry.EffectsFromEntry(agent.ClassName, app.ID, entry)
	}
	if len(effects) == 0 {
		return
	}
	var schema map[string]interface{}
	if e.in.PropsSchema != nil {
		schema = e.in.PropsSchema(app, agent.ClassName)
	}
	defaultOf := func(name string) (interface{}, bool) { return dependencies.SchemaPropertyDefault(schema, name) }
	appID := ""
	if app != nil {
		appID = app.ID
	}
	for _, effect := range e.forDeployment(effects, agent.Properties, defaultOf) {
		e.add(GuildEffect{
			SourceKind: registry.EffectSourceAgent, SourceID: sourceID, SourceName: agentLabel(agent),
			Effect: effect.Effect, Declaration: effect.DeclarationSHA256(), Unavailable: effect.Unavailable,
			AgentClass: agent.ClassName, AppID: appID,
		}, agent)
	}
}

// DeployedEffect is an effect switched on for a deployment. Unavailable is a
// desktop-only effect on hosted Forge, which hosted Forge refuses.
type DeployedEffect struct {
	registry.Effect
	Unavailable bool
}

// DeployedEffects keeps the effects switched on (when matches properties,
// with defaultOf's defaults) whose where is the deployment's or empty. On
// hosted Forge an effect switched on with a desktop declaration and no hosted
// one is kept as unavailable: hosted Forge refuses it.
func DeployedEffects(effects []registry.Effect, properties map[string]interface{}, defaultOf func(string) (interface{}, bool), deployment string) []DeployedEffect {
	if deployment == "" {
		deployment = DeploymentHosted
	}
	var on []registry.Effect
	for _, effect := range effects {
		if effect.Matches(properties, defaultOf) {
			on = append(on, effect)
		}
	}
	var out []DeployedEffect
	for _, effect := range on {
		if effect.AppliesTo(deployment) {
			out = append(out, DeployedEffect{Effect: effect})
			continue
		}
		if deployment == DeploymentHosted && effect.Where == DeploymentDesktop && !declaredFor(on, effect.ID, DeploymentHosted) {
			out = append(out, DeployedEffect{Effect: effect, Unavailable: true})
		}
	}
	return out
}

func (e *effectsWalk) forDeployment(effects []registry.Effect, properties map[string]interface{}, defaultOf func(string) (interface{}, bool)) []DeployedEffect {
	return DeployedEffects(effects, properties, defaultOf, e.in.Deployment)
}

// declaredFor reports whether effects declare id for a deployment, or for
// both.
func declaredFor(effects []registry.Effect, id, deployment string) bool {
	for _, effect := range effects {
		if effect.ID == id && effect.AppliesTo(deployment) {
			return true
		}
	}
	return false
}

// add records an effect, merging the agents that use it.
func (e *effectsWalk) add(effect GuildEffect, agent *protocol.AgentSpec) {
	key := effect.Key()
	existing, ok := e.found[key]
	if !ok {
		copied := effect
		existing = &copied
		e.found[key] = existing
	}
	existing.Guild = existing.Guild || effect.Guild
	if existing.ProfileID == "" {
		existing.ProfileID = effect.ProfileID
	}
	if agent != nil && !containsString(existing.AgentIDs, agent.ID) {
		existing.AgentIDs = append(existing.AgentIDs, agent.ID)
		existing.AgentNames = append(existing.AgentNames, agentLabel(agent))
	}
}

// EffectSummary names an effect and its source for a message: what it does and
// who causes it.
func EffectSummary(effect GuildEffect) string {
	if effect.UnknownResolver {
		return fmt.Sprintf("resolver %s matches no dependency implementation, and one with effects shares its class name", effect.SourceID)
	}
	who := effect.SourceName
	if who == "" {
		who = effect.SourceID
	}
	return fmt.Sprintf("%s (%s, from %s)", strings.TrimSpace(effect.Effect.Summary), effect.Effect.ID, who)
}
