package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// AgentOverrideRequest replaces an agent class's registry entry, for every
// app (no app_id: host-wide, for a host administrator) or for one app the
// organization installed, in that organization's chats only. An app override
// whose access (runtime, executable and arguments, image, packages, network,
// filesystem) goes beyond what the organization approved for the app's
// installed versions needs a host administrator too.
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
// sees, or let an organization's agents run with more access than it
// approved. Only in local identity mode (as Studio runs Forge), where the
// local organization's single user owns the host: a request with no
// effective identity headers (the CLI, the host's own tools), or one the
// front end makes for the local user and organization. Outside local
// identity mode no request is: a front end serving many organizations names
// the user in the effective identity headers, and a request without them is
// refused (dependencyOrg).
func (s *Server) hostAdmin(r *http.Request) bool {
	if !s.localIdentityMode() {
		return false
	}
	user := strings.TrimSpace(r.Header.Get(effectiveUserHeader))
	org := strings.TrimSpace(r.Header.Get(effectiveOrgHeader))
	if user == "" && org == "" {
		return true
	}
	if s.localUI == nil || s.configurationError != nil {
		return false
	}
	return (org == "" || org == s.localUI.org.ID) && (user == "" || user == s.localUI.user.ID)
}

// localIdentityMode reports whether Forge runs with its local identity
// (FORGE_IDENTITY_MODE local, the default), as Studio runs it.
func (s *Server) localIdentityMode() bool {
	return envString("FORGE_IDENTITY_MODE", "local") == "local"
}

// effectiveOrgHeader carries the organization the authenticating front end
// vouches for.
const effectiveOrgHeader = "X-Forge-Effective-Org"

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
		appID := strings.TrimSpace(r.URL.Query().Get("app_id"))
		var classes map[string]bool
		if appID != "" {
			var status int
			var err error
			if classes, status, err = s.appClasses(orgID, appID); err != nil {
				ReplyError(w, status, err.Error())
				return
			}
		}
		rows, err := s.store.ListAgentOverrides(orgID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to list agent overrides")
			return
		}
		out := make([]AgentOverrideResponse, 0, len(rows))
		for _, row := range rows {
			// With app_id: the app's own overrides, and the global ones of
			// classes the app uses.
			if appID != "" && row.AppID != appID && (row.AppID != "" || !classes[row.ClassName]) {
				continue
			}
			out = append(out, overrideResponse(row))
		}
		ReplyJSON(w, http.StatusOK, out)
	}
}

// appClasses lists the agent classes an app the organization installed uses,
// in any of its installed versions. Only those versions' blueprints are
// read, once each (installSpecs).
func (s *Server) appClasses(orgID, appID string) (map[string]bool, int, error) {
	installs, err := s.store.ListOrgAppInstalls(orgID, appID)
	if err != nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("failed to read installed apps")
	}
	if len(installs) == 0 {
		return nil, http.StatusUnprocessableEntity, fmt.Errorf("app %s isn't installed for this organization", appID)
	}
	specs, err := s.installSpecs(installs)
	if err != nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("failed to read the app's blueprint")
	}
	classes := map[string]bool{}
	for _, install := range installs {
		spec, ok := specs[install.BlueprintID]
		if !ok {
			return nil, http.StatusInternalServerError, fmt.Errorf("failed to read the app's blueprint")
		}
		for _, agent := range spec.Agents {
			classes[agent.ClassName] = true
		}
	}
	return classes, http.StatusOK, nil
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
			scopeOrg := ownerOrg
			if scopeOrg == "" {
				scopeOrg = orgID
			}
			err = s.activateEntryOAuth(scopeOrg, entry)
		}
		if err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		if appID != "" && !s.hostAdmin(r) {
			beyond, err := s.overrideAccessBeyond(ownerOrg, appID, entry)
			if err != nil {
				ReplyError(w, http.StatusInternalServerError, err.Error())
				return
			}
			if len(beyond) > 0 {
				ReplyError(w, http.StatusForbidden, fmt.Sprintf(
					"the override gives %s access the organization didn't approve for app %s: %s; only a host administrator may set it",
					entry.ClassName, appID, strings.Join(beyond, "; ")))
				return
			}
		}
		updatedBy, userOK := s.storeUserID(w, r, "")
		if !userOK {
			return
		}
		row := store.AgentOverride{OrgID: ownerOrg, AppID: appID, ClassName: entry.ClassName, Entry: store.RawJSON(raw), UpdatedBy: updatedBy}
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
// provider catalog, as the registry does for its own entries: the host
// file's providers and the organization's stored ones.
func (s *Server) activateEntryOAuth(orgID string, entry registry.AgentRegistryEntry) error {
	if s.oauthManager == nil {
		return nil
	}
	for _, need := range entry.Requirements.OAuth {
		if err := s.oauthManager.ActivateProviderRequirements(orgID, need.Provider, need.Scopes); err != nil {
			return fmt.Errorf("agent override %s OAuth requirements: %w", entry.ClassName, err)
		}
	}
	return nil
}

// overrideAccessBeyond lists what an app override would let a class do
// beyond the access the organization approved for each installed version of
// the app: another runtime, package, image or executable and arguments, or
// more packages, network hosts or folders. A class a version didn't approve
// at all is beyond it too.
func (s *Server) overrideAccessBeyond(orgID, appID string, entry registry.AgentRegistryEntry) ([]string, error) {
	installs, err := s.store.ListOrgAppInstalls(orgID, appID)
	if err != nil {
		return nil, fmt.Errorf("failed to read installed apps")
	}
	var host map[string]registry.AgentRegistryEntry
	if reg, err := s.agentRegistry(); err == nil {
		host = reg.PlatformEntries()
	}
	requested := []app.AgentAccess{entryAccess(entry)}
	var out []string
	for i := range installs {
		install := &installs[i].Install
		var pkg *app.Package
		if len(install.ApprovedAccess) == 0 {
			// Recorded before approvals were: installing the package
			// approved what it asks for.
			pkg, _ = installedPackage(install.AppID, install.Version)
		}
		for _, item := range app.AccessBeyond(approvedAccess(install, pkg, host), requested) {
			item = install.Version + ": " + item
			if !slices.Contains(out, item) {
				out = append(out, item)
			}
		}
	}
	return out, nil
}

// entryAccess is the access a registry entry gives its class.
func entryAccess(entry registry.AgentRegistryEntry) app.AgentAccess {
	access := app.AgentAccess{
		ClassName: entry.ClassName, Source: "override", Runtime: string(entry.Runtime), Package: entry.Package,
		Image: entry.Image, Executable: entry.Executable, Args: entry.Args, WithDependencies: entry.WithDependencies,
		Network: []string{}, Filesystem: []registry.FilesystemPermission{},
	}
	if entry.Network != nil {
		access.Network = entry.Network
	}
	if entry.Filesystem != nil {
		access.Filesystem = entry.Filesystem
	}
	return access
}

func (s *Server) handleDeleteAgentOverride() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.dependencyOrg(w, r)
		if !ok {
			return
		}
		q := r.URL.Query()
		appID := strings.TrimSpace(q.Get("app_id"))
		// An organization may always delete its own app override, even of
		// an app it no longer has: deleting gives nothing new.
		ownerOrg := orgID
		if appID == "" {
			if ownerOrg, ok = s.overrideScope(w, r, orgID, appID); !ok {
				return
			}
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
		if row.AppID != "" && row.OrgID == "" {
			continue // an app override no organization holds applies to none
		}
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
		if overrides.Orgs == nil {
			overrides.Orgs = map[string]map[string][]registry.AgentRegistryEntry{}
		}
		if overrides.Orgs[row.OrgID] == nil {
			overrides.Orgs[row.OrgID] = map[string][]registry.AgentRegistryEntry{}
		}
		overrides.Orgs[row.OrgID][row.AppID] = append(overrides.Orgs[row.OrgID][row.AppID], parsed)
	}
	return registry.WriteOverrides(registry.OverridesPath(), overrides)
}
