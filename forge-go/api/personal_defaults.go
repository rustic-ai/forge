package api

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/guild/store"
)

// PersonalDefaultRequest saves the caller's own default for one app
// (agent-and-personal-defaults.md, "Personal defaults"): for one agent's
// need (match "agent", with agent_id, key and provided_type), a key
// (match "key") or a type (match "type", no key).
type PersonalDefaultRequest struct {
	AppID        string `json:"app_id"`
	Match        string `json:"match"`
	AgentID      string `json:"agent_id,omitempty"`
	Key          string `json:"key,omitempty"`
	ProvidedType string `json:"provided_type,omitempty"`
	ProfileID    string `json:"profile_id"`
}

// PersonalDefaultResponse is one of the caller's own defaults.
type PersonalDefaultResponse struct {
	AppID        string    `json:"app_id"`
	Match        string    `json:"match"`
	AgentID      string    `json:"agent_id,omitempty"`
	AgentName    string    `json:"agent_name,omitempty"`
	Key          string    `json:"key,omitempty"`
	ProvidedType string    `json:"provided_type,omitempty"`
	ProfileID    string    `json:"profile_id"`
	ProfileName  string    `json:"profile_name,omitempty"`
	UpdatedAt    time.Time `json:"updated_at"`
}

func personalDefaultResponse(row store.DependencyPersonalDefault, catalog *dependencies.Catalog) PersonalDefaultResponse {
	match := dependencies.MatchKey
	switch {
	case row.AgentID != "":
		match = dependencies.MatchAgent
	case row.Key == "":
		match = dependencies.MatchType
	}
	out := PersonalDefaultResponse{AppID: row.AppID, Match: match, AgentID: row.AgentID, Key: row.Key,
		ProvidedType: row.Type, ProfileID: row.ProfileID, UpdatedAt: row.UpdatedAt}
	if catalog != nil {
		if profile := catalog.Profiles[row.ProfileID]; profile != nil {
			out.ProfileName = profile.DisplayName
		}
	}
	return out
}

// personalIdentity is the caller and their organization: a person's own
// defaults are read and written only by that person, named by the request's
// identity, never by its body. Membership of the organization is all it
// needs.
func (s *Server) personalIdentity(w http.ResponseWriter, r *http.Request) (userID, orgID string, ok bool) {
	userID, ok = s.requestUser(w, r, "")
	if !ok {
		return "", "", false
	}
	orgID, ok = s.orgFor(w, r, r.URL.Query().Get("organization_id"), true)
	if !ok {
		return "", "", false
	}
	if userID == "" {
		ReplyError(w, http.StatusForbidden, "a person's own defaults need a signed-in user")
		return "", "", false
	}
	return userID, orgID, true
}

// handleListPersonalDefaults is GET /api/me/dependency-defaults: the
// caller's own defaults in the organization.
func (s *Server) handleListPersonalDefaults(w http.ResponseWriter, r *http.Request) {
	userID, orgID, ok := s.personalIdentity(w, r)
	if !ok {
		return
	}
	rows, err := s.store.ListPersonalDefaults(orgID, userID)
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to list your defaults")
		return
	}
	catalog, err := dependencies.LoadCatalog(s.store, orgID)
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to read dependency profiles")
		return
	}
	var appIDs []string
	for _, row := range rows {
		if row.AgentID != "" {
			appIDs = append(appIDs, row.AppID)
		}
	}
	names := s.appAgentNames(orgID, appIDs)
	out := make([]PersonalDefaultResponse, 0, len(rows))
	for _, row := range rows {
		response := personalDefaultResponse(row, catalog)
		if row.AgentID != "" {
			response.AgentName = names[row.AppID][row.AgentID]
		}
		out = append(out, response)
	}
	ReplyJSON(w, http.StatusOK, out)
}

// handleSavePersonalDefault is PUT /api/me/dependency-defaults: saves the
// caller's own default for an installed app, replacing one for the same
// need. The profile must exist and provide the type; an agent's default
// follows the rules of everyone's (an explicit agent id, a need of the key
// and type, not shared). No integrity check runs: a person's own default
// never keeps a need bound for anyone else.
func (s *Server) handleSavePersonalDefault(w http.ResponseWriter, r *http.Request) {
	userID, orgID, ok := s.personalIdentity(w, r)
	if !ok {
		return
	}
	var req PersonalDefaultRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	req.AppID, req.AgentID, req.Key = strings.TrimSpace(req.AppID), strings.TrimSpace(req.AgentID), strings.TrimSpace(req.Key)
	req.ProvidedType, req.ProfileID = strings.TrimSpace(req.ProvidedType), strings.TrimSpace(req.ProfileID)
	if status, err := checkPersonalMatch(req.Match, req.AppID, req.AgentID, req.Key, req.ProvidedType); err != nil {
		ReplyError(w, status, err.Error())
		return
	}
	if req.ProfileID == "" {
		ReplyError(w, http.StatusUnprocessableEntity, "profile_id is required")
		return
	}
	if status, err := s.checkAppInstalled(orgID, req.AppID); err != nil {
		ReplyError(w, status, err.Error())
		return
	}
	catalog, err := dependencies.LoadCatalog(s.store, orgID)
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to read dependency profiles")
		return
	}
	profile, ok := catalog.Profiles[req.ProfileID]
	if !ok {
		problem := firstNonEmptyString(catalog.Problems[req.ProfileID], "it doesn't exist")
		ReplyError(w, http.StatusUnprocessableEntity, fmt.Sprintf("profile %q can't be used: %s", req.ProfileID, problem))
		return
	}
	if req.ProvidedType != "" && profile.ProvidedType != req.ProvidedType {
		ReplyError(w, http.StatusUnprocessableEntity, fmt.Sprintf("profile %q provides %s, not %s", req.ProfileID, profile.ProvidedType, req.ProvidedType))
		return
	}
	if !s.signInsVisible(profile.Requirements, orgID, userID) {
		ReplyError(w, http.StatusUnprocessableEntity, fmt.Sprintf("profile %q can't be used: it signs in with a provider you can't use", req.ProfileID))
		return
	}
	if req.AgentID != "" {
		if status, err := s.checkAgentDefault(catalog, req.AppID, req.AgentID, req.Key, req.ProvidedType); err != nil {
			ReplyError(w, status, err.Error())
			return
		}
	}
	row := store.DependencyPersonalDefault{OrgID: orgID, UserID: userID, AppID: req.AppID, AgentID: req.AgentID,
		Key: req.Key, Type: req.ProvidedType, ProfileID: req.ProfileID}
	if err := s.store.SavePersonalDefault(&row); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			ReplyError(w, http.StatusConflict, fmt.Sprintf("profile %q was deleted; choose another profile", req.ProfileID))
			return
		}
		ReplyError(w, http.StatusInternalServerError, "failed to save your default")
		return
	}
	ReplyJSON(w, http.StatusOK, personalDefaultResponse(row, catalog))
}

// handleDeletePersonalDefault is DELETE /api/me/dependency-defaults: removes
// one of the caller's own defaults, named by its app, match, agent, key and
// type in the query.
func (s *Server) handleDeletePersonalDefault(w http.ResponseWriter, r *http.Request) {
	userID, orgID, ok := s.personalIdentity(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	appID, agentID := strings.TrimSpace(q.Get("app_id")), strings.TrimSpace(q.Get("agent_id"))
	key, providedType := strings.TrimSpace(q.Get("key")), strings.TrimSpace(q.Get("provided_type"))
	if status, err := checkPersonalMatch(q.Get("match"), appID, agentID, key, providedType); err != nil {
		ReplyError(w, status, err.Error())
		return
	}
	if err := s.store.DeletePersonalDefault(orgID, userID, appID, agentID, key, providedType); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			ReplyError(w, http.StatusNotFound, "default not found")
			return
		}
		ReplyError(w, http.StatusInternalServerError, "failed to remove your default")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// checkPersonalMatch checks a personal default's grain: every one is for an
// app, and names what its match needs, as everyone's defaults do.
func checkPersonalMatch(match, appID, agentID, key, providedType string) (int, error) {
	if appID == "" {
		return http.StatusUnprocessableEntity, fmt.Errorf("your own default is for one app: name its app_id")
	}
	if match == "" {
		return http.StatusUnprocessableEntity, fmt.Errorf(`match is required: "agent", "key" or "type"`)
	}
	return checkBindingMatch(match, store.BindingLevelApp, agentID, key, providedType)
}

// appAgentNames names the agents of the given apps, by app and agent id, as
// the installed versions' blueprints do; a later version's name wins. An app
// whose blueprints can't be read is left out, and its agents are shown by id.
func (s *Server) appAgentNames(orgID string, appIDs []string) map[string]map[string]string {
	out := map[string]map[string]string{}
	for _, appID := range appIDs {
		if out[appID] != nil {
			continue
		}
		names := map[string]string{}
		out[appID] = names
		installs, err := s.store.ListOrgAppInstalls(orgID, appID)
		if err != nil {
			continue
		}
		specs, err := s.installSpecs(installs)
		if err != nil {
			continue
		}
		for _, install := range installs {
			if spec, ok := specs[install.BlueprintID]; ok {
				for _, agent := range spec.Agents {
					if agent.Name != "" {
						names[agent.ID] = agent.Name
					}
				}
			}
		}
	}
	return out
}
