package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/dependencies/deptest"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/supervisor"
	"github.com/stretchr/testify/require"
)

const upgradeTestApp = "com.example.helper"

// upgradeTestPusher stands in for the control plane: a guild manager spawn
// marks the manager and the guild's agents running, as a manager would, and
// a stop removes the agent's status.
type upgradeTestPusher struct {
	mu      sync.Mutex
	db      store.Store
	status  supervisor.AgentStatusStore
	spawns  int
	stops   int
	failing map[string]bool // agent names that fail to start
	// crashing are agent names that start, then crash and are restarted.
	crashing map[string]bool
	// launchIDs gives the statuses launch ids: the manager's from its spawn request, each
	// agent's a new one, as the manager mints them.
	launchIDs bool
	// beforeSpawn runs on a manager spawn before any status is written.
	beforeSpawn func(req protocol.SpawnRequest)
	// startDelay delays the new statuses, so what was there before is seen first.
	startDelay time.Duration
}

func (p *upgradeTestPusher) Push(ctx context.Context, _ string, payload []byte) error {
	var wrapper struct {
		Command string          `json:"command"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(payload, &wrapper); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch wrapper.Command {
	case "stop":
		var req protocol.StopRequest
		if err := json.Unmarshal(wrapper.Payload, &req); err != nil {
			return err
		}
		p.stops++
		return testDeleteStatus(ctx, p.status, req.GuildID, req.AgentID)
	case "spawn":
		var req protocol.SpawnRequest
		if err := json.Unmarshal(wrapper.Payload, &req); err != nil {
			return err
		}
		p.spawns++
		if p.beforeSpawn != nil {
			p.beforeSpawn(req)
		}
		if p.startDelay > 0 {
			delay := p.startDelay
			time.AfterFunc(delay, func() {
				p.mu.Lock()
				defer p.mu.Unlock()
				_ = p.startGuild(context.Background(), req)
			})
			return nil
		}
		return p.startGuild(ctx, req)
	}
	return nil
}

// startGuild writes the statuses a started manager and its agents would.
func (p *upgradeTestPusher) startGuild(ctx context.Context, req protocol.SpawnRequest) error {
	running := &supervisor.AgentStatusJSON{State: "running", Timestamp: time.Now()}
	if p.launchIDs {
		running.LaunchID = req.LaunchID
	}
	if err := testWriteStatus(ctx, p.status, req.GuildID, req.GuildID+"#manager_agent", running, time.Hour); err != nil {
		return err
	}
	model, err := p.db.GetGuild(req.GuildID)
	if err != nil {
		return nil
	}
	for _, agent := range model.Agents {
		if agent.Status == store.AgentStatusDeleted {
			continue
		}
		state := &supervisor.AgentStatusJSON{State: "running", Timestamp: time.Now()}
		if p.failing[agent.Name] {
			state = &supervisor.AgentStatusJSON{State: "failed", Timestamp: time.Now()}
		}
		if p.launchIDs {
			state.LaunchID = launchevents.NewLaunchID()
		}
		if err := testWriteStatus(ctx, p.status, req.GuildID, agent.ID, state, time.Hour); err != nil {
			return err
		}
		if p.crashing[agent.Name] {
			guildID, agentID := req.GuildID, agent.ID
			time.AfterFunc(50*time.Millisecond, func() {
				restarting := &supervisor.AgentStatusJSON{State: "restarting", Timestamp: time.Now()}
				_ = testWriteStatus(context.Background(), p.status, guildID, agentID, restarting, time.Hour)
			})
		}
	}
	return nil
}

func (p *upgradeTestPusher) counts() (int, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.spawns, p.stops
}

type upgradeTestEnv struct {
	*appTestEnv
	srv    *Server
	status supervisor.AgentStatusStore
	pusher *upgradeTestPusher
}

func newUpgradeTestEnv(t *testing.T) *upgradeTestEnv {
	t.Helper()
	env := newAppTestEnv(t, emptyHostRegistry)
	t.Setenv("FORGE_IDENTITY_MODE", "local")
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	status := supervisor.NewRedisAgentStatusStore(rdb)
	pusher := &upgradeTestPusher{db: env.db, status: status, failing: map[string]bool{}, crashing: map[string]bool{}}
	env.mux = http.NewServeMux()
	srv := RegisterCatalogRoutesWithRuntime(env.mux, env.db, pusher)
	srv.statusStore = status
	env.mux.HandleFunc("GET /api/guilds/{id}/app", srv.HandleGetGuildApp)
	env.mux.HandleFunc("POST /api/guilds/{id}/upgrade/plan", srv.HandlePlanGuildUpgrade)
	env.mux.HandleFunc("POST /api/guilds/{id}/upgrade", srv.HandleStartGuildUpgrade)
	env.mux.HandleFunc("GET /api/guilds/{id}/upgrades", srv.HandleListGuildUpgrades)
	env.mux.HandleFunc("GET /api/guilds/{id}/upgrades/{upgrade_id}", srv.HandleGetGuildUpgrade)
	env.mux.HandleFunc("DELETE /api/guilds/{id}/upgrades/{upgrade_id}", srv.HandleCancelGuildUpgrade)
	env.mux.HandleFunc("POST /api/guilds/{id}/upgrades/{upgrade_id}/apply", srv.HandleApplyGuildUpgrade)
	env.mux.HandleFunc("POST /api/guilds/{id}/relaunch", srv.HandleRelaunchGuild)
	env.mux.HandleFunc("DELETE /api/guilds/{id}", srv.HandleDeleteGuild)
	return &upgradeTestEnv{appTestEnv: env, srv: srv, status: status, pusher: pusher}
}

// buildUpgradeTestApp builds a version of a test app whose blueprint has
// the named agents (without ids, so launch gives them stable ids) and a
// route to the first.
func buildUpgradeTestApp(t *testing.T, version string, agents []string, pkg, notes string) *app.Package {
	t.Helper()
	return buildUpgradeTestAppNeeding(t, version, agents, pkg, notes, "")
}

// buildUpgradeTestAppNeeding is buildUpgradeTestApp whose agent class has
// needs, a registry "needs:" list in flow style.
func buildUpgradeTestAppNeeding(t *testing.T, version string, agents []string, pkg, notes, needs string) *app.Package {
	t.Helper()
	return buildUpgradeTestAppWith(t, version, agents, pkg, notes, needs, nil)
}

// buildUpgradeTestAppWith is buildUpgradeTestAppNeeding whose blueprint spec edit changes.
func buildUpgradeTestAppWith(t *testing.T, version string, agents []string, pkg, notes, needs string, edit func(spec map[string]interface{})) *app.Package {
	t.Helper()
	specAgents := []interface{}{}
	for _, name := range agents {
		specAgents = append(specAgents, map[string]interface{}{
			"name": name, "description": name + " agent", "class_name": testAppAgentClass,
		})
	}
	spec := map[string]interface{}{
		"name": "Helper", "description": "Helps",
		"agents": specAgents,
		"routes": map[string]interface{}{"steps": []interface{}{
			map[string]interface{}{"agent": map[string]interface{}{"name": agents[0]}, "destination": map[string]interface{}{"topics": "out"}},
		}},
	}
	if edit != nil {
		edit(spec)
	}
	manifest := app.Manifest{
		Schema: app.SchemaVersion, ID: upgradeTestApp, Version: version, Publisher: "Example",
		Listing:   app.Listing{Name: "Helper", Tagline: "Helps", Category: "Testing", ReleaseNotes: notes},
		Blueprint: app.BlueprintSection{Exposure: "private"},
	}
	blueprint := app.BlueprintDoc{Name: "Helper", Description: "Helps", Version: version, Exposure: "private", Spec: spec}
	extra := map[string][]byte{
		app.RegistryFile: []byte("entries:\n  - id: EchoAgent\n    class_name: " + testAppAgentClass +
			"\n    runtime: uvx\n    package: " + pkg + "\n    network:\n      - api.example.com\n" + needsLine(needs)),
		app.AgentsFile: []byte(`{"` + testAppAgentClass + `": {"qualified_class_name": "` + testAppAgentClass +
			`", "agent_name": "Agent ` + version + `", "agent_props_schema": {"type": "object"}, "message_handlers": {}, "agent_dependencies": []}}`),
	}
	pack, err := app.NewPackage(manifest, blueprint, extra)
	require.NoError(t, err)
	return pack
}

func needsLine(needs string) string {
	if needs == "" {
		return ""
	}
	return "    needs: " + needs + "\n"
}

func (env *upgradeTestEnv) install(t *testing.T, pkg *app.Package) string {
	t.Helper()
	// Each version here asks for a new package; the tests are about what an
	// upgrade does once its access is approved.
	rr := env.upload(t, "/catalog/apps", pkg, approvedInstallFields)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	return decodeJSON[AppInstallResult](t, rr).BlueprintID
}

// launch launches a guild from a blueprint the way the launch handler does,
// without the preflight and preparation steps.
func (env *upgradeTestEnv) launch(t *testing.T, blueprintID, guildID string) *store.GuildModel {
	t.Helper()
	blueprint, err := env.db.GetBlueprint(blueprintID)
	require.NoError(t, err)
	launch, err := materializeBlueprintLaunch(env.db, blueprint, LaunchGuildFromBlueprintRequest{
		GuildID: &guildID, GuildName: "Chat " + guildID, UserID: "user-1", OrgID: "org-1",
	})
	require.NoError(t, err)
	model, err := guild.BootstrapWithDependencyProfiles(context.Background(), env.db, env.pusher, nil, launch.Spec, "org-1", "user-1", launch.DependencyProfiles)
	require.NoError(t, err)
	require.NoError(t, env.db.AddGuildToBlueprint(blueprintID, model.ID))
	stored, err := env.db.GetGuild(model.ID)
	require.NoError(t, err)
	return stored
}

func (env *upgradeTestEnv) call(t *testing.T, method, path string, body interface{}) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		data, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(data)
	} else {
		reader = bytes.NewReader(nil)
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	if !strings.Contains(path, "user_id=") {
		path += sep + "user_id=user-1&org_id=org-1"
	}
	req := httptest.NewRequest(method, path, reader)
	rr := httptest.NewRecorder()
	env.mux.ServeHTTP(rr, req)
	return rr
}

func (env *upgradeTestEnv) plan(t *testing.T, guildID string) UpgradePlanResponse {
	t.Helper()
	rr := env.call(t, http.MethodPost, "/api/guilds/"+guildID+"/upgrade/plan", map[string]string{})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	return decodeJSON[UpgradePlanResponse](t, rr)
}

func (env *upgradeTestEnv) start(t *testing.T, guildID string, plan UpgradePlanResponse, apply string) string {
	t.Helper()
	rr := env.call(t, http.MethodPost, "/api/guilds/"+guildID+"/upgrade", StartUpgradeRequest{PlanID: plan.PlanID, Fingerprint: plan.Fingerprint, Apply: apply})
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	return decodeJSON[map[string]string](t, rr)["upgrade_id"]
}

func (env *upgradeTestEnv) waitStatus(t *testing.T, id string, want ...string) *store.AppGuildUpgrade {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		upgrade, err := env.db.GetAppGuildUpgrade(id)
		require.NoError(t, err)
		for _, status := range want {
			if upgrade.Status == status {
				return upgrade
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("update %s is %s (%s), want %v", id, upgrade.Status, upgrade.Problem, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (env *upgradeTestEnv) clearStatuses(t *testing.T, guildID string) {
	t.Helper()
	model, err := env.db.GetGuild(guildID)
	require.NoError(t, err)
	for _, id := range guildWorkloadIDs(model) {
		require.NoError(t, testDeleteStatus(context.Background(), env.status, guildID, id))
	}
}

func liveAgents(model *store.GuildModel) map[string]store.AgentModel {
	agents := map[string]store.AgentModel{}
	for _, agent := range model.Agents {
		if agent.Status != store.AgentStatusDeleted {
			agents[agent.Name] = agent
		}
	}
	return agents
}

func shortUpgradeTimings(env *upgradeTestEnv) {
	env.srv.upgradeTimings = &upgradeTimings{Lease: 5 * time.Second, Renew: time.Second, StartTimeout: 2 * time.Second, Settle: 300 * time.Millisecond, RecoveryEvery: time.Minute}
}

func TestAppLaunchPinsGuildToItsVersion(t *testing.T) {
	env := newUpgradeTestEnv(t)
	v1 := env.install(t, buildUpgradeTestApp(t, "0.1.0", []string{"Assistant"}, "helper-1", ""))
	model := env.launch(t, v1, "pinned-guild")

	record := readGuildAppRecord(model.Properties)
	require.NotNil(t, record)
	require.Equal(t, "0.1.0", record.Version)
	assistant := liveAgents(model)["Assistant"]
	require.Equal(t, assistant.ID, record.Agents["Assistant"])
	require.Len(t, record.Routes, 1)
	require.Equal(t, model.Routes[0].ID, record.Routes[0])
	require.Equal(t, &protocol.AppRef{ID: upgradeTestApp, Version: "0.1.0"}, store.ToAgentSpec(&assistant).ForgeApp)

	// Installing 0.2.0 leaves the chat on 0.1.0's definition.
	v2 := env.install(t, buildUpgradeTestApp(t, "0.2.0", []string{"Assistant"}, "helper-2", "Better answers"))
	reg, err := registry.Load("", nil)
	require.NoError(t, err)
	entry, err := reg.LookupAgent(store.ToAgentSpec(&assistant))
	require.NoError(t, err)
	require.Equal(t, "helper-1", entry.Package)

	// New chats use 0.2.0: 0.1.0's blueprint leaves listings and can't launch.
	listed := decodeJSON[[]BlueprintInfoResponse](t, env.call(t, http.MethodGet, "/catalog/blueprints", nil))
	ids := []string{}
	for _, bp := range listed {
		ids = append(ids, bp.ID)
	}
	require.Contains(t, ids, v2)
	require.NotContains(t, ids, v1)
	rr := env.call(t, http.MethodPost, "/catalog/blueprints/"+v1+"/guilds", LaunchGuildFromBlueprintRequest{
		GuildName: "x", UserID: "user-1", OrgID: "org-1", PreflightID: "p", Fingerprint: "f", PreparationID: "q",
	})
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	require.Equal(t, v2, decodeJSON[map[string]string](t, rr)["latest_blueprint_id"])
	// Fetching it by id still works.
	require.Equal(t, http.StatusOK, env.call(t, http.MethodGet, "/catalog/blueprints/"+v1, nil).Code)

	info := decodeJSON[GuildAppResponse](t, env.call(t, http.MethodGet, "/api/guilds/pinned-guild/app", nil))
	require.Equal(t, "0.1.0", info.Version)
	require.Equal(t, "0.2.0", info.LatestVersion)
	require.Equal(t, v2, info.LatestBlueprintID)
	require.True(t, info.UpdateAvailable && info.Updatable && info.CanUpdate)
	require.Equal(t, "Better answers", info.ReleaseNotes)
	require.Nil(t, info.Pending)

	// can_update is guild.update from the permissions table: in local identity
	// mode every request is the local user's, who holds it for every chat.
	// A participant's can_update is in permissions_test.go.

	// Each version keeps its own catalog entry.
	for version, name := range map[string]string{"0.1.0": "Agent 0.1.0", "0.2.0": "Agent 0.2.0"} {
		require.Equal(t, name, appAgentName(t, env.db, version))
	}
}

func TestGuildAppRecordBackfill(t *testing.T) {
	env := newUpgradeTestEnv(t)
	v1 := env.install(t, buildUpgradeTestApp(t, "0.1.0", []string{"Assistant", "Critic"}, "helper-1", ""))
	model := env.launch(t, v1, "old-guild")
	// A guild launched before the record existed.
	properties := store.JSONB{}
	for key, value := range model.Properties {
		if key != guild.AppRecordKey {
			properties[key] = value
		}
	}
	require.NoError(t, env.db.UpdateGuildProperties(model.ID, properties))
	for _, agent := range model.Agents {
		agent.Guild = nil
		agent.ForgeApp = nil
		require.NoError(t, env.db.UpdateAgent(&agent))
	}

	info := decodeJSON[GuildAppResponse](t, env.call(t, http.MethodGet, "/api/guilds/old-guild/app", nil))
	require.True(t, info.Updatable, info.Reason)
	stored, err := env.db.GetGuild(model.ID)
	require.NoError(t, err)
	record := readGuildAppRecord(stored.Properties)
	require.NotNil(t, record)
	require.Len(t, record.Agents, 2)
	require.Len(t, record.Routes, 1)
	for _, agent := range stored.Agents {
		require.NotNil(t, store.ToAgentSpec(&agent).ForgeApp, agent.Name)
	}
	require.Equal(t, &protocol.AppRef{ID: upgradeTestApp, Version: "0.1.0"}, guild.AppRefForAgent(stored.Properties, record.Agents["Critic"]))
}

func TestGuildUpgradeOfStoppedChatSwitchesAtOnce(t *testing.T) {
	env := newUpgradeTestEnv(t)
	shortUpgradeTimings(env)
	v1 := env.install(t, buildUpgradeTestApp(t, "0.1.0", []string{"Assistant", "Critic"}, "helper-1", ""))
	model := env.launch(t, v1, "stopped-guild")
	before := liveAgents(model)
	env.clearStatuses(t, model.ID)
	require.NoError(t, env.db.UpdateGuildStatus(model.ID, store.GuildStatusStopped))
	v2 := env.install(t, buildUpgradeTestApp(t, "0.2.0", []string{"Assistant", "Researcher"}, "helper-2", "New researcher"))

	plan := env.plan(t, model.ID)
	require.False(t, plan.Running)
	require.True(t, plan.Ready, plan.Errors)
	require.Equal(t, []string{"Assistant"}, plan.Agents.Kept)
	require.Equal(t, []string{"Researcher"}, plan.Agents.Added)
	require.Equal(t, []string{"Critic"}, plan.Agents.Removed)
	require.Equal(t, "New researcher", plan.ReleaseNotes)
	require.NotEmpty(t, plan.Agents.Changed)

	spawnsBefore, _ := env.pusher.counts()
	id := env.start(t, model.ID, plan, upgradeApplyNextRestart)
	env.waitStatus(t, id, store.UpgradeDone)
	spawnsAfter, _ := env.pusher.counts()
	require.Equal(t, spawnsBefore, spawnsAfter, "a stopped chat isn't started")

	after, err := env.db.GetGuild(model.ID)
	require.NoError(t, err)
	agents := liveAgents(after)
	require.Equal(t, before["Assistant"].ID, agents["Assistant"].ID, "kept agents keep their ids")
	require.Contains(t, agents, "Researcher")
	require.NotContains(t, agents, "Critic")
	require.Equal(t, &protocol.AppRef{ID: upgradeTestApp, Version: "0.2.0"}, store.ToAgentSpec(&after.Agents[0]).ForgeApp)
	record := readGuildAppRecord(after.Properties)
	require.Equal(t, "0.2.0", record.Version)
	require.Equal(t, after.Status, store.GuildStatusStopped)
	blueprint, err := env.db.GetBlueprintForGuild(model.ID)
	require.NoError(t, err)
	require.Equal(t, v2, blueprint.ID)

	// 0.1.0 is unused now and removed.
	require.Eventually(t, func() bool {
		_, statErr := os.Stat(filepath.Join(env.appsDir, upgradeTestApp, "0.1.0"))
		_, installErr := env.db.GetAppInstall(upgradeTestApp, "0.1.0")
		return os.IsNotExist(statErr) && errors.Is(installErr, store.ErrNotFound)
	}, 5*time.Second, 20*time.Millisecond)
	_, err = env.db.GetAppInstall(upgradeTestApp, "0.2.0")
	require.NoError(t, err)
}

func TestGuildUpgradeRestartNow(t *testing.T) {
	env := newUpgradeTestEnv(t)
	shortUpgradeTimings(env)
	v1 := env.install(t, buildUpgradeTestApp(t, "0.1.0", []string{"Assistant"}, "helper-1", ""))
	model := env.launch(t, v1, "running-guild")
	env.install(t, buildUpgradeTestApp(t, "0.2.0", []string{"Assistant", "Researcher"}, "helper-2", ""))

	plan := env.plan(t, model.ID)
	require.True(t, plan.Running)
	_, stopsBefore := env.pusher.counts()
	id := env.start(t, model.ID, plan, upgradeApplyRestartNow)
	env.waitStatus(t, id, store.UpgradeDone)
	_, stopsAfter := env.pusher.counts()
	require.Greater(t, stopsAfter, stopsBefore, "the chat was stopped")

	after, err := env.db.GetGuild(model.ID)
	require.NoError(t, err)
	researcher := liveAgents(after)["Researcher"]
	status, err := env.status.GetStatus(context.Background(), model.ID, researcher.ID)
	require.NoError(t, err)
	require.NotNil(t, status)
	require.Equal(t, "running", status.State)
	upgrade, err := env.db.GetAppGuildUpgrade(id)
	require.NoError(t, err)
	require.Empty(t, upgrade.Snapshot, "the snapshot is cleared once done")
}

func TestGuildUpgradeWaitsForTheNextRestart(t *testing.T) {
	env := newUpgradeTestEnv(t)
	shortUpgradeTimings(env)
	v1 := env.install(t, buildUpgradeTestApp(t, "0.1.0", []string{"Assistant"}, "helper-1", ""))
	model := env.launch(t, v1, "waiting-guild")
	env.install(t, buildUpgradeTestApp(t, "0.2.0", []string{"Assistant", "Researcher"}, "helper-2", ""))

	id := env.start(t, model.ID, env.plan(t, model.ID), upgradeApplyNextRestart)
	env.waitStatus(t, id, store.UpgradePendingRestart)
	info := decodeJSON[GuildAppResponse](t, env.call(t, http.MethodGet, "/api/guilds/waiting-guild/app", nil))
	require.NotNil(t, info.Pending)
	require.Equal(t, store.UpgradePendingRestart, info.Pending.Status)

	// The chat keeps its old rows meanwhile.
	current, err := env.db.GetGuild(model.ID)
	require.NoError(t, err)
	require.Equal(t, "0.1.0", readGuildAppRecord(current.Properties).Version)
	require.NotContains(t, liveAgents(current), "Researcher")

	// 0.1.0 can't be uninstalled while the update refers to it.
	rr := env.call(t, http.MethodDelete, "/catalog/apps/"+upgradeTestApp+"/0.1.0?organization_id=org-1", nil)
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())

	// A relaunch while some workloads run (only the manager died) doesn't apply it.
	require.NoError(t, testDeleteStatus(context.Background(), env.status, model.ID, model.ID+"#manager_agent"))
	rr = env.call(t, http.MethodPost, "/api/guilds/waiting-guild/relaunch", nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, store.UpgradePendingRestart, env.waitStatus(t, id, store.UpgradePendingRestart).Status)

	// Once nothing runs, the relaunch applies it.
	env.clearStatuses(t, model.ID)
	rr = env.call(t, http.MethodPost, "/api/guilds/waiting-guild/relaunch", nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.True(t, decodeJSON[map[string]bool](t, rr)["is_relaunching"])
	env.waitStatus(t, id, store.UpgradeDone)
	after, err := env.db.GetGuild(model.ID)
	require.NoError(t, err)
	require.Contains(t, liveAgents(after), "Researcher")
}

func TestGuildUpgradeRestartNowAppliesAWaitingUpdate(t *testing.T) {
	env := newUpgradeTestEnv(t)
	shortUpgradeTimings(env)
	v1 := env.install(t, buildUpgradeTestApp(t, "0.1.0", []string{"Assistant"}, "helper-1", ""))
	model := env.launch(t, v1, "apply-guild")
	env.install(t, buildUpgradeTestApp(t, "0.2.0", []string{"Assistant"}, "helper-2", ""))
	id := env.start(t, model.ID, env.plan(t, model.ID), upgradeApplyNextRestart)
	env.waitStatus(t, id, store.UpgradePendingRestart)

	rr := env.call(t, http.MethodPost, "/api/guilds/apply-guild/upgrades/"+id+"/apply?user_id=someone&org_id=org-1", nil)
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	rr = env.call(t, http.MethodPost, "/api/guilds/apply-guild/upgrades/"+id+"/apply", nil)
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	env.waitStatus(t, id, store.UpgradeDone)
	rr = env.call(t, http.MethodPost, "/api/guilds/apply-guild/upgrades/"+id+"/apply", nil)
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
}

func TestGuildUpgradeRollsBackAFailedStart(t *testing.T) {
	env := newUpgradeTestEnv(t)
	shortUpgradeTimings(env)
	v1 := env.install(t, buildUpgradeTestApp(t, "0.1.0", []string{"Assistant"}, "helper-1", ""))
	model := env.launch(t, v1, "rollback-guild")
	before := liveAgents(model)
	env.install(t, buildUpgradeTestApp(t, "0.2.0", []string{"Assistant", "Broken"}, "helper-2", ""))
	env.pusher.failing["Broken"] = true

	id := env.start(t, model.ID, env.plan(t, model.ID), upgradeApplyRestartNow)
	upgrade := env.waitStatus(t, id, store.UpgradeRolledBack, store.UpgradeFailed)
	require.Equal(t, store.UpgradeRolledBack, upgrade.Status, upgrade.Problem)
	require.Contains(t, upgrade.Problem, "failed to start")

	after, err := env.db.GetGuild(model.ID)
	require.NoError(t, err)
	require.Equal(t, "0.1.0", readGuildAppRecord(after.Properties).Version)
	agents := liveAgents(after)
	require.NotContains(t, agents, "Broken")
	require.Equal(t, before["Assistant"].ID, agents["Assistant"].ID)
	require.Equal(t, &protocol.AppRef{ID: upgradeTestApp, Version: "0.1.0"}, store.ToAgentSpec(ptr(agents["Assistant"])).ForgeApp)
	blueprint, err := env.db.GetBlueprintForGuild(model.ID)
	require.NoError(t, err)
	require.Equal(t, v1, blueprint.ID)

	info := decodeJSON[GuildAppResponse](t, env.call(t, http.MethodGet, "/api/guilds/rollback-guild/app", nil))
	require.NotNil(t, info.LastUpgrade)
	require.Equal(t, store.UpgradeRolledBack, info.LastUpgrade.Status)
	// The old version is still used, so it stays.
	_, err = env.db.GetAppInstall(upgradeTestApp, "0.1.0")
	require.NoError(t, err)
}

// An agent the supervisor reports running and then restarts has crashed:
// the update rolls back instead of finishing.
func TestGuildUpgradeRollsBackAnAgentThatCrashesAfterStarting(t *testing.T) {
	env := newUpgradeTestEnv(t)
	shortUpgradeTimings(env)
	v1 := env.install(t, buildUpgradeTestApp(t, "0.1.0", []string{"Assistant"}, "helper-1", ""))
	model := env.launch(t, v1, "crash-guild")
	env.install(t, buildUpgradeTestApp(t, "0.2.0", []string{"Assistant", "Flaky"}, "helper-2", ""))
	env.pusher.mu.Lock()
	env.pusher.crashing["Flaky"] = true
	env.pusher.mu.Unlock()

	id := env.start(t, model.ID, env.plan(t, model.ID), upgradeApplyRestartNow)
	upgrade := env.waitStatus(t, id, store.UpgradeRolledBack, store.UpgradeDone, store.UpgradeFailed)
	require.Equal(t, store.UpgradeRolledBack, upgrade.Status, upgrade.Problem)
	require.Contains(t, upgrade.Problem, "crashed while starting")
	after, err := env.db.GetGuild(model.ID)
	require.NoError(t, err)
	require.Equal(t, "0.1.0", readGuildAppRecord(after.Properties).Version)
}

// launchFailureJSON is a stored AgentLaunchFailure of the given launch.
func launchFailureJSON(t *testing.T, launchID, reason, message string) store.NullableJSON {
	t.Helper()
	raw, err := json.Marshal(launchevents.FailureFrom(launchevents.Failed("g", "a", launchID, launchevents.Reason(reason), message)))
	require.NoError(t, err)
	return store.NullableJSON(raw)
}

// Statuses and failures an earlier launch left behind (a late write from a stopped node, a failure
// recorded before the update) neither abort the update nor stand in for the new launch.
func TestGuildUpgradeIgnoresAStaleLaunchStatus(t *testing.T) {
	env := newUpgradeTestEnv(t)
	shortUpgradeTimings(env)
	env.pusher.launchIDs = true
	v1 := env.install(t, buildUpgradeTestApp(t, "0.1.0", []string{"Assistant"}, "helper-1", ""))
	model := env.launch(t, v1, "stale-guild")
	assistant := liveAgents(model)["Assistant"].ID
	env.install(t, buildUpgradeTestApp(t, "0.2.0", []string{"Assistant", "Researcher"}, "helper-2", ""))

	old := launchevents.NewLaunchIDAt(time.Now().Add(-time.Hour))
	env.pusher.startDelay = 400 * time.Millisecond
	env.pusher.beforeSpawn = func(req protocol.SpawnRequest) {
		ctx := context.Background()
		failed := &supervisor.AgentStatusJSON{State: "failed", Timestamp: time.Now(), LaunchID: old, Reason: "crashed", Terminal: true}
		require.NoError(t, testWriteStatus(ctx, env.status, req.GuildID, req.GuildID+"#manager_agent", failed, time.Hour))
		require.NoError(t, testWriteStatus(ctx, env.status, req.GuildID, assistant, failed, time.Hour))
		_, _, err := env.db.RecordLaunchStatus(req.GuildID, assistant, store.LaunchStatusUpdate{
			LastError: launchFailureJSON(t, old, "crashed", "the old launch crashed"), SetLastError: true,
		})
		require.NoError(t, err)
		require.NoError(t, env.db.SetGuildError(req.GuildID, launchFailureJSON(t, old, "crash_loop", "the old manager crashed")))
	}

	id := env.start(t, model.ID, env.plan(t, model.ID), upgradeApplyRestartNow)
	upgrade := env.waitStatus(t, id, store.UpgradeDone, store.UpgradeRolledBack, store.UpgradeFailed)
	require.Equal(t, store.UpgradeDone, upgrade.Status, upgrade.Problem)

	// The new launch, not the stale status, passed it.
	status, err := env.status.GetStatus(context.Background(), model.ID, assistant)
	require.NoError(t, err)
	require.NotNil(t, status)
	require.Equal(t, "running", status.State)
	require.NotEqual(t, old, status.LaunchID)
}

// A stale status doesn't pass an update either: the update waits for the new launch's own status.
func TestGuildUpgradeWaitsPastAStaleRunningStatus(t *testing.T) {
	env := newUpgradeTestEnv(t)
	shortUpgradeTimings(env)
	env.pusher.launchIDs = true
	v1 := env.install(t, buildUpgradeTestApp(t, "0.1.0", []string{"Assistant"}, "helper-1", ""))
	model := env.launch(t, v1, "stale-running-guild")
	assistant := liveAgents(model)["Assistant"].ID
	env.install(t, buildUpgradeTestApp(t, "0.2.0", []string{"Assistant"}, "helper-2", ""))

	old := launchevents.NewLaunchIDAt(time.Now().Add(-time.Hour))
	// Everything looks running, but as earlier launches; the new launch never starts.
	env.pusher.startDelay = time.Hour
	env.pusher.beforeSpawn = func(req protocol.SpawnRequest) {
		ctx := context.Background()
		running := &supervisor.AgentStatusJSON{State: "running", Timestamp: time.Now(), LaunchID: old}
		require.NoError(t, testWriteStatus(ctx, env.status, req.GuildID, req.GuildID+"#manager_agent", running, time.Hour))
		require.NoError(t, testWriteStatus(ctx, env.status, req.GuildID, assistant, running, time.Hour))
	}

	id := env.start(t, model.ID, env.plan(t, model.ID), upgradeApplyRestartNow)
	upgrade := env.waitStatus(t, id, store.UpgradeDone, store.UpgradeRolledBack, store.UpgradeFailed)
	require.Equal(t, store.UpgradeRolledBack, upgrade.Status, upgrade.Problem)
	require.Contains(t, upgrade.Problem, "didn't start in time")
}

// A failure the new launch records ends the update at once, with the failure's reason.
func TestGuildUpgradeRollsBackOnAFailureOfTheNewLaunch(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		record     func(t *testing.T, env *upgradeTestEnv, req protocol.SpawnRequest, researcher string)
	}{
		{
			name: "agent",
			want: "failed to start (credential_missing): OPENAI_API_KEY is not set",
			record: func(t *testing.T, env *upgradeTestEnv, req protocol.SpawnRequest, researcher string) {
				_, _, err := env.db.RecordLaunchStatus(req.GuildID, researcher, store.LaunchStatusUpdate{
					LastError:    launchFailureJSON(t, launchevents.NewLaunchID(), "credential_missing", "OPENAI_API_KEY is not set"),
					SetLastError: true,
				})
				require.NoError(t, err)
			},
		},
		{
			name: "manager",
			want: "the chat's manager failed to start (launch_config_too_large)",
			record: func(t *testing.T, env *upgradeTestEnv, req protocol.SpawnRequest, _ string) {
				require.NoError(t, env.db.SetGuildError(req.GuildID, launchFailureJSON(t, req.LaunchID, "launch_config_too_large", "FORGE_GUILD_JSON is 300000 bytes")))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newUpgradeTestEnv(t)
			shortUpgradeTimings(env)
			env.pusher.launchIDs = true
			v1 := env.install(t, buildUpgradeTestApp(t, "0.1.0", []string{"Assistant"}, "helper-1", ""))
			model := env.launch(t, v1, "fresh-failure-"+tc.name)
			env.install(t, buildUpgradeTestApp(t, "0.2.0", []string{"Assistant", "Researcher"}, "helper-2", ""))
			env.pusher.beforeSpawn = func(req protocol.SpawnRequest) {
				current, err := env.db.GetGuild(req.GuildID)
				require.NoError(t, err)
				tc.record(t, env, req, liveAgents(current)["Researcher"].ID)
			}

			id := env.start(t, model.ID, env.plan(t, model.ID), upgradeApplyRestartNow)
			upgrade := env.waitStatus(t, id, store.UpgradeDone, store.UpgradeRolledBack, store.UpgradeFailed)
			require.Equal(t, store.UpgradeRolledBack, upgrade.Status, upgrade.Problem)
			require.Contains(t, upgrade.Problem, tc.want)
		})
	}
}

func ptr[T any](value T) *T { return &value }

func TestGuildUpgradeNeedsAttentionWhenTheChatChanged(t *testing.T) {
	env := newUpgradeTestEnv(t)
	shortUpgradeTimings(env)
	v1 := env.install(t, buildUpgradeTestApp(t, "0.1.0", []string{"Assistant"}, "helper-1", ""))
	model := env.launch(t, v1, "attention-guild")
	env.install(t, buildUpgradeTestApp(t, "0.2.0", []string{"Assistant"}, "helper-2", ""))
	id := env.start(t, model.ID, env.plan(t, model.ID), upgradeApplyNextRestart)
	env.waitStatus(t, id, store.UpgradePendingRestart)

	// Someone changes an app agent while the update waits.
	agent := model.Agents[0]
	agent.Guild = nil
	agent.Description = "changed"
	agent.SpecData = store.RawJSON(`{"changed":true}`)
	require.NoError(t, env.db.UpdateAgent(&agent))

	env.clearStatuses(t, model.ID)
	rr := env.call(t, http.MethodPost, "/api/guilds/attention-guild/relaunch", nil)
	require.Equal(t, http.StatusOK, rr.Code)
	upgrade := env.waitStatus(t, id, store.UpgradeNeedsAttention)
	require.Contains(t, upgrade.Problem, "changed")
	after, err := env.db.GetGuild(model.ID)
	require.NoError(t, err)
	require.Equal(t, "0.1.0", readGuildAppRecord(after.Properties).Version)
	// The chat was started on its old rows.
	status, err := env.status.GetStatus(context.Background(), model.ID, model.ID+"#manager_agent")
	require.NoError(t, err)
	require.NotNil(t, status)
}

func TestGuildUpgradeRefusals(t *testing.T) {
	env := newUpgradeTestEnv(t)
	shortUpgradeTimings(env)
	v1 := env.install(t, buildUpgradeTestApp(t, "0.1.0", []string{"Assistant"}, "helper-1", ""))
	model := env.launch(t, v1, "refuse-guild")

	// Nothing newer is installed.
	rr := env.call(t, http.MethodPost, "/api/guilds/refuse-guild/upgrade/plan", map[string]string{})
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())

	env.install(t, buildUpgradeTestApp(t, "0.2.0", []string{"Assistant"}, "helper-2", ""))
	rr = env.call(t, http.MethodPost, "/api/guilds/refuse-guild/upgrade/plan?user_id=someone&org_id=org-1", map[string]string{})
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	rr = env.call(t, http.MethodPost, "/api/guilds/refuse-guild/upgrade/plan?user_id=user-1&org_id=org-2", map[string]string{})
	require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())

	plan := env.plan(t, model.ID)
	rr = env.call(t, http.MethodPost, "/api/guilds/refuse-guild/upgrade", StartUpgradeRequest{PlanID: plan.PlanID, Fingerprint: "stale", Apply: upgradeApplyNextRestart})
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())

	// An update in flight blocks another.
	require.NoError(t, env.db.CreateAppGuildUpgrade(&store.AppGuildUpgrade{ID: "busy", GuildID: model.ID, AppID: upgradeTestApp, FromVersion: "0.1.0", ToVersion: "0.2.0", Status: store.UpgradeSwitching}))
	plan = env.plan(t, model.ID)
	rr = env.call(t, http.MethodPost, "/api/guilds/refuse-guild/upgrade", StartUpgradeRequest{PlanID: plan.PlanID, Fingerprint: plan.Fingerprint, Apply: upgradeApplyNextRestart})
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	require.NoError(t, env.db.SetAppGuildUpgradeStatus("busy", nil, store.UpgradeFailed, "", "test"))

	// A new update replaces a waiting one.
	first := env.start(t, model.ID, env.plan(t, model.ID), upgradeApplyNextRestart)
	env.waitStatus(t, first, store.UpgradePendingRestart)
	second := env.start(t, model.ID, env.plan(t, model.ID), upgradeApplyNextRestart)
	env.waitStatus(t, first, store.UpgradeCancelled)
	env.waitStatus(t, second, store.UpgradePendingRestart)

	// Cancel.
	rr = env.call(t, http.MethodDelete, "/api/guilds/refuse-guild/upgrades/"+second, nil)
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	env.waitStatus(t, second, store.UpgradeCancelled)
	history := decodeJSON[[]AppGuildUpgradeResponse](t, env.call(t, http.MethodGet, "/api/guilds/refuse-guild/upgrades", nil))
	require.Len(t, history, 3)
}

func TestGuildUpgradeRecoveryRollsBackAnAbandonedSwitch(t *testing.T) {
	env := newUpgradeTestEnv(t)
	shortUpgradeTimings(env)
	v1 := env.install(t, buildUpgradeTestApp(t, "0.1.0", []string{"Assistant"}, "helper-1", ""))
	model := env.launch(t, v1, "abandoned-guild")
	env.install(t, buildUpgradeTestApp(t, "0.2.0", []string{"Assistant", "Researcher"}, "helper-2", ""))
	planResp := env.plan(t, model.ID)
	plan := env.srv.upgradePlans().get(planResp.PlanID)
	require.NotNil(t, plan)

	// A server switched the rows and died before starting the chat.
	snapshot, err := env.db.ReadGuildAppRows(model.ID, plan.stored.RemoveAgents, plan.stored.RemoveRoutes)
	require.NoError(t, err)
	snapshotJSON, err := json.Marshal(snapshot)
	require.NoError(t, err)
	planJSON, err := json.Marshal(plan.stored)
	require.NoError(t, err)
	require.NoError(t, env.db.ReplaceGuildAppRows(model.ID, &plan.stored.Rows, plan.stored.RemoveAgents, plan.stored.RemoveRoutes, false))
	upgrade := &store.AppGuildUpgrade{ID: "abandoned", GuildID: model.ID, AppID: upgradeTestApp, FromVersion: "0.1.0", ToVersion: "0.2.0",
		Status: store.UpgradeStarting, Apply: upgradeApplyRestartNow, Plan: store.RawJSON(planJSON), CreatedBy: "user-1"}
	require.NoError(t, env.db.CreateAppGuildUpgrade(upgrade))
	require.NoError(t, env.db.SaveAppGuildUpgradeSnapshot("abandoned", store.RawJSON(snapshotJSON)))
	require.NoError(t, env.db.ClaimAppGuildUpgrade("abandoned", "dead-server", time.Now().Add(-time.Second)))

	// Another server's live claim is left alone.
	require.NoError(t, env.db.ClaimAppGuildUpgrade("abandoned", "live-server", time.Now().Add(time.Hour)))
	env.srv.recoverAppUpgrades(context.Background())
	require.Equal(t, store.UpgradeStarting, env.waitStatus(t, "abandoned", store.UpgradeStarting).Status)
	require.NoError(t, env.db.ClaimAppGuildUpgrade("abandoned", "live-server", time.Now().Add(-time.Second)))

	env.srv.recoverAppUpgrades(context.Background())
	env.waitStatus(t, "abandoned", store.UpgradeRolledBack)
	after, err := env.db.GetGuild(model.ID)
	require.NoError(t, err)
	require.Equal(t, "0.1.0", readGuildAppRecord(after.Properties).Version)
	require.NotContains(t, liveAgents(after), "Researcher")
	require.Len(t, after.Routes, 1)
}

func TestGuildDeletionRemovesAnUnusedOldVersion(t *testing.T) {
	env := newUpgradeTestEnv(t)
	v1 := env.install(t, buildUpgradeTestApp(t, "0.1.0", []string{"Assistant"}, "helper-1", ""))
	model := env.launch(t, v1, "delete-guild")
	env.install(t, buildUpgradeTestApp(t, "0.2.0", []string{"Assistant"}, "helper-2", ""))
	env.clearStatuses(t, model.ID)
	rr := env.call(t, http.MethodDelete, "/api/guilds/delete-guild", nil)
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	require.Eventually(t, func() bool {
		_, err := env.db.GetAppInstall(upgradeTestApp, "0.1.0")
		return err == store.ErrNotFound
	}, 5*time.Second, 20*time.Millisecond)
	// The latest version stays, and its catalog agent row too.
	_, err := env.db.GetAppInstall(upgradeTestApp, "0.2.0")
	require.NoError(t, err)
	require.Equal(t, "Agent 0.2.0", appAgentName(t, env.db, "0.2.0"))
	_, err = env.db.GetAppAgentEntry(upgradeTestApp, "0.1.0", testAppAgentClass)
	require.ErrorIs(t, err, store.ErrNotFound)
}

// appAgentName is the catalog agent name an installed version gives the
// test class.
func appAgentName(t *testing.T, db store.Store, version string) string {
	t.Helper()
	row, err := db.GetAppAgentEntry(upgradeTestApp, version, testAppAgentClass)
	require.NoError(t, err)
	entry, err := catalogEntryFromDoc(testAppAgentClass, json.RawMessage(row.Catalog))
	require.NoError(t, err)
	return entry.AgentName
}

func TestUninstallingANewerVersionKeepsTheOlderCatalogAgents(t *testing.T) {
	env := newUpgradeTestEnv(t)
	env.install(t, buildUpgradeTestApp(t, "0.1.0", []string{"Assistant"}, "helper-1", ""))
	env.install(t, buildUpgradeTestApp(t, "0.2.0", []string{"Assistant"}, "helper-2", ""))
	require.Equal(t, "Agent 0.2.0", appAgentName(t, env.db, "0.2.0"))
	rr := env.call(t, http.MethodDelete, "/catalog/apps/"+upgradeTestApp+"/0.2.0?organization_id=org-1", nil)
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	require.Equal(t, "Agent 0.1.0", appAgentName(t, env.db, "0.1.0"))
	_, err := env.db.GetAppAgentEntry(upgradeTestApp, "0.2.0", testAppAgentClass)
	require.ErrorIs(t, err, store.ErrNotFound)

	listed := decodeJSON[[]AppInstallResponse](t, env.call(t, http.MethodGet, "/catalog/apps?organization_id=org-1", nil))
	require.Len(t, listed, 1)
	require.True(t, listed[0].Latest)
}

func TestFixableFieldsAsksForNewFieldsFirstThenProfiles(t *testing.T) {
	properties := map[string]interface{}{
		"assistant_llm": map[string]interface{}{"type": "string", "x-rustic-profile": map[string]interface{}{}},
		"reviewer_llm":  map[string]interface{}{"type": "string", "x-rustic-profile": map[string]interface{}{}},
		"prompt":        map[string]interface{}{"type": "string"},
	}
	old := map[string]interface{}{"assistant_llm": "llm_openai", "prompt": "hi"}
	require.Equal(t, []string{"reviewer_llm"}, fixableFields(properties, old, nil),
		"a field the chat never had, filled from a default, is the one to ask for")
	entered := map[string]interface{}{"reviewer_llm": "nope"}
	require.Equal(t, []string{"assistant_llm", "reviewer_llm"}, fixableFields(properties, old, entered),
		"with every field set, the profile choices are asked for again")
	require.Equal(t, []string{}, fixableFields(map[string]interface{}{"prompt": map[string]interface{}{}}, map[string]interface{}{"prompt": "x"}, nil))
}

func TestGuildUpgradeChecksTheCredentialsOfDefaultBindings(t *testing.T) {
	env := newUpgradeTestEnv(t)
	v1 := env.install(t, buildUpgradeTestApp(t, "0.1.0", []string{"Assistant"}, "helper-1", ""))
	model := env.launch(t, v1, "credential-guild")
	// The new version needs a model, bound by the organization's default to
	// a profile whose key isn't set.
	deptest.Implementation(t, env.db, dependencies.Implementation{ID: "com.example.chat", ClassName: "com.example.ChatResolver", ProvidedType: "t.Chat"})
	deptest.Profile(t, env.db, "org-1", "hosted-chat", "com.example.chat", nil, &protocol.CredentialRequirements{
		Secrets: []protocol.SecretNeed{{Key: "EXAMPLE_API_KEY", Env: "EXAMPLE_API_KEY", Label: "Example API Key"}},
	})
	deptest.OrgDefault(t, env.db, "org-1", "model", "t.Chat", "hosted-chat")
	env.install(t, buildUpgradeTestAppNeeding(t, "0.2.0", []string{"Assistant"}, "helper-2", "", "[{key: model, type: t.Chat, scopes: [agent]}]"))

	plan := env.plan(t, model.ID)
	require.Empty(t, plan.Errors)
	require.False(t, plan.Ready, "the update was ready without the default profile's key")
	found := false
	for _, requirement := range plan.Requirements {
		for _, source := range requirement.Sources {
			if requirement.Kind == "secret" && source.ProfileKey == "hosted-chat" {
				found = true
			}
		}
	}
	require.True(t, found, "requirements = %+v", plan.Requirements)
}

func TestGuildUpgradeAddingAnEffectAsksForAgreement(t *testing.T) {
	env := newUpgradeTestEnv(t)
	v1 := env.install(t, buildUpgradeTestApp(t, "0.1.0", []string{"Assistant"}, "helper-1", ""))
	model := env.launch(t, v1, "effect-guild")
	// The new version needs search, which the organization's default binds
	// to a browser search that keeps a profile.
	deptest.Implementation(t, env.db, dependencies.Implementation{ID: testBrowserImpl, ClassName: testBrowserClass, ProvidedType: testSearchType,
		DisplayName: "Browser search", PropertiesSchema: headlessSchema(true), Effects: testBrowserEffects})
	deptest.Profile(t, env.db, "org-1", "browser", testBrowserImpl, nil, nil)
	deptest.OrgDefault(t, env.db, "org-1", "search", testSearchType, "browser")
	env.install(t, buildUpgradeTestAppNeeding(t, "0.2.0", []string{"Assistant"}, "helper-2", "", "[{key: search, type: "+testSearchType+", scopes: [agent]}]"))

	plan := env.plan(t, model.ID)
	require.Empty(t, plan.Errors)
	require.False(t, plan.Ready)
	var row *LaunchRequirement
	for i := range plan.Requirements {
		if plan.Requirements[i].Kind == requirementKindEffect {
			row = &plan.Requirements[i]
		}
	}
	require.NotNil(t, row, "requirements = %+v", plan.Requirements)
	require.Equal(t, EffectNotAgreed, row.Reason)
	require.NotNil(t, row.Action)
	require.Equal(t, "allow_effect", row.Action.Kind, "the review offers Allow")

	// Started without the agreement, the update is refused.
	rr := env.call(t, http.MethodPost, "/api/guilds/"+model.ID+"/upgrade", StartUpgradeRequest{PlanID: plan.PlanID, Fingerprint: plan.Fingerprint, Apply: upgradeApplyNextRestart})
	require.Equal(t, http.StatusPreconditionFailed, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "keys, accounts or your agreement")

	// Allowed, it starts.
	_, _, err := env.db.RecordEffectAgreement(&store.DependencyEffectAgreement{OrgID: "org-1", Scope: store.EffectScopeUser, UserID: "user-1",
		SourceKind: row.Effect.SourceKind, SourceID: row.Effect.SourceID, EffectID: row.Effect.ID, DeclarationSHA256: row.Effect.DeclarationSHA256, AgreedBy: "user-1"})
	require.NoError(t, err)
	plan = env.plan(t, model.ID)
	require.True(t, plan.Ready, "%+v", plan.Requirements)
	env.start(t, model.ID, plan, upgradeApplyNextRestart)
}

// An update changes a chat's app, not whose own defaults it reads: a chat
// recorded with no person stays so though its owner updates it.
func TestGuildUpgradeKeepsWhoseDefaultsTheChatReads(t *testing.T) {
	env := newUpgradeTestEnv(t)
	shortUpgradeTimings(env)
	v1 := env.install(t, buildUpgradeTestApp(t, "0.1.0", []string{"Assistant"}, "helper-1", ""))
	model := env.launch(t, v1, "owner-guild")
	env.clearStatuses(t, model.ID)
	require.NoError(t, env.db.UpdateGuildStatus(model.ID, store.GuildStatusStopped))
	stored, err := env.db.GetGuild(model.ID)
	require.NoError(t, err)
	stored.Properties[guild.DependencyDefaultsOfProperty] = ""
	require.NoError(t, env.db.UpdateGuild(stored))
	env.install(t, buildUpgradeTestApp(t, "0.2.0", []string{"Assistant"}, "helper-2", ""))

	plan := env.plan(t, model.ID)
	require.True(t, plan.Ready, plan.Errors)
	id := env.start(t, model.ID, plan, upgradeApplyNextRestart)
	env.waitStatus(t, id, store.UpgradeDone)
	after, err := env.db.GetGuild(model.ID)
	require.NoError(t, err)
	require.Equal(t, "", after.Properties[guild.DependencyDefaultsOfProperty])
}

// An updated service stays a service, shared with the organization if it
// was, with when it started: other chats find it by them.
func TestGuildUpgradeKeepsAServiceAService(t *testing.T) {
	env := newUpgradeTestEnv(t)
	shortUpgradeTimings(env)
	v1 := env.install(t, buildUpgradeTestApp(t, "0.1.0", []string{"Assistant"}, "helper-1", ""))
	model := env.launch(t, v1, "service-guild")
	env.clearStatuses(t, model.ID)
	require.NoError(t, env.db.UpdateGuildStatus(model.ID, store.GuildStatusStopped))
	stored, err := env.db.GetGuild(model.ID)
	require.NoError(t, err)
	stored.Properties[serviceProperty] = true
	stored.Properties[serviceSharedProperty] = true
	stored.Properties[serviceStartedAtProperty] = "2026-12-16T01:00:00Z"
	require.NoError(t, env.db.UpdateGuild(stored))
	env.install(t, buildUpgradeTestApp(t, "0.2.0", []string{"Assistant"}, "helper-2", ""))

	plan := env.plan(t, model.ID)
	require.True(t, plan.Ready, plan.Errors)
	id := env.start(t, model.ID, plan, upgradeApplyNextRestart)
	env.waitStatus(t, id, store.UpgradeDone)
	after, err := env.db.GetGuild(model.ID)
	require.NoError(t, err)
	require.Equal(t, true, after.Properties[serviceProperty])
	require.Equal(t, true, after.Properties[serviceSharedProperty], "a shared service stays shared")
	require.Equal(t, "2026-12-16T01:00:00Z", after.Properties[serviceStartedAtProperty])
}
