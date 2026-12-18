package api

import (
	"context"
	"encoding/json"
	"errors"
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

// serviceRestartUntilLeading is how often the loop checks, until its first
// pass as the leader runs, so services start as soon as the term is ready.
const serviceRestartUntilLeading = time.Second

// serviceRestartAttempts is how many times in a row, within one leader term,
// the loop tries a service that doesn't come up: a start intake refuses (a
// sign-in or a load error) never reaches error, so the loop stops by itself.
const serviceRestartAttempts = 3

// leaderTokenHolder is a Leadership that also gives the lease's token, which
// fences the leader's writes.
type leaderTokenHolder interface {
	Token() int64
}

// placementHolder is a LeaderDecisions that also says whether the leader holds
// a placement for an agent.
type placementHolder interface {
	Placed(guildID, agentID string) bool
}

// serviceRestarts is the loop's memory within one leader term.
type serviceRestarts struct {
	mu       sync.Mutex
	term     int64
	leading  bool
	attempts map[string]int
}

// begin starts a pass: it says whether this server leads, and forgets the
// attempts of an earlier term, told apart by the lease's token when there is
// one, else by having stopped leading.
func (r *serviceRestarts) begin(leads bool, term int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if leads && (!r.leading || term != r.term) {
		r.attempts = map[string]int{}
	}
	r.leading = leads
	r.term = term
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

// running forgets a service's attempts once it has come up.
func (r *serviceRestarts) running(guildID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.attempts, guildID)
}

// StartServiceRestarts runs a pass every second until one runs as the leader,
// then every 30 seconds, until ctx ends.
func (s *Server) StartServiceRestarts(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(serviceRestartUntilLeading)
		defer ticker.Stop()
		waiting := true
		for {
			if s.restartServicesIfLeading(ctx) && waiting {
				waiting = false
				ticker.Reset(serviceRestartEvery)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// restartServicesIfLeading runs a pass when this server leads with its term
// ready, and says whether it did.
func (s *Server) restartServicesIfLeading(ctx context.Context) bool {
	var term int64
	if holder, ok := s.leadership.(leaderTokenHolder); ok {
		term = holder.Token()
	}
	if !s.serviceRestarts.begin(s.leads(), term) {
		return false
	}
	s.restartServices(ctx)
	return true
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
	ids := make([]string, 0, len(services))
	for _, service := range services {
		ids = append(ids, service.ID)
	}
	rows, err := s.store.ListGuildBindingsFor(ids)
	if err != nil {
		slog.Warn("service restarts: read the services' bindings", "error", err)
	}
	orderBoundServicesFirst(services, rows)
	for index := range services {
		model := &services[index]
		if !serviceShouldRun(model) {
			continue
		}
		state, err := s.managerState(ctx, model)
		if err != nil {
			continue
		}
		if state != managerDown {
			s.serviceRestarts.running(model.ID)
			continue
		}
		if s.serviceRestarts.tried(model.ID) >= serviceRestartAttempts || s.managerPlaced(model) {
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

// orderBoundServicesFirst orders services so one another service is bound to
// comes before it, keeping the order within each level: one start per pass then
// starts a bound service in an earlier pass than the services bound to it
// (guild-dependencies.md, "After a restart"). Install refuses cycles of
// required dependencies; a cycle in stored data anyway counts as level 0.
func orderBoundServicesFirst(services []store.GuildModel, bindings []store.GuildBinding) {
	boundTo := map[string][]string{}
	for _, row := range bindings {
		boundTo[row.GuildID] = append(boundTo[row.GuildID], row.BoundGuildID)
	}
	present := map[string]*store.GuildModel{}
	for index := range services {
		present[services[index].ID] = &services[index]
	}
	levels := map[string]int{}
	visiting := map[string]bool{}
	var level func(id string) int
	level = func(id string) int {
		if value, ok := levels[id]; ok {
			return value
		}
		if visiting[id] {
			return 0
		}
		visiting[id] = true
		deepest := 0
		for _, target := range boundTo[id] {
			if _, ok := present[target]; ok && target != id {
				if next := level(target) + 1; next > deepest {
					deepest = next
				}
			}
		}
		visiting[id] = false
		levels[id] = deepest
		return deepest
	}
	for id := range present {
		level(id)
	}
	sort.SliceStable(services, func(i, j int) bool { return levels[services[i].ID] < levels[services[j].ID] })
}

// managerPlaced says whether the leader holds a placement for the service's
// manager: one the reconciler is placing, retrying or placing again after a
// lost node, which the loop leaves to it.
func (s *Server) managerPlaced(model *store.GuildModel) bool {
	holder, ok := s.decisions.(placementHolder)
	return ok && holder.Placed(model.ID, model.ID+"#manager_agent")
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

// serviceUpdateInTheWay reads a service's active update: whether one that is
// switching or starting will start it itself, or a waiting one is to be
// applied instead of starting the old version. A read that fails holds the
// start back.
func (s *Server) serviceUpdateInTheWay(model *store.GuildModel) (wait bool, apply *store.AppGuildUpgrade, err error) {
	active, err := s.store.GetActiveAppGuildUpgrade(model.ID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil, nil
	}
	if err != nil {
		return true, nil, err
	}
	switch active.Status {
	case store.UpgradeSwitching, store.UpgradeStarting:
		return true, nil, nil
	case store.UpgradePendingRestart:
		return false, active, nil
	}
	return false, nil, nil
}

// restartService starts one service, as opening a chat does, and says whether
// it started one (a start or an update applied). Every try counts towards the
// service's attempts in this term.
func (s *Server) restartService(ctx context.Context, model *store.GuildModel) (bool, error) {
	wait, waiting, err := s.serviceUpdateInTheWay(model)
	if wait || err != nil {
		return false, err
	}
	if waiting != nil {
		workloads, err := s.activeGuildWorkloads(ctx, model)
		if err != nil {
			return false, err
		}
		if len(workloads) == 0 {
			s.serviceRestarts.record(model.ID)
			go s.applyWaitingUpgrade(waiting.ID, false)
			return true, nil
		}
		// Some of its workloads still run: started as it is, as opening it does.
	}
	s.serviceRestarts.record(model.ID)
	if blocked := s.blockedRequirements(model, nil); blocked != nil {
		return false, s.recordServiceBlocked(model, blocked)
	}
	// An update may have begun since it was read: leave the service to it.
	if wait, _, err := s.serviceUpdateInTheWay(model); wait || err != nil {
		return false, err
	}
	// Under its bound services' locks, as opening it does.
	if err := s.startDependent(ctx, model, func(ctx context.Context) error { return s.spawnServiceManager(ctx, model) }); err != nil {
		return false, err
	}
	slog.Info("service restarts: started a service", "guild_id", model.ID)
	return true, nil
}

// recordServiceBlocked records a blocked service's block as its launch
// failure, under the leader's token, so its row shows it failed and Retry
// shows what it needs. A launch a person asks for gets the block in its reply.
// A block Studio has no honest text for, or a check that couldn't run, is not
// recorded: the try counts, and the loop gives up after its attempts.
func (s *Server) recordServiceBlocked(model *store.GuildModel, blocked *LaunchPreflightResponse) error {
	failure, ok := serviceBlockedFailure(blocked, time.Now())
	if !ok {
		return nil
	}
	holder, ok := s.leadership.(leaderTokenHolder)
	if !ok {
		return nil
	}
	body, err := json.Marshal(failure)
	if err != nil {
		return err
	}
	applied, err := s.store.SetGuildLaunchError(holder.Token(), model.ID, model.ID+"#manager_agent", "", store.NullableJSON(body))
	if err == nil && !applied {
		slog.Info("service restarts: a blocked service's failure was not recorded", "guild_id", model.ID)
	}
	return err
}

// serviceBlockedFailure is the launch failure a blocked service records, with
// the unmet requirements' labels as its message:
//   - missing credentials, with the credentials, when a credential is missing;
//   - a refused start that needs agreement, when an effect isn't agreed.
//
// A dependency block, or an effect check that couldn't run, records nothing.
func serviceBlockedFailure(blocked *LaunchPreflightResponse, now time.Time) (launchevents.Failure, bool) {
	var (
		labels      []string
		credentials []launchevents.CredentialNeed
		effects     bool
		other       bool
	)
	for _, requirement := range blocked.Requirements {
		if requirement.Optional || requirement.Status == "configured" {
			continue
		}
		labels = append(labels, requirement.Label)
		switch {
		case requirement.Kind == "secret" || requirement.Kind == "oauth":
			need := launchevents.CredentialNeed{Kind: requirement.Kind, Label: requirement.Label}
			if requirement.secretKey != "" {
				key := requirement.secretKey
				need.Key = &key
			}
			if requirement.provider != "" {
				provider := requirement.provider
				need.Provider = &provider
			}
			credentials = append(credentials, need)
		case requirement.Kind == "effect" && requirement.Status != effectStatusCheckFailed:
			effects = true
		default:
			other = true
		}
	}
	failure := launchevents.Failure{
		Terminal:  true,
		Lifecycle: "launch_failed",
		Message:   strings.Join(labels, ", "),
		At:        now.UTC().Format(time.RFC3339Nano),
		Source:    "forge",
	}
	switch {
	case len(credentials) > 0 && !effects && !other:
		failure.Reason = launchevents.ReasonCredentialMissing
		failure.MissingCredentials = credentials
		return failure, true
	case effects && len(credentials) == 0 && !other:
		cause := launchevents.CauseConsentRequired
		failure.Reason = launchevents.ReasonSpawnRejected
		failure.Cause = &cause
		return failure, true
	}
	return launchevents.Failure{}, false
}
