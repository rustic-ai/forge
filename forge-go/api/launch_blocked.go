package api

import (
	"fmt"
	"log/slog"
	"net/http"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

// blockedRequirements checks a stored guild's credentials before Forge relaunches it or retries
// its agents. With no agent ids it checks what a launch of the whole guild checks: every agent's
// credentials and the models its configuration lets members add later. With agent ids it checks
// only those agents. It returns nil when the launch may go ahead.
//
// A requirement that cannot be resolved (an agent class no longer registered, say) does not
// block: the launch reports it, and spawning still refuses an agent whose credentials are missing.
// Effects fail closed (effect-consent.md, "Failing closed, only for effects"): an effect evaluation
// that can't run refuses the launch with reason effect_check_failed. The guild's owner, from the
// database, agrees.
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
	ectx := storedEffectContext(model)
	if len(agentIDs) == 0 {
		response, err = s.evaluateRequirements(spec, profiles, model.OrganizationID, ectx)
	} else {
		response, err = s.evaluateAgentRequirements(spec, profiles, agentIDs, model.OrganizationID, ectx)
	}
	if err != nil {
		if guild.IsEffectCheckError(err) {
			return effectCheckFailedResponse(err, spec, model.OrganizationID)
		}
		slog.Warn("could not check the guild's credentials before launching it", "guild_id", model.ID, "error", err)
		return nil
	}
	if response.Ready {
		return nil
	}
	return &response
}

// evaluateAgentRequirements is evaluateRequirements for some of a guild's agents. It loads the
// catalog and the binding plan for effects, which it evaluates first: the agents' own and the
// guild map's, evaluated once per guild whichever agent uses it.
func (s *Server) evaluateAgentRequirements(spec *protocol.GuildSpec, dependencyProfiles map[string][]string, agentIDs []string, orgID string, ectx effectContext) (LaunchPreflightResponse, error) {
	reg, err := s.agentRegistry()
	if err != nil {
		return LaunchPreflightResponse{}, &guild.EffectCheckError{Err: fmt.Errorf("load agent registry: %w", err)}
	}
	effects, err := launchEffectRequirements(s.store, reg, s.Deployment(), spec, dependencyProfiles, agentIDs, orgID, ectx)
	if err != nil {
		return LaunchPreflightResponse{}, err
	}
	blockOnEffects := func(err error) (LaunchPreflightResponse, error) {
		if len(unmetEffects(effects)) > 0 {
			return effectsBlockedResponse(effects, spec, orgID), nil
		}
		return LaunchPreflightResponse{}, err
	}
	catalog, err := dependencies.LoadCatalog(s.store, orgID)
	if err != nil {
		return blockOnEffects(fmt.Errorf("load dependency profiles: %w", err))
	}
	profiles := map[string]configuredDependencyProfile{}
	for id, profile := range catalog.Profiles {
		profiles[id] = configuredFromProfile(profile)
	}
	// A stored agent's credentials are its profiles' at the versions its
	// bindings record (implementation-version-per-launch.md).
	versions := guild.AgentProfileVersions(catalog, spec, nil)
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
		agentRequirements, err := resolveAgentCredentialRequirements(agent, dependencyProfiles[agent.ID], reg, profilesAt(catalog, profiles, versions[agent.ID]), orgID)
		if err != nil {
			return blockOnEffects(err)
		}
		resolved = append(resolved, agentRequirements)
	}
	response, err := s.evaluateResolvedRequirements(resolved, spec, orgID, ectx.signInUser())
	if err != nil {
		return blockOnEffects(err)
	}
	addEffectRequirements(&response, effects)
	return response, nil
}

// replyBlockedLaunch answers a relaunch or retry whose credentials are missing the way a blocked
// blueprint launch is answered: 412 with a preflight whose actions set the missing credentials.
func (s *Server) replyBlockedLaunch(w http.ResponseWriter, response *LaunchPreflightResponse, userID, orgID string) {
	s.rememberLaunchPreflight(response, userID, orgID, "")
	ReplyJSON(w, http.StatusPreconditionFailed, response)
}
