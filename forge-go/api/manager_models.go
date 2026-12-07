package api

import (
	"encoding/json"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

type EnsureGuildRequest struct {
	GuildSpec      *protocol.GuildSpec `json:"guild_spec"`
	OrganizationID string              `json:"organization_id"`
	CreatedBy      string              `json:"created_by"`
}

type EnsureGuildResponse struct {
	GuildSpec  *protocol.GuildSpec `json:"guild_spec"`
	WasCreated bool                `json:"was_created"`
	Status     store.GuildStatus   `json:"status"`
	// AgentFailures holds each agent's stored launch failure (rusticai-core's
	// AgentLaunchFailure), so a restarted manager does not relaunch an agent whose
	// failure was terminal.
	AgentFailures map[string]json.RawMessage `json:"agent_failures,omitempty"`
}

type GuildSpecWithStatusResponse struct {
	GuildSpec *protocol.GuildSpec `json:"guild_spec"`
	Status    store.GuildStatus   `json:"status"`
	CreatedBy string              `json:"created_by"`
	LastError json.RawMessage     `json:"last_error,omitempty"`
}

type UpdateGuildStatusRequest struct {
	Status store.GuildStatus `json:"status"`
}

type UpdateGuildStatusResponse struct {
	GuildID string            `json:"guild_id"`
	Status  store.GuildStatus `json:"status"`
}

type EnsureAgentResponse struct {
	AgentID string `json:"agent_id"`
	Created bool   `json:"created"`
	// MissingCredentials names the mandatory credentials the agent would launch without. The
	// manager does not launch an agent while any is missing.
	MissingCredentials []launchevents.CredentialNeed `json:"missing_credentials"`
	// AgentSpec is the agent as Forge stored it: pinned to the guild's app
	// version and lock, with its dependency bindings. The manager registers
	// and launches this spec, not the one it sent.
	AgentSpec *protocol.AgentSpec `json:"agent_spec,omitempty"`
}

type EnsureAgentRequest struct {
	Version            string              `json:"version"`
	AgentSpec          *protocol.AgentSpec `json:"agent_spec"`
	DependencyProfiles []string            `json:"dependency_profiles"`
}

type UpdateAgentStatusRequest struct {
	Status store.AgentStatus `json:"status"`
}

type UpdateAgentStatusResponse struct {
	AgentID string            `json:"agent_id"`
	Status  store.AgentStatus `json:"status"`
	Found   bool              `json:"found"`
}

type AddRouteRequest struct {
	RoutingRule *protocol.RoutingRule `json:"routing_rule"`
}

type AddRouteResponse struct {
	RuleHashID string `json:"rule_hashid"`
}

type RemoveRouteResponse struct {
	Deleted bool `json:"deleted"`
}

// HeartbeatStatusUpdateRequest records what the manager learned about one agent's launch.
// An empty status leaves the stored one as it is. LastError records the agent's launch
// failure; ClearLastError clears it when a new launch starts (an agent in error goes back
// to pending launch).
type HeartbeatStatusUpdateRequest struct {
	AgentID        string            `json:"agent_id"`
	AgentStatus    store.AgentStatus `json:"agent_status,omitempty"`
	GuildStatus    store.GuildStatus `json:"guild_status,omitempty"`
	LastError      json.RawMessage   `json:"last_error,omitempty"`
	ClearLastError bool              `json:"clear_last_error,omitempty"`
}

type HeartbeatStatusUpdateResponse struct {
	AgentID     string            `json:"agent_id"`
	AgentStatus store.AgentStatus `json:"agent_status"`
	GuildStatus store.GuildStatus `json:"guild_status"`
	AgentFound  bool              `json:"agent_found"`
}
