package dependencies

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// Binding levels, in the order a need is resolved.
const (
	LevelLaunch = "launch"
	LevelApp    = store.BindingLevelApp
	LevelOrg    = store.BindingLevelOrg
	// LevelChoice is a profile chosen for one launch in its requirements
	// step, for every need of a key and type (Input.Choices), by someone
	// who may not set a default (dependency-defaults.md, "Launch").
	LevelChoice = "choice"
)

// Profile is an organization's profile with its implementation: what a need
// bound to it resolves to.
type Profile struct {
	ID                    string                          `json:"id"`
	DisplayName           string                          `json:"display_name"`
	Description           string                          `json:"description,omitempty"`
	Provider              string                          `json:"provider,omitempty"`
	ImplementationID      string                          `json:"implementation_id"`
	ImplementationVersion string                          `json:"implementation_version"`
	ClassName             string                          `json:"class_name"`
	ProvidedType          string                          `json:"provided_type"`
	Package               string                          `json:"package,omitempty"`
	Capabilities          []string                        `json:"capabilities"`
	Aliases               []string                        `json:"aliases"`
	Properties            map[string]interface{}          `json:"properties"`
	Requirements          protocol.CredentialRequirements `json:"requirements"`
	Needs                 []ImplementationNeed            `json:"needs"`
	// Virtual is a system default's profile not yet stored: a launch that
	// uses it stores it (StoreVirtualProfiles).
	Virtual bool `json:"virtual,omitempty"`
}

// Spec is the dependency spec a need bound to the profile gets.
func (p *Profile) Spec() protocol.DependencySpec {
	properties := map[string]interface{}{}
	for k, v := range p.Properties {
		properties[k] = v
	}
	return protocol.DependencySpec{ClassName: p.ClassName, ProvidedType: p.ProvidedType, Properties: properties}
}

// SpecError is a binding failure a guild's spec, its launch choices or an
// organization's profiles cause, as opposed to one reading the store: the
// API answers it 422, with its message, rather than 500.
type SpecError struct{ Err error }

func (e *SpecError) Error() string { return e.Err.Error() }
func (e *SpecError) Unwrap() error { return e.Err }

// SpecErrorf formats a SpecError.
func SpecErrorf(format string, args ...interface{}) error {
	return &SpecError{Err: fmt.Errorf(format, args...)}
}

// IsSpecError reports whether err, or an error it wraps, is a SpecError.
func IsSpecError(err error) bool {
	var spec *SpecError
	return errors.As(err, &spec)
}

// Catalog is what an organization has configured: its profiles and
// bindings. A profile that can't be used (its implementation is missing) is
// left out of Profiles and listed in Problems with the reason.
type Catalog struct {
	OrgID    string
	Profiles map[string]*Profile
	Problems map[string]string
	Bindings []store.DependencyBinding
	// Personal holds the launching person's own defaults (WithPersonal);
	// LoadCatalog leaves it empty, so the integrity check, the admin
	// answers and anyone else's launch never read them.
	Personal []store.DependencyPersonalDefault
	// Implementations holds every implementation version the organization
	// sees that this Forge can read (its engines met), by implementationKey.
	Implementations map[string]*Implementation
	// Unreadable maps an implementation id with a stored row that can't be
	// decoded to why. Effects fail closed on it (effect-consent.md, "An
	// unreadable row fails closed").
	Unreadable map[string]string
	// classIDs maps a resolver class, normalized (NormalizeResolverClass),
	// to the implementation ids that have it, readable or not.
	classIDs map[string][]string
	// versions is what a profile is chosen from at another version of its
	// implementation (implementation-version-per-launch.md).
	versions catalogVersions
	// System maps a provided type to its system default
	// (dependency-defaults.md, "System defaults").
	System map[string]*SystemDefault
	// Virtual holds the profiles system defaults give that aren't stored
	// yet, by id, and virtualRows the rows a launch stores for them.
	Virtual     map[string]*Profile
	virtualRows map[string]*store.DependencyProfile
	// builtin holds the ids of built-in implementations.
	builtin map[string]bool
}

// LoadCatalog reads an organization's profiles, with their implementations,
// and its bindings: three queries, whatever the number of profiles.
func LoadCatalog(db store.DependencyStore, orgID string) (*Catalog, error) {
	rows, err := db.ListDependencyProfiles(orgID)
	if err != nil {
		return nil, err
	}
	impls, unreadable, skipped, addedAt, builtin, err := loadImplementations(db, orgID)
	if err != nil {
		return nil, err
	}
	checks, err := db.ListDependencyVersionChecks(orgID)
	if err != nil {
		return nil, err
	}
	catalog := &Catalog{
		OrgID: orgID, Profiles: map[string]*Profile{}, Problems: map[string]string{},
		Implementations: impls, Unreadable: map[string]string{}, classIDs: map[string][]string{},
		versions: newCatalogVersions(skipped, addedAt, checks),
		builtin:  builtin,
	}
	for _, impl := range impls {
		catalog.addClass(impl.ClassName, impl.ID)
	}
	for _, row := range unreadable {
		catalog.Unreadable[row.id] = row.reason
		catalog.addClass(row.className, row.id)
	}
	for i := range rows {
		profile, err := profileWith(&rows[i], impls[implementationKey(rows[i].ImplementationID, rows[i].ImplementationVersion)])
		if err != nil {
			catalog.Problems[rows[i].ID] = err.Error()
			continue
		}
		catalog.Profiles[profile.ID] = profile
		catalog.versions.rows[profile.ID] = &rows[i]
	}
	if catalog.Bindings, err = db.ListDependencyBindings(orgID); err != nil {
		return nil, err
	}
	catalog.computeSystemDefaults()
	return catalog, nil
}

// LoadProfile reads one profile with its implementation.
func LoadProfile(db store.DependencyStore, orgID, id string) (*Profile, error) {
	row, err := db.GetDependencyProfile(orgID, id)
	if err != nil {
		return nil, err
	}
	implRow, err := db.GetOrgDependencyImplementation(orgID, row.ImplementationID, row.ImplementationVersion)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	var impl *Implementation
	if implRow != nil {
		if impl, err = FromRecord(implRow); err != nil {
			return nil, err
		}
	}
	return profileWith(row, impl)
}

// unreadableRow is a stored implementation row that can't be decoded.
type unreadableRow struct {
	id, className, reason string
}

// loadImplementations reads every implementation an organization sees, by
// implementationKey. One that can't be decoded is left out and returned in
// unreadable. skipped lists, per id, the stored versions left out (unreadable,
// or engines this Forge doesn't meet), and addedAt says when each readable
// version is stored. builtin holds the ids of built-in implementations.
func loadImplementations(db store.DependencyStore, orgID string) (map[string]*Implementation, []unreadableRow, map[string][]string, map[string]time.Time, map[string]bool, error) {
	rows, err := db.ListOrgDependencyImplementations(orgID, "")
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	builtin := map[string]bool{}
	out := make(map[string]*Implementation, len(rows))
	var unreadable []unreadableRow
	skipped := map[string][]string{}
	addedAt := map[string]time.Time{}
	for i := range rows {
		impl, err := FromRecord(&rows[i])
		if err != nil {
			unreadable = append(unreadable, unreadableRow{id: rows[i].ID, className: rows[i].ClassName, reason: err.Error()})
			skipped[rows[i].ID] = append(skipped[rows[i].ID], rows[i].Version)
			continue
		}
		// A version whose engines this Forge doesn't meet is left out
		// (compatibility-policy.md, catalog filtering).
		if impl.ForgeAccepts() {
			out[implementationKey(impl.ID, impl.Version)] = impl
			addedAt[implementationKey(impl.ID, impl.Version)] = rows[i].AddedAt
			if rows[i].Source == SourceBuiltin {
				builtin[impl.ID] = true
			}
		} else {
			skipped[impl.ID] = append(skipped[impl.ID], impl.Version)
		}
	}
	return out, unreadable, skipped, addedAt, builtin, nil
}

func implementationKey(id, version string) string { return id + "@" + version }

// profileWith builds a profile from its row and implementation; a nil
// implementation is a profile that can't be used.
func profileWith(row *store.DependencyProfile, impl *Implementation) (*Profile, error) {
	if impl == nil {
		return nil, fmt.Errorf("profile %q uses implementation %s %s, which isn't installed", row.ID, row.ImplementationID, row.ImplementationVersion)
	}
	return BuildProfile(row, impl)
}

// BuildProfile combines a profile row with its implementation. A profile's
// credentials are the implementation's plus its own.
func BuildProfile(row *store.DependencyProfile, impl *Implementation) (*Profile, error) {
	profile := &Profile{
		ID: row.ID, DisplayName: row.DisplayName, Description: row.Description, Provider: row.Provider,
		ImplementationID: impl.ID, ImplementationVersion: impl.Version,
		ClassName: impl.ClassName, ProvidedType: impl.ProvidedType, Package: impl.Package,
		Capabilities: append([]string{}, impl.Capabilities...),
		Aliases:      append([]string{}, row.Aliases...),
		Properties:   map[string]interface{}{},
		Needs:        append([]ImplementationNeed{}, impl.Needs...),
	}
	for i := range profile.Needs {
		if name := profile.Needs[i].KeyFromProperty; name != "" {
			profile.Needs[i].DefaultKey = impl.PropertyDefault(name)
		}
	}
	if len(row.Capabilities) > 0 {
		// A profile narrows what its implementation can do; it can't claim
		// more than the implementation or one of its presets has.
		if extra := CapabilitiesBeyond(row.Capabilities, AllowedCapabilities(impl)); len(extra) > 0 {
			return nil, fmt.Errorf("profile %q claims capabilities %s, which implementation %s %s doesn't have", row.ID, strings.Join(extra, ", "), impl.ID, impl.Version)
		}
		profile.Capabilities = append([]string{}, row.Capabilities...)
	}
	if strings.TrimSpace(profile.DisplayName) == "" {
		profile.DisplayName = row.ID
	}
	if len(row.Properties) > 0 && string(row.Properties) != "null" {
		if err := json.Unmarshal(row.Properties, &profile.Properties); err != nil {
			return nil, fmt.Errorf("profile %q properties: %w", row.ID, err)
		}
	}
	var own protocol.CredentialRequirements
	if len(row.Requirements) > 0 && string(row.Requirements) != "null" {
		if err := json.Unmarshal(row.Requirements, &own); err != nil {
			return nil, fmt.Errorf("profile %q requirements: %w", row.ID, err)
		}
	}
	requirements, err := MergeRequirements(impl.Requirements, own)
	if err != nil {
		return nil, fmt.Errorf("profile %q requirements: %w", row.ID, err)
	}
	profile.Requirements = requirements
	return profile, nil
}

// AllowedCapabilities are the capabilities a profile of an implementation
// may claim: the implementation's and its presets', once each. Saving a
// profile, moving it to a version, a launch-time version and a default all
// apply this one rule (profile-schema.md, "One capability rule").
func AllowedCapabilities(impl *Implementation) []string {
	out := []string{}
	add := func(values []string) {
		for _, value := range values {
			if !slices.Contains(out, value) {
				out = append(out, value)
			}
		}
	}
	add(impl.Capabilities)
	for i := range impl.Presets {
		add(impl.Presets[i].Capabilities)
	}
	return out
}

// CapabilitiesBeyond lists the capabilities in have that allowed doesn't
// hold, compared as needs compare them (registry.HasCapabilities).
func CapabilitiesBeyond(have, allowed []string) []string {
	var out []string
	for _, capability := range have {
		if !registry.HasCapabilities(allowed, []string{capability}) {
			out = append(out, capability)
		}
	}
	return out
}

// MergeRequirements joins credential requirements; a secret or provider
// declared twice must use the same label.
func MergeRequirements(parts ...protocol.CredentialRequirements) (protocol.CredentialRequirements, error) {
	out := protocol.NewCredentialRequirements()
	secrets := map[string]int{}
	providers := map[string]int{}
	for _, part := range parts {
		part.Normalize()
		for _, secret := range part.Secrets {
			if i, ok := secrets[secret.Key]; ok {
				if out.Secrets[i].Label != secret.Label {
					return out, fmt.Errorf("secret %q is labelled %q and %q", secret.Key, out.Secrets[i].Label, secret.Label)
				}
				continue
			}
			secrets[secret.Key] = len(out.Secrets)
			out.Secrets = append(out.Secrets, secret)
		}
		for _, need := range part.OAuth {
			if i, ok := providers[need.Provider]; ok {
				existing := &out.OAuth[i]
				for _, scope := range need.Scopes {
					if !containsFold(existing.Scopes, scope) {
						existing.Scopes = append(existing.Scopes, scope)
					}
				}
				sort.Strings(existing.Scopes)
				continue
			}
			providers[need.Provider] = len(out.OAuth)
			out.OAuth = append(out.OAuth, need)
		}
	}
	out.Normalize()
	return out, out.Validate()
}

// bindingFor finds the profile bound to a need at a level. A typed need takes
// the binding for its type, else the key's untyped binding. An untyped need
// takes the key's untyped binding, else the only typed one; several typed
// bindings and no untyped one are ambiguous, reported as the problem.
// appID is used at the app level only.
func (c *Catalog) bindingFor(level, appID string, need registry.Need) (profileID, problem string) {
	var untyped string
	var typed []store.DependencyBinding
	for _, binding := range c.bindingsAt(level, appID) {
		if binding.AgentID != "" || binding.Key != need.Key {
			continue
		}
		switch {
		case binding.Type == "":
			untyped = binding.ProfileID
		case need.Type == "" || binding.Type == need.Type:
			typed = append(typed, binding)
		}
	}
	switch {
	case need.Type != "" && len(typed) > 0:
		return typed[0].ProfileID, ""
	case untyped != "":
		return untyped, ""
	case len(typed) == 1:
		return typed[0].ProfileID, ""
	case len(typed) > 1:
		types := make([]string, 0, len(typed))
		for _, binding := range typed {
			types = append(types, binding.Type)
		}
		return "", fmt.Sprintf("the %s bindings of %q are for several types (%s) and the need names none", level, need.Key, strings.Join(types, ", "))
	}
	return "", ""
}

// fit returns the profile if it can satisfy the need, else why not: it
// doesn't exist or can't be used, provides another type, or lacks one of
// the need's capabilities.
func (c *Catalog) fit(profileID string, need registry.Need) (*Profile, string) {
	profile := c.Lookup(profileID)
	if profile == nil {
		if problem, known := c.Problems[profileID]; known {
			return nil, problem
		}
		return nil, fmt.Sprintf("profile %q doesn't exist", profileID)
	}
	if need.Type != "" && profile.ProvidedType != need.Type {
		return nil, fmt.Sprintf("profile %q provides %s, not %s", profileID, profile.ProvidedType, need.Type)
	}
	if !registry.HasCapabilities(profile.Capabilities, need.Capabilities) {
		return nil, fmt.Sprintf("profile %q lacks capabilities %s (it has %s)", profileID,
			strings.Join(need.Capabilities, ", "), strings.Join(profile.Capabilities, ", "))
	}
	return profile, ""
}

// AgentInput is one agent whose needs are resolved.
type AgentInput struct {
	ID string
	// DefaultsID is the id the app's agent defaults name the agent by, when
	// it isn't ID: an app update that keeps an agent's id from a version
	// that named it otherwise (guild.AppAgentIDsKey).
	DefaultsID string
	Name       string
	ClassName  string
	// Needs are the class's and the agent's plugins' needs.
	Needs []registry.Need
	// Explicit holds the keys already bound in the agent's dependency_map:
	// launch selections, or a spec that names a dependency itself.
	Explicit map[string]protocol.DependencySpec
	// LaunchProfiles maps a key bound at launch to the profile chosen.
	LaunchProfiles map[string]string
	// LaunchVersions maps a key bound at launch to the implementation
	// version a stored spec recorded for it: the version is kept, not
	// chosen again.
	LaunchVersions map[string]string
	// Lock is what the agent's lock pins, which the version of each profile
	// it is bound to must fit; nil for an agent without a lock, which gets
	// each profile's saved version.
	Lock *LockPins
	// Limits holds, by key, what a launch field left unchanged allows the
	// agent's need: a default it doesn't allow is passed over.
	Limits map[string]FieldLimit
}

// FieldLimit is what a launch field allows the need it targets: the
// profiles it lists and the capabilities it asks for. Left unchanged, the
// field follows the defaults, but only those it allows
// (dependency-defaults.md, "Launch").
type FieldLimit struct {
	Field        string   `json:"field"`
	Profiles     []string `json:"profiles,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
}

// Problem says why the field doesn't allow the profile, or "".
func (l FieldLimit) Problem(profile *Profile) string {
	if len(l.Profiles) > 0 && !containsFold(l.Profiles, profile.ID) {
		return fmt.Sprintf("launch field %q allows only %s", l.Field, strings.Join(l.Profiles, ", "))
	}
	for _, capability := range l.Capabilities {
		if !containsFold(profile.Capabilities, capability) {
			return fmt.Sprintf("launch field %q asks for capability %s", l.Field, capability)
		}
	}
	return ""
}

// ChoiceKey is the key of Input.Choices for a need's key and type.
func ChoiceKey(key, providedType string) string { return key + "\x00" + providedType }

// Input is what a guild's needs are resolved against.
type Input struct {
	App    *protocol.AppRef
	Agents []AgentInput
	// GuildExplicit holds the keys the guild's dependency_map already binds.
	GuildExplicit map[string]protocol.DependencySpec
	// Preferred maps a need key to the implementation the app prefers.
	Preferred map[string]string
	// Choices maps a need's key and type (ChoiceKey) to the profile chosen
	// for this launch in its requirements step. It serves every need of the
	// key and type, agents', resolvers' and shared ones alike, before any
	// default.
	Choices map[string]string
}

// BoundNeed is a need and the profile it resolved to.
type BoundNeed struct {
	AgentID   string
	Need      registry.Need
	Level     string
	ProfileID string
	// ImplementationVersion is the version of the profile's implementation
	// the need is bound to: the profile's saved version, or another stored
	// version that fits the agent's lock.
	ImplementationVersion string
	// Spec is what the need resolves to, with the implementation version.
	// Bound at app or org level, it goes into the guild's dependency_map
	// unless the key collides.
	Spec protocol.DependencySpec
	// Package is the resolver's package, installed into the agent's
	// environment.
	Package string
	// Via names the profile whose resolver injects this need, for a
	// resolver's own need.
	Via string
	// Match says how a need not chosen at launch found its profile: a key
	// default, a type default or the system default.
	Match string
	// Virtual is set when the profile is a system default's not yet
	// stored: the launch stores it.
	Virtual bool
}

// NoFittingVersion says why a need is unbound when its binding's profile
// has no stored version that fits an agent's lock.
type NoFittingVersion struct {
	ProfileID   string
	ProfileName string
	// ImplementationID is the profile's implementation, SavedVersion the
	// version it names, and VersionsConsidered every stored version of the
	// implementation, oldest first.
	ImplementationID   string
	SavedVersion       string
	VersionsConsidered []string
	// AppID and AppVersion are the app version whose lock no version fits.
	AppID      string
	AppVersion string
}

// UnboundNeed is a need no level binds.
type UnboundNeed struct {
	Need                    registry.Need
	AgentIDs                []string
	AgentNames              []string
	PreferredImplementation string
	// Via lists the profiles whose resolvers need it; empty when only
	// agents do. One binding of the key serves the agents and every one.
	Via []string
	// ViaNames are the display names of the profiles in Via.
	ViaNames []string
	// Reasons say why bindings that exist for the key don't fit the need.
	Reasons []string
	// NoFittingVersion is set when a binding's profile is passed over
	// because none of its stored versions fits an agent's lock.
	NoFittingVersion *NoFittingVersion
	// Limits are the launch fields left unchanged that target the need: a
	// choice for it must be one they allow.
	Limits []FieldLimit `json:"-"`
}

// AllowedChoices narrows a need's choices to those its launch fields allow:
// with the fields' capabilities asked of every choice (Choices takes them
// with the need's), a field listing profiles keeps only those profiles and
// the presets set up under those ids.
func AllowedChoices(choices []Choice, limits []FieldLimit) []Choice {
	out := choices[:0:0]
	for _, choice := range choices {
		allowed := true
		for _, limit := range limits {
			if len(limit.Profiles) == 0 {
				continue
			}
			id := choice.ProfileID
			if choice.Kind == ChoicePreset {
				id = choice.Preset
			}
			if id == "" || !containsFold(limit.Profiles, id) {
				allowed = false
				break
			}
		}
		if allowed {
			out = append(out, choice)
		}
	}
	return out
}

// Resolution is how a guild's needs are bound.
type Resolution struct {
	Bound   []BoundNeed
	Unbound []UnboundNeed
	// VirtualRows holds, by id, the rows of the virtual profiles Bound
	// names: a launch stores them (StoreVirtualProfiles).
	VirtualRows map[string]*store.DependencyProfile `json:"-"`
}

// maxSharedRounds bounds how often Resolve goes over the agents again when it
// finds more agents sharing a guild-scoped need.
const maxSharedRounds = 4

// Resolve binds every agent's needs: a key the agent or the guild already
// binds is kept; a launch choice binds an agent-scoped need; any other need
// takes the app's binding, then the organization's default. A binding whose
// profile doesn't fit the need (type or capabilities) is passed over for the
// next level, and a need nothing fits is unbound, with the reasons. A
// resolver's own needs are resolved the same way, recursively; a cycle is an
// error, and so is a launch choice for a shared need or one that doesn't fit.
//
// Each need is bound to a version of its profile's implementation that fits
// the agent's lock (implementation-version-per-launch.md): the saved version
// if it fits, else the newest stored version that fits. A need shared by the
// whole guild gets one version, which must fit every agent that shares it.
func Resolve(catalog *Catalog, in Input) (*Resolution, error) {
	locks := map[string]*LockPins{}
	groups := map[string][]string{}
	sharedCaps := map[string][]string{}
	for _, agent := range in.Agents {
		locks[agent.ID] = agent.Lock
		for _, need := range agent.Needs {
			if need.Shared() {
				sharedCaps[need.Key] = joinScopes(sharedCaps[need.Key], need.Capabilities)
				if !containsString(groups[need.Key], agent.ID) {
					groups[need.Key] = append(groups[need.Key], agent.ID)
				}
			}
		}
	}
	for round := 1; ; round++ {
		r := &resolver{catalog: catalog, in: in, res: &Resolution{}, unbound: map[string]*UnboundNeed{}, shared: map[string][]*LockPins{},
			sharedCaps: sharedCaps, perKeyUse: map[string]string{}}
		if in.App != nil {
			r.appID = in.App.ID
		}
		for key, ids := range groups {
			for _, id := range ids {
				r.shared[key] = append(r.shared[key], locks[id])
			}
		}
		r.reservePerKey()
		for _, agent := range in.Agents {
			for _, need := range agent.Needs {
				if err := r.walk(agent, need, "", nil); err != nil {
					return nil, err
				}
			}
		}
		// A resolver's own shared need is found only by walking: when it
		// adds an agent to a shared need, go over the agents again.
		grown := false
		for _, bound := range r.res.Bound {
			if bound.Level != LevelLaunch && bound.Need.Shared() && !containsString(groups[bound.Need.Key], bound.AgentID) {
				groups[bound.Need.Key] = append(groups[bound.Need.Key], bound.AgentID)
				grown = true
			}
		}
		if grown && round < maxSharedRounds {
			continue
		}
		keys := make([]string, 0, len(r.unbound))
		for key := range r.unbound {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			r.res.Unbound = append(r.res.Unbound, *r.unbound[key])
		}
		return r.res, nil
	}
}

type resolver struct {
	catalog *Catalog
	in      Input
	appID   string
	res     *Resolution
	unbound map[string]*UnboundNeed
	// shared holds, per key of a guild-scoped need, the locks of every agent
	// that shares it.
	shared map[string][]*LockPins
	// sharedCaps holds, per key of a guild-scoped need, the capabilities
	// every agent sharing it asks for: the need is resolved against them
	// all, so one key never splits into per-agent profiles.
	sharedCaps map[string][]string
	// perKeyUse maps an agent and a profile of a per-key implementation to
	// the key it serves.
	perKeyUse map[string]string
}

// reservePerKey records, before any need is walked, the profiles of
// per-key implementations that launch choices and key defaults give an
// agent's needs: those name their key, so a type or system default walked
// earlier must not take the profile for another key of the agent. Without
// it, which key kept its store depended on the order of the needs.
func (r *resolver) reservePerKey() {
	for _, agent := range r.in.Agents {
		for _, need := range agent.Needs {
			for _, profileID := range r.namedProfiles(agent, need) {
				profile, problem := r.catalog.fit(profileID, need)
				if problem != "" || profile == nil {
					continue
				}
				if r.catalog.perKey(profile) {
					use := agent.ID + "\x00" + profile.ID
					if _, taken := r.perKeyUse[use]; !taken {
						r.perKeyUse[use] = need.Key
					}
				}
				break
			}
		}
	}
}

// namedProfiles are the profiles that name a need's key, in the order the
// need tries them: its launch choice, a choice for this launch, agent
// defaults, then key defaults.
func (r *resolver) namedProfiles(agent AgentInput, need registry.Need) []string {
	if profileID, ok := agent.LaunchProfiles[need.Key]; ok {
		return []string{profileID}
	}
	var out []string
	for _, step := range defaultSteps {
		if step.match != MatchKey && step.match != MatchAgent {
			continue
		}
		if profileID, problem := r.stepProfile(step.level, step.match, agent, need); problem == "" && profileID != "" {
			out = append(out, profileID)
		}
	}
	return out
}

// walk binds one need. via is the profile whose resolver needs it; chain
// lists the implementations walked through, for finding cycles.
func (r *resolver) walk(agent AgentInput, need registry.Need, via string, chain []string) error {
	if profileID, ok := agent.LaunchProfiles[need.Key]; ok && via == "" {
		return r.bindLaunch(agent, need, profileID, chain)
	}
	if _, ok := agent.Explicit[need.Key]; ok {
		return nil
	}
	// The guild's own binding of the key serves the need, unless it is
	// known to provide another type: the need is then bound for the agent.
	if spec, ok := r.in.GuildExplicit[need.Key]; ok && (spec.ProvidedType == "" || need.Type == "" || spec.ProvidedType == need.Type) {
		return nil
	}
	if need.Shared() {
		need.Capabilities = joinScopes(need.Capabilities, r.sharedCaps[need.Key])
	}
	profile, level, match, reasons, noFit, err := r.boundVersion(agent, need, via, chain)
	if err != nil {
		return err
	}
	if profile != nil {
		return r.bind(agent, need, profile, level, match, via, chain)
	}
	r.markUnbound(agent, need, via, reasons, noFit)
	return nil
}

// defaultSteps are the defaults a need not chosen at launch is resolved
// against, in order (agent-and-personal-defaults.md, "Which default
// applies"): a choice for this launch, then agent defaults, key defaults and
// type defaults, at each the person's own for the app first, the app's before
// the organization's, then the type's system default.
var defaultSteps = []struct{ level, match string }{
	{LevelChoice, MatchKey},
	{LevelPersonal, MatchAgent}, {LevelApp, MatchAgent},
	{LevelPersonal, MatchKey}, {LevelApp, MatchKey}, {LevelOrg, MatchKey},
	{LevelPersonal, MatchType}, {LevelApp, MatchType}, {LevelOrg, MatchType},
	{LevelSystem, MatchSystem},
}

// stepProfile is the profile one step gives a need, or why it gives none.
func (r *resolver) stepProfile(level, match string, agent AgentInput, need registry.Need) (profileID, problem string) {
	if (level == LevelApp || level == LevelPersonal) && r.appID == "" {
		return "", ""
	}
	switch {
	case level == LevelChoice:
		return r.in.Choices[ChoiceKey(need.Key, need.Type)], ""
	case match == MatchAgent:
		profileID = r.catalog.agentBindingFor(level, r.appID, agent.defaultsID(), need)
	case match == MatchKey:
		return r.catalog.bindingFor(level, r.appID, need)
	case match == MatchType:
		return r.catalog.typeBindingFor(level, r.appID, need), ""
	case match == MatchSystem:
		if def := r.catalog.System[need.Type]; def != nil && need.Type != "" {
			return def.ProfileID, def.Problem
		}
		return "", ""
	}
	// An agent's default can't split a need agents share: one binding
	// serves them all.
	if match == MatchAgent && profileID != "" && need.Shared() {
		return "", fmt.Sprintf("%q is shared by the app's agents, so one agent's default can't set it", need.Key)
	}
	return profileID, ""
}

// defaultsID is the id agent defaults name the agent by.
func (a AgentInput) defaultsID() string {
	if a.DefaultsID != "" {
		return a.DefaultsID
	}
	return a.ID
}

// stepLabel names a step in the reasons a need is unbound.
func stepLabel(level, match string) string {
	if level == LevelChoice {
		return "choice for this launch"
	}
	if level == LevelPersonal {
		return "your " + match + " default"
	}
	switch match {
	case MatchAgent:
		return "agent default"
	case MatchType:
		return level + " type default"
	case MatchSystem:
		return "system default"
	}
	return level + " binding"
}

// boundVersion is the first default whose profile has a version that fits
// the need for the agent. reasons say why the defaults passed over don't fit,
// and noFit is set when one was passed over for its versions.
func (r *resolver) boundVersion(agent AgentInput, need registry.Need, via string, chain []string) (profile *Profile, level, match string, reasons []string, noFit *NoFittingVersion, err error) {
	// A launch field left unchanged limits its agent's own need, not a
	// resolver's need of the same key.
	limit, limited := agent.Limits[need.Key]
	limited = limited && via == ""
	for _, step := range defaultSteps {
		profileID, problem := r.stepProfile(step.level, step.match, agent, need)
		if problem == "" && profileID == "" {
			continue
		}
		var chosen *Profile
		var missing *NoFittingVersion
		if problem == "" {
			chosen, problem, missing, err = r.choose(profileID, agent, need, chain)
			if err != nil {
				return nil, "", "", nil, nil, err
			}
		}
		if problem == "" && limited {
			problem = limit.Problem(chosen)
		}
		if problem == "" && step.match != MatchKey && step.match != MatchAgent {
			problem = r.perKeyProblem(agent, need, chosen)
		}
		if problem != "" {
			reasons = append(reasons, stepLabel(step.level, step.match)+": "+problem)
			if noFit == nil {
				noFit = missing
			}
			continue
		}
		return chosen, step.level, step.match, reasons, nil, nil
	}
	return nil, "", "", reasons, noFit, nil
}

// perKeyProblem says why a type or system default can't serve the need: its
// profile's implementation keeps storage by agent, not by key, and another
// key of the agent already uses the profile.
func (r *resolver) perKeyProblem(agent AgentInput, need registry.Need, profile *Profile) string {
	if !r.catalog.perKey(profile) {
		return ""
	}
	if key, ok := r.perKeyUse[agent.ID+"\x00"+profile.ID]; ok && key != need.Key {
		return fmt.Sprintf("profile %q already serves %q of agent %q, and %s keeps one store per agent, so a second key would share it", profile.ID, key, agent.Name, profile.ImplementationID)
	}
	return ""
}

// bind records a need's profile, from a launch choice (match empty) or a
// default, and walks the needs of its resolver. A per-key profile is
// recorded against the key it serves, and a system default's profile not
// yet stored is one the launch stores, however it was chosen.
func (r *resolver) bind(agent AgentInput, need registry.Need, profile *Profile, level, match, via string, chain []string) error {
	if r.catalog.perKey(profile) {
		if _, ok := r.perKeyUse[agent.ID+"\x00"+profile.ID]; !ok {
			r.perKeyUse[agent.ID+"\x00"+profile.ID] = need.Key
		}
	}
	if profile.Virtual {
		if r.res.VirtualRows == nil {
			r.res.VirtualRows = map[string]*store.DependencyProfile{}
		}
		r.res.VirtualRows[profile.ID] = r.catalog.VirtualRow(profile.ID)
	}
	r.res.Bound = append(r.res.Bound, BoundNeed{
		AgentID: agent.ID, Need: need, Level: level, ProfileID: profile.ID, ImplementationVersion: profile.ImplementationVersion,
		Spec: profile.BoundSpec(), Package: profile.Package, Via: via, Match: match, Virtual: profile.Virtual,
	})
	return r.walkResolverNeeds(agent, need, profile, chain)
}

// DefaultFor is what a need gets when nothing is chosen for it at launch, by
// the steps Resolve takes: the profile, its level and how it matched, empty
// when the need is unbound. No agent's lock is applied: a launch resolves
// again, with them (a launch field's default, which shows this, isn't sent
// unless changed).
func (c *Catalog) DefaultFor(appID string, need registry.Need) (profile *Profile, level, match string) {
	r := &resolver{catalog: c, appID: appID, res: &Resolution{}, unbound: map[string]*UnboundNeed{},
		shared: map[string][]*LockPins{}, sharedCaps: map[string][]string{}, perKeyUse: map[string]string{}}
	agent := AgentInput{ID: "", Name: "", Explicit: map[string]protocol.DependencySpec{}, LaunchProfiles: map[string]string{}}
	chosen, level, match, _, _, err := r.boundVersion(agent, need, "", nil)
	if err != nil || chosen == nil {
		return nil, "", ""
	}
	return chosen, level, match
}

// bindLaunch binds a need to the profile chosen for it at launch. Only an
// agent-scoped need is bound at launch (a shared one binds once, at app or
// organization level), and the profile must fit it. A version a stored spec
// recorded for the key is kept while it is stored.
func (r *resolver) bindLaunch(agent AgentInput, need registry.Need, profileID string, chain []string) error {
	if need.Shared() {
		return SpecErrorf("need %q of agent %q is used at guild or organization scope; it is bound for the app or the organization, not chosen at launch", need.Key, agent.Name)
	}
	if recorded := agent.LaunchVersions[need.Key]; recorded != "" {
		if profile := r.catalog.ProfileAt(profileID, recorded); profile != nil {
			if _, problem := r.catalog.fit(profileID, need); problem == "" {
				return r.bind(agent, need, profile, LevelLaunch, "", "", chain)
			}
		}
	}
	profile, problem, _, err := r.choose(profileID, agent, need, chain)
	if err != nil {
		return err
	}
	if problem != "" {
		return SpecErrorf("need %q of agent %q can't use the profile chosen at launch: %s", need.Key, agent.Name, problem)
	}
	return r.bind(agent, need, profile, LevelLaunch, "", "", chain)
}

// walkResolverNeeds walks the needs of a bound profile's resolver, for the
// same agent.
func (r *resolver) walkResolverNeeds(agent AgentInput, need registry.Need, profile *Profile, chain []string) error {
	if len(profile.Needs) == 0 {
		return nil
	}
	if containsString(chain, profile.ImplementationID) {
		return SpecErrorf("dependency cycle: %s needs %s again", strings.Join(append(chain, profile.ImplementationID), " -> "), profile.ImplementationID)
	}
	chain = append(append([]string(nil), chain...), profile.ImplementationID)
	for _, child := range profile.Needs {
		// An optional need is never bound for the resolver's sake: the
		// resolver uses the key only when another need of the agent or
		// guild binds it, so it brings no profile, credentials or packages
		// of its own.
		if child.Optional {
			continue
		}
		key, err := child.keyFor(profile)
		if err != nil {
			return err
		}
		if err := r.walk(agent, registry.Need{Key: key, Type: child.Type, Scopes: need.Scopes}, profile.ID, chain); err != nil {
			return err
		}
	}
	return nil
}

// ResolvedNeeds is the profile's resolver needs with each key read from
// its property where the implementation names one (key_from_property), so
// two profiles compare by the keys their resolvers inject under. An unset
// property takes the schema's default; it fails when there is none.
func (p *Profile) ResolvedNeeds() ([]ImplementationNeed, error) {
	out := make([]ImplementationNeed, 0, len(p.Needs))
	for _, need := range p.Needs {
		key, err := need.keyFor(p)
		if err != nil {
			return nil, err
		}
		out = append(out, ImplementationNeed{Key: key, Type: need.Type, Optional: need.Optional})
	}
	return out, nil
}

// keyFor is the key a resolver's need is injected under for a profile.
func (n ImplementationNeed) keyFor(profile *Profile) (string, error) {
	if n.KeyFromProperty == "" {
		return n.Key, nil
	}
	raw, set := profile.Properties[n.KeyFromProperty]
	value, _ := raw.(string)
	if !set || raw == nil {
		// The resolver falls back to its settings' default, which the
		// schema states.
		value = n.DefaultKey
	}
	if strings.TrimSpace(value) == "" {
		return "", SpecErrorf("profile %q names its %s dependency in property %q, which is empty", profile.ID, n.Type, n.KeyFromProperty)
	}
	return value, nil
}

func (r *resolver) markUnbound(agent AgentInput, need registry.Need, via string, reasons []string, noFit *NoFittingVersion) {
	// One entry per key and type: a binding of the key serves the agents
	// and the resolvers that need it alike.
	id := need.Key + "\x00" + need.Type
	entry, ok := r.unbound[id]
	if !ok {
		entry = &UnboundNeed{Need: need, PreferredImplementation: r.in.Preferred[need.Key]}
		entry.Need.Scopes = nil
		entry.Need.Capabilities = nil
		r.unbound[id] = entry
	}
	entry.Need.Scopes = joinScopes(entry.Need.Scopes, need.Scopes)
	entry.Need.Capabilities = joinScopes(entry.Need.Capabilities, need.Capabilities)
	if via != "" && !containsString(entry.Via, via) {
		name := via
		if profile := r.catalog.Lookup(via); profile != nil && profile.DisplayName != "" {
			name = profile.DisplayName
		}
		entry.Via = append(entry.Via, via)
		entry.ViaNames = append(entry.ViaNames, name)
	}
	for _, reason := range reasons {
		if !containsString(entry.Reasons, reason) {
			entry.Reasons = append(entry.Reasons, reason)
		}
	}
	if entry.NoFittingVersion == nil && noFit != nil {
		copied := *noFit
		entry.NoFittingVersion = &copied
	}
	if !containsString(entry.AgentIDs, agent.ID) {
		entry.AgentIDs = append(entry.AgentIDs, agent.ID)
		entry.AgentNames = append(entry.AgentNames, agent.Name)
	}
	if limit, ok := agent.Limits[need.Key]; ok && via == "" {
		entry.Limits = append(entry.Limits, limit)
	}
}

// NeededVia reports whether profileID's resolver needs it.
func (u UnboundNeed) NeededVia(profileID string) bool { return containsString(u.Via, profileID) }

// BoundOnce reports whether the need is bound for the app or the
// organization rather than chosen at launch: a shared need, or one a
// resolver injects.
func (u UnboundNeed) BoundOnce() bool { return u.Need.Shared() || len(u.Via) > 0 }

// ProfilesByAgent lists, per agent id, the profiles its needs are bound to.
func (r *Resolution) ProfilesByAgent() map[string][]string {
	out := map[string][]string{}
	for _, bound := range r.Bound {
		if !containsString(out[bound.AgentID], bound.ProfileID) {
			out[bound.AgentID] = append(out[bound.AgentID], bound.ProfileID)
		}
	}
	for id := range out {
		sort.Strings(out[id])
	}
	return out
}

// PackagesByAgent lists, per agent id, the resolver packages its bindings
// need.
func (r *Resolution) PackagesByAgent() map[string][]string {
	out := map[string][]string{}
	for _, bound := range r.Bound {
		if bound.Package != "" && !containsString(out[bound.AgentID], bound.Package) {
			out[bound.AgentID] = append(out[bound.AgentID], bound.Package)
		}
	}
	for id := range out {
		sort.Strings(out[id])
	}
	return out
}

// Apply writes the resolved bindings into a guild spec. Launch bindings go
// into the agent's dependency_map. App and org bindings go into the guild's,
// unless agents bind one key to different specs: then each of those agents
// gets the binding in its own map. The spec's agents must be the ones the
// resolution was made for.
func (r *Resolution) Apply(spec *protocol.GuildSpec) {
	if spec.DependencyMap == nil {
		spec.DependencyMap = map[string]protocol.DependencySpec{}
	}
	agents := map[string]*protocol.AgentSpec{}
	for i := range spec.Agents {
		if spec.Agents[i].DependencyMap == nil {
			spec.Agents[i].DependencyMap = map[string]protocol.DependencySpec{}
		}
		agents[spec.Agents[i].ID] = &spec.Agents[i]
	}
	shared := map[string][]BoundNeed{}
	var keys []string
	for _, bound := range r.Bound {
		agent := agents[bound.AgentID]
		if agent == nil {
			continue
		}
		if bound.Level == LevelLaunch {
			agent.DependencyMap[bound.Need.Key] = bound.Spec
			continue
		}
		if _, ok := shared[bound.Need.Key]; !ok {
			keys = append(keys, bound.Need.Key)
		}
		shared[bound.Need.Key] = append(shared[bound.Need.Key], bound)
	}
	sort.Strings(keys)
	for _, key := range keys {
		bindings := shared[key]
		same := true
		for _, bound := range bindings[1:] {
			if !reflect.DeepEqual(bound.Spec, bindings[0].Spec) {
				same = false
				break
			}
		}
		if existing, ok := spec.DependencyMap[key]; ok && !reflect.DeepEqual(existing, bindings[0].Spec) {
			same = false
		}
		if same {
			spec.DependencyMap[key] = bindings[0].Spec
			continue
		}
		for _, bound := range bindings {
			agents[bound.AgentID].DependencyMap[key] = bound.Spec
		}
	}
}

// ApplyToAgent writes the bindings of one agent added to a running guild
// into its own dependency_map, except those the guild's map already holds
// the same way.
func (r *Resolution) ApplyToAgent(agent *protocol.AgentSpec, guildMap map[string]protocol.DependencySpec) {
	if agent.DependencyMap == nil {
		agent.DependencyMap = map[string]protocol.DependencySpec{}
	}
	// The agent's launch choices win: a resolver's need of the same key,
	// bound from a default, reads the key from the agent's map too, so it
	// gets the choice as well, as it does in Apply.
	launch := map[string]bool{}
	for _, bound := range r.Bound {
		if bound.AgentID == agent.ID && bound.Level == LevelLaunch {
			launch[bound.Need.Key] = true
			agent.DependencyMap[bound.Need.Key] = bound.Spec
		}
	}
	for _, bound := range r.Bound {
		if bound.AgentID != agent.ID || bound.Level == LevelLaunch || launch[bound.Need.Key] {
			continue
		}
		if existing, ok := guildMap[bound.Need.Key]; ok && sameDependency(existing, bound.Spec) {
			continue
		}
		agent.DependencyMap[bound.Need.Key] = bound.Spec
	}
}

// sameDependency reports whether a stored guild entry is a binding's spec.
// A stored entry may have lost its type, and one stored before versions were
// recorded has none, so the type and the version count only when both carry
// one.
func sameDependency(stored, bound protocol.DependencySpec) bool {
	if stored.ProvidedType == "" || bound.ProvidedType == "" {
		stored.ProvidedType, bound.ProvidedType = "", ""
	}
	if stored.ImplementationVersion == "" || bound.ImplementationVersion == "" {
		stored.ImplementationVersion, bound.ImplementationVersion = "", ""
	}
	return reflect.DeepEqual(stored, bound)
}

// AddResolverPackages adds each agent's resolver packages to its
// environment: to its lock's resolvers when it is locked (installed
// constrained by the lock), else to its extra packages.
func (r *Resolution) AddResolverPackages(spec *protocol.GuildSpec) {
	packages := r.PackagesByAgent()
	for i := range spec.Agents {
		AddAgentResolverPackages(&spec.Agents[i], packages[spec.Agents[i].ID])
	}
}

// AddAgentResolverPackages adds resolver packages to one agent.
func AddAgentResolverPackages(agent *protocol.AgentSpec, packages []string) {
	for _, pkg := range packages {
		if agent.ForgeLock != nil {
			if !containsString(agent.ForgeLock.Resolvers, pkg) {
				agent.ForgeLock.Resolvers = append(agent.ForgeLock.Resolvers, pkg)
				sort.Strings(agent.ForgeLock.Resolvers)
			}
			continue
		}
		if !containsString(agent.ForgeExtraDeps, pkg) {
			agent.ForgeExtraDeps = append(agent.ForgeExtraDeps, pkg)
		}
	}
}

// Error describes the needs left unbound.
func (r *Resolution) Error() error {
	if len(r.Unbound) == 0 {
		return nil
	}
	parts := make([]string, 0, len(r.Unbound))
	for _, need := range r.Unbound {
		label := need.Need.Key
		if need.Need.Type != "" {
			label += " (" + need.Need.Type + ")"
		}
		if len(need.Need.Capabilities) > 0 {
			label += " with " + strings.Join(need.Need.Capabilities, ", ")
		}
		if len(need.Via) > 0 {
			label += " for profiles " + strings.Join(need.Via, ", ")
		}
		part := fmt.Sprintf("%s, needed by %s", label, strings.Join(need.AgentNames, ", "))
		if len(need.Reasons) > 0 {
			part += " (" + strings.Join(need.Reasons, "; ") + ")"
		}
		parts = append(parts, part)
	}
	return SpecErrorf("no binding for: %s", strings.Join(parts, "; "))
}

// joinScopes joins two lists of values, sorted and without repeats.
func joinScopes(a, b []string) []string {
	out := append([]string(nil), a...)
	for _, scope := range b {
		if !containsString(out, scope) {
			out = append(out, scope)
		}
	}
	sort.Strings(out)
	return out
}

func containsString(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}

func containsFold(values []string, value string) bool {
	for _, v := range values {
		if strings.EqualFold(strings.TrimSpace(v), strings.TrimSpace(value)) {
			return true
		}
	}
	return false
}
