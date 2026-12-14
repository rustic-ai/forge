package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

// Preparation at install and update (launch-verdicts-and-agent-status.md, "Preparation at
// install"): the launch preparation's run, for an app version, reserving nothing.

// AppPreparationRequest names who an install run is for, as the install endpoints' user_id and
// organization_id do. The front end's effective identity (X-Forge-Effective-User,
// X-Forge-Effective-Org) takes precedence, so a hosted caller can't name another organization;
// without it the body, else the local identity, is used.
type AppPreparationRequest struct {
	UserID         string `json:"user_id,omitempty"`
	OrganizationID string `json:"organization_id,omitempty"`
}

// syntheticPreparationGuild is the guild id an install or update run prepares under: never
// created, and the same for the same subject, so a repeated request finds its running run.
func syntheticPreparationGuild(kind string, parts ...string) string {
	sum := sha256.Sum256([]byte(kind + "\x00" + strings.Join(parts, "\x00")))
	return "prep-" + kind + "-" + hex.EncodeToString(sum[:8])
}

// preparationFingerprint fingerprints what a run prepares: its agents and their profiles.
func preparationFingerprint(spec *protocol.GuildSpec, profiles map[string][]string) string {
	data, _ := json.Marshal(struct {
		Agents   []protocol.AgentSpec `json:"agents"`
		Profiles map[string][]string  `json:"profiles"`
	}{spec.Agents, profiles})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// appPreparationIdentity is installIdentity's rule with the caller's headers first: the effective
// user and organization, else the body's, else the local identity.
func (s *Server) appPreparationIdentity(r *http.Request, body AppPreparationRequest) (userID, orgID string) {
	userID = strings.TrimSpace(r.Header.Get(effectiveUserHeader))
	if userID == "" {
		userID = strings.TrimSpace(body.UserID)
	}
	orgID = strings.TrimSpace(r.Header.Get(effectiveOrgHeader))
	if orgID == "" {
		orgID = strings.TrimSpace(body.OrganizationID)
	}
	if s.localUI != nil {
		if userID == "" {
			userID = s.localUI.user.ID
		}
		if orgID == "" {
			orgID = s.localUI.org.ID
		}
	}
	return userID, orgID
}

// handleCreateAppPreparation starts an install run of an app version for the caller's
// organization: POST /catalog/apps/{app_id}/{version}/preparations. It answers the launch
// preparation snapshot, which GET and DELETE /catalog/launch-preparations/{id} poll and cancel,
// or 204 when the blueprint doesn't materialize with the organization's defaults (a required
// setting with no default): the first launch prepares it.
func (s *Server) handleCreateAppPreparation() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.preparationControl == nil {
			ReplyError(w, http.StatusServiceUnavailable, "runtime preparation is unavailable")
			return
		}
		var body AppPreparationRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			ReplyError(w, http.StatusUnprocessableEntity, "invalid json")
			return
		}
		userID, orgID := s.appPreparationIdentity(r, body)
		if userID == "" || orgID == "" {
			ReplyError(w, http.StatusUnprocessableEntity, "user_id and organization_id are required")
			return
		}
		appID, version := r.PathValue("app_id"), r.PathValue("version")
		blueprintID, err := orgBlueprintForVersion(s.store, orgID, appID, version)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if blueprintID == "" {
			ReplyError(w, http.StatusNotFound, "this app version isn't installed for the organization")
			return
		}
		blueprint, err := s.store.GetBlueprint(blueprintID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				ReplyError(w, http.StatusNotFound, "this app version isn't installed for the organization")
			} else {
				ReplyError(w, http.StatusInternalServerError, err.Error())
			}
			return
		}
		if allowed, err := canLaunchBlueprint(s.store, blueprint, userID, orgID); err != nil || !allowed {
			ReplyError(w, http.StatusForbidden, "Insufficient permissions to prepare this app")
			return
		}
		guildID := syntheticPreparationGuild(preparationKindInstall, orgID, blueprintID)
		launch, err := materializeBlueprintLaunch(s.store, blueprint, LaunchGuildFromBlueprintRequest{
			GuildID: &guildID, GuildName: blueprint.Name, UserID: userID, OrgID: orgID,
		})
		if err != nil {
			slog.Info("Install preparation skipped: the app doesn't materialize with its defaults",
				"app", appID, "version", version, "org", orgID, "reason", err)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		record, created, err := s.startPreparationRun(preparationStart{
			kind: preparationKindInstall, blueprintID: blueprintID, userID: userID, orgID: orgID, guildID: guildID,
			fingerprint: preparationFingerprint(launch.Spec, launch.DependencyProfiles),
			spec:        launch.Spec, dependencyProfiles: launch.DependencyProfiles,
		})
		if err != nil {
			code := preparationFailureCode(err, "dependency_prepare_failed")
			ReplyJSON(w, http.StatusServiceUnavailable, LaunchPreparationResponse{
				Kind: preparationKindInstall, Status: "failed", Phase: "complete", GeneratedAt: time.Now().UTC(),
				Error: &LaunchPreparationError{Code: code, Message: preparationFailureMessage(code)},
			})
			return
		}
		status := http.StatusAccepted
		response := s.launchPreparationSnapshot(record)
		if !created || response.Status == "ready" {
			status = http.StatusOK
		}
		ReplyJSON(w, status, response)
	}
}

// errUpgradeCancelled ends an update's preparation when the update was cancelled meanwhile.
var errUpgradeCancelled = errors.New("the update was cancelled")

// prepareUpgrade runs an update's preparation: the new version's environments, with the chat's
// organization and configuration, on the nodes that would run its agents, while the chat keeps
// running. It reserves nothing: the start claims capacity. The run's id is saved on the update,
// so its snapshot can be polled. A failed run fails the update with its first failed unit's
// message; a run that failed with units also returns its final snapshot, which the update keeps.
func (s *Server) prepareUpgrade(ctx context.Context, upgrade *store.AppGuildUpgrade, plan *storedUpgradePlan) (*LaunchPreparationResponse, error) {
	if s.preparationControl == nil || plan.Spec == nil {
		return nil, nil
	}
	orgID := ""
	if model, err := s.store.GetGuild(upgrade.GuildID); err == nil {
		orgID = model.OrganizationID
	}
	spec := *plan.Spec
	spec.ID = syntheticPreparationGuild(preparationKindUpdate, upgrade.ID)
	record, _, err := s.startPreparationRun(preparationStart{
		kind: preparationKindUpdate, blueprintID: plan.ToBlueprint, userID: upgrade.CreatedBy, orgID: orgID,
		guildID: spec.ID, fingerprint: upgrade.ID, spec: &spec, dependencyProfiles: plan.DependencyProfiles,
	})
	if err != nil {
		return nil, err
	}
	if err := s.store.SetAppGuildUpgradePreparation(upgrade.ID, record.response.ID); err != nil {
		slog.Warn("app update: save the preparation's id", "upgrade_id", upgrade.ID, "error", err)
	} else {
		upgrade.PreparationID = record.response.ID
	}
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-record.done:
			return s.preparationOutcome(record)
		case <-ctx.Done():
			s.cancelPreparation(record)
			return nil, ctx.Err()
		case <-ticker.C:
			if current, err := s.store.GetAppGuildUpgrade(upgrade.ID); err == nil && current.Status != store.UpgradePreparing {
				s.cancelPreparation(record)
				return nil, errUpgradeCancelled
			}
		}
	}
}

// preparationOutcome is how an ended run ended for an update: nil when ready, else the first unit
// failure's message (what the per-agent loop reported before), else the run's own error. With the
// error it returns the run's final snapshot when the run failed with units, read under the same
// lock, so the update saves it with its change to failed; a canceled run, or one that failed with
// no units, returns none.
func (s *Server) preparationOutcome(record *launchPreparationRecord) (*LaunchPreparationResponse, error) {
	cache := s.preparationStore()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if record.response.Status == "ready" {
		return nil, nil
	}
	var saved *LaunchPreparationResponse
	if record.response.Status == "failed" && len(record.failures) > 0 {
		snapshot := snapshotLocked(record, time.Now().UTC())
		// A failure that isn't the units' (an expired run) carries no units to show.
		if snapshot.Error != nil && len(snapshot.Error.Units) > 0 {
			saved = &snapshot
		}
	}
	switch {
	case len(record.failures) > 0 && record.failures[0].Message != "":
		return saved, errors.New(record.failures[0].Message)
	case record.response.Error != nil && record.response.Error.Message != "":
		return saved, errors.New(record.response.Error.Message)
	default:
		return saved, errors.New("the preparation " + record.response.Status)
	}
}

// cancelPreparation cancels a running preparation, as DELETE does.
func (s *Server) cancelPreparation(record *launchPreparationRecord) {
	cache := s.preparationStore()
	cache.mu.Lock()
	if record.response.Status == "queued" || record.response.Status == "preparing" {
		record.response.Status = "canceled"
		record.response.Phase = "complete"
		record.response.Error = &LaunchPreparationError{Code: "preparation_canceled", Message: "launch preparation canceled"}
		if record.cancel != nil {
			record.cancel()
		}
	}
	cache.mu.Unlock()
	s.releasePreparationPlacements(record)
}
