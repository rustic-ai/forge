package pluginspec

import (
	"encoding/json"
	"testing"
)

func agent(t *testing.T, raw string) map[string]interface{} {
	t.Helper()
	var out map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestFindListsNestedPlugins(t *testing.T) {
	a := agent(t, `{"properties": {"llm_request_wrappers": [{"kind": "a.One", "inner": {"kind": "a.Two"}}], "kind": ""}}`)
	plugins := Find(a["properties"])
	if len(plugins) != 2 || plugins[0].Kind != "a.One" || plugins[1].Kind != "a.Two" {
		t.Fatalf("plugins = %+v", plugins)
	}
}

func TestAgentDeclaresDependencyNeedsBothPlaces(t *testing.T) {
	both := agent(t, `{"additional_dependencies": ["k"], "properties": {"w": [{"kind": "a.One", "depends_on": ["k"]}]}}`)
	if !AgentDeclaresDependency(both, "k") {
		t.Fatal("declared in both places")
	}
	pluginOnly := agent(t, `{"properties": {"w": [{"kind": "a.One", "depends_on": ["k"]}]}}`)
	if AgentDeclaresDependency(pluginOnly, "k") {
		t.Fatal("not in additional_dependencies")
	}
	agentOnly := agent(t, `{"additional_dependencies": ["k"], "properties": {"w": [{"kind": "a.One"}]}}`)
	if AgentDeclaresDependency(agentOnly, "k") {
		t.Fatal("no plugin lists it")
	}
}
