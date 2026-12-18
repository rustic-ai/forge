package api

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/scheduler"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

// restartLeadership is a leader lease that also gives its token.
type restartLeadership struct {
	leader atomic.Bool
	token  atomic.Int64
}

func (l *restartLeadership) IsLeader() bool                       { return l.leader.Load() }
func (l *restartLeadership) LeaderAddress() (string, bool, error) { return "", true, nil }
func (l *restartLeadership) Token() int64                         { return l.token.Load() }

// newRestartEnv is an upgrade test environment whose server leads, and which
// records the guilds whose manager it is asked to spawn.
func newRestartEnv(t *testing.T) (*upgradeTestEnv, *restartLeadership, *[]string) {
	t.Helper()
	env := newUpgradeTestEnv(t)
	token, acquired, err := env.db.AcquireLeader("test", "", time.Minute)
	if err != nil || !acquired {
		t.Fatalf("acquire the lease: %v %v", acquired, err)
	}
	leadership := &restartLeadership{}
	leadership.leader.Store(true)
	leadership.token.Store(token)
	env.srv.leadership = leadership
	spawned := &[]string{}
	env.pusher.beforeSpawn = func(req protocol.SpawnRequest) {
		*spawned = append(*spawned, req.GuildID)
	}
	return env, leadership, spawned
}

// countingRelaunches counts the relaunch records a store is given.
type countingRelaunches struct {
	store.Store
	relaunches map[string]int
}

func (c *countingRelaunches) CreateGuildRelaunch(entry *store.GuildRelaunchModel) error {
	c.relaunches[entry.GuildID]++
	return c.Store.CreateGuildRelaunch(entry)
}

func guildStartedAt(t *testing.T, s store.Store, id string) string {
	t.Helper()
	model, err := s.GetGuild(id)
	if err != nil {
		t.Fatal(err)
	}
	startedAt, _ := model.Properties[serviceStartedAtProperty].(string)
	return startedAt
}

func TestRestartsStartARunningServiceWhoseManagerIsDown(t *testing.T) {
	env, _, spawned := newRestartEnv(t)
	addService(t, env.db, "svc", "ana", "ai.example.scholar", "2026-12-01T00:00:00Z", store.GuildStatusRunning)
	counting := &countingRelaunches{Store: env.srv.store, relaunches: map[string]int{}}
	env.srv.store = counting

	env.srv.restartServicesIfLeading(context.Background())
	if counting.relaunches["svc"] != 1 {
		t.Fatalf("one relaunch is recorded: %d", counting.relaunches["svc"])
	}

	if len(*spawned) != 1 || (*spawned)[0] != "svc" {
		t.Fatalf("the service is started again: %v", *spawned)
	}
	if got := guildStartedAt(t, env.db, "svc"); got != "2026-12-01T00:00:00Z" {
		t.Fatalf("an automatic start doesn't change which service new chats pick: %q", got)
	}

	env.srv.restartServicesIfLeading(context.Background())
	if len(*spawned) != 1 {
		t.Fatalf("a running service isn't started again: %v", *spawned)
	}
}

func TestRestartsLeaveStoppedFailedServicesAndChatsAlone(t *testing.T) {
	env, _, spawned := newRestartEnv(t)
	addService(t, env.db, "svc-stopped", "ana", "ai.example.scholar", "", store.GuildStatusStopped)
	addService(t, env.db, "svc-stopping", "ana", "ai.example.scholar", "", store.GuildStatusStopping)
	addService(t, env.db, "svc-failed", "ana", "ai.example.scholar", "", store.GuildStatusError)
	failure, _ := json.Marshal(launchevents.Failure{LaunchID: "l-1", Reason: launchevents.ReasonExecFailed})
	failed, err := env.db.GetGuild("svc-failed")
	if err != nil {
		t.Fatal(err)
	}
	failed.LastError = store.NullableJSON(failure)
	if err := env.db.UpdateGuild(failed); err != nil {
		t.Fatal(err)
	}
	if err := env.db.CreateGuild(&store.GuildModel{ID: "chat", Name: "chat", OrganizationID: "org", CreatedBy: "ana", Status: store.GuildStatusRunning}); err != nil {
		t.Fatal(err)
	}

	env.srv.restartServicesIfLeading(context.Background())

	if len(*spawned) != 0 {
		t.Fatalf("nothing is started: %v", *spawned)
	}
}

func TestRestartsStartAServiceInErrorOnlyFromAnUnhealthyAgent(t *testing.T) {
	env, _, spawned := newRestartEnv(t)
	addService(t, env.db, "svc", "ana", "ai.example.scholar", "", store.GuildStatusError)

	env.srv.restartServicesIfLeading(context.Background())

	if len(*spawned) != 1 {
		t.Fatalf("a service in error with no launch failure is started: %v", *spawned)
	}
}

func TestRestartsStartOneServicePerPassMostRecentFirst(t *testing.T) {
	env, _, spawned := newRestartEnv(t)
	addService(t, env.db, "older", "ana", "ai.example.scholar", "2026-12-01T00:00:00Z", store.GuildStatusRunning)
	addService(t, env.db, "newer", "ana", "ai.example.scholar", "2026-12-10T00:00:00Z", store.GuildStatusRunning)

	env.srv.restartServicesIfLeading(context.Background())
	if len(*spawned) != 1 || (*spawned)[0] != "newer" {
		t.Fatalf("the most recently started service first, alone: %v", *spawned)
	}
	env.srv.restartServicesIfLeading(context.Background())
	if len(*spawned) != 2 || (*spawned)[1] != "older" {
		t.Fatalf("the other at the next pass: %v", *spawned)
	}
}

func TestRestartsStopTryingAServiceThatNeverComesUp(t *testing.T) {
	env, leadership, spawned := newRestartEnv(t)
	env.pusher.startDelay = time.Hour // the start is taken but nothing comes up
	addService(t, env.db, "svc", "ana", "ai.example.scholar", "", store.GuildStatusRunning)

	for pass := 0; pass < serviceRestartAttempts+2; pass++ {
		env.srv.restartServicesIfLeading(context.Background())
	}
	if len(*spawned) != serviceRestartAttempts {
		t.Fatalf("tried %d times, want %d", len(*spawned), serviceRestartAttempts)
	}

	leadership.leader.Store(false)
	env.srv.restartServicesIfLeading(context.Background())
	leadership.leader.Store(true)
	env.srv.restartServicesIfLeading(context.Background())
	if len(*spawned) != serviceRestartAttempts+1 {
		t.Fatalf("a new term tries again: %v", *spawned)
	}
}

func TestRestartsRunOnlyOnTheLeader(t *testing.T) {
	env, leadership, spawned := newRestartEnv(t)
	leadership.leader.Store(false)
	addService(t, env.db, "svc", "ana", "ai.example.scholar", "", store.GuildStatusRunning)

	env.srv.restartServicesIfLeading(context.Background())

	if len(*spawned) != 0 {
		t.Fatalf("a server that doesn't lead starts nothing: %v", *spawned)
	}
}

func TestRestartsLeaveAServiceMidUpdateToTheUpdate(t *testing.T) {
	env, _, spawned := newRestartEnv(t)
	addService(t, env.db, "svc", "ana", "ai.example.scholar", "", store.GuildStatusRunning)
	if err := env.db.CreateAppGuildUpgrade(&store.AppGuildUpgrade{ID: "up-1", GuildID: "svc", AppID: "ai.example.scholar", FromVersion: "1.0.0", ToVersion: "1.1.0", Status: store.UpgradeSwitching}); err != nil {
		t.Fatal(err)
	}

	env.srv.restartServicesIfLeading(context.Background())

	if len(*spawned) != 0 {
		t.Fatalf("an update that is switching starts the service itself: %v", *spawned)
	}
}

func TestRestartsRecordABlockedServicesBlockAsItsLaunchFailure(t *testing.T) {
	env, _, _ := newRestartEnv(t)
	addService(t, env.db, "svc", "ana", "ai.example.scholar", "", store.GuildStatusRunning)
	model, err := env.db.GetGuild("svc")
	if err != nil {
		t.Fatal(err)
	}
	blocked := &LaunchPreflightResponse{Status: "blocked", Requirements: []LaunchRequirement{
		{Kind: "secret", Label: "Search API key", Status: "missing", secretKey: "SEARCH_API_KEY"},
		{Kind: "secret", Label: "Already set", Status: "configured", secretKey: "OTHER"},
	}}

	if err := env.srv.recordServiceBlocked(model, blocked); err != nil {
		t.Fatal(err)
	}

	model, err = env.db.GetGuild("svc")
	if err != nil {
		t.Fatal(err)
	}
	if model.Status != store.GuildStatusError {
		t.Fatalf("the service is in error: %s", model.Status)
	}
	var failure launchevents.Failure
	if err := json.Unmarshal(model.LastError, &failure); err != nil {
		t.Fatal(err)
	}
	if failure.Reason != launchevents.ReasonCredentialMissing || failure.Message != "Search API key" {
		t.Fatalf("its failure names what's missing: %+v", failure)
	}
	if len(failure.MissingCredentials) != 1 || failure.MissingCredentials[0].Key == nil || *failure.MissingCredentials[0].Key != "SEARCH_API_KEY" {
		t.Fatalf("its failure lists the missing credential, so Studio can ask for it: %+v", failure.MissingCredentials)
	}
	if serviceShouldRun(model) {
		t.Fatal("a blocked service isn't started again until it's retried")
	}
}

func TestServiceBlockedFailureOnlyWhereStudioHasHonestText(t *testing.T) {
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	failure, ok := serviceBlockedFailure(&LaunchPreflightResponse{Requirements: []LaunchRequirement{
		{Kind: "effect", Label: "Browse the web", Status: "missing"},
	}}, now)
	if !ok || failure.Reason != launchevents.ReasonSpawnRejected || failure.Cause == nil || *failure.Cause != launchevents.CauseConsentRequired || !failure.Terminal {
		t.Fatalf("an effect not agreed is a refused start that needs agreement: %+v", failure)
	}
	if _, ok := serviceBlockedFailure(&LaunchPreflightResponse{Requirements: []LaunchRequirement{
		{Kind: "dependency", Label: "Search", Status: "missing"},
	}}, now); ok {
		t.Fatal("a dependency block isn't recorded")
	}
	if _, ok := serviceBlockedFailure(&LaunchPreflightResponse{Requirements: []LaunchRequirement{
		{Kind: "effect", Label: "Browse the web", Status: effectStatusCheckFailed},
	}}, now); ok {
		t.Fatal("an effect check that couldn't run isn't recorded: it may pass on the next try")
	}
}

// placedDecisions is a leader whose manager placements are all held, though down: the reconciler
// is placing them again.
type placedDecisions struct{}

func (placedDecisions) AgentRunState(string, string) scheduler.AgentRunState {
	return scheduler.AgentDown
}
func (placedDecisions) Stamp(string) (protocol.CommandStamp, bool) {
	return protocol.CommandStamp{}, false
}
func (placedDecisions) Placed(string, string) bool { return true }

func TestRestartsLeaveAPlacedManagerToTheReconciler(t *testing.T) {
	env, _, spawned := newRestartEnv(t)
	env.srv.decisions = placedDecisions{}
	addService(t, env.db, "svc", "ana", "ai.example.scholar", "", store.GuildStatusRunning)

	env.srv.restartServicesIfLeading(context.Background())

	if len(*spawned) != 0 {
		t.Fatalf("a placement the reconciler holds isn't started again: %v", *spawned)
	}
}

func TestRestartsStartAServiceWithAWaitingUpdateWhoseAgentsStillRun(t *testing.T) {
	env, _, spawned := newRestartEnv(t)
	if err := env.db.CreateGuild(&store.GuildModel{ID: "svc", Name: "svc", OrganizationID: "org", CreatedBy: "ana", Status: store.GuildStatusRunning,
		Properties: store.JSONB{serviceProperty: true},
		Agents:     []store.AgentModel{{ID: "svc-agent", Name: "agent", ClassName: "x.Agent"}}}); err != nil {
		t.Fatal(err)
	}
	if err := env.db.CreateAppGuildUpgrade(&store.AppGuildUpgrade{ID: "up-1", GuildID: "svc", AppID: "ai.example.scholar", FromVersion: "1.0.0", ToVersion: "1.1.0", Status: store.UpgradePendingRestart}); err != nil {
		t.Fatal(err)
	}
	running := &supervisor.AgentStatusJSON{State: "running", Timestamp: time.Now()}
	if err := testWriteStatus(context.Background(), env.status, "svc", "svc-agent", running, time.Hour); err != nil {
		t.Fatal(err)
	}

	env.srv.restartServicesIfLeading(context.Background())

	if len(*spawned) != 1 {
		t.Fatalf("with its agents still running it's started as it is, as opening it does: %v", *spawned)
	}
}

func TestRestartsForgetAttemptsOnceTheServiceRuns(t *testing.T) {
	env, _, spawned := newRestartEnv(t)
	addService(t, env.db, "svc", "ana", "ai.example.scholar", "", store.GuildStatusRunning)

	for crash := 0; crash < serviceRestartAttempts+1; crash++ {
		env.srv.restartServicesIfLeading(context.Background()) // starts it
		env.srv.restartServicesIfLeading(context.Background()) // sees it running
		if err := testDeleteStatus(context.Background(), env.status, "svc", "svc#manager_agent"); err != nil {
			t.Fatal(err)
		}
	}
	if len(*spawned) != serviceRestartAttempts+1 {
		t.Fatalf("a service that came up each time keeps being started: %v", *spawned)
	}
}

func TestRestartsForgetAttemptsInANewTerm(t *testing.T) {
	env, leadership, spawned := newRestartEnv(t)
	env.pusher.startDelay = time.Hour
	addService(t, env.db, "svc", "ana", "ai.example.scholar", "", store.GuildStatusRunning)
	for pass := 0; pass < serviceRestartAttempts+1; pass++ {
		env.srv.restartServicesIfLeading(context.Background())
	}
	leadership.token.Add(1) // a new term on the same server, between two passes

	env.srv.restartServicesIfLeading(context.Background())

	if len(*spawned) != serviceRestartAttempts+1 {
		t.Fatalf("a new term tries again: %v", *spawned)
	}
}

func TestRestartsRunAsSoonAsTheServerLeads(t *testing.T) {
	env, leadership, spawned := newRestartEnv(t)
	leadership.leader.Store(false)
	addService(t, env.db, "svc", "ana", "ai.example.scholar", "", store.GuildStatusRunning)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	env.srv.StartServiceRestarts(ctx)
	time.Sleep(1500 * time.Millisecond)
	leadership.leader.Store(true)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		env.pusher.mu.Lock()
		n := len(*spawned)
		env.pusher.mu.Unlock()
		if n == 1 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the first pass runs within seconds of the term being ready, not 30 seconds later")
}

func TestRestartsOrderABoundServiceBeforeTheServicesBoundToIt(t *testing.T) {
	var rows []store.GuildBinding
	bound := func(id string, to ...string) store.GuildModel {
		for _, target := range to {
			rows = append(rows, store.GuildBinding{GuildID: id, Field: "f-" + target, BoundGuildID: target, AppID: "a", Required: true})
		}
		return store.GuildModel{ID: id}
	}
	services := []store.GuildModel{bound("council-svc", "scholar"), bound("scholar", "index"), bound("index"), bound("alone")}
	orderBoundServicesFirst(services, rows)
	var ids []string
	for _, s := range services {
		ids = append(ids, s.ID)
	}
	if want := []string{"index", "alone", "scholar", "council-svc"}; strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("order %v, want %v", ids, want)
	}
}
