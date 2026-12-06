package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// AgentOverrideRequest replaces an agent class's registry entry, for every
// app (no app_id: host-wide, for a host administrator) or for one app the
// organization installed.
type AgentOverrideRequest struct {
	AppID string `json:"app_id,omitempty"`
	// Entry is a registry entry, as in registry.yaml.
	Entry map[string]interface{} `json:"entry"`
}

// AgentOverrideResponse is a stored override.
type AgentOverrideResponse struct {
	AppID string `json:"app_id,omitempty"`
	// Global is set for an override of every app.
	Global    bool                   `json:"global"`
	ClassName string                 `json:"class_name"`
	Entry     map[string]interface{} `json:"entry"`
	UpdatedBy string                 `json:"updated_by,omitempty"`
	UpdatedAt time.Time              `json:"updated_at"`
}

// parseOverrideEntry reads a registry entry given as a JSON object in
// registry.yaml's shape. A platform class can't be overridden.
func parseOverrideEntry(entry map[string]interface{}) (registry.AgentRegistryEntry, []byte, error) {
	data, err := yaml.Marshal(map[string]interface{}{"entries": []interface{}{entry}})
	if err != nil {
		return registry.AgentRegistryEntry{}, nil, err
	}
	entries, err := registry.ParseEntries(data, "agent override")
	if err != nil {
		return registry.AgentRegistryEntry{}, nil, err
	}
	if len(entries) != 1 {
		return registry.AgentRegistryEntry{}, nil, fmt.Errorf("an override holds one entry")
	}
	parsed := entries[0]
	if registry.IsPlatformClass(parsed.ClassName) {
		return registry.AgentRegistryEntry{}, nil, fmt.Errorf("%s is a platform class; it can't be overridden", parsed.ClassName)
	}
	raw, err := json.Marshal(entry)
	return parsed, raw, err
}

func overrideResponse(row store.AgentOverride) AgentOverrideResponse {
	entry := map[string]interface{}{}
	_ = json.Unmarshal(row.Entry, &entry)
	return AgentOverrideResponse{AppID: row.AppID, Global: row.AppID == "", ClassName: row.ClassName, Entry: entry, UpdatedBy: row.UpdatedBy, UpdatedAt: row.UpdatedAt}
}

// hostAdmin reports whether a request may change what every organization
// sees: a call made to Forge directly (the CLI, the host's own tools), or, in
// local identity mode, one for the local organization, whose single user
// owns the host. A request a front end makes for one of an organization's
// users names that user or organization in the effective identity headers,
// and may not.
func (s *Server) hostAdmin(r *http.Request) bool {
	user := strings.TrimSpace(r.Header.Get(effectiveUserHeader))
	org := strings.TrimSpace(r.Header.Get("X-Forge-Effective-Org"))
	if user == "" && org == "" {
		return true
	}
	if s.localUI == nil || s.configurationError != nil {
		return false
	}
	return (org == "" || org == s.localUI.org.ID) && (user == "" || user == s.localUI.user.ID)
}

// overrideScope checks who may change an override: a global one needs a
// host administrator, an app's one an app the organization installed. It
// answers the request when it refuses.
func (s *Server) overrideScope(w http.ResponseWriter, r *http.Request, orgID, appID string) (string, bool) {
	if appID == "" {
		if !s.hostAdmin(r) {
			ReplyError(w, http.StatusForbidden, "an override of every app changes every organization's agents; only a host administrator may set it")
			return "", false
		}
		return "", true
	}
	if status, err := s.checkAppInstalled(orgID, appID); err != nil {
		ReplyError(w, status, err.Error())
		return "", false
	}
	return orgID, true
}

func (s *Server) handleListAgentOverrides() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.dependencyOrg(w, r)
		if !ok {
			return
		}
		rows, err := s.store.ListAgentOverrides(orgID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to list agent overrides")
			return
		}
		out := make([]AgentOverrideResponse, 0, len(rows))
		for _, row := range rows {
			out = append(out, overrideResponse(row))
		}
		ReplyJSON(w, http.StatusOK, out)
	}
}

func (s *Server) handleSaveAgentOverride() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.dependencyOrg(w, r)
		if !ok {
			return
		}
		var req AgentOverrideRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		appID := strings.TrimSpace(req.AppID)
		ownerOrg, ok := s.overrideScope(w, r, orgID, appID)
		if !ok {
			return
		}
		entry, raw, err := parseOverrideEntry(req.Entry)
		if err == nil {
			err = s.activateEntryOAuth(entry)
		}
		if err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		if appID != "" {
			if status, err := s.checkOverrideNotShared(ownerOrg, appID, entry.ClassName); err != nil {
				ReplyError(w, status, err.Error())
				return
			}
		}
		row := store.AgentOverride{OrgID: ownerOrg, AppID: appID, ClassName: entry.ClassName, Entry: store.RawJSON(raw), UpdatedBy: s.storeUserID(r, "")}
		if err := s.store.SaveAgentOverride(&row); err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to save agent override")
			return
		}
		if err := s.applyAgentOverrides(); err != nil {
			ReplyError(w, http.StatusInternalServerError, "override saved, but not written for the registry: "+err.Error())
			return
		}
		ReplyJSON(w, http.StatusOK, overrideResponse(row))
	}
}

// activateEntryOAuth checks an override's OAuth requirements against the
// provider catalog, as the registry does for its own entries.
func (s *Server) activateEntryOAuth(entry registry.AgentRegistryEntry) error {
	if s.oauthManager == nil {
		return nil
	}
	for _, need := range entry.Requirements.OAuth {
		if err := s.oauthManager.ActivateProviderRequirements(need.Provider, need.Scopes); err != nil {
			return fmt.Errorf("agent override %s OAuth requirements: %w", entry.ClassName, err)
		}
	}
	return nil
}

// checkOverrideNotShared refuses an app override another organization
// already sets for the same class. The registry keys app overrides by app id
// alone, so two organizations' overrides of one app's class would collide.
func (s *Server) checkOverrideNotShared(orgID, appID, className string) (int, error) {
	rows, err := s.store.ListAllAgentOverrides()
	if err != nil {
		return http.StatusInternalServerError, fmt.Errorf("failed to read agent overrides")
	}
	for _, row := range rows {
		if row.AppID == appID && row.ClassName == className && row.OrgID != orgID {
			return http.StatusConflict, fmt.Errorf("another organization overrides %s for app %s", className, appID)
		}
	}
	return http.StatusOK, nil
}

func (s *Server) handleDeleteAgentOverride() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.dependencyOrg(w, r)
		if !ok {
			return
		}
		q := r.URL.Query()
		appID := strings.TrimSpace(q.Get("app_id"))
		ownerOrg, ok := s.overrideScope(w, r, orgID, appID)
		if !ok {
			return
		}
		if err := s.store.DeleteAgentOverride(ownerOrg, appID, strings.TrimSpace(q.Get("class_name"))); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				ReplyError(w, http.StatusNotFound, "agent override not found")
				return
			}
			ReplyError(w, http.StatusInternalServerError, "failed to delete agent override")
			return
		}
		if err := s.applyAgentOverrides(); err != nil {
			ReplyError(w, http.StatusInternalServerError, "override deleted, but the registry's copy not updated: "+err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// applyAgentOverrides writes the overrides for the registries and reloads
// them, so a change takes effect without a restart.
func (s *Server) applyAgentOverrides() error {
	if err := MirrorAgentOverrides(s.store); err != nil {
		return err
	}
	registry.OverridesChanged()
	if s.credentialRegistry != nil {
		return s.credentialRegistry.Reload()
	}
	return nil
}

// MirrorAgentOverrides writes the stored agent overrides to the file every
// registry reads (registry.OverridesPath), so nodes and agent processes see
// them. Forge calls it at start and after every change; callers in this
// process then call registry.OverridesChanged.
func MirrorAgentOverrides(db store.DependencyStore) error {
	rows, err := db.ListAllAgentOverrides()
	if err != nil {
		return err
	}
	overrides := registry.Overrides{}
	for _, row := range rows {
		var entry map[string]interface{}
		if err := json.Unmarshal(row.Entry, &entry); err != nil {
			continue
		}
		parsed, _, err := parseOverrideEntry(entry)
		if err != nil {
			continue
		}
		if row.AppID == "" {
			overrides.Global = append(overrides.Global, parsed)
			continue
		}
		if overrides.Apps == nil {
			overrides.Apps = map[string][]registry.AgentRegistryEntry{}
		}
		overrides.Apps[row.AppID] = append(overrides.Apps[row.AppID], parsed)
	}
	return registry.WriteOverrides(registry.OverridesPath(), overrides)
}
