package dependencies

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

func testProfile(id, impl, providedType, pkg string, needs ...ImplementationNeed) *Profile {
	return &Profile{
		ID: id, ImplementationID: impl, ImplementationVersion: "1.0.0", ClassName: impl + ".Resolver",
		ProvidedType: providedType, Package: pkg, Properties: map[string]interface{}{"name": id}, Needs: needs,
	}
}

func testCatalog(profiles []*Profile, bindings ...store.DependencyBinding) *Catalog {
	catalog := &Catalog{OrgID: "org", Profiles: map[string]*Profile{}, Bindings: bindings}
	for _, p := range profiles {
		catalog.Profiles[p.ID] = p
	}
	return catalog
}

func orgBinding(key, providedType, profile string) store.DependencyBinding {
	return store.DependencyBinding{OrgID: "org", Level: LevelOrg, Key: key, Type: providedType, ProfileID: profile}
}

func appBinding(app, key, providedType, profile string) store.DependencyBinding {
	return store.DependencyBinding{OrgID: "org", Level: LevelApp, AppID: app, Key: key, Type: providedType, ProfileID: profile}
}

func agentInput(id string, needs ...registry.Need) AgentInput {
	return AgentInput{ID: id, Name: id, Needs: needs, Explicit: map[string]protocol.DependencySpec{}, LaunchProfiles: map[string]string{}}
}

func TestResolvePrecedenceLaunchAppOrg(t *testing.T) {
	catalog := testCatalog([]*Profile{
		testProfile("org-llm", "com.example.org", "t.LLM", "org-pkg==1"),
		testProfile("app-llm", "com.example.app", "t.LLM", "app-pkg==1"),
		testProfile("launch-llm", "com.example.launch", "t.LLM", ""),
	}, orgBinding("llm", "t.LLM", "org-llm"), appBinding("com.example.a", "llm", "t.LLM", "app-llm"))
	need := registry.Need{Key: "llm", Type: "t.LLM", Scopes: []string{registry.ScopeAgent}}

	launch := agentInput("launch", need)
	launch.LaunchProfiles["llm"] = "launch-llm"
	explicit := agentInput("explicit", need)
	explicit.Explicit["llm"] = protocol.DependencySpec{ClassName: "own.Resolver"}

	res, err := Resolve(catalog, Input{App: &protocol.AppRef{ID: "com.example.a"}, Agents: []AgentInput{launch, agentInput("app", need), explicit}})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, b := range res.Bound {
		got[b.AgentID] = b.Level + ":" + b.ProfileID
	}
	if got["launch"] != "launch:launch-llm" || got["app"] != "app:app-llm" || len(got) != 2 {
		t.Fatalf("bound = %v", got)
	}

	// Another app, with no binding of its own, falls back to the org default.
	res, err = Resolve(catalog, Input{App: &protocol.AppRef{ID: "com.example.b"}, Agents: []AgentInput{agentInput("other", need)}})
	if err != nil || len(res.Bound) != 1 || res.Bound[0].ProfileID != "org-llm" || res.Bound[0].Level != LevelOrg {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if pkgs := res.PackagesByAgent()["other"]; len(pkgs) != 1 || pkgs[0] != "org-pkg==1" {
		t.Fatalf("packages = %v", pkgs)
	}
}

func TestResolveReportsTypeMismatchAsUnbound(t *testing.T) {
	catalog := testCatalog([]*Profile{testProfile("kv", "com.example.kv", "t.KV", "")}, orgBinding("llm", "", "kv"))
	res, err := Resolve(catalog, Input{Agents: []AgentInput{agentInput("a", registry.Need{Key: "llm", Type: "t.LLM"})}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Unbound) != 1 || len(res.Unbound[0].Reasons) != 1 || !strings.Contains(res.Unbound[0].Reasons[0], "profile \"kv\" provides t.KV") {
		t.Fatalf("a binding of the wrong type isn't reported as unbound with its reason: %+v", res.Unbound)
	}

	res, err = Resolve(testCatalog(nil), Input{
		Preferred: map[string]string{"llm": "com.example.chat-resolver"},
		Agents: []AgentInput{
			agentInput("a", registry.Need{Key: "llm", Type: "t.LLM", Scopes: []string{registry.ScopeGuild}}),
			agentInput("b", registry.Need{Key: "llm", Type: "t.LLM", Scopes: []string{registry.ScopeAgent}}),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Unbound) != 1 {
		t.Fatalf("one need shared by two agents is one unbound need: %+v", res.Unbound)
	}
	unbound := res.Unbound[0]
	if strings.Join(unbound.AgentIDs, ",") != "a,b" || strings.Join(unbound.Need.Scopes, ",") != "agent,guild" || unbound.PreferredImplementation != "com.example.chat-resolver" {
		t.Fatalf("unbound = %+v", unbound)
	}
	if err := res.Error(); err == nil || !strings.Contains(err.Error(), "llm (t.LLM), needed by a, b") {
		t.Fatalf("error = %v", err)
	}
}

func TestApplyBindsSharedKeysOnceAndSplitsCollisions(t *testing.T) {
	catalog := testCatalog([]*Profile{
		testProfile("fs", "ai.rustic.fs", "t.FS", ""),
		testProfile("llm-a", "ai.rustic.a", "t.LLM", ""),
		testProfile("llm-b", "ai.rustic.b", "t.LLMB", ""),
	}, orgBinding("filesystem", "t.FS", "fs"), orgBinding("llm", "t.LLM", "llm-a"), orgBinding("llm", "t.LLMB", "llm-b"))
	spec := &protocol.GuildSpec{Agents: []protocol.AgentSpec{{ID: "a"}, {ID: "b"}}}
	res, err := Resolve(catalog, Input{Agents: []AgentInput{
		agentInput("a", registry.Need{Key: "filesystem", Type: "t.FS", Scopes: []string{registry.ScopeGuild}}, registry.Need{Key: "llm", Type: "t.LLM"}),
		agentInput("b", registry.Need{Key: "filesystem", Type: "t.FS", Scopes: []string{registry.ScopeAgent}}, registry.Need{Key: "llm", Type: "t.LLMB"}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	res.Apply(spec)
	if spec.DependencyMap["filesystem"].ClassName != "ai.rustic.fs.Resolver" {
		t.Fatalf("a shared need is bound once, in the guild map: %+v", spec.DependencyMap)
	}
	if _, ok := spec.Agents[0].DependencyMap["filesystem"]; ok {
		t.Fatal("the shared binding was also written to the agent")
	}
	if _, ok := spec.DependencyMap["llm"]; ok {
		t.Fatal("a key bound two ways went into the guild map")
	}
	if spec.Agents[0].DependencyMap["llm"].ClassName != "ai.rustic.a.Resolver" || spec.Agents[1].DependencyMap["llm"].ClassName != "ai.rustic.b.Resolver" {
		t.Fatalf("collision not split per agent: %+v / %+v", spec.Agents[0].DependencyMap, spec.Agents[1].DependencyMap)
	}
}

func TestResolveWalksResolverNeedsAndRefusesCycles(t *testing.T) {
	agent := ImplementationNeed{KeyFromProperty: "llm_key", Type: "t.LLM"}
	reactor := testProfile("agentic", "ai.rustic.agentic", "t.Agentic", "agentic==1", agent)
	reactor.Properties["llm_key"] = "brain"
	catalog := testCatalog([]*Profile{reactor, testProfile("llm", "com.example.llm", "t.LLM", "llm==1")},
		orgBinding("agentic", "t.Agentic", "agentic"), orgBinding("brain", "t.LLM", "llm"))
	res, err := Resolve(catalog, Input{Agents: []AgentInput{agentInput("a", registry.Need{Key: "agentic", Type: "t.Agentic"})}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Bound) != 2 || res.Bound[1].Need.Key != "brain" || res.Bound[1].Via != "agentic" {
		t.Fatalf("bound = %+v", res.Bound)
	}
	if pkgs := res.PackagesByAgent()["a"]; strings.Join(pkgs, ",") != "agentic==1,llm==1" {
		t.Fatalf("packages = %v", pkgs)
	}

	loop := testProfile("loop", "ai.rustic.loop", "t.Loop", "", ImplementationNeed{Key: "again", Type: "t.Loop"})
	cyclic := testCatalog([]*Profile{loop}, orgBinding("start", "t.Loop", "loop"), orgBinding("again", "t.Loop", "loop"))
	if _, err := Resolve(cyclic, Input{Agents: []AgentInput{agentInput("a", registry.Need{Key: "start", Type: "t.Loop"})}}); err == nil || !strings.Contains(err.Error(), "dependency cycle") || !IsSpecError(err) {
		t.Fatalf("err = %v", err)
	}
}

func TestAddResolverPackagesGoesToTheLockWhenLocked(t *testing.T) {
	locked := protocol.AgentSpec{ID: "locked", ForgeLock: &protocol.AgentLock{}}
	plain := protocol.AgentSpec{ID: "plain"}
	AddAgentResolverPackages(&locked, []string{"b==1", "a==1", "a==1"})
	AddAgentResolverPackages(&plain, []string{"a==1"})
	if strings.Join(locked.ForgeLock.Resolvers, ",") != "a==1,b==1" || len(locked.ForgeExtraDeps) != 0 {
		t.Fatalf("locked = %+v", locked)
	}
	if strings.Join(plain.ForgeExtraDeps, ",") != "a==1" {
		t.Fatalf("plain = %+v", plain)
	}
}

func TestResolveFallsToTheNextLevelWhenCapabilitiesDontFit(t *testing.T) {
	plain := testProfile("plain", "ai.rustic.plain", "t.LLM", "")
	tools := testProfile("tools", "ai.rustic.tools", "t.LLM", "")
	tools.Capabilities = []string{"chat", "Tools"}
	need := registry.Need{Key: "llm", Type: "t.LLM", Capabilities: []string{"tools"}}

	catalog := testCatalog([]*Profile{plain, tools}, appBinding("com.example.a", "llm", "t.LLM", "plain"), orgBinding("llm", "t.LLM", "tools"))
	res, err := Resolve(catalog, Input{App: &protocol.AppRef{ID: "com.example.a"}, Agents: []AgentInput{agentInput("a", need)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Bound) != 1 || res.Bound[0].ProfileID != "tools" || res.Bound[0].Level != LevelOrg {
		t.Fatalf("the app binding lacking a capability wasn't passed over: %+v", res.Bound)
	}

	none := testCatalog([]*Profile{plain}, orgBinding("llm", "t.LLM", "plain"))
	res, err = Resolve(none, Input{Agents: []AgentInput{agentInput("a", need)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Unbound) != 1 || strings.Join(res.Unbound[0].Need.Capabilities, ",") != "tools" || !strings.Contains(res.Unbound[0].Reasons[0], "lacks capabilities tools") {
		t.Fatalf("unbound = %+v", res.Unbound)
	}
}

func TestBindingForUntypedNeeds(t *testing.T) {
	a := testProfile("a", "ai.rustic.a", "t.A", "")
	b := testProfile("b", "ai.rustic.b", "t.B", "")
	untyped := registry.Need{Key: "dep"}

	// The untyped binding wins over typed ones, whatever their order.
	catalog := testCatalog([]*Profile{a, b}, orgBinding("dep", "t.A", "a"), orgBinding("dep", "", "b"))
	res, err := Resolve(catalog, Input{Agents: []AgentInput{agentInput("x", untyped)}})
	if err != nil || len(res.Bound) != 1 || res.Bound[0].ProfileID != "b" {
		t.Fatalf("res = %+v, %v", res, err)
	}

	// A single typed binding serves an untyped need.
	catalog = testCatalog([]*Profile{a}, orgBinding("dep", "t.A", "a"))
	if res, err = Resolve(catalog, Input{Agents: []AgentInput{agentInput("x", untyped)}}); err != nil || len(res.Bound) != 1 {
		t.Fatalf("res = %+v, %v", res, err)
	}

	// Several typed ones and no untyped one are ambiguous.
	catalog = testCatalog([]*Profile{a, b}, orgBinding("dep", "t.A", "a"), orgBinding("dep", "t.B", "b"))
	res, err = Resolve(catalog, Input{Agents: []AgentInput{agentInput("x", untyped)}})
	if err != nil || len(res.Bound) != 0 || len(res.Unbound) != 1 || !strings.Contains(res.Unbound[0].Reasons[0], "several types") {
		t.Fatalf("res = %+v, %v", res, err)
	}

	// A typed need never takes another type's binding.
	res, err = Resolve(testCatalog([]*Profile{a}, orgBinding("dep", "t.A", "a")), Input{Agents: []AgentInput{agentInput("x", registry.Need{Key: "dep", Type: "t.B"})}})
	if err != nil || len(res.Bound) != 0 || len(res.Unbound) != 1 {
		t.Fatalf("res = %+v, %v", res, err)
	}
}

func TestResolveRefusesALaunchChoiceForASharedNeed(t *testing.T) {
	catalog := testCatalog([]*Profile{testProfile("fs", "ai.rustic.fs", "t.FS", "")})
	agent := agentInput("a", registry.Need{Key: "filesystem", Type: "t.FS", Scopes: []string{registry.ScopeAgent, registry.ScopeGuild}})
	agent.LaunchProfiles["filesystem"] = "fs"
	if _, err := Resolve(catalog, Input{Agents: []AgentInput{agent}}); err == nil || !strings.Contains(err.Error(), "not chosen at launch") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadCatalogSkipsAProfileWhoseImplementationIsMissing(t *testing.T) {
	db := newTestStore(t)
	ok := Implementation{ID: "ai.rustic.ok", Version: "1.0.0", ClassName: "ok.Resolver", ProvidedType: "t.OK"}
	row, err := ok.Record(SourceBuiltin, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SaveDependencyImplementation(row); err != nil {
		t.Fatal(err)
	}
	for _, profile := range []store.DependencyProfile{
		{OrgID: "org", ID: "good", ImplementationID: "ai.rustic.ok", ImplementationVersion: "1.0.0"},
		{OrgID: "org", ID: "broken", ImplementationID: "ai.rustic.gone", ImplementationVersion: "1.0.0"},
	} {
		if err := db.SaveDependencyProfile(&profile); err != nil {
			t.Fatal(err)
		}
	}
	catalog, err := LoadCatalog(db, "org")
	if err != nil {
		t.Fatal(err)
	}
	if catalog.Profiles["good"] == nil || catalog.Profiles["broken"] != nil || !strings.Contains(catalog.Problems["broken"], "isn't installed") {
		t.Fatalf("profiles = %v, problems = %v", catalog.Profiles, catalog.Problems)
	}
}

func newTestStore(t *testing.T) store.Store {
	t.Helper()
	db, err := store.NewGormStore(store.DriverSQLite, filepath.Join(t.TempDir(), "forge.db"))
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func TestResolveNeverBindsOptionalResolverNeeds(t *testing.T) {
	primary := testProfile("primary", "com.example.primary", "t.Primary", "primary==1",
		ImplementationNeed{Key: "extra", Type: "t.Extra", Optional: true})
	primary.DisplayName = "Primary"
	extra := testProfile("extra", "com.example.extra", "t.Extra", "extra==1")
	need := registry.Need{Key: "primary", Type: "t.Primary", Scopes: []string{registry.ScopeGuild}}

	res, err := Resolve(testCatalog([]*Profile{primary, extra}, orgBinding("primary", "t.Primary", "primary")),
		Input{Agents: []AgentInput{agentInput("a", need)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Unbound) != 0 || len(res.Bound) != 1 {
		t.Fatalf("an unbound optional need blocked or bound: %+v", res)
	}

	// An organization default for the type doesn't bind it either: the
	// resolver would bring that profile's credentials and packages into an
	// agent that never asked for it.
	catalog := testCatalog([]*Profile{primary, extra},
		orgBinding("primary", "t.Primary", "primary"), orgBinding("extra", "t.Extra", "extra"))
	res, err = Resolve(catalog, Input{Agents: []AgentInput{agentInput("a", need)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Bound) != 1 || res.Bound[0].ProfileID != "primary" {
		t.Fatalf("an optional need was bound from a default: %+v", res.Bound)
	}
	if pkgs := res.PackagesByAgent()["a"]; strings.Join(pkgs, ",") != "primary==1" {
		t.Fatalf("packages = %v", pkgs)
	}

	// When the agent needs the key itself, it is bound once, for that need,
	// and the resolver finds it beside it.
	res, err = Resolve(catalog, Input{Agents: []AgentInput{agentInput("a", need,
		registry.Need{Key: "extra", Type: "t.Extra", Scopes: []string{registry.ScopeGuild}})}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Bound) != 2 || res.Bound[1].ProfileID != "extra" || res.Bound[1].Via != "" {
		t.Fatalf("the agent's own need isn't bound: %+v", res.Bound)
	}
	if pkgs := res.PackagesByAgent()["a"]; strings.Join(pkgs, ",") != "extra==1,primary==1" {
		t.Fatalf("packages = %v", pkgs)
	}
}

func TestResolveReportsOneUnboundNeedForEveryoneThatNeedsTheKey(t *testing.T) {
	store := testProfile("store", "com.example.store", "t.Store", "", ImplementationNeed{Key: "helper", Type: "t.Helper"})
	store.DisplayName = "Example Store"
	other := testProfile("other", "com.example.other", "t.Other", "", ImplementationNeed{Key: "helper", Type: "t.Helper"})
	catalog := testCatalog([]*Profile{store, other},
		orgBinding("store", "t.Store", "store"), orgBinding("other", "t.Other", "other"))
	res, err := Resolve(catalog, Input{Agents: []AgentInput{
		agentInput("a", registry.Need{Key: "store", Type: "t.Store", Scopes: []string{registry.ScopeAgent}},
			registry.Need{Key: "other", Type: "t.Other", Scopes: []string{registry.ScopeAgent}}),
		agentInput("b", registry.Need{Key: "helper", Type: "t.Helper", Scopes: []string{registry.ScopeAgent}}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Unbound) != 1 {
		t.Fatalf("one key is one unbound need: %+v", res.Unbound)
	}
	unbound := res.Unbound[0]
	if strings.Join(unbound.Via, ",") != "store,other" || strings.Join(unbound.ViaNames, ",") != "Example Store,other" ||
		strings.Join(unbound.AgentIDs, ",") != "a,b" {
		t.Fatalf("unbound = %+v", unbound)
	}
	if !unbound.BoundOnce() || !unbound.NeededVia("store") || unbound.NeededVia("b") {
		t.Fatalf("a need a resolver injects is bound once, not at launch: %+v", unbound)
	}
	if err := res.Error(); err == nil || !strings.Contains(err.Error(), "for profiles store, other") {
		t.Fatalf("error = %v", err)
	}
}

func TestValidateAcceptsOptionalNeeds(t *testing.T) {
	impl := Implementation{ID: "com.example.primary", Version: "1.0.0", DisplayName: "Primary", ClassName: "x.Resolver",
		ProvidedType: "t.Primary", Needs: []ImplementationNeed{{Key: "extra", Type: "t.Extra", Optional: true}}}
	if err := impl.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestApplyToAgentKeepsLaunchChoicesWhateverTheKeyOrder(t *testing.T) {
	for _, storeKey := range []string{"a-store", "z-store"} {
		chosen := testProfile("chat-launch", "com.example.chat", "t.Chat", "")
		fallback := testProfile("chat-default", "com.example.chat", "t.Chat", "")
		storeProfile := testProfile("store", "com.example.store", "t.Store", "", ImplementationNeed{Key: "m-chat", Type: "t.Chat"})
		catalog := testCatalog([]*Profile{chosen, fallback, storeProfile},
			orgBinding("m-chat", "t.Chat", "chat-default"), orgBinding(storeKey, "t.Store", "store"))
		agent := agentInput("a",
			registry.Need{Key: "m-chat", Type: "t.Chat", Scopes: []string{registry.ScopeAgent}},
			registry.Need{Key: storeKey, Type: "t.Store", Scopes: []string{registry.ScopeAgent}})
		agent.LaunchProfiles["m-chat"] = "chat-launch"
		res, err := Resolve(catalog, Input{Agents: []AgentInput{agent}})
		if err != nil {
			t.Fatal(err)
		}
		spec := &protocol.AgentSpec{ID: "a"}
		res.ApplyToAgent(spec, map[string]protocol.DependencySpec{})
		if name := spec.DependencyMap["m-chat"].Properties["name"]; name != "chat-launch" {
			t.Fatalf("with key %s the agent's launch choice became %v", storeKey, name)
		}
	}
}

func TestResolveBindsANeedTheGuildBindsAsAnotherType(t *testing.T) {
	vectors := testProfile("vectors", "com.example.vectors", "t.Vectors", "")
	catalog := testCatalog([]*Profile{vectors}, orgBinding("model", "t.Vectors", "vectors"))
	need := registry.Need{Key: "model", Type: "t.Vectors", Scopes: []string{registry.ScopeAgent}}

	res, err := Resolve(catalog, Input{Agents: []AgentInput{agentInput("a", need)},
		GuildExplicit: map[string]protocol.DependencySpec{"model": {ClassName: "com.example.chat.Resolver", ProvidedType: "t.Chat"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Bound) != 1 || res.Bound[0].ProfileID != "vectors" {
		t.Fatalf("a guild binding of another type served the need: %+v", res.Bound)
	}

	res, err = Resolve(catalog, Input{Agents: []AgentInput{agentInput("a", need)},
		GuildExplicit: map[string]protocol.DependencySpec{"model": {ClassName: "com.example.vectors.Resolver", ProvidedType: "t.Vectors"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Bound) != 0 {
		t.Fatalf("the guild's binding of the type didn't serve the need: %+v", res.Bound)
	}
}

func TestResolvedNeedsReadKeysFromProperties(t *testing.T) {
	profile := testProfile("store", "com.example.store", "t.Store", "", ImplementationNeed{KeyFromProperty: "helper_key", Type: "t.Helper"})
	profile.Properties["helper_key"] = "first"
	first, err := profile.ResolvedNeeds()
	if err != nil || len(first) != 1 || first[0].Key != "first" || first[0].KeyFromProperty != "" {
		t.Fatalf("needs = %+v %v", first, err)
	}
	profile.Properties["helper_key"] = ""
	if _, err := profile.ResolvedNeeds(); err == nil || !IsSpecError(err) {
		t.Fatalf("an empty key property resolved: %v", err)
	}
}

func TestDefaultForFollowsTheResolutionSteps(t *testing.T) {
	catalog := testCatalog([]*Profile{
		testProfile("org-llm", "com.example.org", "t.LLM", ""),
		testProfile("app-llm", "com.example.app", "t.LLM", ""),
		testProfile("any-llm", "com.example.any", "t.LLM", ""),
	}, orgBinding("llm", "t.LLM", "org-llm"), appBinding("com.example.a", "llm", "t.LLM", "app-llm"),
		store.DependencyBinding{OrgID: "org", Level: LevelOrg, Type: "t.LLM", ProfileID: "any-llm"})
	need := registry.Need{Key: "llm", Type: "t.LLM"}
	id := func(appID string, need registry.Need) string {
		profile, level, match := catalog.DefaultFor(appID, need)
		if profile == nil {
			return ""
		}
		return level + ":" + match + ":" + profile.ID
	}
	if got := id("com.example.a", need); got != "app:key:app-llm" {
		t.Fatalf("app with a binding: %q", got)
	}
	if got := id("com.example.b", need); got != "org:key:org-llm" {
		t.Fatalf("app without one: %q", got)
	}
	if got := id("com.example.b", registry.Need{Key: "router_llm", Type: "t.LLM"}); got != "org:type:any-llm" {
		t.Fatalf("another key of the type: %q", got)
	}
	if got := id("com.example.b", registry.Need{Key: "llm", Type: "t.Other"}); got != "" {
		t.Fatalf("type mismatch: %q", got)
	}
}
