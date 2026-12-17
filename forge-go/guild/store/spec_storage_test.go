package store_test

import (
	"encoding/json"
	"testing"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

func routeTo(agentName string, markForwarded bool) protocol.RoutingRule {
	return protocol.RoutingRule{
		Agent:         &protocol.AgentTag{Name: pointerStr(agentName)},
		Destination:   &protocol.RoutingDestination{Topics: protocol.TopicsFromSlice([]string{agentName + "-out"})},
		MarkForwarded: markForwarded,
	}
}

func agentNames(spec *protocol.GuildSpec) []string {
	names := make([]string, 0, len(spec.Agents))
	for _, agent := range spec.Agents {
		names = append(names, agent.Name)
	}
	return names
}

func routeAgentNames(spec *protocol.GuildSpec) []string {
	names := make([]string, 0, len(spec.Routes.Steps))
	for _, step := range spec.Routes.Steps {
		names = append(names, *step.Agent.Name)
	}
	return names
}

func assertOrder(t *testing.T, what string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s = %v, want %v", what, got, want)
		}
	}
}

// The metastore is shared with rusticai-core, which since 1.5 stores each
// row's complete spec in spec_data and orders agents and routes by position.
func TestStore_KeepsSpecOrderForwardingFlagAndSpecData(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()

	// IDs sort in the opposite order to the spec, so ID order can't pass.
	spec := &protocol.GuildSpec{
		ID:   "spec-storage-guild",
		Name: "Spec Storage Guild",
		Agents: []protocol.AgentSpec{
			{ID: "spec-storage-c", Name: "first", ClassName: "test.Agent"},
			{ID: "spec-storage-b", Name: "second", ClassName: "test.Agent"},
			{ID: "spec-storage-a", Name: "third", ClassName: "test.Agent"},
		},
		Routes: &protocol.RoutingSlip{Steps: []protocol.RoutingRule{
			routeTo("first", false),
			routeTo("second", true),
			routeTo("third", false),
		}},
	}

	model := store.FromGuildSpec(spec, "org-1", "user-1")
	agents := append([]store.AgentModel{}, model.Agents...)
	model.Agents = nil
	if err := db.CreateGuildWithAgents(model, agents); err != nil {
		t.Fatalf("CreateGuildWithAgents: %v", err)
	}

	stored, err := db.GetGuild(spec.ID)
	if err != nil {
		t.Fatalf("GetGuild: %v", err)
	}
	got := store.ToGuildSpec(stored)
	assertOrder(t, "agents", agentNames(got), []string{"first", "second", "third"})
	assertOrder(t, "routes", routeAgentNames(got), []string{"first", "second", "third"})
	for i, step := range got.Routes.Steps {
		if want := i == 1; step.MarkForwarded != want {
			t.Errorf("route %d MarkForwarded = %v, want %v", i, step.MarkForwarded, want)
		}
	}

	var guildData map[string]interface{}
	if err := json.Unmarshal(stored.SpecData, &guildData); err != nil {
		t.Fatalf("guild spec_data is not JSON: %v (%s)", err, stored.SpecData)
	}
	if guildData["id"] != spec.ID {
		t.Errorf("guild spec_data id = %v, want %q", guildData["id"], spec.ID)
	}
	for _, key := range []string{"agents", "routes"} {
		if _, ok := guildData[key]; ok {
			t.Errorf("guild spec_data has %q; agents and routes have their own rows", key)
		}
	}
	for _, agent := range stored.Agents {
		var agentData protocol.AgentSpec
		if err := json.Unmarshal(agent.SpecData, &agentData); err != nil || agentData.ID != agent.ID {
			t.Errorf("agent %s spec_data = %s (%v)", agent.ID, agent.SpecData, err)
		}
	}
	for _, route := range stored.Routes {
		var ruleData protocol.RoutingRule
		if err := json.Unmarshal(route.SpecData, &ruleData); err != nil || ruleData.MarkForwarded != route.MarkForwarded {
			t.Errorf("route %d spec_data = %s (%v)", route.Position, route.SpecData, err)
		}
	}

	// Rows added one at a time go after the existing ones.
	if err := db.CreateAgent(store.FromAgentSpec(&protocol.AgentSpec{ID: "spec-storage-0", Name: "fourth", ClassName: "test.Agent"}, spec.ID)); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	added := routeTo("fourth", false)
	if err := db.CreateGuildRoute(store.FromRoutingRule(spec.ID, &added)); err != nil {
		t.Fatalf("CreateGuildRoute: %v", err)
	}

	stored, err = db.GetGuild(spec.ID)
	if err != nil {
		t.Fatalf("GetGuild after adding: %v", err)
	}
	got = store.ToGuildSpec(stored)
	assertOrder(t, "agents after adding", agentNames(got), []string{"first", "second", "third", "fourth"})
	assertOrder(t, "routes after adding", routeAgentNames(got), []string{"first", "second", "third", "fourth"})

	listed, err := db.ListAgentsByGuild(spec.ID)
	if err != nil {
		t.Fatalf("ListAgentsByGuild: %v", err)
	}
	listedNames := make([]string, 0, len(listed))
	for _, agent := range listed {
		listedNames = append(listedNames, agent.Name)
	}
	assertOrder(t, "listed agents", listedNames, []string{"first", "second", "third", "fourth"})
}

// A rule's presentation has no column: it is kept in spec_data and read back
// from there.
func TestStore_RoutePresentationSurvivesStorage(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()

	step := protocol.PresentationStep
	withStep := routeTo("first", false)
	withStep.Presentation = &step
	spec := &protocol.GuildSpec{
		ID:     "presentation-guild",
		Name:   "Presentation Guild",
		Agents: []protocol.AgentSpec{{ID: "presentation-a", Name: "first", ClassName: "test.Agent"}},
		Routes: &protocol.RoutingSlip{Steps: []protocol.RoutingRule{withStep, routeTo("first", false)}},
	}
	model := store.FromGuildSpec(spec, "org-1", "user-1")
	agents := append([]store.AgentModel{}, model.Agents...)
	model.Agents = nil
	if err := db.CreateGuildWithAgents(model, agents); err != nil {
		t.Fatalf("CreateGuildWithAgents: %v", err)
	}
	added := routeTo("first", false)
	added.Presentation = &step
	if err := db.CreateGuildRoute(store.FromRoutingRule(spec.ID, &added)); err != nil {
		t.Fatalf("CreateGuildRoute: %v", err)
	}

	stored, err := db.GetGuild(spec.ID)
	if err != nil {
		t.Fatalf("GetGuild: %v", err)
	}
	got := store.ToGuildSpec(stored).Routes.Steps
	if len(got) != 3 {
		t.Fatalf("routes = %d, want 3", len(got))
	}
	for i, want := range []bool{true, false, true} {
		has := got[i].Presentation != nil && *got[i].Presentation == protocol.PresentationStep
		if has != want || (!want && got[i].Presentation != nil) {
			t.Errorf("route %d presentation = %v, want step: %v", i, got[i].Presentation, want)
		}
	}
	encoded, err := json.Marshal(got[1])
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &keys); err != nil {
		t.Fatal(err)
	}
	if _, ok := keys["presentation"]; ok {
		t.Errorf("a rule without presentation was written with it: %s", encoded)
	}
}
