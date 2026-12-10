package supervisor

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/rustic-ai/forge/forge-go/lockedenv"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// platformConstraints returns the constraints file pinning the platform's
// installed packages. Tests replace it.
var platformConstraints = lockedenv.PlatformConstraints

// resolveAgentCommand returns the command that runs an agent on the host.
// An agent locked by its app package runs from its locked environment,
// built here if the dependency prewarmer hasn't built it already; any other
// uvx agent resolves its packages through uvx. One with extra packages (the
// resolver packages of its bindings among them) resolves under the
// platform's installed versions, so they can't move the platform, as for a
// locked agent.
func resolveAgentCommand(ctx context.Context, entry *registry.AgentRegistryEntry, agentSpec *protocol.AgentSpec) ([]string, error) {
	if agentSpec.ForgeLock == nil || entry.Runtime != registry.RuntimeUVX {
		cmd := registry.ResolveCommand(entry, agentSpec.ForgeExtraDeps)
		if entry.Runtime != registry.RuntimeUVX || len(agentSpec.ForgeExtraDeps) == 0 {
			return cmd, nil
		}
		constraints, err := platformConstraints(ctx)
		if err != nil {
			return nil, fmt.Errorf("pin the platform packages for %s's extra packages: %w", agentSpec.ID, err)
		}
		return append([]string{cmd[0], "--with-requirements", constraints}, cmd[1:]...), nil
	}
	ensure := lockedenv.Ensure
	if entry.LockDropped {
		// A Studio override changed the class's packages: the lock no
		// longer describes the agent.
		ensure = lockedenv.EnsureOverridden
	}
	dir, err := ensure(ctx, agentSpec.ForgeLock, registry.AgentRequirements(entry, agentSpec.ForgeExtraDeps))
	if err != nil {
		return nil, fmt.Errorf("prepare locked environment for %s: %w", agentSpec.ID, err)
	}
	return lockedenv.Command(dir), nil
}

// resolveContainerCommand returns the uvx command for an agent run inside a
// container. A host environment can't run there, so a locked agent gets its
// lock's pinned versions through uv instead; hashes aren't enforced. The
// lock file is checked against its manifest hash and validated first, and
// an unusable lock stops the launch rather than running unpinned.
func resolveContainerCommand(entry *registry.AgentRegistryEntry, agentSpec *protocol.AgentSpec) ([]string, error) {
	extraDeps := agentSpec.ForgeExtraDeps
	if agentSpec.ForgeLock != nil && entry.Runtime == registry.RuntimeUVX && !entry.LockDropped {
		pins, err := lockedenv.PinnedRequirements(agentSpec.ForgeLock)
		if err != nil {
			return nil, fmt.Errorf("locked agent %s can't run in a container: %w", agentSpec.ID, err)
		}
		slog.Info("locked agent runs in a container with pinned versions; hashes are not enforced there", "agent_id", agentSpec.ID, "lock", agentSpec.ForgeLock.File)
		extraDeps = append(append(append([]string(nil), extraDeps...), pins...), agentSpec.ForgeLock.Resolvers...)
	} else if agentSpec.ForgeLock != nil {
		extraDeps = append(append([]string(nil), extraDeps...), agentSpec.ForgeLock.Resolvers...)
	}
	return registry.ResolveCommand(entry, extraDeps), nil
}

// RunsInContainer reports whether an agent of entry's class runs inside a
// container under sup, where a host locked environment is of no use.
func RunsInContainer(sup AgentSupervisor, entry *registry.AgentRegistryEntry) bool {
	switch s := sup.(type) {
	case *DockerSupervisor:
		return true
	case *DispatchingSupervisor:
		selected, err := s.selectSupervisor(entry)
		if err != nil {
			return false
		}
		_, docker := selected.(*DockerSupervisor)
		return docker || (selected == s.dockerSup && hasSupervisor(s.dockerSup))
	}
	return false
}
