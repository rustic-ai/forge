package dependencies

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

func storeImplementation(t *testing.T, db store.Store, impl Implementation, source, orgID string) {
	t.Helper()
	row, err := impl.Record(source, "", "")
	if err != nil {
		t.Fatal(err)
	}
	row.OrgID = orgID
	if err := db.SaveDependencyImplementation(row); err != nil {
		t.Fatal(err)
	}
}

func setHostDefaults(t *testing.T, entries ...HostDefault) {
	t.Helper()
	if err := SetHostDefaults(entries); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = SetHostDefaults(nil) })
}

func TestTypeDefaultsComeAfterKeyDefaultsAtEveryLevel(t *testing.T) {
	catalog := testCatalog([]*Profile{
		testProfile("org-llm", "com.example.org", "t.LLM", ""),
		testProfile("app-llm", "com.example.app", "t.LLM", ""),
		testProfile("router-llm", "com.example.router", "t.LLM", ""),
	},
		store.DependencyBinding{OrgID: "org", Level: LevelOrg, Type: "t.LLM", ProfileID: "org-llm"},
		store.DependencyBinding{OrgID: "org", Level: LevelApp, AppID: "com.example.a", Type: "t.LLM", ProfileID: "app-llm"},
		orgBinding("router_llm", "t.LLM", "router-llm"),
	)
	agent := agentInput("a",
		registry.Need{Key: "llm", Type: "t.LLM"},
		registry.Need{Key: "router_llm", Type: "t.LLM"},
	)
	res, err := Resolve(catalog, Input{App: &protocol.AppRef{ID: "com.example.a"}, Agents: []AgentInput{agent}})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, b := range res.Bound {
		got[b.Need.Key] = b.Level + ":" + b.Match + ":" + b.ProfileID
	}
	// The app's type default covers llm; the organization's key default
	// for router_llm beats it for the router.
	if got["llm"] != "app:type:app-llm" || got["router_llm"] != "org:key:router-llm" {
		t.Fatalf("bound = %v", got)
	}

	res, err = Resolve(catalog, Input{App: &protocol.AppRef{ID: "com.example.b"}, Agents: []AgentInput{agent}})
	if err != nil || len(res.Bound) != 2 || res.Bound[0].ProfileID != "org-llm" || res.Bound[0].Match != MatchType {
		t.Fatalf("another app takes the organization's type default: %+v, %v", res, err)
	}
}

func TestATypeDefaultServesAResolversNeed(t *testing.T) {
	router := testProfile("router", "com.example.router", "t.Router", "", ImplementationNeed{Key: "router_llm", Type: "t.LLM"})
	catalog := testCatalog([]*Profile{router, testProfile("llm", "com.example.chat", "t.LLM", "")},
		orgBinding("router", "t.Router", "router"),
		store.DependencyBinding{OrgID: "org", Level: LevelOrg, Type: "t.LLM", ProfileID: "llm"},
	)
	res, err := Resolve(catalog, Input{Agents: []AgentInput{agentInput("a", registry.Need{Key: "router", Type: "t.Router"})}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Unbound) != 0 || len(res.Bound) != 2 || res.Bound[1].Need.Key != "router_llm" || res.Bound[1].ProfileID != "llm" || res.Bound[1].Via != "router" {
		t.Fatalf("res = %+v", res)
	}
}

func TestADefaultThatDoesntFitIsPassedOverForTheSystemDefault(t *testing.T) {
	db := newTestStore(t)
	storeImplementation(t, db, Implementation{
		ID: "ai.rustic.fs", Version: "1.0.0", ClassName: "fs.Resolver", ProvidedType: "t.FS", PerKey: true,
		Presets: []Preset{
			{ID: "fs_async", DisplayName: "Async"},
			{ID: "fs_sync", DisplayName: "Sync", Capabilities: []string{"synchronous"}, Default: true},
		},
	}, SourceBuiltin, "")
	if err := db.SaveDependencyProfile(&store.DependencyProfile{OrgID: "org", ID: "fs_async", ImplementationID: "ai.rustic.fs", ImplementationVersion: "1.0.0"}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveDependencyBinding(&store.DependencyBinding{OrgID: "org", Level: LevelOrg, Type: "t.FS", ProfileID: "fs_async"}); err != nil {
		t.Fatal(err)
	}
	catalog, err := LoadCatalog(db, "org")
	if err != nil {
		t.Fatal(err)
	}
	if def := catalog.System["t.FS"]; def == nil || def.ProfileID != "fs_sync" || def.Source != SystemSourceImplementation || catalog.Virtual["fs_sync"] == nil {
		t.Fatalf("system default = %+v, virtual = %v", def, catalog.Virtual)
	}

	res, err := Resolve(catalog, Input{Agents: []AgentInput{
		agentInput("researcher", registry.Need{Key: "filesystem", Type: "t.FS", Capabilities: []string{"synchronous"}}),
		agentInput("writer", registry.Need{Key: "filesystem", Type: "t.FS"}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]BoundNeed{}
	for _, b := range res.Bound {
		got[b.AgentID] = b
	}
	if b := got["researcher"]; b.ProfileID != "fs_sync" || b.Match != MatchSystem || !b.Virtual {
		t.Fatalf("researcher = %+v", b)
	}
	if b := got["writer"]; b.ProfileID != "fs_async" || b.Match != MatchType || b.Virtual {
		t.Fatalf("writer = %+v", b)
	}

	// A launch stores the virtual profile, once; a second launch finds it.
	// Storing it isn't a write an admin's checks depend on, so it doesn't
	// count: a save checked meanwhile still commits.
	before, err := db.DependencyWriteVersion("org")
	if err != nil {
		t.Fatal(err)
	}
	if err := StoreVirtualProfiles(db, "org", res); err != nil {
		t.Fatal(err)
	}
	if after, err := db.DependencyWriteVersion("org"); err != nil || after != before {
		t.Fatalf("storing a system default's profile moved the write version from %d to %d (%v)", before, after, err)
	}
	row, err := db.GetDependencyProfile("org", "fs_sync")
	if err != nil || row.ImplementationID != "ai.rustic.fs" || !strings.Contains(strings.Join(row.Capabilities, ","), "synchronous") {
		t.Fatalf("stored = %+v, %v", row, err)
	}
	if err := StoreVirtualProfiles(db, "org", res); err != nil {
		t.Fatal(err)
	}
	catalog, err = LoadCatalog(db, "org")
	if err != nil || catalog.Profiles["fs_sync"] == nil || catalog.Virtual["fs_sync"] != nil || catalog.System["t.FS"].ProfileID != "fs_sync" {
		t.Fatalf("after the launch the system default is the stored profile: %+v, %v", catalog.System["t.FS"], err)
	}
}

func TestATypeDefaultServesOneKeyOfAPerKeyTypePerAgent(t *testing.T) {
	catalog := testCatalog([]*Profile{testProfile("fs", "ai.rustic.fs", "t.FS", ""), testProfile("llm", "com.example.chat", "t.LLM", "")},
		store.DependencyBinding{OrgID: "org", Level: LevelOrg, Type: "t.FS", ProfileID: "fs"},
		store.DependencyBinding{OrgID: "org", Level: LevelOrg, Type: "t.LLM", ProfileID: "llm"},
	)
	catalog.Implementations = map[string]*Implementation{
		implementationKey("ai.rustic.fs", "1.0.0"):     {ID: "ai.rustic.fs", Version: "1.0.0", ProvidedType: "t.FS", PerKey: true},
		implementationKey("com.example.chat", "1.0.0"): {ID: "com.example.chat", Version: "1.0.0", ProvidedType: "t.LLM"},
	}
	res, err := Resolve(catalog, Input{Agents: []AgentInput{
		agentInput("a",
			registry.Need{Key: "filesystem", Type: "t.FS"}, registry.Need{Key: "scratch", Type: "t.FS"},
			registry.Need{Key: "llm", Type: "t.LLM"}, registry.Need{Key: "router_llm", Type: "t.LLM"},
		),
		agentInput("b", registry.Need{Key: "filesystem", Type: "t.FS"}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	bound := map[string]bool{}
	for _, b := range res.Bound {
		bound[b.AgentID+"/"+b.Need.Key] = true
	}
	if !bound["a/filesystem"] || bound["a/scratch"] || !bound["a/llm"] || !bound["a/router_llm"] || !bound["b/filesystem"] {
		t.Fatalf("bound = %v", bound)
	}
	if len(res.Unbound) != 1 || res.Unbound[0].Need.Key != "scratch" || !strings.Contains(strings.Join(res.Unbound[0].Reasons, ";"), "one store per agent") {
		t.Fatalf("unbound = %+v", res.Unbound)
	}
}

func TestAPerKeyTypeDefaultServesAResolversNeed(t *testing.T) {
	memory := testProfile("memory", "com.example.memory", "t.Memory", "", ImplementationNeed{Key: "filesystem", Type: "t.FS"})
	catalog := testCatalog([]*Profile{memory, testProfile("fs", "ai.rustic.fs", "t.FS", "")},
		orgBinding("memory", "t.Memory", "memory"),
		store.DependencyBinding{OrgID: "org", Level: LevelOrg, Type: "t.FS", ProfileID: "fs"},
	)
	catalog.Implementations = map[string]*Implementation{
		implementationKey("ai.rustic.fs", "1.0.0"):       {ID: "ai.rustic.fs", Version: "1.0.0", ProvidedType: "t.FS", PerKey: true},
		implementationKey("com.example.memory", "1.0.0"): {ID: "com.example.memory", Version: "1.0.0", ProvidedType: "t.Memory"},
	}
	// The resolver's file system takes the per-key profile; the agent's own
	// file system under another key may not share it.
	res, err := Resolve(catalog, Input{Agents: []AgentInput{agentInput("a",
		registry.Need{Key: "memory", Type: "t.Memory"}, registry.Need{Key: "scratch", Type: "t.FS"})}})
	if err != nil {
		t.Fatal(err)
	}
	bound := map[string]string{}
	for _, b := range res.Bound {
		bound[b.Need.Key] = b.ProfileID
	}
	if bound["memory"] != "memory" || bound["filesystem"] != "fs" || bound["scratch"] != "" || len(res.Unbound) != 1 {
		t.Fatalf("bound = %v, unbound = %+v", bound, res.Unbound)
	}

	res, err = Resolve(catalog, Input{Agents: []AgentInput{agentInput("a", registry.Need{Key: "memory", Type: "t.Memory"})}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Unbound) != 0 || len(res.Bound) != 2 || res.Bound[1].Need.Key != "filesystem" || res.Bound[1].ProfileID != "fs" {
		t.Fatalf("res = %+v", res)
	}
}

func TestASharedNeedIsResolvedAgainstEveryAgentsCapabilities(t *testing.T) {
	plain := testProfile("plain", "com.example.kv", "t.KV", "")
	fast := testProfile("fast", "com.example.kv", "t.KV", "")
	fast.Capabilities = []string{"fast"}
	catalog := testCatalog([]*Profile{plain, fast},
		store.DependencyBinding{OrgID: "org", Level: LevelOrg, Type: "t.KV", ProfileID: "plain"},
	)
	catalog.System = map[string]*SystemDefault{"t.KV": {Type: "t.KV", ProfileID: "fast"}}
	res, err := Resolve(catalog, Input{Agents: []AgentInput{
		agentInput("a", registry.Need{Key: "kv", Type: "t.KV", Scopes: []string{registry.ScopeGuild}}),
		agentInput("b", registry.Need{Key: "kv", Type: "t.KV", Scopes: []string{registry.ScopeGuild}, Capabilities: []string{"fast"}}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range res.Bound {
		if b.ProfileID != "fast" {
			t.Fatalf("one shared key split into per-agent profiles: %+v", res.Bound)
		}
	}
	if len(res.Bound) != 2 {
		t.Fatalf("bound = %+v, unbound = %+v", res.Bound, res.Unbound)
	}
}

func TestSystemDefaultsFromConfigurationAndMarks(t *testing.T) {
	db := newTestStore(t)
	storeImplementation(t, db, Implementation{ID: "ai.rustic.kv-redis", Version: "1.0.0", ClassName: "r.R", ProvidedType: "t.KV",
		Presets: []Preset{{ID: "kv_redis", DisplayName: "Redis", Default: true}}}, SourceBuiltin, "")
	storeImplementation(t, db, Implementation{ID: "ai.rustic.kv-nats", Version: "1.0.0", ClassName: "n.N", ProvidedType: "t.KV",
		Presets: []Preset{{ID: "kv_nats", DisplayName: "NATS"}}}, SourceBuiltin, "")
	// A store's mark counts only for a type no built-in implementation provides.
	storeImplementation(t, db, Implementation{ID: "com.store.kv", Version: "1.0.0", ClassName: "s.S", ProvidedType: "t.KV",
		Presets: []Preset{{ID: "kv_store", DisplayName: "Store", Default: true}}}, "store", "org")
	storeImplementation(t, db, Implementation{ID: "com.store.maps", Version: "1.0.0", ClassName: "m.M", ProvidedType: "t.Maps",
		Presets: []Preset{{ID: "maps", DisplayName: "Maps", Default: true}}}, "store", "org")
	storeImplementation(t, db, Implementation{ID: "ai.rustic.chat", Version: "1.0.0", ClassName: "c.C", ProvidedType: "t.LLM"}, SourceBuiltin, "")
	if err := db.SaveDependencyProfile(&store.DependencyProfile{OrgID: "org", ID: "llm", ImplementationID: "ai.rustic.chat", ImplementationVersion: "1.0.0"}); err != nil {
		t.Fatal(err)
	}

	catalog, err := LoadCatalog(db, "org")
	if err != nil {
		t.Fatal(err)
	}
	if catalog.System["t.KV"].ProfileID != "kv_redis" || catalog.System["t.Maps"].ProfileID != "maps" || catalog.System["t.LLM"] != nil {
		t.Fatalf("marks: %+v %+v %+v", catalog.System["t.KV"], catalog.System["t.Maps"], catalog.System["t.LLM"])
	}

	setHostDefaults(t,
		HostDefault{Type: "t.KV", Implementation: "ai.rustic.kv-nats", Preset: "kv_nats"},
		HostDefault{Type: "t.LLM", Profile: "llm"},
	)
	catalog, err = LoadCatalog(db, "org")
	if err != nil {
		t.Fatal(err)
	}
	kv, llm := catalog.System["t.KV"], catalog.System["t.LLM"]
	if kv.ProfileID != "kv_nats" || kv.Source != SystemSourceConfig || llm.ProfileID != "llm" || llm.Source != SystemSourceConfig {
		t.Fatalf("configuration: %+v %+v", kv, llm)
	}

	// A profile of the preset's id from another implementation keeps the
	// system default from applying.
	if err := db.SaveDependencyProfile(&store.DependencyProfile{OrgID: "org", ID: "kv_nats", ImplementationID: "ai.rustic.kv-redis", ImplementationVersion: "1.0.0"}); err != nil {
		t.Fatal(err)
	}
	catalog, err = LoadCatalog(db, "org")
	if err != nil {
		t.Fatal(err)
	}
	if def := catalog.System["t.KV"]; def.ProfileID != "" || !strings.Contains(def.Problem, "already exists") {
		t.Fatalf("collision: %+v", def)
	}
	res, err := Resolve(catalog, Input{Agents: []AgentInput{agentInput("a", registry.Need{Key: "kv", Type: "t.KV"})}})
	if err != nil || len(res.Unbound) != 1 || !strings.Contains(strings.Join(res.Unbound[0].Reasons, ";"), "system default: a profile named") {
		t.Fatalf("res = %+v, %v", res, err)
	}
}

func TestParseHostDefaults(t *testing.T) {
	entries, err := ParseHostDefaults([]byte("defaults:\n  - type: t.KV\n    implementation: ai.rustic.kv-nats\n    preset: kv_nats\n  - type: t.LLM\n    profile: llm\n"), "test")
	if err != nil || len(entries) != 2 || entries[1].Profile != "llm" {
		t.Fatalf("entries = %+v, %v", entries, err)
	}
	for _, bad := range []string{
		"defaults:\n  - type: t.KV\n",
		"defaults:\n  - type: t.KV\n    profile: a\n  - type: t.KV\n    profile: b\n",
		"defaults:\n  - type: t.KV\n    profile: a\n    implementation: b\n",
		"defaults:\n  - type: t.KV\n    profile: a\n    unknown: b\n",
	} {
		if _, err := ParseHostDefaults([]byte(bad), "test"); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	if _, err := ParseHostDefaults(nil, "empty"); err != nil {
		t.Fatalf("an empty file: %v", err)
	}
}

func TestOnlyOnePresetMayBeTheDefault(t *testing.T) {
	impl := Implementation{ID: "ai.rustic.x", Version: "1.0.0", ClassName: "x.X", ProvidedType: "t.X",
		Presets: []Preset{{ID: "a", DisplayName: "A", Default: true}, {ID: "b", DisplayName: "B", Default: true}}}
	if err := impl.Validate(); err == nil || !strings.Contains(err.Error(), "only one preset") {
		t.Fatalf("err = %v", err)
	}
}

func TestChoicesPutThePreferredFirstThenReadyProfilesThenPresets(t *testing.T) {
	catalog := testCatalog([]*Profile{
		testProfile("b-llm", "com.example.b", "t.LLM", ""),
		testProfile("a-llm", "com.example.a", "t.LLM", ""),
		testProfile("p-llm", "com.example.pref", "t.LLM", ""),
		testProfile("other", "com.example.o", "t.Other", ""),
	})
	need := registry.Need{Key: "llm", Type: "t.LLM"}
	ready := func(profile *Profile) bool { return profile.ID != "a-llm" }
	var got []string
	for _, choice := range catalog.Choices(need, "com.example.pref", ready) {
		got = append(got, choice.ProfileID)
	}
	want := []string{"p-llm", "b-llm", "a-llm"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("choices %v, want %v", got, want)
	}
}

func TestTheDefaultsFileIsReadAgainWhenItChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dependency-defaults.yaml")
	t.Setenv(HostDefaultsEnv, path)
	t.Cleanup(func() { _ = SetHostDefaults(nil) })
	entries, err := UseHostDefaultsFile()
	if err != nil || len(entries) != 0 {
		t.Fatalf("no file: %v %v", entries, err)
	}
	if err := os.WriteFile(path, []byte("defaults:\n  - type: t.LLM\n    profile: llm\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := currentHostDefaults()["t.LLM"].Profile; got != "llm" {
		t.Fatalf("after writing the file: %q", got)
	}
	// A file that no longer parses keeps what was read.
	if err := os.WriteFile(path, []byte("defaults:\n  - type: t.LLM\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := currentHostDefaults()["t.LLM"].Profile; got != "llm" {
		t.Fatalf("after a bad file: %q", got)
	}
}

// perKeyCatalog has a per-key file system profile, fs, and a second one,
// other, both of type t.FS.
func perKeyCatalog(bindings ...store.DependencyBinding) *Catalog {
	catalog := testCatalog([]*Profile{testProfile("fs", "ai.rustic.fs", "t.FS", ""), testProfile("other", "ai.rustic.fs", "t.FS", "")}, bindings...)
	catalog.Implementations = map[string]*Implementation{
		implementationKey("ai.rustic.fs", "1.0.0"): {ID: "ai.rustic.fs", Version: "1.0.0", ProvidedType: "t.FS", PerKey: true},
	}
	return catalog
}

func TestAKeyDefaultKeepsItsPerKeyProfileWhateverTheOrderOfTheNeeds(t *testing.T) {
	catalog := perKeyCatalog(
		store.DependencyBinding{OrgID: "org", Level: LevelOrg, Type: "t.FS", ProfileID: "fs"},
		orgBinding("scratch", "t.FS", "fs"),
	)
	for _, needs := range [][]registry.Need{
		{{Key: "filesystem", Type: "t.FS"}, {Key: "scratch", Type: "t.FS"}},
		{{Key: "scratch", Type: "t.FS"}, {Key: "filesystem", Type: "t.FS"}},
	} {
		res, err := Resolve(catalog, Input{Agents: []AgentInput{agentInput("a", needs...)}})
		if err != nil {
			t.Fatal(err)
		}
		// scratch names fs by its key; the type default can't give fs to
		// filesystem as well, whichever need comes first.
		if len(res.Bound) != 1 || res.Bound[0].Need.Key != "scratch" || res.Bound[0].ProfileID != "fs" {
			t.Fatalf("order %v: bound = %+v", needs, res.Bound)
		}
		if len(res.Unbound) != 1 || res.Unbound[0].Need.Key != "filesystem" || !strings.Contains(strings.Join(res.Unbound[0].Reasons, ";"), "one store per agent") {
			t.Fatalf("order %v: unbound = %+v", needs, res.Unbound)
		}
	}
}

func TestASystemDefaultChosenAtLaunchIsStoredAndCountsForPerKey(t *testing.T) {
	db := newTestStore(t)
	storeImplementation(t, db, Implementation{
		ID: "ai.rustic.fs", Version: "1.0.0", ClassName: "fs.Resolver", ProvidedType: "t.FS", PerKey: true,
		Presets: []Preset{{ID: "fs_sync", DisplayName: "Sync", Default: true}},
	}, SourceBuiltin, "")
	catalog, err := LoadCatalog(db, "org")
	if err != nil {
		t.Fatal(err)
	}
	agent := agentInput("a", registry.Need{Key: "filesystem", Type: "t.FS"}, registry.Need{Key: "scratch", Type: "t.FS"})
	agent.LaunchProfiles = map[string]string{"scratch": "fs_sync"}
	res, err := Resolve(catalog, Input{Agents: []AgentInput{agent}})
	if err != nil {
		t.Fatal(err)
	}
	if res.VirtualRows["fs_sync"] == nil {
		t.Fatalf("the launch doesn't store the profile chosen at launch: %+v", res)
	}
	// scratch holds fs_sync, so the system default can't give it to
	// filesystem too.
	if len(res.Bound) != 1 || res.Bound[0].Need.Key != "scratch" || res.Bound[0].Level != LevelLaunch {
		t.Fatalf("bound = %+v", res.Bound)
	}
	if err := StoreVirtualProfiles(db, "org", res); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetDependencyProfile("org", "fs_sync"); err != nil {
		t.Fatalf("not stored: %v", err)
	}
}

func TestAChoiceForThisLaunchServesEveryNeedOfItsKeyAndType(t *testing.T) {
	router := testProfile("router", "com.example.router", "t.Router", "", ImplementationNeed{Key: "router_llm", Type: "t.LLM"})
	catalog := testCatalog([]*Profile{router, testProfile("llm", "com.example.chat", "t.LLM", ""), testProfile("other", "com.example.other", "t.LLM", "")},
		orgBinding("router", "t.Router", "router"),
		orgBinding("router_llm", "t.LLM", "other"),
	)
	res, err := Resolve(catalog, Input{
		Agents: []AgentInput{
			agentInput("a", registry.Need{Key: "router", Type: "t.Router"}, registry.Need{Key: "llm", Type: "t.LLM"}),
			agentInput("b", registry.Need{Key: "llm", Type: "t.LLM", Scopes: []string{"guild"}}),
		},
		Choices: map[string]string{ChoiceKey("router_llm", "t.LLM"): "llm", ChoiceKey("llm", "t.LLM"): "llm"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Unbound) != 0 {
		t.Fatalf("unbound = %+v", res.Unbound)
	}
	for _, b := range res.Bound {
		if b.Need.Type == "t.LLM" && (b.ProfileID != "llm" || b.Level != LevelChoice || b.Match != MatchKey) {
			t.Fatalf("a choice for this launch, before the organization's key default: %+v", b)
		}
	}
}

func TestALaunchFieldLeftUnchangedFollowsOnlyTheDefaultsItAllows(t *testing.T) {
	catalog := testCatalog([]*Profile{testProfile("org-llm", "com.example.org", "t.LLM", ""), testProfile("app-llm", "com.example.app", "t.LLM", "")},
		orgBinding("llm", "t.LLM", "org-llm"),
		store.DependencyBinding{OrgID: "org", Level: LevelOrg, Type: "t.LLM", ProfileID: "app-llm"},
	)
	agent := agentInput("a", registry.Need{Key: "llm", Type: "t.LLM"})
	agent.Limits = map[string]FieldLimit{"llm": {Field: "model", Profiles: []string{"app-llm"}}}
	res, err := Resolve(catalog, Input{Agents: []AgentInput{agent}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Bound) != 1 || res.Bound[0].ProfileID != "app-llm" || res.Bound[0].Match != MatchType {
		t.Fatalf("bound = %+v", res.Bound)
	}

	agent.Limits = map[string]FieldLimit{"llm": {Field: "model", Profiles: []string{"nothing"}}}
	res, err = Resolve(catalog, Input{Agents: []AgentInput{agent}})
	if err != nil || len(res.Unbound) != 1 || !strings.Contains(strings.Join(res.Unbound[0].Reasons, ";"), `launch field "model" allows only nothing`) {
		t.Fatalf("res = %+v, %v", res, err)
	}
	// The need's choices are those the field allows.
	agent.Limits = map[string]FieldLimit{"llm": {Field: "model", Profiles: []string{"missing"}}}
	res, err = Resolve(testCatalog([]*Profile{testProfile("org-llm", "com.example.org", "t.LLM", "")}), Input{Agents: []AgentInput{agent}})
	if err != nil || len(res.Unbound) != 1 || len(res.Unbound[0].Limits) != 1 {
		t.Fatalf("res = %+v, %v", res, err)
	}
	choices := []Choice{{Kind: ChoiceProfile, ProfileID: "org-llm"}, {Kind: ChoicePreset, Preset: "missing"}, {Kind: ChoiceImplementation}}
	if got := AllowedChoices(choices, res.Unbound[0].Limits); len(got) != 1 || got[0].Preset != "missing" {
		t.Fatalf("allowed = %+v", got)
	}
}

func TestWithImplementationIsTheCatalogAnAddWouldLeave(t *testing.T) {
	db := newTestStore(t)
	catalog, err := LoadCatalog(db, "org")
	if err != nil {
		t.Fatal(err)
	}
	impl := &Implementation{ID: "com.example.kv", Version: "1.0.0", ClassName: "kv.Resolver", ProvidedType: "t.KV",
		Presets: []Preset{{ID: "kv", DisplayName: "KV", Default: true}}}
	after := catalog.WithImplementation(impl)
	if def := after.System["t.KV"]; def == nil || def.ProfileID != "kv" {
		t.Fatalf("system default after the add = %+v", def)
	}
	if catalog.System["t.KV"] != nil || len(catalog.Implementations) != 0 {
		t.Fatal("the catalog it came from changed")
	}
}

func TestNamedBySystemDefaultCoversAProfileTheConfigurationNames(t *testing.T) {
	c := &Catalog{Virtual: map[string]*Profile{"virtual": {ID: "virtual"}}, System: map[string]*SystemDefault{
		"t.A": {Type: "t.A", ProfileID: "stored"},
		"t.B": {Type: "t.B", Problem: "missing", namedProfile: "named"},
	}}
	for id, want := range map[string]bool{"virtual": true, "stored": true, "named": true, "mine": false} {
		if got := c.NamedBySystemDefault(id); got != want {
			t.Errorf("NamedBySystemDefault(%q) = %v, want %v", id, got, want)
		}
	}
}
