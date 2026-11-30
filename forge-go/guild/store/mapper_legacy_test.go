package store

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAgentsStoredWithLegacyDependencyProfilesAreCleaned(t *testing.T) {
	model := &AgentModel{
		ID:        "vector_agent",
		Name:      "Vector Agent",
		ClassName: "rustic_ai.core.agents.indexing.vector_agent.VectorAgent",
		Properties: JSONB{
			legacyDependencyProfilesProperty: []interface{}{"filesystem", "vectorstore"},
		},
	}

	spec := ToAgentSpec(model)
	require.NotContains(t, spec.Properties, legacyDependencyProfilesProperty)
	require.Contains(t, model.Properties, legacyDependencyProfilesProperty, "the stored row is not modified")
	require.Equal(t, []string{"filesystem", "vectorstore"}, model.LaunchDependencyProfiles())
}

func TestLaunchDependencyProfilesPreferTheColumn(t *testing.T) {
	model := &AgentModel{
		DependencyProfiles: JSONBStringList{"llm_local"},
		Properties:         JSONB{legacyDependencyProfilesProperty: []interface{}{"llm_openai"}, "model": "x"},
	}
	require.Equal(t, []string{"llm_local"}, model.LaunchDependencyProfiles())
	require.Equal(t, map[string]interface{}{"model": "x"}, ToAgentSpec(model).Properties)
}
