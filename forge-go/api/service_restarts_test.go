package api

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

// restartLeadership is a leader lease that also gives its token.
type restartLeadership struct {
	leader bool
	token  int64
}

func (l *restartLeadership) IsLeader() bool                       { return l.leader }
func (l *restartLeadership) LeaderAddress() (string, bool, error) { return "", true, nil }
func (l *restartLeadership) Token() int64                         { return l.token }

// newRestartEnv is an upgrade test environment whose server leads, and which
// records the guilds whose manager it is asked to spawn.
func newRestartEnv(t *testing.T) (*upgradeTestEnv, *restartLeadership, *[]string) {
	t.Helper()
	env := newUpgradeTestEnv(t)
	token, acquired, err := env.db.AcquireLeader("test", "", time.Minute)
	if err != nil || !acquired {
		t.Fatalf("acquire the lease: %v %v", acquired, err)
	}
	leadership := &restartLeadership{leader: true, token: token}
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

	leadership.leader = false
	env.srv.restartServicesIfLeading(context.Background())
	leadership.leader = true
	env.srv.restartServicesIfLeading(context.Background())
	if len(*spawned) != serviceRestartAttempts+1 {
		t.Fatalf("a new term tries again: %v", *spawned)
	}
}

func TestRestartsRunOnlyOnTheLeader(t *testing.T) {
	env, leadership, spawned := newRestartEnv(t)
	leadership.leader = false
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
		{Kind: "secret", Label: "Search API key", Status: "missing"},
		{Kind: "secret", Label: "Already set", Status: "configured"},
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
	if serviceShouldRun(model) {
		t.Fatal("a blocked service isn't started again until it's opened")
	}
}

func TestServiceBlockedFailureForABlockThatIsntACredential(t *testing.T) {
	failure := serviceBlockedFailure(&LaunchPreflightResponse{Requirements: []LaunchRequirement{
		{Kind: "dependency", Label: "Search", Status: "missing"},
		{Kind: "effect", Label: "Browse the web", Status: "blocked", Optional: false},
	}}, time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC))
	if failure.Reason != launchevents.ReasonSpawnRejected || failure.Message != "Search, Browse the web" || !failure.Terminal {
		t.Fatalf("a refused start naming both: %+v", failure)
	}
}
