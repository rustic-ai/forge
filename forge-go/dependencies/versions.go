package dependencies

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/version"
)

// Implementation version per launch (implementation-version-per-launch.md).
//
// A profile names one implementation version, its saved version. For an
// agent with a lock, a need bound to the profile takes the stored version of
// the profile's implementation that fits the lock: the saved version if it
// fits, else the newest stored version that fits, else none (the need is
// unbound, with NoFittingVersion). The whole profile is built from the chosen
// version (BuildProfile); the profile's own fields are kept.

// catalogVersions is what a catalog chooses versions from.
type catalogVersions struct {
	// rows are the stored rows of the catalog's usable profiles.
	rows map[string]*store.DependencyProfile
	// skipped lists, per implementation id, the stored versions this Forge
	// can't use: rows it can't read, and versions whose engines it doesn't
	// meet.
	skipped map[string][]string
	// addedAt says when each readable version was stored, by
	// implementationKey.
	addedAt map[string]time.Time
	// checks holds, per profile id, the state of the checks recorded for
	// versions stored after the profile was saved, by implementationKey.
	checks map[string]map[string]string
	cache  *versionCache
}

// versionCache holds the profiles built at another version, by profile id and
// implementationKey, and why one can't be built or its properties don't
// validate.
type versionCache struct {
	mu       sync.Mutex
	built    map[string]*Profile
	problems map[string]string
}

func newVersionCache() *versionCache {
	return &versionCache{built: map[string]*Profile{}, problems: map[string]string{}}
}

// initMu guards creating the parts of a catalog built without LoadCatalog
// (tests build catalogs by hand).
var initMu sync.Mutex

func newCatalogVersions(skipped map[string][]string, addedAt map[string]time.Time, checks []store.DependencyVersionCheck) catalogVersions {
	out := catalogVersions{
		rows: map[string]*store.DependencyProfile{}, skipped: skipped, addedAt: addedAt,
		checks: map[string]map[string]string{}, cache: newVersionCache(),
	}
	if out.skipped == nil {
		out.skipped = map[string][]string{}
	}
	if out.addedAt == nil {
		out.addedAt = map[string]time.Time{}
	}
	for _, check := range checks {
		if out.checks[check.ProfileID] == nil {
			out.checks[check.ProfileID] = map[string]string{}
		}
		out.checks[check.ProfileID][implementationKey(check.ImplementationID, check.ImplementationVersion)] = check.State
	}
	return out
}

func (v *catalogVersions) ensure() *versionCache {
	initMu.Lock()
	defer initMu.Unlock()
	if v.rows == nil {
		v.rows = map[string]*store.DependencyProfile{}
	}
	if v.cache == nil {
		v.cache = newVersionCache()
	}
	if v.checks == nil {
		v.checks = map[string]map[string]string{}
	}
	if v.addedAt == nil {
		v.addedAt = map[string]time.Time{}
	}
	if v.skipped == nil {
		v.skipped = map[string][]string{}
	}
	return v.cache
}

// BoundSpec is the dependency spec a need bound to the profile gets: Spec
// with the implementation version it was bound to.
func (p *Profile) BoundSpec() protocol.DependencySpec {
	spec := p.Spec()
	spec.ImplementationVersion = p.ImplementationVersion
	return spec
}

// Clone copies a catalog, so a caller can change its profiles, bindings or
// rows (a change being checked) without changing the catalog it came from.
func (c *Catalog) Clone() *Catalog {
	out := &Catalog{
		OrgID: c.OrgID, Profiles: map[string]*Profile{}, Problems: map[string]string{},
		Bindings: append([]store.DependencyBinding(nil), c.Bindings...), Implementations: c.Implementations,
		Personal:   append([]store.DependencyPersonalDefault(nil), c.Personal...),
		Unreadable: c.Unreadable, classIDs: c.classIDs, builtin: c.builtin,
	}
	for id, profile := range c.Profiles {
		out.Profiles[id] = profile
	}
	for id, problem := range c.Problems {
		out.Problems[id] = problem
	}
	out.versions = catalogVersions{
		rows: map[string]*store.DependencyProfile{}, skipped: c.versions.skipped, addedAt: c.versions.addedAt,
		checks: map[string]map[string]string{}, cache: newVersionCache(),
	}
	for id, row := range c.versions.rows {
		out.versions.rows[id] = row
	}
	for id, checks := range c.versions.checks {
		copied := map[string]string{}
		for key, state := range checks {
			copied[key] = state
		}
		out.versions.checks[id] = copied
	}
	out.RefreshSystemDefaults()
	return out
}

// WithImplementation is the catalog with impl stored for the organization:
// what adding it would leave, its system defaults included.
func (c *Catalog) WithImplementation(impl *Implementation) *Catalog {
	out := c.Clone()
	out.Implementations = make(map[string]*Implementation, len(c.Implementations)+1)
	for key, existing := range c.Implementations {
		out.Implementations[key] = existing
	}
	out.Implementations[implementationKey(impl.ID, impl.Version)] = impl
	out.classIDs = make(map[string][]string, len(c.classIDs)+1)
	for class, ids := range c.classIDs {
		out.classIDs[class] = append([]string(nil), ids...)
	}
	out.addClass(impl.ClassName, impl.ID)
	out.RefreshSystemDefaults()
	return out
}

// WithSavedProfile is the catalog with a profile saved now as row, built as
// profile: what a profile save or move would leave. Every version stored
// before it is then one the profile may be bound to, except those still
// waiting for the checks for new versions (PendingVersions).
func (c *Catalog) WithSavedProfile(row *store.DependencyProfile, profile *Profile) *Catalog {
	out := c.Clone()
	// A version waiting for its checks keeps waiting: the save checks the
	// saved version, not it.
	if pending := c.PendingVersions(profile.ID); len(pending) > 0 {
		if out.versions.checks[profile.ID] == nil {
			out.versions.checks[profile.ID] = map[string]string{}
		}
		for _, ver := range pending {
			out.versions.checks[profile.ID][implementationKey(profile.ImplementationID, ver)] = store.VersionCheckPending
		}
	}
	saved := *row
	saved.ImplementationVersion = profile.ImplementationVersion
	saved.UpdatedAt = time.Now().UTC()
	out.Profiles[profile.ID] = profile
	delete(out.Problems, profile.ID)
	out.versions.rows[profile.ID] = &saved
	out.RefreshSystemDefaults()
	return out
}

// WithPassedVersion is the catalog with a version of a profile's
// implementation counted as having passed the checks for new versions: what
// a check of that version resolves against.
func (c *Catalog) WithPassedVersion(profileID, implementationVersion string) *Catalog {
	out := c.Clone()
	profile := out.Profiles[profileID]
	if profile == nil {
		return out
	}
	if out.versions.checks[profileID] == nil {
		out.versions.checks[profileID] = map[string]string{}
	}
	out.versions.checks[profileID][implementationKey(profile.ImplementationID, implementationVersion)] = store.VersionCheckPassed
	return out
}

// ProfileRow is a usable profile's stored row, or nil.
func (c *Catalog) ProfileRow(profileID string) *store.DependencyProfile {
	return c.versions.rows[profileID]
}

// ProfileAt is the profile built from a version of its implementation: the
// profile itself at its saved version (or ver empty), else the profile's row
// with that stored version. It is nil when the profile doesn't exist, the
// version isn't stored or readable, or the profile can't be built from it.
func (c *Catalog) ProfileAt(profileID, ver string) *Profile {
	saved := c.Lookup(profileID)
	if saved == nil {
		return nil
	}
	if strings.TrimSpace(ver) == "" || ver == saved.ImplementationVersion {
		return saved
	}
	profile, _ := c.buildAt(saved, ver)
	return profile
}

// VersionProblem says why a profile can't be built at a stored version of its
// implementation, or its properties don't validate there; "" when it can.
func (c *Catalog) VersionProblem(profileID, ver string) string {
	saved := c.Lookup(profileID)
	if saved == nil {
		return fmt.Sprintf("profile %q can't be used", profileID)
	}
	if ver == saved.ImplementationVersion {
		return c.savedProblem(saved)
	}
	_, problem := c.buildAt(saved, ver)
	return problem
}

// buildAt builds a profile at another version of its implementation, or says
// why it can't be: the version isn't readable, or the profile can't be built
// from it or its properties don't validate against its schema.
func (c *Catalog) buildAt(saved *Profile, ver string) (*Profile, string) {
	key := saved.ID + "\x00" + implementationKey(saved.ImplementationID, ver)
	cache := c.versions.ensure()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if profile, ok := cache.built[key]; ok {
		return profile, ""
	}
	if problem, ok := cache.problems[key]; ok {
		return nil, problem
	}
	impl := c.Implementations[implementationKey(saved.ImplementationID, ver)]
	row := c.versions.rows[saved.ID]
	var profile *Profile
	problem := ""
	switch {
	case impl == nil:
		problem = fmt.Sprintf("implementation %s %s can't be read", saved.ImplementationID, ver)
	case row == nil:
		problem = fmt.Sprintf("profile %q has no stored row", saved.ID)
	default:
		built, err := BuildProfile(row, impl)
		if err == nil {
			err = impl.ValidateProperties(built.Properties)
		}
		if err != nil {
			problem = err.Error()
		} else {
			profile = built
		}
	}
	if profile != nil {
		cache.built[key] = profile
	} else {
		cache.problems[key] = problem
	}
	return profile, problem
}

// savedProblem says why a profile's saved version doesn't validate its
// properties, "" when it does or there's nothing to check it against.
func (c *Catalog) savedProblem(saved *Profile) string {
	impl := c.Implementations[implementationKey(saved.ImplementationID, saved.ImplementationVersion)]
	if impl == nil || len(impl.PropertiesSchema) == 0 {
		return ""
	}
	key := saved.ID + "\x00saved"
	cache := c.versions.ensure()
	cache.mu.Lock()
	problem, ok := cache.problems[key]
	cache.mu.Unlock()
	if ok {
		return problem
	}
	if err := impl.ValidateProperties(saved.Properties); err != nil {
		problem = err.Error()
	}
	cache.mu.Lock()
	cache.problems[key] = problem
	cache.mu.Unlock()
	return problem
}

// StoredVersions lists every stored version of an implementation the
// organization sees, readable or not, oldest first.
func (c *Catalog) StoredVersions(implementationID string) []string {
	var out []string
	for _, impl := range c.Implementations {
		if impl.ID == implementationID {
			out = append(out, impl.Version)
		}
	}
	for _, ver := range c.versions.skipped[implementationID] {
		if !containsString(out, ver) {
			out = append(out, ver)
		}
	}
	sort.Slice(out, func(i, j int) bool { return version.CompareVersions(out[i], out[j]) < 0 })
	return out
}

// usableVersion reports whether a version, other than the profile's saved
// one, may be chosen for it (implementation-version-per-launch.md, "New
// versions"): one whose checks are recorded only once they passed; else one
// stored before the profile was saved, which the save's checks covered.
func (c *Catalog) usableVersion(profileID, implementationID, ver string) bool {
	key := implementationKey(implementationID, ver)
	if state, recorded := c.versions.checks[profileID][key]; recorded {
		return state == store.VersionCheckPassed
	}
	row := c.versions.rows[profileID]
	added, known := c.versions.addedAt[key]
	return row != nil && known && !added.After(row.UpdatedAt)
}

// UsableVersions lists the stored versions of a profile's implementation,
// other than its saved one, that may be chosen for it, newest first.
func (c *Catalog) UsableVersions(profileID string) []string {
	saved := c.Lookup(profileID)
	if saved == nil {
		return nil
	}
	var out []string
	for _, ver := range c.candidates(saved)[1:] {
		if c.usableVersion(profileID, saved.ImplementationID, ver) {
			out = append(out, ver)
		}
	}
	return out
}

// PendingVersions lists the stored versions of a profile's implementation,
// other than its saved one, that wait for the checks for new versions: those
// stored after the profile was saved with no check recorded, and those whose
// check is recorded as pending. Oldest first.
func (c *Catalog) PendingVersions(profileID string) []string {
	saved := c.Lookup(profileID)
	row := c.versions.rows[profileID]
	if saved == nil || row == nil {
		return nil
	}
	var out []string
	for _, impl := range c.Implementations {
		if impl.ID != saved.ImplementationID || impl.Version == saved.ImplementationVersion {
			continue
		}
		key := implementationKey(impl.ID, impl.Version)
		if state, recorded := c.versions.checks[profileID][key]; recorded {
			if state == store.VersionCheckPending {
				out = append(out, impl.Version)
			}
			continue
		}
		if added, known := c.versions.addedAt[key]; known && added.After(row.UpdatedAt) {
			out = append(out, impl.Version)
		}
	}
	sort.Slice(out, func(i, j int) bool { return version.CompareVersions(out[i], out[j]) < 0 })
	return out
}

// candidates are the versions a need bound to the profile may take, in the
// order they are tried: the saved version, then every other readable stored
// version, newest first.
func (c *Catalog) candidates(saved *Profile) []string {
	out := []string{saved.ImplementationVersion}
	var others []string
	for _, impl := range c.Implementations {
		if impl.ID == saved.ImplementationID && impl.Version != saved.ImplementationVersion {
			others = append(others, impl.Version)
		}
	}
	sort.Slice(others, func(i, j int) bool { return version.CompareVersions(others[i], others[j]) > 0 })
	return append(out, others...)
}

// locksFor lists the locks a need's version must fit: the agent's, or for a
// need shared by the whole guild, every agent's that shares it.
func (r *resolver) locksFor(agent AgentInput, need registry.Need) []*LockPins {
	if need.Shared() {
		if locks, ok := r.shared[need.Key]; ok && len(locks) > 0 {
			return locks
		}
	}
	return []*LockPins{agent.Lock}
}

// versionProblem says why a version of a profile doesn't fit a need for the
// given locks, "" when it does; lockOnly is set when only the lock rules it
// out. Its own needs are checked separately.
func (r *resolver) versionProblem(saved, candidate *Profile, need registry.Need, locks []*LockPins) (problem string, lockOnly bool) {
	isSaved := candidate == saved
	if !isSaved && !r.catalog.usableVersion(saved.ID, saved.ImplementationID, candidate.ImplementationVersion) {
		return fmt.Sprintf("version %s hasn't passed the checks for new versions", candidate.ImplementationVersion), false
	}
	if need.Type != "" && candidate.ProvidedType != need.Type {
		return fmt.Sprintf("profile %q provides %s, not %s", saved.ID, candidate.ProvidedType, need.Type), false
	}
	if !registry.HasCapabilities(candidate.Capabilities, need.Capabilities) {
		return fmt.Sprintf("profile %q lacks capabilities %s (it has %s)", saved.ID,
			strings.Join(need.Capabilities, ", "), strings.Join(candidate.Capabilities, ", ")), false
	}
	if isSaved {
		if problem := r.catalog.savedProblem(saved); problem != "" {
			return problem, false
		}
	}
	for _, lock := range locks {
		fit, why := lock.fitPackage(candidate.Package)
		switch fit {
		case packageMatches:
		case packageNotHeld:
			// A package the lock doesn't hold, a platform resolver, or an
			// agent without a lock: only the saved version, installed as
			// before, constrained by the lock.
			if !isSaved {
				if lock == nil {
					return fmt.Sprintf("version %s isn't the saved version, and an agent has no lock", candidate.ImplementationVersion), true
				}
				return fmt.Sprintf("version %s isn't the saved version, and the lock of %s %s doesn't hold its package", candidate.ImplementationVersion, lock.App, lock.Version), true
			}
		case packageDiffers:
			return fmt.Sprintf("version %s doesn't fit the lock of %s %s: %s", candidate.ImplementationVersion, lock.App, lock.Version, why), true
		}
	}
	return "", false
}

// choose picks the version of a profile a need is bound to for an agent:
// the saved version if it fits, else the newest stored version that fits. A
// version fits when it passes versionProblem and its resolver's own needs
// bind (chosen the same way, for the same agent). When no version's own needs
// all bind, the first that fits otherwise is chosen, and its unbound needs
// are reported as they were before versions were chosen. problem says why none
// fits; missing is set when the lock is why.
func (r *resolver) choose(profileID string, agent AgentInput, need registry.Need, chain []string) (*Profile, string, *NoFittingVersion, error) {
	saved, problem := r.catalog.fit(profileID, need)
	if saved == nil && r.catalog.Lookup(profileID) == nil {
		return nil, problem, nil, nil
	}
	if saved == nil {
		saved = r.catalog.Lookup(profileID)
	}
	locks := r.locksFor(agent, need)
	var partial *Profile
	savedProblem, savedLockOnly := "", false
	for i, ver := range r.catalog.candidates(saved) {
		candidate := saved
		if i > 0 {
			built, why := r.catalog.buildAt(saved, ver)
			if built == nil {
				_ = why
				continue
			}
			candidate = built
		}
		if why, lockOnly := r.versionProblem(saved, candidate, need, locks); why != "" {
			if i == 0 {
				savedProblem, savedLockOnly = why, lockOnly
			}
			continue
		}
		complete, err := r.resolverNeedsBind(agent, need, candidate, chain)
		if err != nil {
			if i == 0 {
				return nil, "", nil, err
			}
			continue
		}
		if complete {
			return candidate, "", nil, nil
		}
		if partial == nil {
			partial = candidate
		}
	}
	if partial != nil {
		return partial, "", nil, nil
	}
	if !savedLockOnly {
		if savedProblem == "" {
			savedProblem = problem
		}
		return nil, savedProblem, nil, nil
	}
	missing := r.noFittingVersion(saved, agent, locks)
	return nil, fmt.Sprintf("profile %q has no version that fits the lock of %s %s (versions considered: %s; %s)",
		saved.ID, missing.AppID, missing.AppVersion, strings.Join(missing.VersionsConsidered, ", "), savedProblem), missing, nil
}

// resolverNeedsBind reports whether every required need of a candidate's
// resolver binds for the agent, trying it on a resolver of its own so
// nothing is recorded.
func (r *resolver) resolverNeedsBind(agent AgentInput, need registry.Need, candidate *Profile, chain []string) (bool, error) {
	if len(candidate.Needs) == 0 {
		return true, nil
	}
	// The trial starts from what the walk has recorded so far, on copies, so
	// a per-key profile another key already holds is refused here as it
	// would be there.
	perKeyUse := make(map[string]string, len(r.perKeyUse))
	for k, v := range r.perKeyUse {
		perKeyUse[k] = v
	}
	trial := &resolver{catalog: r.catalog, in: r.in, appID: r.appID, res: &Resolution{}, unbound: map[string]*UnboundNeed{},
		shared: r.shared, sharedCaps: r.sharedCaps, perKeyUse: perKeyUse}
	if err := trial.walkResolverNeeds(agent, need, candidate, chain); err != nil {
		return false, err
	}
	return len(trial.unbound) == 0, nil
}

// noFittingVersion describes a profile no version of which fits: the app
// version is the agent's lock's, else the first lock that has one.
func (r *resolver) noFittingVersion(saved *Profile, agent AgentInput, locks []*LockPins) *NoFittingVersion {
	out := &NoFittingVersion{
		ProfileID: saved.ID, ProfileName: saved.DisplayName, ImplementationID: saved.ImplementationID,
		SavedVersion: saved.ImplementationVersion, VersionsConsidered: r.catalog.StoredVersions(saved.ImplementationID),
	}
	if out.ProfileName == "" {
		out.ProfileName = saved.ID
	}
	lock := agent.Lock
	if lock == nil {
		for _, candidate := range locks {
			if candidate != nil {
				lock = candidate
				break
			}
		}
	}
	if lock != nil {
		out.AppID, out.AppVersion = lock.App, lock.Version
	} else if r.in.App != nil {
		out.AppID, out.AppVersion = r.in.App.ID, r.in.App.Version
	}
	return out
}

// VersionsByAgent lists, per agent id, the implementation version each
// profile its needs are bound to was bound at.
func (r *Resolution) VersionsByAgent() map[string]map[string]string {
	out := map[string]map[string]string{}
	if r == nil {
		return out
	}
	for _, bound := range r.Bound {
		if out[bound.AgentID] == nil {
			out[bound.AgentID] = map[string]string{}
		}
		out[bound.AgentID][bound.ProfileID] = bound.ImplementationVersion
	}
	return out
}

// ProfilesForSpec lists the organization's profiles, by id, each built at the
// version a stored dependency spec records (its saved version when the spec
// records none, or records one that can't be built), for finding the profile
// whose spec a stored binding is.
func (c *Catalog) ProfilesForSpec(dep protocol.DependencySpec) []*Profile {
	ids := make([]string, 0, len(c.Profiles))
	for id := range c.Profiles {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]*Profile, 0, len(ids))
	for _, id := range ids {
		if profile := c.ProfileAt(id, dep.ImplementationVersion); profile != nil {
			out = append(out, profile)
		} else {
			// The recorded version is no longer stored or readable: the
			// spec can still be the saved version's.
			out = append(out, c.Profiles[id])
		}
	}
	return out
}
