package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/guild/store"
)

// GuildAppPending is a chat's update in flight.
type GuildAppPending struct {
	UpgradeID string `json:"upgrade_id"`
	ToVersion string `json:"to_version"`
	Status    string `json:"status"`
	Apply     string `json:"apply"`
	Step      string `json:"step,omitempty"`
}

// GuildAppResponse is what a chat knows about the app version it runs.
type GuildAppResponse struct {
	AppID             string `json:"app_id"`
	Name              string `json:"name,omitempty"`
	Version           string `json:"version"`
	BlueprintID       string `json:"blueprint_id,omitempty"`
	LatestVersion     string `json:"latest_version,omitempty"`
	LatestBlueprintID string `json:"latest_blueprint_id,omitempty"`
	UpdateAvailable   bool   `json:"update_available"`
	ReleaseNotes      string `json:"release_notes,omitempty"`
	FixesVulns        bool   `json:"fixes_vulnerabilities"`
	Updatable         bool   `json:"updatable"`
	Reason            string `json:"reason,omitempty"`
	// CanUpdate is whether the caller holds guild.update. Deprecated: read
	// the guild's permissions; kept for one release.
	CanUpdate bool             `json:"can_update"`
	Pending   *GuildAppPending `json:"pending"`
	// LastUpgrade is the chat's most recent finished update when it needs
	// the creator's attention (rolled back, failed or needs attention).
	LastUpgrade *AppGuildUpgradeResponse `json:"last_upgrade,omitempty"`
	// LaunchPreset and LaunchPresetTitle name the preset the chat started
	// from ("Started as Put something on trial").
	LaunchPreset      string `json:"launch_preset,omitempty"`
	LaunchPresetTitle string `json:"launch_preset_title,omitempty"`
}

// updateIdentity is who reads or updates a chat's app: the caller, by the
// identity rule (identity.go). The query's user_id and org_id may name only
// the caller. It answers the request when it refuses.
func (s *Server) updateIdentity(w http.ResponseWriter, r *http.Request) (string, string, bool) {
	query := r.URL.Query()
	return s.requestIdentity(w, r, query.Get("user_id"), query.Get("org_id"))
}

// HandleGetGuildApp reports the app version a chat runs and whether it can be
// updated.
func (s *Server) HandleGetGuildApp(w http.ResponseWriter, r *http.Request) {
	userID, orgID, ok := s.updateIdentity(w, r)
	if !ok {
		return
	}
	model, err := s.loadGuildForUpdate(r.PathValue("id"), userID, orgID, false)
	if err != nil {
		replyUpgradeError(w, err)
		return
	}
	record, reason, err := resolveGuildApp(s.store, model)
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if record == nil && reason == "" {
		ReplyError(w, http.StatusNotFound, "this chat wasn't launched from an installed app")
		return
	}
	// can_update is guild.update from the permissions table, kept for one
	// release beside GET /api/guilds/{id}'s permissions.
	permissions, err := s.guildPermissionsFor(r, model)
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to read the caller's permissions")
		return
	}
	resp := GuildAppResponse{CanUpdate: slices.Contains(permissions, PermissionGuildUpdate)}
	if blueprint, err := s.store.GetBlueprintForGuild(model.ID); err == nil && blueprint != nil {
		resp.BlueprintID = blueprint.ID
		if install := appInstallForBlueprint(s.store, blueprint.ID); install != nil {
			resp.AppID, resp.Version = install.AppID, install.Version
			resp.Name = listingFromManifest(install.Manifest).Name
		}
	}
	if record != nil {
		resp.AppID, resp.Version, resp.Updatable = record.ID, record.Version, true
		resp.LaunchPreset, resp.LaunchPresetTitle = record.LaunchPreset, record.LaunchPresetTitle
	} else {
		resp.Reason = reason
	}
	if latest, err := latestAppVersionForOrg(s.store, model.OrganizationID, resp.AppID); err == nil && latest != nil {
		resp.LatestVersion = latest.Version
		resp.LatestBlueprintID = latest.BlueprintID
		if latest.OrgID != model.OrganizationID {
			if id, err := orgBlueprintForVersion(s.store, model.OrganizationID, resp.AppID, latest.Version); err == nil && id != "" {
				resp.LatestBlueprintID = id
			}
		}
		resp.UpdateAvailable = app.CompareVersions(latest.Version, resp.Version) > 0
		if resp.UpdateAvailable {
			listing := listingFromManifest(latest.Install.Manifest)
			resp.ReleaseNotes = listing.ReleaseNotes
			if resp.Name == "" {
				resp.Name = listing.Name
			}
			resp.FixesVulns = s.versionFixesVulnerabilities(r, resp.AppID, resp.Version, latest.Version)
		}
	}
	if active, err := s.store.GetActiveAppGuildUpgrade(model.ID); err == nil {
		resp.Pending = &GuildAppPending{UpgradeID: active.ID, ToVersion: active.ToVersion, Status: active.Status, Apply: active.Apply, Step: active.Step}
	}
	if history, err := s.store.ListAppGuildUpgrades(model.ID); err == nil && len(history) > 0 {
		last := history[0]
		switch last.Status {
		case store.UpgradeRolledBack, store.UpgradeFailed, store.UpgradeNeedsAttention:
			if last.FromVersion == resp.Version {
				response := upgradeResponse(&last, false)
				resp.LastUpgrade = &response
			}
		}
	}
	ReplyJSON(w, http.StatusOK, resp)
}

// versionFixesVulnerabilities reports whether the newer version's SBOM drops
// known advisories the current version has. It needs the vulnerability
// check to be on.
func (s *Server) versionFixesVulnerabilities(r *http.Request, appID, current, latest string) bool {
	if !app.OSVCheckEnabled() {
		return false
	}
	oldPkg, err := installedPackage(appID, current)
	if err != nil {
		return false
	}
	newPkg, err := installedPackage(appID, latest)
	if err != nil {
		return false
	}
	oldBOM, err := oldPkg.ReadSBOM()
	if err != nil || oldBOM == nil {
		return false
	}
	client := app.NewOSVClient()
	oldReport := client.Check(r.Context(), app.PackageURLs(oldBOM))
	if oldReport == nil || len(oldReport.Items) == 0 {
		return false
	}
	newIDs := map[string]bool{}
	if newBOM, err := newPkg.ReadSBOM(); err == nil && newBOM != nil {
		if newReport := client.Check(r.Context(), app.PackageURLs(newBOM)); newReport != nil {
			for _, item := range newReport.Items {
				newIDs[item.ID] = true
			}
		}
	}
	for _, item := range oldReport.Items {
		if !newIDs[item.ID] {
			return true
		}
	}
	return false
}

// HandlePlanGuildUpgrade works out what updating a chat does.
func (s *Server) HandlePlanGuildUpgrade(w http.ResponseWriter, r *http.Request) {
	userID, orgID, ok := s.updateIdentity(w, r)
	if !ok {
		return
	}
	model, err := s.loadGuildForUpdate(r.PathValue("id"), userID, orgID, true)
	if err != nil {
		replyUpgradeError(w, err)
		return
	}
	var req UpgradePlanRequest
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			ReplyError(w, http.StatusUnprocessableEntity, "invalid json payload: "+err.Error())
			return
		}
	}
	plan, err := s.planGuildUpgrade(r, model, userID, req)
	if err != nil {
		replyUpgradeError(w, err)
		return
	}
	s.upgradePlans().put(plan)
	ReplyJSON(w, http.StatusOK, plan.response)
}

// HandleStartGuildUpgrade starts an update from a plan.
func (s *Server) HandleStartGuildUpgrade(w http.ResponseWriter, r *http.Request) {
	userID, orgID, ok := s.updateIdentity(w, r)
	if !ok {
		return
	}
	model, err := s.loadGuildForUpdate(r.PathValue("id"), userID, orgID, true)
	if err != nil {
		replyUpgradeError(w, err)
		return
	}
	var req StartUpgradeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		ReplyError(w, http.StatusUnprocessableEntity, "invalid json payload: "+err.Error())
		return
	}
	upgrade, err := s.startGuildUpgrade(r, model, userID, req)
	if err != nil {
		replyUpgradeError(w, err)
		return
	}
	ReplyJSON(w, http.StatusAccepted, map[string]string{"upgrade_id": upgrade.ID})
}

// HandleListGuildUpgrades lists a chat's updates, newest first.
func (s *Server) HandleListGuildUpgrades(w http.ResponseWriter, r *http.Request) {
	userID, orgID, ok := s.updateIdentity(w, r)
	if !ok {
		return
	}
	model, err := s.loadGuildForUpdate(r.PathValue("id"), userID, orgID, false)
	if err != nil {
		replyUpgradeError(w, err)
		return
	}
	upgrades, err := s.store.ListAppGuildUpgrades(model.ID)
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, err.Error())
		return
	}
	resp := make([]AppGuildUpgradeResponse, 0, len(upgrades))
	for i := range upgrades {
		resp = append(resp, upgradeResponse(&upgrades[i], false))
	}
	ReplyJSON(w, http.StatusOK, resp)
}

func (s *Server) loadUpgrade(w http.ResponseWriter, r *http.Request, mustBeCreator bool) (*store.GuildModel, *store.AppGuildUpgrade, bool) {
	userID, orgID, ok := s.updateIdentity(w, r)
	if !ok {
		return nil, nil, false
	}
	model, err := s.loadGuildForUpdate(r.PathValue("id"), userID, orgID, mustBeCreator)
	if err != nil {
		replyUpgradeError(w, err)
		return nil, nil, false
	}
	upgrade, err := s.store.GetAppGuildUpgrade(r.PathValue("upgrade_id"))
	if errors.Is(err, store.ErrNotFound) || (err == nil && upgrade.GuildID != model.ID) {
		ReplyError(w, http.StatusNotFound, "update not found")
		return nil, nil, false
	}
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, err.Error())
		return nil, nil, false
	}
	return model, upgrade, true
}

// HandleGetGuildUpgrade reports an update's status.
func (s *Server) HandleGetGuildUpgrade(w http.ResponseWriter, r *http.Request) {
	_, upgrade, ok := s.loadUpgrade(w, r, false)
	if !ok {
		return
	}
	ReplyJSON(w, http.StatusOK, upgradeResponse(upgrade, true))
}

// HandleCancelGuildUpgrade cancels an update that is preparing or waiting.
func (s *Server) HandleCancelGuildUpgrade(w http.ResponseWriter, r *http.Request) {
	model, upgrade, ok := s.loadUpgrade(w, r, true)
	if !ok {
		return
	}
	err := s.store.SetAppGuildUpgradeStatus(upgrade.ID, []string{store.UpgradePreparing, store.UpgradePendingRestart}, store.UpgradeCancelled, "", "")
	if errors.Is(err, store.ErrConflict) {
		ReplyError(w, http.StatusConflict, "only an update that is preparing or waiting can be cancelled")
		return
	}
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, err.Error())
		return
	}
	go s.cleanupAppVersions(upgrade.AppID, model.OrganizationID)
	w.WriteHeader(http.StatusNoContent)
}

// HandleApplyGuildUpgrade restarts a chat now to apply its waiting update.
func (s *Server) HandleApplyGuildUpgrade(w http.ResponseWriter, r *http.Request) {
	_, upgrade, ok := s.loadUpgrade(w, r, true)
	if !ok {
		return
	}
	if upgrade.Status != store.UpgradePendingRestart {
		ReplyError(w, http.StatusConflict, "this update isn't waiting for a restart")
		return
	}
	go s.applyWaitingUpgrade(upgrade.ID, true)
	ReplyJSON(w, http.StatusAccepted, map[string]string{"upgrade_id": upgrade.ID})
}
