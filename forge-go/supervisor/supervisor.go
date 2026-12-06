package supervisor

import (
	"context"

	"github.com/rustic-ai/forge/forge-go/helper/envvars"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// AgentSupervisor defines the lifecycle management interface for forging agents.
type AgentSupervisor interface {
	// Launch starts one launch of an agent. The supervisor writes the launch's manifest to a
	// file the agent reads, and starts it with the launch's environment.
	Launch(ctx context.Context, guildID string, agentSpec *protocol.AgentSpec, reg *registry.Registry, launch envvars.AgentLaunch) error

	// Stop requests graceful termination of an agent
	Stop(ctx context.Context, guildID, agentID string) error

	// Status returns the current lifecycle state of an agent
	Status(ctx context.Context, guildID, agentID string) (string, error)

	// StopAll terminates all agents managed by this supervisor
	StopAll(ctx context.Context) error
}
