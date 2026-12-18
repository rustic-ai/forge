package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/launchevents"
)

// After a restart (org-services.md, "After a restart"): a service keeps the
// status running when Forge stops, but no manager runs it, and nobody opens a
// service, chats call it. So the leader starts services again by itself, as
// opening a chat starts a chat. Nothing here is specific to any app.

// serviceRestartEvery is how often the leader looks for services to start.
const serviceRestartEvery = 30 * time.Second

// serviceRestartAttempts is how many times in one leader term the loop starts
// a service that still isn't running: a start intake refuses (a sign-in or a
// load error) never reaches error, so the loop stops trying by itself.
const serviceRestartAttempts = 3

// leaderTokenHolder is a Leadership that also gives the lease's token, which
// fences the leader's writes.
type leaderTokenHolder interface {
	Token() int64
}

// serviceRestarts is the loop's memory within one leader term.
type serviceRestarts struct {
	mu       sync.Mutex
	leading  bool
	attempts map[string]int
}

// begin starts a pass: it says whether this server leads, and forgets the
// attempts of an earlier term when it has just become the leader.
func (r *serviceRestarts) begin(leads bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if leads && !r.leading {
		r.attempts = map[string]int{}
	}
	r.leading = leads
	return leads
}

func (r *serviceRestarts) tried(guildID string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.attempts[guildID]
}

func (r *serviceRestarts) record(guildID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.attempts == nil {
		r.attempts = map[string]int{}
	}
	r.attempts[guildID]++
}

// StartServiceRestarts runs a pass once this server leads with its term ready,
// then every 30 seconds until ctx ends.
func (s *Server) StartServiceRestarts(ctx context.Context) {
	go func() {
		s.restartServicesIfLeading(ctx)
		ticker := time.NewTicker(serviceRestartEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.restartServicesIfLeading(ctx)
			}
		}
	}()
}

func (s *Server) restartServicesIfLeading(ctx context.Context) {
	if s.serviceRestarts.begin(s.leads()) {
		s.restartServices(ctx)
	}
}

// restartServices starts at most one service that should run and doesn't, the
// most recently started first. A service that is blocked gets the block as its
// launch failure and isn't started; a service mid-update is left to the update.
func (s *Server) restartServices(ctx context.Context) {
	if s.store == nil || s.controlPusher == nil {
		return
	}
	services, err := s.store.ListServiceGuilds()
	if err != nil {
		slog.Warn("service restarts: list services", "error", err)
		return
	}
	sort.SliceStable(services, func(i, j int) bool {
		a, _ := services[i].Properties[serviceStartedAtProperty].(string)
		b, _ := services[j].Properties[serviceStartedAtProperty].(string)
		return a > b
	})
	for index := range services {
		model := &services[index]
		if !serviceShouldRun(model) || s.serviceRestarts.tried(model.ID) >= serviceRestartAttempts {
			continue
		}
		state, err := s.managerState(ctx, model)
		if err != nil || state != managerDown {
			continue
		}
		started, err := s.restartService(ctx, model)
		if err != nil {
			slog.Warn("service restarts: start", "guild_id", model.ID, "error", err)
		}
		if started {
			return
		}
	}
}

// serviceShouldRun says whether a service is meant to be running: its owner
// hasn't stopped it, and no launch failure is recorded for it. One in error
// only because an agent was unhealthy, with no launch failure, should run.
func serviceShouldRun(model *store.GuildModel) bool {
	switch model.Status {
	case store.GuildStatusStopped, store.GuildStatusStopping:
		return false
	}
	return model.LastError.IsNull()
}

// restartService starts one service, as opening a chat does, and says whether
// it started one (a start or an update applied).
func (s *Server) restartService(ctx context.Context, model *store.GuildModel) (bool, error) {
	if active, err := s.store.GetActiveAppGuildUpgrade(model.ID); err == nil {
		switch active.Status {
		case store.UpgradeSwitching, store.UpgradeStarting:
			return false, nil
		case store.UpgradePendingRestart:
			workloads, err := s.activeGuildWorkloads(ctx, model)
			if err != nil || len(workloads) > 0 {
				return false, err
			}
			s.serviceRestarts.record(model.ID)
			go s.applyWaitingUpgrade(active.ID, false)
			return true, nil
		}
	}
	if blocked := s.blockedRequirements(model, nil); blocked != nil {
		return false, s.recordServiceBlocked(model, blocked)
	}
	s.serviceRestarts.record(model.ID)
	if err := s.spawnServiceManager(ctx, model); err != nil {
		return false, err
	}
	slog.Info("service restarts: started a service", "guild_id", model.ID)
	return true, nil
}

// recordServiceBlocked records a blocked service's block as its launch
// failure, under the leader's token, so its row shows it failed and opening it
// shows what it needs. A launch a person asks for gets the block in its reply.
func (s *Server) recordServiceBlocked(model *store.GuildModel, blocked *LaunchPreflightResponse) error {
	holder, ok := s.leadership.(leaderTokenHolder)
	if !ok {
		return nil
	}
	body, err := json.Marshal(serviceBlockedFailure(blocked, time.Now()))
	if err != nil {
		return err
	}
	_, err = s.store.SetGuildLaunchError(holder.Token(), model.ID, model.ID+"#manager_agent", "", store.NullableJSON(body))
	return err
}

// serviceBlockedFailure is a launch failure for a blocked service: missing
// credentials when a credential is what's missing, else a refused start. Its
// message names the unmet requirements by their labels.
func serviceBlockedFailure(blocked *LaunchPreflightResponse, now time.Time) launchevents.Failure {
	reason := launchevents.ReasonSpawnRejected
	labels := make([]string, 0, len(blocked.Requirements))
	for _, requirement := range blocked.Requirements {
		if requirement.Optional || requirement.Status == "configured" {
			continue
		}
		if requirement.Kind == "secret" || requirement.Kind == "oauth" {
			reason = launchevents.ReasonCredentialMissing
		}
		labels = append(labels, requirement.Label)
	}
	return launchevents.Failure{
		Reason:    reason,
		Terminal:  true,
		Lifecycle: "launch_failed",
		Message:   strings.Join(labels, ", "),
		At:        now.UTC().Format(time.RFC3339Nano),
		Source:    "forge",
	}
}
