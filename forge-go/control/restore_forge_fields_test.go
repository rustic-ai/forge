package control

import (
	"testing"

	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/stretchr/testify/require"
)

func TestRestoreForgeFieldsTakesTheStoredBindingsAndLock(t *testing.T) {
	stored := protocol.AgentSpec{
		ID:            "g#a",
		ForgeApp:      &protocol.AppRef{ID: "com.example.app", Version: "1.0.0"},
		ForgeLock:     &protocol.AgentLock{SHA256: "stored"},
		DependencyMap: map[string]protocol.DependencySpec{"llm": {ClassName: "bound.LLM"}},
	}
	guildSpec := &protocol.GuildSpec{Agents: []protocol.AgentSpec{stored}}
	requested := &protocol.AgentSpec{
		ID:            "g#a",
		ForgeApp:      &protocol.AppRef{ID: "com.other.app", Version: "9.9.9"},
		ForgeLock:     &protocol.AgentLock{SHA256: "requested"},
		DependencyMap: map[string]protocol.DependencySpec{"llm": {ClassName: "own.LLM"}},
	}
	restoreForgeFields(requested, guildSpec, "g")
	require.Equal(t, "com.example.app", requested.ForgeApp.ID)
	require.Equal(t, "stored", requested.ForgeLock.SHA256)
	require.Equal(t, "bound.LLM", requested.DependencyMap["llm"].ClassName)

	other := &protocol.AgentSpec{ID: "g#b", DependencyMap: map[string]protocol.DependencySpec{"llm": {ClassName: "own.LLM"}}}
	restoreForgeFields(other, guildSpec, "g")
	require.Equal(t, "own.LLM", other.DependencyMap["llm"].ClassName, "an agent the guild doesn't store is left as is")
}
