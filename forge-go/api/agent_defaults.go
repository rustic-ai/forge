package api

import (
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/guild/store"
)

// checkAgentDefault refuses an agent default (agent-and-personal-defaults.md,
// "Agent defaults") for an agent no installed version of the app names by an
// explicit id, for an agent with no need of the key and type, and for a need
// agents share, naming them: one binding serves them all.
func (s *Server) checkAgentDefault(catalog *dependencies.Catalog, appID, agentID, key, providedType string) (int, error) {
	installs, err := s.store.ListOrgAppInstalls(catalog.OrgID, appID)
	if err != nil {
		return http.StatusInternalServerError, fmt.Errorf("failed to read installed apps")
	}
	explicit, err := s.explicitAgentIDs(installs)
	if err != nil {
		return http.StatusInternalServerError, fmt.Errorf("failed to read the app's blueprints")
	}
	if !explicit[agentID] {
		return http.StatusUnprocessableEntity, fmt.Errorf("app %s has no agent with the id %q in an installed version; an agent default needs an agent the app names by its id", appID, agentID)
	}
	reg, err := s.agentRegistry()
	if err != nil {
		return http.StatusInternalServerError, err
	}
	found, shared := false, false
	var sharers []string
	for i := range installs {
		input, _, _, err := s.installInput(reg, catalog, &installs[i])
		if err != nil {
			continue
		}
		plan, err := dependencies.Resolve(catalog, input)
		if err != nil {
			continue
		}
		names := map[string]string{}
		for _, agent := range input.Agents {
			names[agent.ID] = agent.Name
		}
		consider := func(id string, need dependenciesNeed) {
			if need.Key != key || need.Type != providedType {
				return
			}
			if id == agentID {
				found = true
				shared = shared || need.Shared
			}
			if need.Shared && !containsAgentName(sharers, names[id]) {
				sharers = append(sharers, names[id])
			}
		}
		for _, bound := range plan.Bound {
			consider(bound.AgentID, dependenciesNeed{Key: bound.Need.Key, Type: bound.Need.Type, Shared: bound.Need.Shared()})
		}
		for _, unbound := range plan.Unbound {
			for _, id := range unbound.AgentIDs {
				consider(id, dependenciesNeed{Key: unbound.Need.Key, Type: unbound.Need.Type, Shared: unbound.Need.Shared()})
			}
		}
		for _, agent := range input.Agents {
			for _, need := range agent.Needs {
				consider(agent.ID, dependenciesNeed{Key: need.Key, Type: need.Type, Shared: need.Shared()})
			}
		}
	}
	if !found {
		return http.StatusUnprocessableEntity, fmt.Errorf("agent %q of app %s has no need %s (%s)", agentID, appID, key, providedType)
	}
	if shared {
		sort.Strings(sharers)
		return http.StatusUnprocessableEntity, fmt.Errorf("%s (%s) is shared by %s, so one agent's default can't set it; set it for the app", key, providedType, strings.Join(sharers, ", "))
	}
	return http.StatusOK, nil
}

type dependenciesNeed struct {
	Key, Type string
	Shared    bool
}

func containsAgentName(names []string, name string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}

// explicitAgentIDs are the agent ids the blueprints of installed app
// versions state: an agent without one gets an id that can change with every
// version, so no default names it.
func (s *Server) explicitAgentIDs(installs []store.OrgAppInstall) (map[string]bool, error) {
	ids := make([]string, 0, len(installs))
	for _, install := range installs {
		ids = append(ids, install.BlueprintID)
	}
	specs, err := s.store.GetBlueprintSpecs(ids)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, spec := range specs {
		agents, _ := spec["agents"].([]interface{})
		for _, raw := range agents {
			agent, _ := raw.(map[string]interface{})
			if id, _ := agent["id"].(string); strings.TrimSpace(id) != "" {
				out[strings.TrimSpace(id)] = true
			}
		}
	}
	return out, nil
}
