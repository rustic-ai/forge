package dependencies

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/lockedenv"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// The implementation-version-per-launch tests: a search profile saved at
// one version of its implementation, with other versions stored beside it.

const (
	searchImpl = "com.example.search"
	searchType = "test.Search"
)

var searchNeed = registry.Need{Key: "search", Type: searchType, Scopes: []string{registry.ScopeAgent}}

// storeVersion stores a version of an implementation, added at added (now
// when zero).
func storeVersion(t *testing.T, db store.DependencyStore, impl Implementation, added time.Time) {
	t.Helper()
	if impl.DisplayName == "" {
		impl.DisplayName = impl.ID
	}
	if impl.ProvidedType == "" {
		impl.ProvidedType = searchType
	}
	row, err := impl.Record(SourceBuiltin, "", "")
	if err != nil {
		t.Fatal(err)
	}
	row.AddedAt = added
	if err := db.SaveDependencyImplementation(row); err != nil {
		t.Fatal(err)
	}
}

// saveSearchProfile saves the org's "search" profile at a version and makes
// it the org default for "search".
func saveSearchProfile(t *testing.T, db store.DependencyStore, version string, properties map[string]interface{}) {
	t.Helper()
	row := &store.DependencyProfile{OrgID: "org", ID: "search", DisplayName: "Browser Search", ImplementationID: searchImpl, ImplementationVersion: version}
	if properties != nil {
		data, _ := json.Marshal(properties)
		row.Properties = store.RawJSON(data)
	}
	if err := db.SaveDependencyProfile(row); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveDependencyBinding(&store.DependencyBinding{OrgID: "org", Level: store.BindingLevelOrg, Key: "search", ProfileID: "search"}); err != nil {
		t.Fatal(err)
	}
}

// pins is a lock of an app version pinning name==version pairs.
func pins(app, version string, pairs ...string) *LockPins {
	var requirements []lockedenv.Requirement
	for _, pair := range pairs {
		name, ver, _ := strings.Cut(pair, "==")
		requirements = append(requirements, lockedenv.Requirement{Name: lockedenv.NormalizeName(name), Version: ver})
	}
	return NewLockPins(app, version, "locks/agent.txt", requirements)
}

func searchAgent(id string, lock *LockPins, needs ...registry.Need) AgentInput {
	if len(needs) == 0 {
		needs = []registry.Need{searchNeed}
	}
	return AgentInput{ID: id, Name: id, ClassName: "app." + id, Needs: needs, Lock: lock,
		Explicit: map[string]protocol.DependencySpec{}, LaunchProfiles: map[string]string{}}
}

// threeVersions stores search 1.1.3, 1.2.0 and 1.3.0 before the profile is
// saved at saved.
func threeVersions(t *testing.T, saved string) store.Store {
	t.Helper()
	db := newTestStore(t)
	past := time.Now().UTC().Add(-time.Hour)
	storeVersion(t, db, Implementation{ID: searchImpl, Version: "1.1.3", ClassName: "search.V1", Package: "rusticai-serpapi[local]==1.5.3"}, past)
	storeVersion(t, db, Implementation{ID: searchImpl, Version: "1.2.0", ClassName: "search.V2", Package: "rusticai-serpapi[local]==1.6.0"}, past)
	storeVersion(t, db, Implementation{ID: searchImpl, Version: "1.3.0", ClassName: "search.V3", Package: "rusticai-serpapi[local]==1.7.0",
		Needs:        []ImplementationNeed{{Key: "browser", Type: "test.Browser"}},
		Requirements: protocol.CredentialRequirements{Secrets: []protocol.SecretNeed{{Key: "SERP_KEY", Env: "SERP_KEY", Label: "Key"}}}}, past)
	storeVersion(t, db, Implementation{ID: "com.example.browser", Version: "1.0.0", ClassName: "browser.Resolver", ProvidedType: "test.Browser"}, past)
	if err := db.SaveDependencyProfile(&store.DependencyProfile{OrgID: "org", ID: "browser", ImplementationID: "com.example.browser", ImplementationVersion: "1.0.0"}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveDependencyBinding(&store.DependencyBinding{OrgID: "org", Level: store.BindingLevelOrg, Key: "browser", ProfileID: "browser"}); err != nil {
		t.Fatal(err)
	}
	saveSearchProfile(t, db, saved, nil)
	return db
}

func resolveSearch(t *testing.T, db store.DependencyStore, agents ...AgentInput) *Resolution {
	t.Helper()
	catalog, err := LoadCatalog(db, "org")
	if err != nil {
		t.Fatal(err)
	}
	res, err := Resolve(catalog, Input{App: &protocol.AppRef{ID: "com.example.scout", Version: "6.1.0"}, Agents: agents})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func boundSearch(t *testing.T, res *Resolution, agentID string) BoundNeed {
	t.Helper()
	for _, bound := range res.Bound {
		if bound.AgentID == agentID && bound.Need.Key == "search" {
			return bound
		}
	}
	t.Fatalf("search isn't bound for %s: %+v", agentID, res)
	return BoundNeed{}
}

func TestVersionChoiceUsesTheSavedVersionWhenItFits(t *testing.T) {
	db := threeVersions(t, "1.2.0")
	bound := boundSearch(t, resolveSearch(t, db, searchAgent("a", pins("com.example.scout", "6.1.0", "rusticai-serpapi==1.6.0"))), "a")
	if bound.ImplementationVersion != "1.2.0" || bound.Spec.ClassName != "search.V2" || bound.Spec.ImplementationVersion != "1.2.0" {
		t.Fatalf("bound = %+v", bound)
	}
}

func TestVersionChoiceUsesAnOlderOrNewerVersionThatFits(t *testing.T) {
	db := threeVersions(t, "1.2.0")
	res := resolveSearch(t, db,
		searchAgent("old", pins("com.example.scout", "6.1.0", "rusticai-serpapi==1.5.3")),
		searchAgent("new", pins("com.example.scout", "6.2.0", "rusticai-serpapi==1.7.0")))
	if got := boundSearch(t, res, "old"); got.ImplementationVersion != "1.1.3" || got.Spec.ClassName != "search.V1" || got.Package != "rusticai-serpapi[local]==1.5.3" {
		t.Fatalf("older: %+v", got)
	}
	newer := boundSearch(t, res, "new")
	if newer.ImplementationVersion != "1.3.0" || newer.Spec.ClassName != "search.V3" {
		t.Fatalf("newer: %+v", newer)
	}
	// The whole profile is the chosen version's: its resolver's own need is
	// bound for the agent too.
	foundBrowser := false
	for _, bound := range res.Bound {
		if bound.AgentID == "new" && bound.Need.Key == "browser" && bound.Via == "search" {
			foundBrowser = true
		}
		if bound.AgentID == "old" && bound.Need.Key == "browser" {
			t.Fatalf("version 1.1.3 has no browser need: %+v", bound)
		}
	}
	if !foundBrowser || len(res.Unbound) != 0 {
		t.Fatalf("the 1.3.0 resolver's needs: %+v", res)
	}
}

func TestVersionChoiceTakesTheNewestOfSeveralThatFit(t *testing.T) {
	db := threeVersions(t, "1.1.3")
	// Another 1.4.0 with the same package as 1.3.0.
	storeVersion(t, db, Implementation{ID: searchImpl, Version: "1.4.0", ClassName: "search.V4", Package: "rusticai-serpapi==1.7.0",
		Needs: []ImplementationNeed{{Key: "browser", Type: "test.Browser"}}}, time.Now().UTC().Add(-time.Hour))
	saveSearchProfile(t, db, "1.1.3", nil)
	bound := boundSearch(t, resolveSearch(t, db, searchAgent("a", pins("com.example.scout", "6.2.0", "rusticai-serpapi==1.7.0"))), "a")
	if bound.ImplementationVersion != "1.4.0" {
		t.Fatalf("bound = %+v", bound)
	}
}

func TestVersionChoiceLeavesTheNeedUnboundWhenNoneFits(t *testing.T) {
	db := threeVersions(t, "1.2.0")
	res := resolveSearch(t, db, searchAgent("a", pins("com.example.scout", "6.1.0", "rusticai-serpapi==2.0.0")))
	if len(res.Unbound) != 1 {
		t.Fatalf("res = %+v", res)
	}
	missing := res.Unbound[0].NoFittingVersion
	if missing == nil || missing.ProfileID != "search" || missing.ProfileName != "Browser Search" || missing.ImplementationID != searchImpl ||
		missing.SavedVersion != "1.2.0" || missing.AppID != "com.example.scout" || missing.AppVersion != "6.1.0" ||
		strings.Join(missing.VersionsConsidered, ",") != "1.1.3,1.2.0,1.3.0" {
		t.Fatalf("no_fitting_version = %+v", missing)
	}
	if len(res.Unbound[0].Reasons) != 1 || !strings.Contains(res.Unbound[0].Reasons[0], "has no version that fits the lock of com.example.scout 6.1.0") {
		t.Fatalf("reasons = %v", res.Unbound[0].Reasons)
	}
}

func TestVersionChoiceRebuildsTheProfileFromTheChosenVersion(t *testing.T) {
	db := threeVersions(t, "1.1.3")
	catalog, err := LoadCatalog(db, "org")
	if err != nil {
		t.Fatal(err)
	}
	newer := catalog.ProfileAt("search", "1.3.0")
	if newer == nil || newer.ClassName != "search.V3" || newer.DisplayName != "Browser Search" || len(newer.Needs) != 1 ||
		newer.Needs[0].Key != "browser" || len(newer.Requirements.Secrets) != 1 || newer.Requirements.Secrets[0].Key != "SERP_KEY" {
		t.Fatalf("profile at 1.3.0 = %+v", newer)
	}
	if saved := catalog.Profiles["search"]; saved.ClassName != "search.V1" || len(saved.Needs) != 0 || len(saved.Requirements.Secrets) != 0 {
		t.Fatalf("saved profile = %+v", saved)
	}
	if catalog.ProfileAt("search", "") != catalog.Profiles["search"] || catalog.ProfileAt("search", "9.9.9") != nil {
		t.Fatal("ProfileAt doesn't read an empty version as the saved one, or builds a version that isn't stored")
	}
}

func TestVersionChoicePassesOverVersionsThatCantBeUsed(t *testing.T) {
	past := time.Now().UTC().Add(-time.Hour)
	lock := pins("com.example.scout", "6.2.0", "rusticai-serpapi==1.7.0")
	cases := map[string]Implementation{
		// Its properties schema refuses the profile's properties.
		"properties": {ID: searchImpl, Version: "1.3.0", ClassName: "search.V3", Package: "rusticai-serpapi==1.7.0",
			PropertiesSchema: map[string]interface{}{"type": "object", "required": []interface{}{"engine"}}},
		// It lacks the capability the need asks for.
		"capability": {ID: searchImpl, Version: "1.3.0", ClassName: "search.V3", Package: "rusticai-serpapi==1.7.0"},
		// This Forge can't read it (its engines exclude this Forge).
		"unreadable": {ID: searchImpl, Version: "1.3.0", ClassName: "search.V3", Package: "rusticai-serpapi==1.7.0", Engines: map[string]string{EngineForge: ">=99.0.0"}},
	}
	for name, newer := range cases {
		t.Run(name, func(t *testing.T) {
			db := newTestStore(t)
			storeVersion(t, db, Implementation{ID: searchImpl, Version: "1.1.3", ClassName: "search.V1", Package: "rusticai-serpapi==1.5.3", Capabilities: []string{"web"}}, past)
			if name != "capability" {
				newer.Capabilities = []string{"web"}
			}
			storeVersion(t, db, newer, past)
			saveSearchProfile(t, db, "1.1.3", nil)
			need := searchNeed
			need.Capabilities = []string{"web"}
			res := resolveSearch(t, db, searchAgent("a", lock, need))
			if len(res.Bound) != 0 || len(res.Unbound) != 1 || res.Unbound[0].NoFittingVersion == nil {
				t.Fatalf("res = %+v", res)
			}
			if name == "unreadable" && strings.Join(res.Unbound[0].NoFittingVersion.VersionsConsidered, ",") != "1.1.3,1.3.0" {
				t.Fatalf("an unreadable version isn't listed as considered: %+v", res.Unbound[0].NoFittingVersion)
			}
		})
	}
}

func TestVersionChoiceWaitsForANewVersionsChecks(t *testing.T) {
	db := newTestStore(t)
	storeVersion(t, db, Implementation{ID: searchImpl, Version: "1.1.3", ClassName: "search.V1", Package: "rusticai-serpapi==1.5.3"}, time.Now().UTC().Add(-time.Hour))
	saveSearchProfile(t, db, "1.1.3", nil)
	// Stored after the profile was saved.
	storeVersion(t, db, Implementation{ID: searchImpl, Version: "1.3.0", ClassName: "search.V3", Package: "rusticai-serpapi==1.7.0"}, time.Now().UTC().Add(time.Hour))
	agent := searchAgent("a", pins("com.example.scout", "6.2.0", "rusticai-serpapi==1.7.0"))
	res := resolveSearch(t, db, agent)
	if len(res.Bound) != 0 || res.Unbound[0].NoFittingVersion == nil {
		t.Fatalf("a version waiting for its checks was chosen: %+v", res)
	}
	catalog, _ := LoadCatalog(db, "org")
	if got := catalog.PendingVersions("search"); len(got) != 1 || got[0] != "1.3.0" {
		t.Fatalf("pending = %v", got)
	}
	// A failed check keeps it out; a passed one lets it in.
	check := &store.DependencyVersionCheck{OrgID: "org", ProfileID: "search", ImplementationID: searchImpl, ImplementationVersion: "1.3.0", State: store.VersionCheckFailed}
	if err := db.SaveDependencyVersionCheck(check); err != nil {
		t.Fatal(err)
	}
	if res := resolveSearch(t, db, agent); len(res.Bound) != 0 {
		t.Fatalf("a version that failed its checks was chosen: %+v", res)
	}
	check.State = store.VersionCheckPassed
	if err := db.SaveDependencyVersionCheck(check); err != nil {
		t.Fatal(err)
	}
	if bound := boundSearch(t, resolveSearch(t, db, agent), "a"); bound.ImplementationVersion != "1.3.0" {
		t.Fatalf("bound = %+v", bound)
	}
	// A profile save doesn't make a waiting version usable unchecked.
	catalog, _ = LoadCatalog(db, "org")
	catalog.versions.checks = map[string]map[string]string{}
	after := catalog.WithSavedProfile(catalog.ProfileRow("search"), catalog.Profiles["search"])
	if after.usableVersion("search", searchImpl, "1.3.0") {
		t.Fatal("a profile save made a version waiting for its checks usable")
	}
}

func TestVersionMatchingRules(t *testing.T) {
	lock := pins("app", "1.0.0", "Rusticai_SerpAPI==1.07.0", "twice==1.0", "twice==1.0", "httpx==0.28.1")
	cases := []struct {
		pkg  string
		want packageFit
	}{
		{"rusticai-serpapi==1.7", packageMatches},                // names and versions normalised
		{"rusticai.serpapi[local,extra]==1.7.0", packageMatches}, // extras aren't compared
		{"rusticai-serpapi>=1.7.0", packageDiffers},              // not one exact version
		{"rusticai-serpapi==1.7.*", packageDiffers},              // a wildcard isn't exact
		{"rusticai-serpapi==1.8.0", packageDiffers},
		{"twice==1.0", packageDiffers}, // pinned twice
		{"absent==1.0", packageNotHeld},
		{"", packageNotHeld}, // a platform resolver
	}
	for _, tc := range cases {
		if got, why := lock.fitPackage(tc.pkg); got != tc.want {
			t.Errorf("%q: got %v (%s), want %v", tc.pkg, got, why, tc.want)
		}
	}
	for _, pair := range [][2]string{{"1.0", "1.0.0"}, {"1.0.0rc1", "1.0.0-RC1"}, {"v1.0.post1", "1.0-1"}, {"1!2.0", "1!2.0.0"}, {"1.0+Local.1", "1.0+local-1"}} {
		a, okA := CanonicalVersion(pair[0])
		b, okB := CanonicalVersion(pair[1])
		if !okA || !okB || a != b {
			t.Errorf("%s and %s: %q %q", pair[0], pair[1], a, b)
		}
	}
}

func TestVersionChoiceForAPackageTheLockDoesntHold(t *testing.T) {
	db := newTestStore(t)
	past := time.Now().UTC().Add(-time.Hour)
	// A platform resolver (no package) and one the lock doesn't hold: only
	// the saved version, constrained by the lock as today.
	storeVersion(t, db, Implementation{ID: searchImpl, Version: "1.1.3", ClassName: "search.V1", Package: "litellm==1.0.0"}, past)
	storeVersion(t, db, Implementation{ID: searchImpl, Version: "1.3.0", ClassName: "search.V3"}, past)
	saveSearchProfile(t, db, "1.1.3", nil)
	if bound := boundSearch(t, resolveSearch(t, db, searchAgent("a", pins("app", "1", "httpx==0.28.1"))), "a"); bound.ImplementationVersion != "1.1.3" {
		t.Fatalf("bound = %+v", bound)
	}
	saveSearchProfile(t, db, "1.3.0", nil)
	if bound := boundSearch(t, resolveSearch(t, db, searchAgent("a", pins("app", "1", "litellm==1.0.0"))), "a"); bound.ImplementationVersion != "1.3.0" {
		t.Fatalf("the saved platform resolver fits every lock: %+v", bound)
	}
	if bound := boundSearch(t, resolveSearch(t, db, searchAgent("a", pins("app", "1", "httpx==0.28.1"))), "a"); bound.ImplementationVersion != "1.3.0" {
		t.Fatalf("bound = %+v", bound)
	}
}

func TestVersionChoiceMatchesEachRowOnItsOwnPackage(t *testing.T) {
	// One version label stored with two packages on two hosts: each
	// organization's catalog reads its own row.
	db := newTestStore(t)
	past := time.Now().UTC().Add(-time.Hour)
	storeVersion(t, db, Implementation{ID: searchImpl, Version: "1.0.0", ClassName: "search.V0", Package: "rusticai-serpapi==1.0.0"}, past)
	storeVersion(t, db, Implementation{ID: searchImpl, Version: "1.1.3", ClassName: "search.V1", Package: "rusticai-serpapi[local]==1.6.0"}, past)
	saveSearchProfile(t, db, "1.0.0", nil)
	if bound := boundSearch(t, resolveSearch(t, db, searchAgent("a", pins("app", "1", "rusticai-serpapi==1.6.0"))), "a"); bound.ImplementationVersion != "1.1.3" {
		t.Fatalf("bound = %+v", bound)
	}
	if res := resolveSearch(t, db, searchAgent("a", pins("app", "1", "rusticai-serpapi==1.5.3"))); len(res.Bound) != 0 {
		t.Fatalf("1.1.3's row pins 1.6.0, not 1.5.3: %+v", res)
	}
}

func TestVersionChoiceForAgentsWithoutALock(t *testing.T) {
	db := threeVersions(t, "1.2.0")
	// No lock (no ForgeLock, an override that dropped it, another runtime:
	// the caller passes nil for each): the saved version, as today.
	if bound := boundSearch(t, resolveSearch(t, db, searchAgent("a", nil)), "a"); bound.ImplementationVersion != "1.2.0" {
		t.Fatalf("bound = %+v", bound)
	}
}

func TestVersionChoiceForAResolversOwnNeeds(t *testing.T) {
	db := threeVersions(t, "1.3.0")
	past := time.Now().UTC().Add(-time.Hour)
	// The browser resolver has versions too; its version is chosen against
	// the same agent's lock.
	storeVersion(t, db, Implementation{ID: "com.example.browser", Version: "1.0.0", ClassName: "browser.V1", ProvidedType: "test.Browser", Package: "browser-pkg==1.0.0"}, past)
	storeVersion(t, db, Implementation{ID: "com.example.browser", Version: "2.0.0", ClassName: "browser.V2", ProvidedType: "test.Browser", Package: "browser-pkg==2.0.0"}, past)
	if err := db.SaveDependencyProfile(&store.DependencyProfile{OrgID: "org", ID: "browser", ImplementationID: "com.example.browser", ImplementationVersion: "1.0.0"}); err != nil {
		t.Fatal(err)
	}
	res := resolveSearch(t, db, searchAgent("a", pins("app", "1", "rusticai-serpapi==1.7.0", "browser-pkg==2.0.0")))
	for _, bound := range res.Bound {
		if bound.Need.Key == "browser" && bound.ImplementationVersion != "2.0.0" {
			t.Fatalf("browser bound at %s", bound.ImplementationVersion)
		}
	}
	// A search version whose resolver needs don't bind for the lock is
	// passed over: none fits.
	res = resolveSearch(t, db, searchAgent("a", pins("app", "1", "rusticai-serpapi==1.7.0", "browser-pkg==3.0.0")))
	if len(res.Unbound) == 0 {
		t.Fatalf("res = %+v", res)
	}
}

func TestVersionChoiceAcrossTwoLocksAndASharedNeed(t *testing.T) {
	db := threeVersions(t, "1.2.0")
	older := pins("com.example.scout", "6.1.0", "rusticai-serpapi==1.5.3")
	newer := pins("com.example.scout", "6.2.0", "rusticai-serpapi==1.7.0")
	res := resolveSearch(t, db, searchAgent("old", older), searchAgent("new", newer))
	if boundSearch(t, res, "old").ImplementationVersion != "1.1.3" || boundSearch(t, res, "new").ImplementationVersion != "1.3.0" {
		t.Fatalf("res = %+v", res)
	}
	// Shared by the whole chat: one version, fitting every agent, else none.
	shared := registry.Need{Key: "search", Type: searchType, Scopes: []string{registry.ScopeGuild}}
	res = resolveSearch(t, db, searchAgent("old", older, shared), searchAgent("new", newer, shared))
	if len(res.Bound) != 0 || len(res.Unbound) != 1 || res.Unbound[0].NoFittingVersion == nil {
		t.Fatalf("a shared need got a version one of its agents' locks doesn't fit: %+v", res)
	}
	res = resolveSearch(t, db, searchAgent("one", older, shared), searchAgent("two", pins("com.example.scholar", "14.0.0", "rusticai-serpapi==1.5.3"), shared))
	if boundSearch(t, res, "one").ImplementationVersion != "1.1.3" || boundSearch(t, res, "two").ImplementationVersion != "1.1.3" {
		t.Fatalf("res = %+v", res)
	}
}

func TestVersionChoiceKeepsARecordedLaunchVersion(t *testing.T) {
	db := threeVersions(t, "1.2.0")
	agent := searchAgent("a", pins("com.example.scout", "6.1.0", "rusticai-serpapi==1.6.0"))
	agent.LaunchProfiles = map[string]string{"search": "search"}
	agent.LaunchVersions = map[string]string{"search": "1.1.3"}
	if bound := boundSearch(t, resolveSearch(t, db, agent), "a"); bound.ImplementationVersion != "1.1.3" || bound.Level != LevelLaunch {
		t.Fatalf("bound = %+v", bound)
	}
}

func TestApplyRecordsTheImplementationVersion(t *testing.T) {
	db := threeVersions(t, "1.2.0")
	res := resolveSearch(t, db, searchAgent("a", pins("com.example.scout", "6.2.0", "rusticai-serpapi==1.7.0")))
	spec := &protocol.GuildSpec{Agents: []protocol.AgentSpec{{ID: "a", Name: "a"}}}
	res.Apply(spec)
	got := spec.DependencyMap["search"]
	if len(spec.Agents[0].DependencyMap) > 0 {
		got = spec.Agents[0].DependencyMap["search"]
	}
	if got.ImplementationVersion != "1.3.0" || got.ClassName != "search.V3" {
		t.Fatalf("spec = %+v", spec)
	}
	data, _ := json.Marshal(got)
	if !strings.Contains(string(data), `"implementation_version":"1.3.0"`) {
		t.Fatalf("json = %s", data)
	}
}
