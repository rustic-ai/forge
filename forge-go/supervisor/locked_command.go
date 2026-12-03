package supervisor

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/rustic-ai/forge/forge-go/lockedenv"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// resolveAgentCommand returns the command that runs an agent on the host.
// An agent locked by its app package runs from its locked environment,
// built here if the dependency prewarmer hasn't built it already; any other
// uvx agent resolves its packages through uvx as before.
func resolveAgentCommand(ctx context.Context, entry *registry.AgentRegistryEntry, agentSpec *protocol.AgentSpec) ([]string, error) {
	if agentSpec.ForgeLock == nil || entry.Runtime != registry.RuntimeUVX {
		return registry.ResolveCommand(entry, agentSpec.ForgeExtraDeps), nil
	}
	dir, err := lockedenv.Ensure(ctx, agentSpec.ForgeLock, registry.AgentRequirements(entry, agentSpec.ForgeExtraDeps))
	if err != nil {
		return nil, fmt.Errorf("prepare locked environment for %s: %w", agentSpec.ID, err)
	}
	return lockedenv.Command(dir), nil
}

// resolveContainerCommand returns the uvx command for an agent run inside a
// container. A host environment can't run there, so a locked agent gets its
// lock's pinned versions through uv instead; hashes aren't enforced.
func resolveContainerCommand(entry *registry.AgentRegistryEntry, agentSpec *protocol.AgentSpec) []string {
	extraDeps := agentSpec.ForgeExtraDeps
	if agentSpec.ForgeLock != nil && entry.Runtime == registry.RuntimeUVX {
		pins, err := lockedenv.PinnedRequirements(agentSpec.ForgeLock)
		if err != nil {
			slog.Warn("locked agent runs unpinned in a container: lock unreadable", "agent_id", agentSpec.ID, "error", err)
		} else {
			slog.Info("locked agent runs in a container with pinned versions; hashes are not enforced there", "agent_id", agentSpec.ID, "lock", agentSpec.ForgeLock.File)
			extraDeps = append(append([]string(nil), extraDeps...), pins...)
		}
	}
	return registry.ResolveCommand(entry, extraDeps)
}
