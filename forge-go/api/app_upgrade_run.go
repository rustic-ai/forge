package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/rustic-ai/forge/forge-go/app/signing"
	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/helper/idgen"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// upgradeTimings is how long an update's lease lasts, how often it is
// renewed, how long a started chat has to come up and how often abandoned
// updates are looked for. A server uses defaultUpgradeTimings unless a test
// sets its own.
// Settle is how long every agent must stay running before a start counts:
// a supervisor reports an agent running as soon as its process starts, and
// one that crashes while starting is restarted rather than failed.
type upgradeTimings struct {
	Lease, Renew, StartTimeout, Settle, RecoveryEvery time.Duration
}

var defaultUpgradeTimings = upgradeTimings{
	Lease:         30 * time.Second,
	Renew:         10 * time.Second,
	StartTimeout:  3 * time.Minute,
	Settle:        15 * time.Second,
	RecoveryEvery: time.Minute,
}

func (s *Server) upgradeTimes() upgradeTimings {
	if s.upgradeTimings == nil {
		return defaultUpgradeTimings
	}
	return *s.upgradeTimings
}

// StartUpgradeRequest starts an update from a plan.
type StartUpgradeRequest struct {
	PlanID      string `json:"plan_id"`
	Fingerprint string `json:"fingerprint"`
	Apply       string `json:"apply"`
}

// AppGuildUpgradeResponse is an update's status.
type AppGuildUpgradeResponse struct {
	ID          string `json:"id"`
	GuildID     string `json:"guild_id"`
	AppID       string `json:"app_id"`
	FromVersion string `json:"from_version"`
	ToVersion   string `json:"to_version"`
	Status      string `json:"status"`
	Apply       string `json:"apply"`
	Step        string `json:"step,omitempty"`
	Problem     string `json:"problem,omitempty"`
	// PreparationID names the update's preparation run, polled at
	// GET /catalog/launch-preparations/{id} while it prepares.
	PreparationID string `json:"preparation_id,omitempty"`
	// Preparation is the final snapshot of a preparation run that failed with units, kept on
	// the update. Its units' lines are sent only for the single update.
	Preparation *LaunchPreparationResponse `json:"preparation,omitempty"`
	CreatedBy   string                     `json:"created_by"`
	CreatedAt   time.Time                  `json:"created_at"`
	UpdatedAt   time.Time                  `json:"updated_at"`
	FinishedAt  *time.Time                 `json:"finished_at,omitempty"`
}

// upgradeResponse is an update's status. withLines sends its saved preparation's unit lines, as
// the single update does; the chat's last_upgrade and the list leave them out.
func upgradeResponse(upgrade *store.AppGuildUpgrade, withLines bool) AppGuildUpgradeResponse {
	return AppGuildUpgradeResponse{
		ID: upgrade.ID, GuildID: upgrade.GuildID, AppID: upgrade.AppID, FromVersion: upgrade.FromVersion,
		ToVersion: upgrade.ToVersion, Status: upgrade.Status, Apply: upgrade.Apply, Step: upgrade.Step,
		Problem: upgrade.Problem, PreparationID: upgrade.PreparationID, Preparation: savedPreparation(upgrade, withLines),
		CreatedBy: upgrade.CreatedBy, CreatedAt: upgrade.CreatedAt, UpdatedAt: upgrade.UpdatedAt, FinishedAt: upgrade.FinishedAt,
	}
}

// savedPreparation decodes an update's saved preparation snapshot, or nil when it has none.
func savedPreparation(upgrade *store.AppGuildUpgrade, withLines bool) *LaunchPreparationResponse {
	if len(upgrade.Preparation) == 0 {
		return nil
	}
	var saved *LaunchPreparationResponse
	if err := json.Unmarshal(upgrade.Preparation, &saved); err != nil {
		slog.Warn("app update: read the saved preparation", "upgrade_id", upgrade.ID, "error", err)
		return nil
	}
	if saved != nil && !withLines && saved.Error != nil {
		for i := range saved.Error.Units {
			saved.Error.Units[i].Lines = nil
		}
	}
	return saved
}

func (s *Server) owner() string {
	upgradePlansMu.Lock()
	defer upgradePlansMu.Unlock()
	if s.upgradeOwner == "" {
		s.upgradeOwner = "forge-" + idgen.NewShortUUID()
	}
	return s.upgradeOwner
}

// guildRunning reports whether any of a guild's workloads run.
func (s *Server) guildRunning(ctx context.Context, model *store.GuildModel) (bool, error) {
	active, err := s.activeGuildWorkloads(ctx, model)
	if err != nil {
		return false, err
	}
	return len(active) > 0, nil
}

// startGuildUpgrade validates a plan and starts the update. It returns the
// new update row.
func (s *Server) startGuildUpgrade(r *http.Request, model *store.GuildModel, userID string, req StartUpgradeRequest) (*store.AppGuildUpgrade, error) {
	if req.Apply == "" {
		req.Apply = upgradeApplyNextRestart
	}
	if req.Apply != upgradeApplyRestartNow && req.Apply != upgradeApplyNextRestart {
		return nil, upgradeErr(http.StatusUnprocessableEntity, "invalid_apply", "apply must be restart_now or next_restart")
	}
	plan := s.upgradePlans().get(req.PlanID)
	if plan == nil || plan.response.GuildID != model.ID || plan.userID != userID {
		return nil, upgradeErr(http.StatusConflict, "plan_expired", "the update plan expired; review the update again")
	}
	if plan.response.Fingerprint != req.Fingerprint {
		return nil, upgradeErr(http.StatusConflict, "plan_changed", "the update plan changed; review it again")
	}
	if len(plan.response.Errors) > 0 || plan.stored.Spec == nil {
		return nil, upgradeErr(http.StatusUnprocessableEntity, "plan_not_ready", "the update can't be applied: %s", strings.Join(plan.response.Errors, " "))
	}
	// Check the plan's inputs again: the rows, and the keys, accounts and agreements.
	record, _, err := resolveGuildApp(s.store, model)
	if err != nil {
		return nil, err
	}
	if record == nil || appRowsDigest(model, record) != plan.stored.RowsDigest {
		return nil, upgradeErr(http.StatusConflict, "plan_changed", "the chat changed since the update was planned; review it again")
	}
	requirements, err := s.evaluateRequirements(plan.stored.requirementsSpec(), plan.stored.DependencyProfiles, model.OrganizationID, plan.stored.requirementsContext(model))
	if err != nil {
		return nil, err
	}
	if !requirements.Ready {
		return nil, &upgradeError{status: http.StatusPreconditionFailed, code: "requirements_missing", detail: "the new version needs keys, accounts or your agreement that aren't set"}
	}

	// A waiting update is replaced by a new one.
	if active, err := s.store.GetActiveAppGuildUpgrade(model.ID); err == nil {
		if active.Status != store.UpgradePendingRestart {
			return nil, upgradeErr(http.StatusConflict, "upgrade_in_progress", "this chat is already being updated")
		}
		if err := s.store.SetAppGuildUpgradeStatus(active.ID, []string{store.UpgradePendingRestart}, store.UpgradeCancelled, "", "replaced by a newer update"); err != nil {
			return nil, upgradeErr(http.StatusConflict, "upgrade_in_progress", "this chat is already being updated")
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}

	stored, err := json.Marshal(plan.stored)
	if err != nil {
		return nil, err
	}
	upgrade := &store.AppGuildUpgrade{
		ID: "upg-" + idgen.NewShortUUID(), GuildID: model.ID, AppID: plan.response.AppID,
		FromVersion: plan.response.FromVersion, ToVersion: plan.response.ToVersion,
		Status: store.UpgradePreparing, Apply: req.Apply, Step: "preparing", Plan: store.RawJSON(stored),
		CreatedBy: userID,
	}
	if err := s.store.CreateAppGuildUpgrade(upgrade); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return nil, upgradeErr(http.StatusConflict, "upgrade_in_progress", "this chat is already being updated")
		}
		return nil, err
	}
	s.upgradePlans().remove(req.PlanID)
	go s.runGuildUpgrade(upgrade.ID)
	return upgrade, nil
}

func decodeUpgradePlan(upgrade *store.AppGuildUpgrade) (*storedUpgradePlan, error) {
	var plan storedUpgradePlan
	if err := json.Unmarshal(upgrade.Plan, &plan); err != nil {
		return nil, fmt.Errorf("read update plan: %w", err)
	}
	return &plan, nil
}

// holdLease claims an update and renews the claim until the returned stop
// function is called.
func (s *Server) holdLease(id string) (func(), error) {
	owner, times := s.owner(), s.upgradeTimes()
	if err := s.store.ClaimAppGuildUpgrade(id, owner, time.Now().Add(times.Lease)); err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(times.Renew)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if err := s.store.ClaimAppGuildUpgrade(id, owner, time.Now().Add(times.Lease)); err != nil {
					slog.Warn("app update: renew lease", "upgrade_id", id, "error", err)
				}
			}
		}
	}()
	return func() { close(done) }, nil
}

func (s *Server) setUpgradeStep(upgrade *store.AppGuildUpgrade, from []string, status, step, problem string) error {
	if err := s.store.SetAppGuildUpgradeStatus(upgrade.ID, from, status, step, problem); err != nil {
		return err
	}
	upgrade.Status, upgrade.Step = status, step
	if problem != "" {
		upgrade.Problem = problem
	}
	return nil
}

// runGuildUpgrade prepares an update, then applies it now or leaves it
// waiting for the chat's next full restart.
func (s *Server) runGuildUpgrade(id string) {
	ctx := context.Background()
	upgrade, err := s.store.GetAppGuildUpgrade(id)
	if err != nil {
		slog.Warn("app update: load", "upgrade_id", id, "error", err)
		return
	}
	release, err := s.holdLease(id)
	if err != nil {
		slog.Warn("app update: claim", "upgrade_id", id, "error", err)
		return
	}
	defer release()
	plan, err := decodeUpgradePlan(upgrade)
	if err != nil {
		s.finishUpgrade(upgrade, []string{store.UpgradePreparing}, store.UpgradeFailed, err.Error())
		return
	}
	if saved, err := s.prepareUpgrade(ctx, upgrade, plan); err != nil {
		s.failUpgradePreparation(upgrade, "preparing the new version failed: "+err.Error(), saved)
		return
	}
	model, err := s.store.GetGuild(upgrade.GuildID)
	if err != nil {
		s.finishUpgrade(upgrade, []string{store.UpgradePreparing}, store.UpgradeFailed, "the chat is gone")
		return
	}
	running, err := s.guildRunning(ctx, model)
	if err != nil {
		s.finishUpgrade(upgrade, []string{store.UpgradePreparing}, store.UpgradeFailed, "couldn't tell whether the chat runs: "+err.Error())
		return
	}
	switch {
	case !running:
		s.applyGuildUpgrade(ctx, upgrade, plan, []string{store.UpgradePreparing}, false)
	case upgrade.Apply == upgradeApplyRestartNow:
		s.restartIntoUpgrade(ctx, upgrade, plan, model, []string{store.UpgradePreparing})
	default:
		if err := s.setUpgradeStep(upgrade, []string{store.UpgradePreparing}, store.UpgradePendingRestart, "waiting", ""); err != nil {
			slog.Info("app update: no longer preparing", "upgrade_id", id, "error", err)
			s.cleanupAppVersions(upgrade.AppID, model.OrganizationID)
		}
	}
}

// restartIntoUpgrade stops a running chat and applies its update.
func (s *Server) restartIntoUpgrade(ctx context.Context, upgrade *store.AppGuildUpgrade, plan *storedUpgradePlan, model *store.GuildModel, from []string) {
	if err := s.setUpgradeStep(upgrade, from, store.UpgradeSwitching, "stopping", ""); err != nil {
		slog.Info("app update: can't start switching", "upgrade_id", upgrade.ID, "error", err)
		return
	}
	if err := s.forceStopGuild(ctx, model); err != nil {
		s.relaunchGuild(ctx, upgrade.GuildID)
		s.finishUpgrade(upgrade, []string{store.UpgradeSwitching}, store.UpgradeFailed, "the chat couldn't be stopped: "+err.Error())
		return
	}
	s.applyGuildUpgrade(ctx, upgrade, plan, []string{store.UpgradeSwitching}, true)
}

// applyGuildUpgrade checks the plan again, switches the chat's app rows and,
// when start is set, starts the chat and waits for it. A failed start rolls
// the rows back.
func (s *Server) applyGuildUpgrade(ctx context.Context, upgrade *store.AppGuildUpgrade, plan *storedUpgradePlan, from []string, start bool) {
	if err := s.setUpgradeStep(upgrade, from, store.UpgradeSwitching, "checking", ""); err != nil {
		slog.Info("app update: can't start switching", "upgrade_id", upgrade.ID, "error", err)
		return
	}
	model, err := s.store.GetGuild(upgrade.GuildID)
	if err != nil {
		s.finishUpgrade(upgrade, []string{store.UpgradeSwitching}, store.UpgradeFailed, "the chat is gone")
		return
	}
	if problem := s.recheckUpgrade(ctx, upgrade, plan, model); problem != "" {
		if start {
			s.relaunchGuild(ctx, model.ID)
		}
		s.finishUpgrade(upgrade, []string{store.UpgradeSwitching}, store.UpgradeNeedsAttention, problem)
		return
	}
	snapshot, err := s.store.ReadGuildAppRows(model.ID, plan.RemoveAgents, plan.RemoveRoutes)
	if err == nil {
		var data []byte
		if data, err = json.Marshal(snapshot); err == nil {
			err = s.store.SaveAppGuildUpgradeSnapshot(upgrade.ID, store.RawJSON(data))
		}
	}
	if err != nil {
		if start {
			s.relaunchGuild(ctx, model.ID)
		}
		s.finishUpgrade(upgrade, []string{store.UpgradeSwitching}, store.UpgradeFailed, "saving the chat's rows failed: "+err.Error())
		return
	}
	upgrade.Step = "switching"
	if err := s.store.ReplaceGuildAppRows(model.ID, &plan.Rows, plan.RemoveAgents, plan.RemoveRoutes, false); err != nil {
		if start {
			s.relaunchGuild(ctx, model.ID)
		}
		s.finishUpgrade(upgrade, []string{store.UpgradeSwitching}, store.UpgradeFailed, "switching the chat failed: "+err.Error())
		return
	}
	if !start {
		s.finishUpgrade(upgrade, []string{store.UpgradeSwitching}, store.UpgradeDone, "")
		return
	}
	if err := s.setUpgradeStep(upgrade, []string{store.UpgradeSwitching}, store.UpgradeStarting, "starting", ""); err != nil {
		return
	}
	if problem := s.startUpgradedGuild(ctx, model.ID, plan); problem != "" {
		s.rollBackUpgrade(ctx, upgrade, plan, snapshot, problem)
		return
	}
	s.finishUpgrade(upgrade, []string{store.UpgradeStarting}, store.UpgradeDone, "")
}

// recheckUpgrade checks, just before switching, that the plan still holds.
// It returns why not, or "".
func (s *Server) recheckUpgrade(ctx context.Context, upgrade *store.AppGuildUpgrade, plan *storedUpgradePlan, model *store.GuildModel) string {
	blueprintID, err := orgBlueprintForVersion(s.store, model.OrganizationID, upgrade.AppID, upgrade.ToVersion)
	if err != nil || blueprintID == "" || blueprintID != plan.ToBlueprint {
		return fmt.Sprintf("%s %s is no longer installed for this organization.", upgrade.AppID, upgrade.ToVersion)
	}
	install, err := s.store.GetAppInstall(upgrade.AppID, upgrade.ToVersion)
	if err != nil {
		return fmt.Sprintf("%s %s is no longer installed.", upgrade.AppID, upgrade.ToVersion)
	}
	pkg, err := installedPackage(install.AppID, install.Version)
	if err != nil {
		return fmt.Sprintf("The files of %s %s are missing.", install.AppID, install.Version)
	}
	trust, _, err := s.packageTrust(ctx, pkg)
	if err != nil {
		return "The new version's signature couldn't be checked: " + err.Error()
	}
	if err := signing.CheckPolicy(registry.AppTrustMode(), trust, install.Source == "bundled"); err != nil {
		return "The new version is no longer trusted: " + err.Error()
	}
	record := readGuildAppRecord(model.Properties)
	if record == nil || appRowsDigest(model, record) != plan.RowsDigest {
		return "The chat changed since the update was planned."
	}
	requirements, err := s.evaluateRequirements(plan.requirementsSpec(), plan.DependencyProfiles, model.OrganizationID, plan.requirementsContext(model))
	if err != nil {
		return "The new version's keys, accounts and agreements couldn't be checked: " + err.Error()
	}
	if !requirements.Ready {
		return "The new version needs keys, accounts or your agreement that aren't set any more."
	}
	return ""
}

// startUpgradedGuild starts a switched chat and waits until its manager and
// the app's agents run. It returns why it didn't start, or "".
func (s *Server) startUpgradedGuild(ctx context.Context, guildID string, plan *storedUpgradePlan) string {
	model, err := s.store.GetGuild(guildID)
	if err != nil {
		return "the chat is gone"
	}
	if err := s.store.CreateGuildRelaunch(&store.GuildRelaunchModel{GuildID: guildID}); err != nil {
		slog.Warn("app update: record relaunch", "guild_id", guildID, "error", err)
	}
	spec := store.ToGuildSpec(model)
	if s.controlPusher == nil {
		return "the control plane is unavailable"
	}
	managerID := guildID + "#manager_agent"
	waitFor := []string{managerID}
	for _, agent := range plan.Rows.Agents {
		waitFor = append(waitFor, agent.ID)
	}
	// Statuses and failures of earlier launches must neither fail nor pass the new one. Remember
	// the launches known now, and forget the recorded failures: the new manager would otherwise
	// not relaunch an agent whose last failure was terminal.
	launches := newUpgradeLaunches()
	for _, agentID := range waitFor {
		if status, err := s.statusStore.GetStatus(ctx, guildID, agentID); err == nil && status != nil {
			launches.forget(status.LaunchID)
		}
	}
	launches.forget(decodeLaunchFailure(model.LastError).LaunchID)
	for _, agent := range model.Agents {
		launches.forget(decodeLaunchFailure(agent.LastError).LaunchID)
	}
	if err := s.store.ClearLaunchFailures(guildID, nil); err != nil {
		slog.Warn("app update: clear launch failures", "guild_id", guildID, "error", err)
	}
	launchID, err := guild.EnqueueGuildManagerLaunch(ctx, s.controlPusher, s.infraPublisher, spec, model.OrganizationID, model.CreatedBy)
	if err != nil {
		return "starting the chat failed: " + err.Error()
	}
	launches.manager = launchID
	times := s.upgradeTimes()
	deadline := time.Now().Add(times.StartTimeout)
	// When every agent last became running; zero while some aren't.
	var runningSince time.Time
	for {
		// A failure the new launch recorded ends the wait at once: the manager's own on the
		// guild, an agent's on its row.
		current, err := s.store.GetGuild(guildID)
		if err != nil {
			return "reading the chat failed: " + err.Error()
		}
		if failure := decodeLaunchFailure(current.LastError); failure.LaunchID != "" && failure.LaunchID == launches.manager {
			return "the chat's manager failed to start" + failureDetail(failure)
		}
		failures := map[string]storedLaunchFailure{}
		for _, agent := range current.Agents {
			if failure := decodeLaunchFailure(agent.LastError); failure.Terminal && launches.isCurrent(failure.LaunchID) {
				failures[agent.ID] = failure
			}
		}
		pending := []string{}
		for _, agentID := range waitFor {
			if failure, failed := failures[agentID]; failed {
				return fmt.Sprintf("agent %s failed to start%s", agentID, failureDetail(failure))
			}
			status, err := s.statusStore.GetStatus(ctx, guildID, agentID)
			if err != nil {
				return "reading the chat's status failed: " + err.Error()
			}
			state := ""
			if status != nil && launches.statusIsCurrent(agentID == managerID, status.LaunchID) {
				state = strings.ToLower(status.State)
			}
			switch state {
			case "running":
			case "failed", "error", "crashed":
				return fmt.Sprintf("agent %s failed to start", agentID)
			case "restarting":
				// A new agent that is restarted has crashed.
				return fmt.Sprintf("agent %s crashed while starting", agentID)
			default:
				pending = append(pending, agentID)
			}
		}
		if len(pending) == 0 {
			if runningSince.IsZero() {
				runningSince = time.Now()
			}
			if time.Since(runningSince) >= times.Settle {
				return ""
			}
		} else {
			runningSince = time.Time{}
		}
		if time.Now().After(deadline) {
			if len(pending) == 0 {
				return ""
			}
			return "the chat didn't start in time; still waiting for " + strings.Join(pending, ", ")
		}
		select {
		case <-ctx.Done():
			return ctx.Err().Error()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// upgradeLaunchClockSkew is how far behind the API's clock a node's may be: a launch id minted
// earlier than the new manager launch by more than this belongs to an earlier launch.
const upgradeLaunchClockSkew = 5 * time.Second

// upgradeLaunches tells the launches an update started from earlier ones. The manager's launch is
// known exactly; its agents' launch ids are minted by the manager, so an agent's launch is earlier
// when its id was seen before the update started or was minted before the manager's launch.
type upgradeLaunches struct {
	manager string
	earlier map[string]bool
}

func newUpgradeLaunches() *upgradeLaunches {
	return &upgradeLaunches{earlier: map[string]bool{}}
}

func (l *upgradeLaunches) forget(launchID string) {
	if launchID != "" {
		l.earlier[launchID] = true
	}
}

// isCurrent reports whether a launch id may belong to the update's launch. An empty id (a
// runtime that predates launch ids) can't be told apart and counts as current.
func (l *upgradeLaunches) isCurrent(launchID string) bool {
	if launchID == "" {
		return true
	}
	if l.earlier[launchID] {
		return false
	}
	minted, ok := launchevents.LaunchIDTime(launchID)
	managerMinted, managerOK := launchevents.LaunchIDTime(l.manager)
	if ok && managerOK && minted.Before(managerMinted.Add(-upgradeLaunchClockSkew)) {
		return false
	}
	return true
}

// statusIsCurrent reports whether a status belongs to the update's launch. The manager's status
// must name the manager's launch, when it names one.
func (l *upgradeLaunches) statusIsCurrent(isManager bool, launchID string) bool {
	if isManager {
		return launchID == "" || launchID == l.manager
	}
	return l.isCurrent(launchID)
}

// failureDetail renders a recorded launch failure for an update's problem text.
func failureDetail(failure storedLaunchFailure) string {
	detail := ""
	if failure.Reason != "" {
		detail = " (" + failure.Reason + ")"
	}
	if failure.Message != "" {
		detail += ": " + failure.Message
	}
	return detail
}

// rollBackUpgrade restores the rows saved before the switch and starts the
// chat on its old version.
func (s *Server) rollBackUpgrade(ctx context.Context, upgrade *store.AppGuildUpgrade, plan *storedUpgradePlan, snapshot *store.GuildAppRows, problem string) {
	if model, err := s.store.GetGuild(upgrade.GuildID); err == nil {
		if err := s.forceStopGuild(ctx, model); err != nil {
			slog.Warn("app update: stop the new version before rolling back", "guild_id", upgrade.GuildID, "error", err)
		}
	}
	if err := s.restoreSnapshot(upgrade.GuildID, plan, snapshot); err != nil {
		s.finishUpgrade(upgrade, nil, store.UpgradeFailed, problem+"; rolling back failed: "+err.Error())
		return
	}
	s.relaunchGuild(ctx, upgrade.GuildID)
	s.finishUpgrade(upgrade, nil, store.UpgradeRolledBack, problem)
}

func (s *Server) restoreSnapshot(guildID string, plan *storedUpgradePlan, snapshot *store.GuildAppRows) error {
	if snapshot == nil {
		return errors.New("no saved rows")
	}
	var added []string
	for _, agent := range plan.Rows.Agents {
		added = append(added, agent.ID)
	}
	var routes []string
	for _, route := range plan.Rows.Routes {
		routes = append(routes, route.ID)
	}
	return s.store.ReplaceGuildAppRows(guildID, snapshot, added, routes, true)
}

// relaunchGuild starts a guild's manager from its stored rows.
func (s *Server) relaunchGuild(ctx context.Context, guildID string) {
	model, err := s.store.GetGuild(guildID)
	if err != nil || s.controlPusher == nil {
		return
	}
	if model.Status == store.GuildStatusStopped || model.Status == store.GuildStatusStopping {
		return
	}
	if err := s.store.CreateGuildRelaunch(&store.GuildRelaunchModel{GuildID: guildID}); err != nil {
		slog.Warn("app update: record relaunch", "guild_id", guildID, "error", err)
	}
	if err := guild.EnqueueGuildManagerSpawn(ctx, s.controlPusher, s.infraPublisher, store.ToGuildSpec(model), model.OrganizationID, model.CreatedBy); err != nil {
		slog.Warn("app update: relaunch", "guild_id", guildID, "error", err)
	}
}

// finishUpgrade moves an update to a final status and removes versions no
// chat uses any more.
func (s *Server) finishUpgrade(upgrade *store.AppGuildUpgrade, from []string, status, problem string) {
	if err := s.setUpgradeStep(upgrade, from, status, "", problem); err != nil {
		slog.Warn("app update: finish", "upgrade_id", upgrade.ID, "status", status, "error", err)
		return
	}
	if status == store.UpgradeDone {
		_ = s.store.SaveAppGuildUpgradeSnapshot(upgrade.ID, nil)
	}
	s.afterUpgradeFinished(upgrade)
}

// failUpgradePreparation fails a preparing update. A run that failed with units leaves its final
// snapshot, saved in the same guarded write as the change to failed, so no poll sees failed
// without it; without one it fails as finishUpgrade does.
func (s *Server) failUpgradePreparation(upgrade *store.AppGuildUpgrade, problem string, saved *LaunchPreparationResponse) {
	if saved == nil {
		s.finishUpgrade(upgrade, []string{store.UpgradePreparing}, store.UpgradeFailed, problem)
		return
	}
	data, err := json.Marshal(saved)
	if err != nil {
		slog.Warn("app update: encode the preparation", "upgrade_id", upgrade.ID, "error", err)
		s.finishUpgrade(upgrade, []string{store.UpgradePreparing}, store.UpgradeFailed, problem)
		return
	}
	if err := s.store.FailAppGuildUpgradePreparation(upgrade.ID, []string{store.UpgradePreparing}, problem, store.RawJSON(data)); err != nil {
		slog.Warn("app update: finish", "upgrade_id", upgrade.ID, "status", store.UpgradeFailed, "error", err)
		return
	}
	upgrade.Status, upgrade.Step, upgrade.Problem, upgrade.Preparation = store.UpgradeFailed, "", problem, store.RawJSON(data)
	s.afterUpgradeFinished(upgrade)
}

// afterUpgradeFinished removes app versions no chat needs any more.
func (s *Server) afterUpgradeFinished(upgrade *store.AppGuildUpgrade) {
	if model, err := s.store.GetGuild(upgrade.GuildID); err == nil {
		s.cleanupAppVersions(upgrade.AppID, model.OrganizationID)
	}
}

// applyWaitingUpgrade applies a waiting update: from the relaunch of a
// fully stopped chat (stop false) or from Restart now (stop true).
func (s *Server) applyWaitingUpgrade(id string, stop bool) {
	ctx := context.Background()
	upgrade, err := s.store.GetAppGuildUpgrade(id)
	if err != nil {
		return
	}
	release, err := s.holdLease(id)
	if err != nil {
		slog.Info("app update: claim waiting update", "upgrade_id", id, "error", err)
		return
	}
	defer release()
	plan, err := decodeUpgradePlan(upgrade)
	if err != nil {
		s.finishUpgrade(upgrade, []string{store.UpgradePendingRestart}, store.UpgradeFailed, err.Error())
		return
	}
	model, err := s.store.GetGuild(upgrade.GuildID)
	if err != nil {
		return
	}
	if stop {
		s.restartIntoUpgrade(ctx, upgrade, plan, model, []string{store.UpgradePendingRestart})
		return
	}
	s.applyGuildUpgrade(ctx, upgrade, plan, []string{store.UpgradePendingRestart}, true)
}

// recoverAppUpgrades settles updates whose server stopped renewing its
// claim: switches and starts roll back, preparations fail. One server wins
// each claim, so a live update on another server is never touched.
func (s *Server) recoverAppUpgrades(ctx context.Context) {
	upgrades, err := s.store.ListActiveAppGuildUpgrades()
	if err != nil {
		slog.Warn("app update recovery: list", "error", err)
		return
	}
	now := time.Now()
	for i := range upgrades {
		upgrade := upgrades[i]
		if upgrade.Status == store.UpgradePendingRestart {
			continue
		}
		if upgrade.LeaseUntil != nil && upgrade.LeaseUntil.After(now) {
			continue
		}
		release, err := s.holdLease(upgrade.ID)
		if err != nil {
			continue
		}
		switch upgrade.Status {
		case store.UpgradePreparing:
			s.finishUpgrade(&upgrade, []string{store.UpgradePreparing}, store.UpgradeFailed, "the server preparing the update stopped")
		case store.UpgradeSwitching, store.UpgradeStarting:
			plan, err := decodeUpgradePlan(&upgrade)
			var snapshot *store.GuildAppRows
			if len(upgrade.Snapshot) > 0 {
				snapshot = &store.GuildAppRows{}
				if json.Unmarshal(upgrade.Snapshot, snapshot) != nil {
					snapshot = nil
				}
			}
			if err != nil || snapshot == nil {
				// Nothing was switched yet.
				s.relaunchGuild(ctx, upgrade.GuildID)
				s.finishUpgrade(&upgrade, nil, store.UpgradeFailed, "the server applying the update stopped before switching")
			} else {
				s.rollBackUpgrade(ctx, &upgrade, plan, snapshot, "the server applying the update stopped")
			}
		}
		release()
	}
}

// StartAppUpgradeRecovery runs recovery now and then every minute until ctx
// ends.
func (s *Server) StartAppUpgradeRecovery(ctx context.Context) {
	go func() {
		// Upgrade runs decide placements: only the leader recovers them.
		if s.leads() {
			s.recoverAppUpgrades(ctx)
		}
		ticker := time.NewTicker(s.upgradeTimes().RecoveryEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if s.leads() {
					s.recoverAppUpgrades(ctx)
				}
			}
		}
	}()
}

// cleanupAppVersions removes an organization's blueprints for versions of an
// app that aren't its latest, that no chat uses and that no update in flight
// refers to; the files go once no organization holds a version.
func (s *Server) cleanupAppVersions(appID, orgID string) {
	if appID == "" || orgID == "" {
		return
	}
	appInstallMu.Lock()
	defer appInstallMu.Unlock()
	versions, err := listOrgAppVersions(s.store)
	if err != nil {
		return
	}
	latest := latestOrgAppVersions(versions)[orgID+"\x00"+appID]
	if latest.Version == "" {
		return
	}
	for _, version := range versions {
		if version.AppID != appID || version.OrgID != orgID || version.Version == latest.Version {
			continue
		}
		count, err := s.store.CountGuildsForBlueprint(version.BlueprintID)
		if err != nil || count > 0 {
			continue
		}
		if busy, err := s.versionHasActiveUpgrade(appID, version.Version); err != nil || busy {
			continue
		}
		if failure := s.removeAppVersionForOrg(appID, version.Version, orgID); failure != nil {
			slog.Warn("remove unused app version", "app", appID, "version", version.Version, "org", orgID, "error", failure.message, "status", failure.status)
			continue
		}
		slog.Info("removed unused app version", "app", appID, "version", version.Version, "org", orgID)
	}
}
