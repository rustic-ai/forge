package supervisor

import (
	"strings"
	"testing"
)

func TestAgentProcessEnvironmentFiltersUndeclaredCredentials(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "parent-openai")
	t.Setenv("GITHUB_TOKEN", "parent-github")
	t.Setenv("FORGE_TEST_SETTING", "preserved")

	environment := agentProcessEnvironment([]string{"GITHUB_TOKEN=resolved-github", "FORGE_AGENT_CONFIG_JSON={}"})
	joined := strings.Join(environment, "\n")
	if strings.Contains(joined, "OPENAI_API_KEY=") {
		t.Fatal("undeclared parent credential leaked into agent environment")
	}
	if !strings.Contains(joined, "GITHUB_TOKEN=resolved-github") {
		t.Fatal("declared resolved credential was not injected")
	}
	if !strings.Contains(joined, "FORGE_TEST_SETTING=preserved") {
		t.Fatal("ordinary parent environment was not preserved")
	}
}

// The node's inherited launch variables would override the launch manifest; only those the
// supervisor sets for this launch reach the agent.
func TestAgentProcessEnvironmentDropsInheritedLaunchVariables(t *testing.T) {
	t.Setenv("FORGE_GUILD_JSON", `{"id":"node-guild"}`)
	t.Setenv("FORGE_AGENT_CONFIG_JSON", `{"id":"node-agent"}`)
	t.Setenv("FORGE_DEPENDENCY_CONFIG_JSON", `{}`)
	t.Setenv("FORGE_CLIENT_MODULE", "node.module")
	t.Setenv("FORGE_CLIENT_TYPE", "NodeClient")
	t.Setenv("FORGE_CLIENT_PROPERTIES_JSON", `{"node":true}`)
	t.Setenv("FORGE_DATA_DIR", "/node/data")

	environment := agentProcessEnvironment([]string{
		"FORGE_LAUNCH_MANIFEST=/launch/manifest.json",
		"FORGE_CLIENT_MODULE=rustic_ai.forge.messaging.supervisor_zmq",
		"FORGE_CLIENT_PROPERTIES_JSON={\"backend_config\":{}}",
		"FORGE_SUPERVISOR_ZMQ_CONFIG_JSON={\"endpoint\":\"ipc://x\"}",
	})
	values := map[string][]string{}
	for _, entry := range environment {
		key, value, _ := strings.Cut(entry, "=")
		values[key] = append(values[key], value)
	}
	for _, key := range []string{"FORGE_GUILD_JSON", "FORGE_AGENT_CONFIG_JSON", "FORGE_DEPENDENCY_CONFIG_JSON", "FORGE_CLIENT_TYPE"} {
		if _, ok := values[key]; ok {
			t.Errorf("inherited %s reached the agent: %v", key, values[key])
		}
	}
	expect := map[string]string{
		"FORGE_CLIENT_MODULE":              "rustic_ai.forge.messaging.supervisor_zmq",
		"FORGE_CLIENT_PROPERTIES_JSON":     `{"backend_config":{}}`,
		"FORGE_SUPERVISOR_ZMQ_CONFIG_JSON": `{"endpoint":"ipc://x"}`,
		"FORGE_LAUNCH_MANIFEST":            "/launch/manifest.json",
		"FORGE_DATA_DIR":                   "/node/data",
	}
	for key, want := range expect {
		if got := values[key]; len(got) != 1 || got[0] != want {
			t.Errorf("%s = %v, want exactly [%s]", key, got, want)
		}
	}
}
