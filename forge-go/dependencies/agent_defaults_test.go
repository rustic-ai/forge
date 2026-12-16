package dependencies

import (
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

const council = "com.example.council"

func agentBinding(agent, key, providedType, profile string) store.DependencyBinding {
	return store.DependencyBinding{OrgID: "org", Level: LevelApp, AppID: council, AgentID: agent, Key: key, Type: providedType, ProfileID: profile}
}

func personal(agent, key, providedType, profile string) store.DependencyPersonalDefault {
	return store.DependencyPersonalDefault{OrgID: "org", UserID: "ann", AppID: council, AgentID: agent, Key: key, Type: providedType, ProfileID: profile}
}

func councilCatalog(bindings ...store.DependencyBinding) *Catalog {
	return testCatalog([]*Profile{
		testProfile("gpt", "com.example.gpt", "t.LLM", ""), testProfile("claude", "com.example.claude", "t.LLM", ""),
		testProfile("gemini", "com.example.gemini", "t.LLM", ""), testProfile("local", "com.example.local", "t.LLM", ""),
	}, bindings...)
}

func councilInput() Input {
	llm := registry.Need{Key: "llm", Type: "t.LLM", Scopes: []string{registry.ScopeAgent}}
	return Input{App: &protocol.AppRef{ID: council, Version: "1.0.0"}, Agents: []AgentInput{
		agentInput("chairman", llm), agentInput("member_1", llm), agentInput("member_2", llm),
	}}
}

func boundBy(t *testing.T, res *Resolution) map[string]string {
	t.Helper()
	if len(res.Unbound) != 0 {
		t.Fatalf("unbound: %+v", res.Unbound)
	}
	out := map[string]string{}
	for _, b := range res.Bound {
		out[b.AgentID] = b.ProfileID + " " + b.Level + ":" + b.Match
	}
	return out
}

func TestAgentDefaultsGiveAnAppsAgentsTheirOwnProfiles(t *testing.T) {
	catalog := councilCatalog(
		appBinding(council, "llm", "t.LLM", "gpt"),
		agentBinding("chairman", "llm", "t.LLM", "claude"),
	)
	res, err := Resolve(catalog, councilInput())
	if err != nil {
		t.Fatal(err)
	}
	got := boundBy(t, res)
	if got["chairman"] != "claude app:agent" || got["member_1"] != "gpt app:key" || got["member_2"] != "gpt app:key" {
		t.Fatalf("bound = %v", got)
	}
	// Each agent's map gets its own, as one key binds two profiles.
	spec := &protocol.GuildSpec{Agents: []protocol.AgentSpec{{ID: "chairman"}, {ID: "member_1"}, {ID: "member_2"}}}
	res.Apply(spec)
	if spec.Agents[0].DependencyMap["llm"].Properties["name"] != "claude" || spec.Agents[1].DependencyMap["llm"].Properties["name"] != "gpt" {
		t.Fatalf("applied: %+v", spec.Agents)
	}
}

func TestAPersonsDefaultsComeFirstAtEachMatchOnly(t *testing.T) {
	catalog := councilCatalog(
		orgBinding("llm", "t.LLM", "gpt"),
		agentBinding("chairman", "llm", "t.LLM", "claude"),
	)
	// A person's type default for the app beats no key or agent default of
	// everyone's.
	mine := catalog.WithPersonal([]store.DependencyPersonalDefault{personal("", "", "t.LLM", "gemini")})
	res, err := Resolve(mine, councilInput())
	if err != nil {
		t.Fatal(err)
	}
	got := boundBy(t, res)
	if got["chairman"] != "claude app:agent" || got["member_1"] != "gpt org:key" {
		t.Fatalf("type default: %v", got)
	}
	// Their key default beats the organization's key default, not an
	// admin's agent default; their agent default beats both.
	mine = catalog.WithPersonal([]store.DependencyPersonalDefault{
		personal("", "llm", "t.LLM", "gemini"), personal("member_2", "llm", "t.LLM", "local"), personal("chairman", "llm", "t.LLM", "local"),
	})
	res, err = Resolve(mine, councilInput())
	if err != nil {
		t.Fatal(err)
	}
	got = boundBy(t, res)
	if got["chairman"] != "local personal:agent" || got["member_1"] != "gemini personal:key" || got["member_2"] != "local personal:agent" {
		t.Fatalf("key and agent defaults: %v", got)
	}
	// Someone else's launch reads none of them.
	res, err = Resolve(catalog, councilInput())
	if err != nil {
		t.Fatal(err)
	}
	if got := boundBy(t, res); got["member_2"] != "gpt org:key" {
		t.Fatalf("everyone's: %v", got)
	}
	// A personal default for another app is not read.
	other := catalog.WithPersonal([]store.DependencyPersonalDefault{{OrgID: "org", UserID: "ann", AppID: "com.example.other", Key: "llm", Type: "t.LLM", ProfileID: "gemini"}})
	res, err = Resolve(other, councilInput())
	if err != nil {
		t.Fatal(err)
	}
	if got := boundBy(t, res); got["member_1"] != "gpt org:key" {
		t.Fatalf("another app's: %v", got)
	}
}

func TestAPersonsTypeDefaultDoesntBeatTheRouterKeyDefault(t *testing.T) {
	router := testProfile("router", "com.example.router", "t.Router", "", ImplementationNeed{Key: "router_llm", Type: "t.LLM"})
	catalog := testCatalog([]*Profile{router, testProfile("gpt", "com.example.gpt", "t.LLM", ""), testProfile("local", "com.example.local", "t.LLM", "")},
		orgBinding("router", "t.Router", "router"), orgBinding("router_llm", "t.LLM", "gpt"),
	).WithPersonal([]store.DependencyPersonalDefault{personal("", "", "t.LLM", "local")})
	res, err := Resolve(catalog, Input{App: &protocol.AppRef{ID: council}, Agents: []AgentInput{
		agentInput("sorter", registry.Need{Key: "router", Type: "t.Router"}, registry.Need{Key: "llm", Type: "t.LLM"}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, b := range res.Bound {
		got[b.Need.Key] = b.ProfileID
	}
	if got["router_llm"] != "gpt" || got["llm"] != "local" {
		t.Fatalf("bound = %v", got)
	}
	// An agent default names its key, so it serves the resolver's need of
	// that key for that agent too.
	catalog.Bindings = append(catalog.Bindings, store.DependencyBinding{OrgID: "org", Level: LevelApp, AppID: council, AgentID: "sorter", Key: "router_llm", Type: "t.LLM", ProfileID: "local"})
	res, err = Resolve(catalog, Input{App: &protocol.AppRef{ID: council}, Agents: []AgentInput{
		agentInput("sorter", registry.Need{Key: "router", Type: "t.Router"}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	var routerLLM *BoundNeed
	for i, b := range res.Bound {
		if b.Need.Key == "router_llm" {
			routerLLM = &res.Bound[i]
		}
	}
	if routerLLM == nil || routerLLM.ProfileID != "local" || routerLLM.Match != MatchAgent || routerLLM.Via != "router" {
		t.Fatalf("resolver's need: %+v (bound %+v, unbound %+v)", routerLLM, res.Bound, res.Unbound)
	}
}

func TestAnAgentDefaultCantSplitASharedNeed(t *testing.T) {
	catalog := councilCatalog(orgBinding("llm", "t.LLM", "gpt"), agentBinding("chairman", "llm", "t.LLM", "claude"))
	shared := registry.Need{Key: "llm", Type: "t.LLM", Scopes: []string{registry.ScopeGuild}}
	res, err := Resolve(catalog, Input{App: &protocol.AppRef{ID: council}, Agents: []AgentInput{agentInput("chairman", shared), agentInput("member_1", shared)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Bound) == 0 || len(res.Unbound) != 0 {
		t.Fatalf("the shared need isn't bound: bound %+v, unbound %+v", res.Bound, res.Unbound)
	}
	for _, b := range res.Bound {
		if b.ProfileID != "gpt" {
			t.Fatalf("a shared need took an agent default: %+v", res.Bound)
		}
	}
	// The default passed over says why where the need goes unbound.
	catalog = councilCatalog(agentBinding("chairman", "llm", "t.LLM", "claude"))
	res, err = Resolve(catalog, Input{App: &protocol.AppRef{ID: council}, Agents: []AgentInput{agentInput("chairman", shared)}})
	if err != nil || len(res.Unbound) != 1 || !strings.Contains(strings.Join(res.Unbound[0].Reasons, ";"), "agent default: \"llm\" is shared") {
		t.Fatalf("res = %+v, %v", res, err)
	}
}

func TestAnAgentDefaultKeepsItsPerKeyProfile(t *testing.T) {
	catalog := perKeyCatalog(
		store.DependencyBinding{OrgID: "org", Level: LevelOrg, Type: "t.FS", ProfileID: "fs"},
		store.DependencyBinding{OrgID: "org", Level: LevelApp, AppID: council, AgentID: "a", Key: "scratch", Type: "t.FS", ProfileID: "fs"},
	)
	res, err := Resolve(catalog, Input{App: &protocol.AppRef{ID: council}, Agents: []AgentInput{
		agentInput("a", registry.Need{Key: "filesystem", Type: "t.FS"}, registry.Need{Key: "scratch", Type: "t.FS"}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Bound) != 1 || res.Bound[0].Need.Key != "scratch" || res.Bound[0].Match != MatchAgent {
		t.Fatalf("bound = %+v", res.Bound)
	}
}

func TestKeyAndTypeDefaultsIgnoreAgentDefaults(t *testing.T) {
	// An agent default for one agent is no key default for another.
	catalog := councilCatalog(agentBinding("chairman", "llm", "t.LLM", "claude"))
	res, err := Resolve(catalog, Input{App: &protocol.AppRef{ID: council}, Agents: []AgentInput{agentInput("member_1", registry.Need{Key: "llm", Type: "t.LLM"})}})
	if err != nil || len(res.Unbound) != 1 {
		t.Fatalf("res = %+v, %v", res, err)
	}
}

// An app update that keeps an agent's id from a version that named it
// otherwise still gives it the defaults its app version's id has.
func TestAnAgentKeepingAnOlderIDReadsItsAppIDsDefaults(t *testing.T) {
	catalog := councilCatalog(
		appBinding(council, "llm", "t.LLM", "gpt"),
		agentBinding("chairman", "llm", "t.LLM", "claude"),
	)
	in := councilInput()
	in.Agents[0].ID, in.Agents[0].DefaultsID = "agent_7f3a", "chairman"
	res, err := Resolve(catalog, in)
	if err != nil {
		t.Fatal(err)
	}
	if got := boundBy(t, res)["agent_7f3a"]; got != "claude app:agent" {
		t.Fatalf("the kept agent is bound to %q, want the chairman's default", got)
	}
}

// A person's own key default needn't name the need's type, as the
// organization's needn't: it matches the need by its key alone.
func TestAPersonsUntypedKeyDefaultServesATypedNeed(t *testing.T) {
	catalog := councilCatalog(appBinding(council, "llm", "t.LLM", "gpt")).
		WithPersonal([]store.DependencyPersonalDefault{personal("", "llm", "", "local")})
	res, err := Resolve(catalog, councilInput())
	if err != nil {
		t.Fatal(err)
	}
	for agent, got := range boundBy(t, res) {
		if got != "local personal:key" {
			t.Fatalf("%s is bound to %q, want the person's untyped key default", agent, got)
		}
	}
}
