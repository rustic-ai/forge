package api

import (
	"log/slog"
	"net/http"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// blockedRequirements checks a stored guild's credentials before Forge relaunches it or retries
// its agents. With no agent ids it checks what a launch of the whole guild checks: every agent's
// credentials and the models its configuration lets members add later. With agent ids it checks
// only those agents. It returns nil when the launch may go ahead.
//
// A requirement that cannot be resolved (an agent class no longer registered, say) does not
// block: the launch reports it, and spawning still refuses an agent whose credentials are missing.
func (s *Server) blockedRequirements(model *store.GuildModel, agentIDs []string) *LaunchPreflightResponse {
	spec := store.ToGuildSpec(model)
	profiles := make(map[string][]string, len(model.Agents))
	for index := range model.Agents {
		agent := &model.Agents[index]
		profiles[agent.ID] = agent.LaunchDependencyProfiles()
	}

	var (
		response LaunchPreflightResponse
		err      error
	)
	if len(agentIDs) == 0 {
		response, err = s.evaluateRequirements(spec, profiles, model.OrganizationID)
	} else {
		response, err = s.evaluateAgentRequirements(spec, profiles, agentIDs, model.OrganizationID)
	}
	if err != nil {
		slog.Warn("could not check the guild's credentials before launching it", "guild_id", model.ID, "error", err)
		return nil
	}
	if response.Ready {
		return nil
	}
	return &response
}

// evaluateAgentRequirements is evaluateRequirements for some of a guild's agents.
func (s *Server) evaluateAgentRequirements(spec *protocol.GuildSpec, dependencyProfiles map[string][]string, agentIDs []string, orgID string) (LaunchPreflightResponse, error) {
	if s.credentialRegistry == nil {
		reg, err := registry.Load("", s.oauthManager)
		if err != nil {
			return LaunchPreflightResponse{}, err
		}
		s.credentialRegistry = reg
	}
	profiles, err := loadConfiguredDependencyProfilesFor(dependencyConfigPath(), spec.App())
	if err != nil {
		return LaunchPreflightResponse{}, err
	}
	wanted := make(map[string]bool, len(agentIDs))
	for _, id := range agentIDs {
		wanted[id] = true
	}
	resolved := []resolvedAgentCredentialRequirements{}
	for index := range spec.Agents {
		agent := &spec.Agents[index]
		if !wanted[agent.ID] {
			continue
		}
		agentRequirements, err := resolveAgentCredentialRequirements(agent, dependencyProfiles[agent.ID], s.credentialRegistry, profiles)
		if err != nil {
			return LaunchPreflightResponse{}, err
		}
		resolved = append(resolved, agentRequirements)
	}
	return s.evaluateResolvedRequirements(resolved, spec, orgID)
}

// replyBlockedLaunch answers a relaunch or retry whose credentials are missing the way a blocked
// blueprint launch is answered: 412 with a preflight whose actions set the missing credentials.
func (s *Server) replyBlockedLaunch(w http.ResponseWriter, response *LaunchPreflightResponse, userID, orgID string) {
	s.rememberLaunchPreflight(response, userID, orgID, "")
	ReplyJSON(w, http.StatusPreconditionFailed, response)
}
