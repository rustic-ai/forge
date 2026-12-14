package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gocloud.dev/blob/memblob"

	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/logstore"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/scheduler"
)

// Tests of launch-verdicts-and-agent-status.md, "Preparation at install": install and update run
// on the launch preparation's run, reserving nothing.

func startKindRun(t *testing.T, server *Server, kind, guildID string, agents ...protocol.AgentSpec) *launchPreparationRecord {
	t.Helper()
	record, created, err := server.startPreparationRun(preparationStart{
		kind: kind, blueprintID: "blueprint", userID: "user", orgID: "org", guildID: guildID,
		fingerprint: "fingerprint-" + guildID, spec: &protocol.GuildSpec{ID: guildID, Name: "Prepared", Agents: agents},
	})
	require.NoError(t, err)
	require.True(t, created)
	return record
}

func usedCPUs() int {
	total := 0
	for _, node := range scheduler.GlobalNodeRegistry.ListHealthy() {
		total += node.UsedCapacity.CPUs
	}
	return total
}

// An install run prepares every unit on the nodes the scheduler would place the agents on, holds
// no capacity while it runs, and reserves nothing when ready: no launch can consume it.
func TestInstallRun_ReservesNothing(t *testing.T) {
	release := make(chan struct{})
	server, stub := preparationFixture(t, func(_ string, request protocol.PrepareRuntimeRequest, _ int) []byte {
		if request.Kind == protocol.PrepareRuntimeAgentEnvironment {
			<-release
		}
		return prepared(request)
	}, "node-1", "node-2")
	before := usedCPUs()
	record := startKindRun(t, server, preparationKindInstall, "prep-install-a",
		protocol.AgentSpec{ID: "w", Name: "Worker", ClassName: workerClass, Resources: protocol.ResourceSpec{NumCPUs: ptr(2.0)}})
	assert.Equal(t, before, usedCPUs(), "an install run holds no capacity while it runs")
	close(release)
	snapshot := waitForPreparation(t, server, record)
	assert.Equal(t, "ready", snapshot.Status)
	assert.Equal(t, preparationKindInstall, snapshot.Kind)
	assert.Equal(t, before, usedCPUs())
	_, found := scheduler.GlobalPreparedPlacementMap.Find("prep-install-a", "w")
	assert.False(t, found, "nothing reserved")
	assert.NotEmpty(t, stub.commands(func(s sentPrepare) bool { return s.request.Kind == protocol.PrepareRuntimePython }))

	guildID := "prep-install-a"
	_, code := server.validateLaunchPreparation(record.response.ID, LaunchGuildFromBlueprintRequest{
		GuildID: &guildID, UserID: "user", OrgID: "org",
	}, "blueprint", snapshot.Fingerprint)
	assert.NotEmpty(t, code, "a launch can't consume an install run")
}

// A launch after an install asks the same nodes for the same environments, so each node finds them
// in its cache.
func TestInstallRun_ALaunchAfterItPreparesTheSameUnits(t *testing.T) {
	server, stub := preparationFixture(t, func(_ string, request protocol.PrepareRuntimeRequest, _ int) []byte {
		return prepared(request)
	}, "node-1")
	worker := protocol.AgentSpec{ID: "w", Name: "Worker", ClassName: workerClass}
	install := startKindRun(t, server, preparationKindInstall, "prep-install-b", worker)
	require.Equal(t, "ready", waitForPreparation(t, server, install).Status)
	launch := startPreparation(t, server, "chat-b", worker)
	require.Equal(t, "ready", waitForPreparation(t, server, launch).Status)

	units := func(guildID string) map[string]bool {
		out := map[string]bool{}
		for _, sent := range stub.commands(func(s sentPrepare) bool { return s.request.GuildID == guildID }) {
			out[sent.node+"/"+sent.request.Kind+"/"+sent.request.Unit] = true
		}
		return out
	}
	assert.Equal(t, units("prep-install-b"), units("chat-b"))
}

// Temporary causes are retried on an install run as on a launch's.
func TestInstallRun_RetriesATemporaryCause(t *testing.T) {
	server, _ := preparationFixture(t, func(_ string, request protocol.PrepareRuntimeRequest, n int) []byte {
		if request.Kind == protocol.PrepareRuntimeAgentEnvironment && n == 1 {
			return failedWith(request, protocol.PrepareFailure{
				Reason: "dependency_install_failed", Cause: "network", Message: "Installing packages: the index didn't answer",
			})
		}
		return prepared(request)
	}, "node-1")
	record := startKindRun(t, server, preparationKindInstall, "prep-install-c", protocol.AgentSpec{ID: "w", Name: "Worker", ClassName: workerClass})
	assert.Equal(t, "ready", waitForPreparation(t, server, record).Status)
}

// Cancelling an install run leaves a launch running at the same time alone.
func TestInstallRun_CancelLeavesALaunchAlone(t *testing.T) {
	release := make(chan struct{})
	server, _ := preparationFixture(t, func(_ string, request protocol.PrepareRuntimeRequest, _ int) []byte {
		if request.GuildID == "prep-install-d" && request.Kind == protocol.PrepareRuntimeAgentEnvironment {
			<-release
		}
		return prepared(request)
	}, "node-1")
	defer close(release)
	install := startKindRun(t, server, preparationKindInstall, "prep-install-d", protocol.AgentSpec{ID: "w", Name: "Worker", ClassName: workerClass})
	launch := startPreparation(t, server, "chat-d", protocol.AgentSpec{ID: "w", Name: "Worker", ClassName: workerClass})

	req := httptest.NewRequest(http.MethodDelete, "/catalog/launch-preparations/"+install.response.ID, nil)
	req.SetPathValue("preparation_id", install.response.ID)
	req.Header.Set(effectiveUserHeader, "someone-else")
	req.Header.Set(effectiveOrgHeader, "org")
	rec := httptest.NewRecorder()
	server.handleCancelLaunchPreparation()(rec, req)
	require.Equal(t, http.StatusNoContent, rec.Code, "any member of the organization may cancel it")
	assert.Equal(t, "canceled", server.launchPreparationSnapshot(install).Status)
	assert.Equal(t, "ready", waitForPreparation(t, server, launch).Status)
}

// An install's or an update's run is read by any member of its organization, and by nobody else; a
// launch's only by the user who made it.
func TestPreparationRuns_WhoMayRead(t *testing.T) {
	server, _ := preparationFixture(t, func(_ string, request protocol.PrepareRuntimeRequest, _ int) []byte {
		return prepared(request)
	}, "node-1")
	install := startKindRun(t, server, preparationKindInstall, "prep-install-e", protocol.AgentSpec{ID: "w", Name: "Worker", ClassName: workerClass})
	launch := startPreparation(t, server, "chat-e", protocol.AgentSpec{ID: "w", Name: "Worker", ClassName: workerClass})
	get := func(id, user, org string) int {
		req := httptest.NewRequest(http.MethodGet, "/catalog/launch-preparations/"+id, nil)
		req.SetPathValue("preparation_id", id)
		req.Header.Set(effectiveUserHeader, user)
		req.Header.Set(effectiveOrgHeader, org)
		rec := httptest.NewRecorder()
		server.handleGetLaunchPreparation()(rec, req)
		return rec.Code
	}
	assert.Equal(t, http.StatusOK, get(install.response.ID, "another-member", "org"))
	assert.Equal(t, http.StatusForbidden, get(install.response.ID, "user", "other-org"))
	assert.Equal(t, http.StatusOK, get(launch.response.ID, "user", "org"))
	assert.Equal(t, http.StatusForbidden, get(launch.response.ID, "another-member", "org"))
}

// A failed unit's lines come from the file its node wrote to the log store, when there is one.
func TestPreparationRun_UnitLinesComeFromTheLogStore(t *testing.T) {
	bucket := memblob.OpenBucket(nil)
	t.Cleanup(func() { _ = bucket.Close() })
	logs := logstore.New(bucket, "mem://logs")
	server, _ := preparationFixture(t, func(node string, request protocol.PrepareRuntimeRequest, _ int) []byte {
		if request.Kind != protocol.PrepareRuntimeAgentEnvironment {
			return prepared(request)
		}
		key, err := logstore.PreparationKey(request.PreparationID, node, request.Unit)
		if err == nil {
			_ = logs.WriteText(context.Background(), key, []string{"the whole output", "Failed (dependency_unresolvable): " + unresolvable.Message})
		}
		return failedWith(request, unresolvable)
	}, "node-1")
	server.logStore = logs
	record := startKindRun(t, server, preparationKindInstall, "prep-install-f", protocol.AgentSpec{ID: "w", Name: "Worker", ClassName: workerClass})
	snapshot := waitForPreparation(t, server, record)
	require.Equal(t, "failed", snapshot.Status)
	require.NotNil(t, snapshot.Error)
	require.NotEmpty(t, snapshot.Error.Units)
	assert.Equal(t, "the whole output", snapshot.Error.Units[0].Lines[0])
}

// installRouteEnv is an installed app on a server that prepares on scripted nodes.
func installRouteEnv(t *testing.T, answer func(string, protocol.PrepareRuntimeRequest, int) []byte) (*upgradeTestEnv, *scriptedPreparations) {
	t.Helper()
	_, stub := preparationFixture(t, answer, "node-1")
	env := newUpgradeTestEnv(t)
	// The host registry has the guild manager every run prepares.
	require.NoError(t, os.WriteFile(os.Getenv("FORGE_AGENT_REGISTRY"), []byte("entries:\n"+
		"  - id: manager\n    class_name: "+guild.GuildManagerClassName+"\n    runtime: uvx\n    package: rusticai-forge\n"), 0o600))
	env.srv.WithLaunchPreparationControl(stub)
	cache := env.srv.preparationStore()
	cache.retryWaits = []time.Duration{time.Millisecond}
	t.Cleanup(cache.runs.Wait)
	return env, stub
}

func postAppPreparation(t *testing.T, env *upgradeTestEnv, path string, body interface{}, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	data, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	env.mux.ServeHTTP(rec, req)
	return rec
}

func TestCreateAppPreparation_Route(t *testing.T) {
	env, stub := installRouteEnv(t, func(_ string, request protocol.PrepareRuntimeRequest, _ int) []byte {
		return prepared(request)
	})
	env.install(t, buildUpgradeTestApp(t, "0.1.0", []string{"Assistant"}, "helper-1", ""))
	identity := map[string]string{"user_id": "user-1", "organization_id": "org-1"}
	path := "/catalog/apps/" + upgradeTestApp + "/0.1.0/preparations"

	rec := postAppPreparation(t, env, path, identity, nil)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	first := decodeJSON[LaunchPreparationResponse](t, rec)
	assert.Equal(t, preparationKindInstall, first.Kind)
	assert.NotEmpty(t, first.ID)

	rec = postAppPreparation(t, env, path, identity, nil)
	require.Equal(t, http.StatusOK, rec.Code, "the same app, version and configuration find the same run")
	assert.Equal(t, first.ID, decodeJSON[LaunchPreparationResponse](t, rec).ID)

	var sent []sentPrepare
	require.Eventually(t, func() bool {
		sent = stub.commands(func(s sentPrepare) bool { return s.request.PreparationID == first.ID })
		return len(sent) > 0
	}, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, "org-1", sent[0].request.OrganizationID)
	assert.True(t, strings.HasPrefix(sent[0].request.GuildID, "prep-install-"), "a synthetic guild")
	_, err := env.db.GetGuild(sent[0].request.GuildID)
	assert.Error(t, err, "the synthetic guild is never created")

	rec = postAppPreparation(t, env, "/catalog/apps/"+upgradeTestApp+"/9.9.9/preparations", identity, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code, "not installed")

	// The caller's headers decide the organization: a body naming another one is refused, and
	// the caller's own organization hasn't installed it.
	rec = postAppPreparation(t, env, path, identity, map[string]string{effectiveUserHeader: "user-2", effectiveOrgHeader: "org-2"})
	assert.Equal(t, http.StatusForbidden, rec.Code, "the body names another user and organization")
	rec = postAppPreparation(t, env, path, map[string]string{}, map[string]string{effectiveUserHeader: "user-2", effectiveOrgHeader: "org-2"})
	assert.Equal(t, http.StatusNotFound, rec.Code, "not installed for the caller's organization")
}

func TestCreateAppPreparation_NothingToPrepareWithoutDefaults(t *testing.T) {
	env, stub := installRouteEnv(t, func(_ string, request protocol.PrepareRuntimeRequest, _ int) []byte {
		return prepared(request)
	})
	env.install(t, buildUpgradeTestAppWith(t, "0.1.0", []string{"Assistant"}, "helper-1", "", "", func(spec map[string]interface{}) {
		// A setting the launch must give: it has no default.
		spec["configuration_schema"] = map[string]interface{}{
			"type": "object", "required": []interface{}{"topic"},
			"properties": map[string]interface{}{"topic": map[string]interface{}{"type": "string", "title": "Topic"}},
		}
		spec["configuration"] = map[string]interface{}{}
	}))
	rec := postAppPreparation(t, env, "/catalog/apps/"+upgradeTestApp+"/0.1.0/preparations",
		map[string]string{"user_id": "user-1", "organization_id": "org-1"}, nil)
	assert.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	assert.Empty(t, stub.commands(func(sentPrepare) bool { return true }))
}

// An update prepares the new version on the launch preparation's run: its id is on the update, and
// a final failure fails the update with the chat kept on its version.
func TestGuildUpgrade_PreparesOnAnUpdateRun(t *testing.T) {
	env, stub := installRouteEnv(t, func(_ string, request protocol.PrepareRuntimeRequest, _ int) []byte {
		if request.Kind == protocol.PrepareRuntimeAgentEnvironment && strings.HasPrefix(request.GuildID, "prep-update-") {
			return failedWith(request, unresolvable)
		}
		return prepared(request)
	})
	shortUpgradeTimings(env)
	v1 := env.install(t, buildUpgradeTestApp(t, "0.1.0", []string{"Assistant"}, "helper-1", ""))
	env.launch(t, v1, "upgrade-guild")
	env.install(t, buildUpgradeTestApp(t, "0.2.0", []string{"Assistant"}, "helper-2", ""))
	id := env.start(t, "upgrade-guild", env.plan(t, "upgrade-guild"), "restart_now")

	upgrade := env.waitStatus(t, id, store.UpgradeFailed)
	assert.Contains(t, upgrade.Problem, unresolvable.Message)
	require.NotEmpty(t, upgrade.PreparationID)
	sent := stub.commands(func(s sentPrepare) bool { return s.request.PreparationID == upgrade.PreparationID })
	require.NotEmpty(t, sent)
	assert.Equal(t, "org-1", sent[0].request.OrganizationID)

	rec := env.call(t, http.MethodGet, "/api/guilds/upgrade-guild/upgrades/"+id, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, upgrade.PreparationID, decodeJSON[AppGuildUpgradeResponse](t, rec).PreparationID)

	model, err := env.db.GetGuild("upgrade-guild")
	require.NoError(t, err)
	record := readGuildAppRecord(model.Properties)
	require.NotNil(t, record)
	assert.Equal(t, "0.1.0", record.Version, "the chat stays on its version")
}

// statusWatchingStore records how updates' statuses change, and can make a chat look gone.
type statusWatchingStore struct {
	store.Store
	mu       sync.Mutex
	statuses []string
	saved    []string
	gone     atomic.Bool
}

func (s *statusWatchingStore) SetAppGuildUpgradeStatus(id string, from []string, status, step, problem string) error {
	s.mu.Lock()
	s.statuses = append(s.statuses, id+":"+status)
	s.mu.Unlock()
	return s.Store.SetAppGuildUpgradeStatus(id, from, status, step, problem)
}

func (s *statusWatchingStore) FailAppGuildUpgradePreparation(id string, from []string, problem string, preparation store.RawJSON) error {
	s.mu.Lock()
	s.saved = append(s.saved, id)
	s.mu.Unlock()
	return s.Store.FailAppGuildUpgradePreparation(id, from, problem, preparation)
}

func (s *statusWatchingStore) GetGuild(id string) (*store.GuildModel, error) {
	if s.gone.Load() {
		return nil, store.ErrNotFound
	}
	return s.Store.GetGuild(id)
}

func (s *statusWatchingStore) calls() (statuses, saved []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.statuses...), append([]string(nil), s.saved...)
}

// upgradeRunEnv is a chat on 0.1.0 with 0.2.0 installed, on a server whose update runs answer
// with answer, and whose store is watched.
func upgradeRunEnv(t *testing.T, answer func(protocol.PrepareRuntimeRequest) []byte) (*upgradeTestEnv, *statusWatchingStore) {
	t.Helper()
	env, _ := installRouteEnv(t, func(_ string, request protocol.PrepareRuntimeRequest, _ int) []byte {
		if request.Kind == protocol.PrepareRuntimeAgentEnvironment && strings.HasPrefix(request.GuildID, "prep-update-") {
			return answer(request)
		}
		return prepared(request)
	})
	shortUpgradeTimings(env)
	watched := &statusWatchingStore{Store: env.db}
	env.srv.store = watched
	v1 := env.install(t, buildUpgradeTestApp(t, "0.1.0", []string{"Assistant"}, "helper-1", ""))
	env.launch(t, v1, "upgrade-guild")
	env.install(t, buildUpgradeTestApp(t, "0.2.0", []string{"Assistant"}, "helper-2", ""))
	return env, watched
}

// requireNoSavedPreparation checks that an update carries no saved preparation, on its row and on
// the single update.
func requireNoSavedPreparation(t *testing.T, env *upgradeTestEnv, id string) {
	t.Helper()
	upgrade, err := env.db.GetAppGuildUpgrade(id)
	require.NoError(t, err)
	assert.Contains(t, []string{"", "null"}, string(upgrade.Preparation))
	rec := env.call(t, http.MethodGet, "/api/guilds/"+upgrade.GuildID+"/upgrades/"+id, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), `"preparation"`)
}

// A run that fails with units leaves its final snapshot on the update, written in the same update
// as the change to failed. The chat's last_upgrade and the list carry it without the units' lines;
// the single update with them.
func TestGuildUpgrade_KeepsAFailedPreparation(t *testing.T) {
	env, watched := upgradeRunEnv(t, func(request protocol.PrepareRuntimeRequest) []byte {
		return failedWith(request, unresolvable)
	})
	id := env.start(t, "upgrade-guild", env.plan(t, "upgrade-guild"), "restart_now")
	upgrade := env.waitStatus(t, id, store.UpgradeFailed)

	statuses, saved := watched.calls()
	assert.Equal(t, []string{id}, saved, "the snapshot is saved once")
	assert.NotContains(t, statuses, id+":"+store.UpgradeFailed, "failed is never written without the snapshot")
	require.NotEmpty(t, upgrade.Preparation)
	var stored LaunchPreparationResponse
	require.NoError(t, json.Unmarshal(upgrade.Preparation, &stored))
	assert.Equal(t, upgrade.PreparationID, stored.ID)
	assert.Equal(t, preparationKindUpdate, stored.Kind)
	assert.Equal(t, "failed", stored.Status)

	// The single update: units with their lines.
	rec := env.call(t, http.MethodGet, "/api/guilds/upgrade-guild/upgrades/"+id, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	single := decodeJSON[AppGuildUpgradeResponse](t, rec)
	require.NotNil(t, single.Preparation)
	assert.Equal(t, "failed", single.Preparation.Status)
	require.NotNil(t, single.Preparation.Error)
	require.NotEmpty(t, single.Preparation.Error.Units)
	unit := single.Preparation.Error.Units[0]
	assert.Equal(t, "dependency_unresolvable", unit.Cause)
	assert.True(t, unit.Terminal)
	assert.Equal(t, unresolvable.Message, unit.Message)
	assert.NotEmpty(t, unit.Agents)
	assert.NotEmpty(t, unit.NodeID, "node ids are stored as they are")
	assert.Equal(t, unresolvable.Lines, unit.Lines)

	withoutLines := func(preparation *LaunchPreparationResponse) {
		t.Helper()
		require.NotNil(t, preparation)
		assert.Equal(t, "failed", preparation.Status)
		require.NotNil(t, preparation.Error)
		require.Len(t, preparation.Error.Units, len(single.Preparation.Error.Units))
		for _, unit := range preparation.Error.Units {
			assert.Empty(t, unit.Lines)
			assert.Equal(t, "dependency_unresolvable", unit.Cause)
			assert.NotEmpty(t, unit.Agents)
			assert.NotEmpty(t, unit.Message)
		}
	}
	// The list: every row without lines.
	rec = env.call(t, http.MethodGet, "/api/guilds/upgrade-guild/upgrades", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), `"lines"`)
	list := decodeJSON[[]AppGuildUpgradeResponse](t, rec)
	require.Len(t, list, 1)
	withoutLines(list[0].Preparation)

	// The chat's app: last_upgrade without lines.
	rec = env.call(t, http.MethodGet, "/api/guilds/upgrade-guild/app", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), `"lines"`)
	app := decodeJSON[GuildAppResponse](t, rec)
	require.NotNil(t, app.LastUpgrade)
	assert.Equal(t, id, app.LastUpgrade.ID)
	withoutLines(app.LastUpgrade.Preparation)
}

// A cancelled update saves nothing, even when its run fails afterwards.
func TestGuildUpgrade_CancelSavesNoPreparation(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	env, watched := upgradeRunEnv(t, func(request protocol.PrepareRuntimeRequest) []byte {
		<-release
		return failedWith(request, unresolvable)
	})
	// Registered after the env's, so it runs first: the env's cleanup waits for the run.
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	id := env.start(t, "upgrade-guild", env.plan(t, "upgrade-guild"), "restart_now")
	require.Eventually(t, func() bool {
		upgrade, err := env.db.GetAppGuildUpgrade(id)
		return err == nil && upgrade.PreparationID != ""
	}, 5*time.Second, 5*time.Millisecond)
	rec := env.call(t, http.MethodDelete, "/api/guilds/upgrade-guild/upgrades/"+id, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	releaseOnce.Do(func() { close(release) })
	env.waitStatus(t, id, store.UpgradeCancelled)
	env.srv.preparationStore().runs.Wait()

	_, saved := watched.calls()
	assert.Empty(t, saved)
	requireNoSavedPreparation(t, env, id)
	assert.Equal(t, store.UpgradeCancelled, env.waitStatus(t, id, store.UpgradeCancelled).Status, "the run's failure doesn't fail it")
}

// "The chat is gone" after a good run fails the update with nothing saved.
func TestGuildUpgrade_ChatGoneSavesNoPreparation(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	env, watched := upgradeRunEnv(t, func(request protocol.PrepareRuntimeRequest) []byte {
		<-release
		return prepared(request)
	})
	// Registered after the env's, so it runs first: the env's cleanup waits for the run.
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	id := env.start(t, "upgrade-guild", env.plan(t, "upgrade-guild"), "restart_now")
	require.Eventually(t, func() bool {
		upgrade, err := env.db.GetAppGuildUpgrade(id)
		return err == nil && upgrade.PreparationID != ""
	}, 5*time.Second, 5*time.Millisecond)
	watched.gone.Store(true)
	releaseOnce.Do(func() { close(release) })
	upgrade := env.waitStatus(t, id, store.UpgradeFailed)
	watched.gone.Store(false)

	assert.Equal(t, "the chat is gone", upgrade.Problem)
	_, saved := watched.calls()
	assert.Empty(t, saved)
	requireNoSavedPreparation(t, env, id)
}

// Recovery fails an update whose preparing server stopped, with nothing saved: the run was in
// that server's memory.
func TestGuildUpgrade_RecoverySavesNoPreparation(t *testing.T) {
	env, watched := upgradeRunEnv(t, func(request protocol.PrepareRuntimeRequest) []byte {
		return prepared(request)
	})
	upgrade := &store.AppGuildUpgrade{ID: "abandoned-prep", GuildID: "upgrade-guild", AppID: upgradeTestApp, FromVersion: "0.1.0",
		ToVersion: "0.2.0", Status: store.UpgradePreparing, Apply: upgradeApplyRestartNow, PreparationID: "prep_gone", CreatedBy: "user-1"}
	require.NoError(t, env.db.CreateAppGuildUpgrade(upgrade))
	require.NoError(t, env.db.ClaimAppGuildUpgrade(upgrade.ID, "dead-server", time.Now().Add(-time.Second)))

	env.srv.recoverAppUpgrades(context.Background())
	failed := env.waitStatus(t, upgrade.ID, store.UpgradeFailed)
	assert.Equal(t, "the server preparing the update stopped", failed.Problem)
	_, saved := watched.calls()
	assert.Empty(t, saved)
	requireNoSavedPreparation(t, env, upgrade.ID)

	rec := env.call(t, http.MethodGet, "/api/guilds/upgrade-guild/app", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	app := decodeJSON[GuildAppResponse](t, rec)
	require.NotNil(t, app.LastUpgrade)
	assert.Nil(t, app.LastUpgrade.Preparation)
}

// preparationOutcome returns a snapshot only for a run that failed with units.
func TestPreparationOutcome_SnapshotOnlyForAFailureWithUnits(t *testing.T) {
	server := &Server{}
	unit := PreparationUnitFailure{Kind: protocol.PrepareRuntimeAgentEnvironment, NodeID: "node-1", Cause: "dependency_unresolvable",
		Terminal: true, Message: "broken", Lines: []string{"uv said no"}, Agents: []PreparationUnitAgent{{AgentID: "a", AgentName: "A"}}}
	cases := []struct {
		name   string
		record *launchPreparationRecord
		saved  bool
	}{
		{"failed with units", &launchPreparationRecord{response: LaunchPreparationResponse{ID: "p1", Status: "failed"}, failures: []PreparationUnitFailure{unit}}, true},
		{"failed with no units", &launchPreparationRecord{response: LaunchPreparationResponse{ID: "p2", Status: "failed",
			Error: &LaunchPreparationError{Code: "dependency_prepare_failed", Message: "setup failed"}}}, false},
		{"expired with units", &launchPreparationRecord{response: LaunchPreparationResponse{ID: "p3", Status: "failed",
			Error: &LaunchPreparationError{Code: "preparation_expired", Message: "expired"}}, failures: []PreparationUnitFailure{unit}}, false},
		{"canceled", &launchPreparationRecord{response: LaunchPreparationResponse{ID: "p4", Status: "canceled",
			Error: &LaunchPreparationError{Code: "preparation_canceled", Message: "canceled"}}, failures: []PreparationUnitFailure{unit}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			saved, err := server.preparationOutcome(tc.record)
			require.Error(t, err)
			if !tc.saved {
				assert.Nil(t, saved)
				return
			}
			require.NotNil(t, saved)
			assert.Equal(t, "broken", err.Error())
			require.NotNil(t, saved.Error)
			require.Len(t, saved.Error.Units, 1)
			assert.Equal(t, []string{"uv said no"}, saved.Error.Units[0].Lines)
		})
	}
	saved, err := server.preparationOutcome(&launchPreparationRecord{response: LaunchPreparationResponse{Status: "ready"}})
	assert.NoError(t, err)
	assert.Nil(t, saved)
}
