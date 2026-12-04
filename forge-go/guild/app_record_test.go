package guild

import (
	"testing"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

func TestRecordAppRoutesListsTheGuildsRoutes(t *testing.T) {
	model := &store.GuildModel{
		Properties: store.JSONB{AppRecordKey: map[string]interface{}{"id": "com.a", "version": "1.0.0", "agents": map[string]interface{}{"A": "a1"}, "routes": []interface{}{}}},
		Routes:     []store.GuildRoutes{{}, {ID: "given"}},
	}
	recordAppRoutes(model)
	if model.Routes[0].ID == "" || model.Routes[1].ID != "given" {
		t.Fatalf("route ids = %q, %q", model.Routes[0].ID, model.Routes[1].ID)
	}
	routes := model.Properties[AppRecordKey].(map[string]interface{})["routes"].([]interface{})
	if len(routes) != 2 || routes[0] != model.Routes[0].ID || routes[1] != "given" {
		t.Fatalf("recorded routes = %v", routes)
	}

	plain := &store.GuildModel{Properties: store.JSONB{}, Routes: []store.GuildRoutes{{}}}
	recordAppRoutes(plain)
	if plain.Routes[0].ID == "" {
		t.Fatal("routes of guilds without an app get ids too")
	}
}

func TestAppRefForAgent(t *testing.T) {
	properties := map[string]interface{}{AppRecordKey: map[string]interface{}{"id": "com.a", "version": "1.0.0", "agents": map[string]interface{}{"A": "a1"}}}
	if ref := AppRefForAgent(properties, "a1"); ref == nil || *ref != (protocol.AppRef{ID: "com.a", Version: "1.0.0"}) {
		t.Fatalf("ref = %+v", ref)
	}
	if ref := AppRefForAgent(properties, "user-proxy"); ref != nil {
		t.Fatalf("an agent the app didn't create got %+v", ref)
	}
	if ref := AppRefForAgent(map[string]interface{}{}, "a1"); ref != nil {
		t.Fatalf("a guild without a record got %+v", ref)
	}
}
