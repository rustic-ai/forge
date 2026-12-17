package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

func setupGuildActionServer(t *testing.T) (*Server, *miniredis.Miniredis, store.Store, *http.ServeMux) {
	t.Helper()
	srv, mr, db, mux, cleanup := setupTestServer(t)
	t.Cleanup(cleanup)
	mux.HandleFunc("POST /api/guilds/{id}/retry", srv.HandleRetryGuild)
	mux.HandleFunc("POST /api/guilds/{id}/stop", srv.HandleStopGuild)
	return srv, mr, db, mux
}

// createActionGuild stores a guild with one agent and its creator's proxy.
func createActionGuild(t *testing.T, db store.Store, guildID string) {
	t.Helper()
	require.NoError(t, db.CreateGuild(&store.GuildModel{
		ID: guildID, Name: "Action Guild", Description: "test", OrganizationID: "org-1", CreatedBy: "user-1",
		BackendConfig: store.JSONB{}, DependencyMap: store.JSONB{}, Status: store.GuildStatusRunning,
	}))
	for _, id := range []string{guildID + "#a-0", "upa-user-1"} {
		require.NoError(t, db.CreateAgent(&store.AgentModel{
			ID: id, GuildID: &guildID, Name: id, ClassName: "rustic_ai.core.test.Agent", Status: store.AgentStatusRunning,
		}))
	}
}

func setManagerStatus(t *testing.T, mr *miniredis.Miniredis, guildID, status string) {
	t.Helper()
	require.NoError(t, mr.Set("forge:agent:status:"+guildID+":"+guildID+"#manager_agent", status))
}

func postAction(t *testing.T, mux *http.ServeMux, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	return rr
}

func actionMode(t *testing.T, rr *httptest.ResponseRecorder) string {
	t.Helper()
	var resp GuildActionResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	return resp.Mode
}

func systemTopicMessages(t *testing.T, srv *Server, guildID string) []protocol.Message {
	t.Helper()
	msgs, err := srv.msgClient.GetMessagesForTopic(context.Background(), guildID, "system_topic")
	require.NoError(t, err)
	return msgs
}

type controlCommand struct {
	Command string          `json:"command"`
	Payload json.RawMessage `json:"payload"`
}

func controlCommands(t *testing.T, mr *miniredis.Miniredis) []controlCommand {
	t.Helper()
	if !mr.Exists("forge:control:requests") {
		return nil
	}
	items, err := mr.List("forge:control:requests")
	require.NoError(t, err)
	commands := make([]controlCommand, 0, len(items))
	for _, item := range items {
		var command controlCommand
		require.NoError(t, json.Unmarshal([]byte(item), &command))
		commands = append(commands, command)
	}
	return commands
}

func TestRetryGuild_LiveManagerGetsATypedRequestFromThePlatform(t *testing.T) {
	srv, mr, db, mux := setupGuildActionServer(t)
	const guildID = "retry-live"
	createActionGuild(t, db, guildID)
	setManagerStatus(t, mr, guildID, `{"state":"running","launch_id":"01JLIVEMANAGERLAUNCH000000"}`)

	rr := postAction(t, mux, "/api/guilds/"+guildID+"/retry", RetryGuildRequest{RequestedBy: "user-1", AgentIDs: []string{guildID + "#a-0"}})
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	assert.Equal(t, "requested", actionMode(t, rr))

	msgs := systemTopicMessages(t, srv, guildID)
	require.Len(t, msgs, 1)
	msg := msgs[0]
	require.NotNil(t, msg.Sender.ID)
	assert.Equal(t, launchevents.SenderPlatformAPI, *msg.Sender.ID, "the platform, never a user, sends protocol requests")
	assert.Equal(t, launchevents.RetryFormat, msg.Format)
	assert.Equal(t, "rustic_ai.core.agents.system.launch.RetryAgentLaunchRequest", msg.Format)
	assert.JSONEq(t, `{"requested_by":"user-1","agent_ids":["retry-live#a-0"]}`, string(msg.Payload))
	assert.Empty(t, controlCommands(t, mr), "the running manager relaunches; Forge doesn't")
}

func TestRetryGuild_WithoutAManagerClearsMemberFailuresAndRelaunches(t *testing.T) {
	srv, mr, db, mux := setupGuildActionServer(t)
	const guildID = "retry-down"
	createActionGuild(t, db, guildID)
	require.NoError(t, db.SetGuildError(guildID, store.NullableJSON(`{"launch_id":"L-OLD","reason":"crash_loop","terminal":true}`)))
	_, _, err := db.RecordLaunchStatus(guildID, guildID+"#a-0", store.LaunchStatusUpdate{
		AgentStatus:  ptr(store.AgentStatusError),
		LastError:    store.NullableJSON(`{"launch_id":"L-A","reason":"credential_missing","terminal":true}`),
		SetLastError: true,
	})
	require.NoError(t, err)

	rr := postAction(t, mux, "/api/guilds/"+guildID+"/retry", RetryGuildRequest{RequestedBy: "user-1"})
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	assert.Equal(t, "relaunched", actionMode(t, rr))

	// The guild error goes in the fenced write that accepts the new manager launch, not here (B10).
	model, err := db.GetGuild(guildID)
	require.NoError(t, err)
	assert.NotEmpty(t, model.LastError, "kept until the new manager launch is accepted")
	agent, err := db.GetAgent(guildID, guildID+"#a-0")
	require.NoError(t, err)
	assert.Empty(t, agent.LastError)
	assert.Equal(t, store.AgentStatusPendingLaunch, agent.Status)

	commands := controlCommands(t, mr)
	require.Len(t, commands, 1)
	assert.Equal(t, "spawn", commands[0].Command)
	var spawn protocol.SpawnRequest
	require.NoError(t, json.Unmarshal(commands[0].Payload, &spawn))
	assert.Equal(t, guildID+"#manager_agent", spawn.AgentSpec.ID)
	assert.NotEmpty(t, spawn.LaunchID)
	assert.NotContains(t, spawn.AgentSpec.Properties, "guild_spec")
	assert.Empty(t, systemTopicMessages(t, srv, guildID))
}

// A manager whose launch failed is not live, whatever state its status still shows: the retry
// relaunches it instead of sending a request nobody receives.
func TestRetryGuild_AFailedManagerLaunchIsNotLive(t *testing.T) {
	for name, status := range map[string]string{
		"failed status":     `{"state":"failed","launch_id":"01JFAILEDMANAGERLAUNCH0000","reason":"exec_failed","terminal":true}`,
		"guild last_error":  `{"state":"starting","launch_id":"01JFAILEDMANAGERLAUNCH0000"}`,
		"terminal starting": `{"state":"starting","launch_id":"01JFAILEDMANAGERLAUNCH0001","terminal":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv, mr, db, mux := setupGuildActionServer(t)
			const guildID = "retry-failed-manager"
			createActionGuild(t, db, guildID)
			require.NoError(t, db.SetGuildError(guildID, store.NullableJSON(`{"launch_id":"01JFAILEDMANAGERLAUNCH0000","reason":"exec_failed","terminal":true}`)))
			setManagerStatus(t, mr, guildID, status)

			rr := postAction(t, mux, "/api/guilds/"+guildID+"/retry", RetryGuildRequest{RequestedBy: "user-1"})
			require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
			assert.Equal(t, "relaunched", actionMode(t, rr))
			assert.Empty(t, systemTopicMessages(t, srv, guildID))
			require.Len(t, controlCommands(t, mr), 1)
		})
	}
}

func TestRetryGuild_Refusals(t *testing.T) {
	_, _, db, mux := setupGuildActionServer(t)
	createActionGuild(t, db, "retry-stopped")
	require.NoError(t, db.UpdateGuildStatus("retry-stopped", store.GuildStatusStopped))

	rr := postAction(t, mux, "/api/guilds/retry-unknown/retry", RetryGuildRequest{RequestedBy: "user-1"})
	assert.Equal(t, http.StatusNotFound, rr.Code)
	rr = postAction(t, mux, "/api/guilds/retry-stopped/retry", RetryGuildRequest{RequestedBy: "user-1"})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	rr = postAction(t, mux, "/api/guilds/retry-stopped/retry", map[string]any{})
	assert.Equal(t, http.StatusUnprocessableEntity, rr.Code)
	rr = postAction(t, mux, "/api/guilds/retry-unknown/stop", StopGuildActionRequest{UserID: "user-1"})
	assert.Equal(t, http.StatusNotFound, rr.Code)
	rr = postAction(t, mux, "/api/guilds/retry-stopped/stop", map[string]any{})
	assert.Equal(t, http.StatusUnprocessableEntity, rr.Code)
}

func TestStopGuild_LiveManagerGetsATypedRequestFromThePlatform(t *testing.T) {
	srv, mr, db, mux := setupGuildActionServer(t)
	const guildID = "stop-live"
	createActionGuild(t, db, guildID)
	setManagerStatus(t, mr, guildID, `{"state":"running"}`)

	rr := postAction(t, mux, "/api/guilds/"+guildID+"/stop", StopGuildActionRequest{UserID: "user-1"})
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	assert.Equal(t, "requested", actionMode(t, rr))

	msgs := systemTopicMessages(t, srv, guildID)
	require.Len(t, msgs, 1)
	require.NotNil(t, msgs[0].Sender.ID)
	assert.Equal(t, launchevents.SenderPlatformAPI, *msgs[0].Sender.ID)
	assert.Equal(t, "rustic_ai.core.agents.system.models.StopGuildRequest", msgs[0].Format)
	assert.JSONEq(t, `{"guild_id":"stop-live","user_id":"user-1"}`, string(msgs[0].Payload))
	assert.Empty(t, controlCommands(t, mr), "the running manager stops the guild")

	model, err := db.GetGuild(guildID)
	require.NoError(t, err)
	// The row records the user's intent at once: the manager may never get the request
	// (agent-state-authority.md, "A stop marks the guild stopping at once").
	assert.Equal(t, store.GuildStatusStopping, model.Status)
}

// With no manager to ask, Forge stops the guild's workloads itself, so Stop works while the
// manager or a proxy is down.
func TestStopGuild_WithoutAManagerStopsTheWorkloads(t *testing.T) {
	srv, mr, db, mux := setupGuildActionServer(t)
	const guildID = "stop-down"
	createActionGuild(t, db, guildID)
	require.NoError(t, mr.Set("forge:agent:status:"+guildID+":"+guildID+"#a-0", `{"state":"running"}`))

	rr := postAction(t, mux, "/api/guilds/"+guildID+"/stop", StopGuildActionRequest{UserID: "user-1"})
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	assert.Equal(t, "stopped", actionMode(t, rr))

	stopped := map[string]bool{}
	for _, command := range controlCommands(t, mr) {
		require.Equal(t, "stop", command.Command)
		var stop protocol.StopRequest
		require.NoError(t, json.Unmarshal(command.Payload, &stop))
		assert.Equal(t, guildID, stop.GuildID)
		assert.Equal(t, "org-1", stop.OrganizationID)
		stopped[stop.AgentID] = true
	}
	assert.Equal(t, map[string]bool{guildID + "#manager_agent": true, guildID + "#a-0": true, "upa-user-1": true}, stopped)
	assert.Empty(t, systemTopicMessages(t, srv, guildID))

	model, err := db.GetGuild(guildID)
	require.NoError(t, err)
	assert.Equal(t, store.GuildStatusStopped, model.Status)
}

// The generated contract routes both actions, under /api and /rustic/api.
func TestContractRouterRoutesGuildActions(t *testing.T) {
	db, err := store.NewGormStore("sqlite", "file::memory:")
	require.NoError(t, err)
	router := buildContractTestRouter(t, db)
	for _, path := range []string{"/api/guilds/missing/retry", "/api/guilds/missing/stop"} {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader([]byte(`{"requested_by":"u","user_id":"u"}`)))
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusNotFound, rr.Code, path)
		assert.Contains(t, rr.Body.String(), "Guild not found", path)
	}
}

// A guild list row tells a guild that cannot start, and a chat whose proxy cannot, from one still
// launching.
func TestGuildListCarriesLastErrorAndTheCallersProxyStatus(t *testing.T) {
	_, _, db, mux := setupGuildActionServer(t)
	createActionGuild(t, db, "list-failed")
	createActionGuild(t, db, "list-ok")
	failure := `{"launch_id":"L1","reason":"launch_config_too_large","terminal":true,"lifecycle":"launch_failed","message":"too big","at":"2026-12-04T00:00:00.000000+00:00","source":"forge"}`
	require.NoError(t, db.SetGuildError("list-failed", store.NullableJSON(failure)))
	require.NoError(t, db.UpdateAgentStatus("list-failed", "upa-user-1", store.AgentStatusError))
	for _, id := range []string{"list-failed", "list-ok"} {
		require.NoError(t, db.AddUserToGuild(id, "user-1"))
	}
	mux.HandleFunc("GET /catalog/users/{user_id}/guilds/", handleGetGuildsForUser(db, nil))
	mux.HandleFunc("GET /catalog/organizations/{org_id}/guilds/", handleGetGuildsForOrg(db, nil))

	rows := func(path string) map[string]map[string]json.RawMessage {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var list []map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &list))
		byID := map[string]map[string]json.RawMessage{}
		for _, row := range list {
			var id string
			require.NoError(t, json.Unmarshal(row["id"], &id))
			byID[id] = row
		}
		return byID
	}

	byID := rows("/catalog/users/user-1/guilds/")
	require.Len(t, byID, 2)
	assert.JSONEq(t, failure, string(byID["list-failed"]["last_error"]))
	assert.JSONEq(t, `"error"`, string(byID["list-failed"]["user_agent_status"]))
	assert.JSONEq(t, `null`, string(byID["list-ok"]["last_error"]))
	assert.JSONEq(t, `"running"`, string(byID["list-ok"]["user_agent_status"]))

	// Another user has no proxy in these guilds; an organization listing has no caller.
	require.NoError(t, db.AddUserToGuild("list-ok", "user-2"))
	assert.JSONEq(t, `null`, string(rows("/catalog/users/user-2/guilds/")["list-ok"]["user_agent_status"]))
	byOrg := rows("/catalog/organizations/org-1/guilds/")
	assert.JSONEq(t, failure, string(byOrg["list-failed"]["last_error"]))
	assert.JSONEq(t, `null`, string(byOrg["list-failed"]["user_agent_status"]))

	// The guild's own details carry it too (the CLI reads it there).
	req := httptest.NewRequest(http.MethodGet, "/api/guilds/list-failed", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var details map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &details))
	assert.JSONEq(t, failure, string(details["last_error"]))
	assert.JSONEq(t, `"error"`, string(details["status"]))
}

func postActionAs(t *testing.T, mux *http.ServeMux, path, user string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(effectiveUserHeader, user)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	return rr
}

// failAgent records a failed launch for one agent of the guild.
func failAgent(t *testing.T, db store.Store, guildID, agentID string) {
	t.Helper()
	_, _, err := db.RecordLaunchStatus(guildID, agentID, store.LaunchStatusUpdate{
		AgentStatus:  ptr(store.AgentStatusError),
		LastError:    store.NullableJSON(`{"launch_id":"L-` + agentID + `","reason":"credential_missing","terminal":true}`),
		SetLastError: true,
	})
	require.NoError(t, err)
}

// An empty agent_ids list and an omitted one mean the same on both paths: every failed agent
// plus the caller's own proxy.
func TestRetryGuild_EmptyAgentIDsMeansAll(t *testing.T) {
	bodies := map[string]any{
		"omitted": map[string]any{"requested_by": "user-1"},
		"null":    map[string]any{"requested_by": "user-1", "agent_ids": nil},
		"empty":   map[string]any{"requested_by": "user-1", "agent_ids": []string{}},
	}
	for name, body := range bodies {
		t.Run("live manager/"+name, func(t *testing.T) {
			srv, mr, db, mux := setupGuildActionServer(t)
			const guildID = "retry-empty-live"
			createActionGuild(t, db, guildID)
			setManagerStatus(t, mr, guildID, `{"state":"running"}`)

			rr := postAction(t, mux, "/api/guilds/"+guildID+"/retry", body)
			require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
			msgs := systemTopicMessages(t, srv, guildID)
			require.Len(t, msgs, 1)
			assert.JSONEq(t, `{"requested_by":"user-1"}`, string(msgs[0].Payload))
		})
		t.Run("no manager/"+name, func(t *testing.T) {
			_, _, db, mux := setupGuildActionServer(t)
			const guildID = "retry-empty-down"
			createActionGuild(t, db, guildID)
			otherID := guildID
			require.NoError(t, db.CreateAgent(&store.AgentModel{
				ID: "upa-user-2", GuildID: &otherID, Name: "upa-user-2", ClassName: "rustic_ai.core.test.Agent", Status: store.AgentStatusRunning,
			}))
			for _, id := range []string{guildID + "#a-0", "upa-user-1", "upa-user-2"} {
				failAgent(t, db, guildID, id)
			}

			rr := postAction(t, mux, "/api/guilds/"+guildID+"/retry", body)
			require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
			assert.Equal(t, "relaunched", actionMode(t, rr))

			for _, id := range []string{guildID + "#a-0", "upa-user-1"} {
				agent, err := db.GetAgent(guildID, id)
				require.NoError(t, err)
				assert.Empty(t, agent.LastError, id)
				assert.Equal(t, store.AgentStatusPendingLaunch, agent.Status, id)
			}
			other, err := db.GetAgent(guildID, "upa-user-2")
			require.NoError(t, err)
			assert.NotEmpty(t, other.LastError, "another user's proxy is not retried for this caller")
			assert.Equal(t, store.AgentStatusError, other.Status)
		})
	}
}

// A manager that is starting cannot take requests yet. A retry clears the failures and leaves
// the launch to the manager when it comes up; a stop stops the workloads directly.
func TestGuildActions_StartingManagerIsNotLive(t *testing.T) {
	for _, state := range []string{"starting", "preparing"} {
		t.Run("retry/"+state, func(t *testing.T) {
			srv, mr, db, mux := setupGuildActionServer(t)
			const guildID = "retry-starting"
			createActionGuild(t, db, guildID)
			failAgent(t, db, guildID, guildID+"#a-0")
			setManagerStatus(t, mr, guildID, `{"state":"`+state+`","launch_id":"01JSTARTINGMANAGERLAUNCH00"}`)

			rr := postAction(t, mux, "/api/guilds/"+guildID+"/retry", RetryGuildRequest{RequestedBy: "user-1"})
			require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
			assert.Equal(t, "relaunched", actionMode(t, rr))
			assert.Empty(t, systemTopicMessages(t, srv, guildID), "nobody listens yet")
			assert.Empty(t, controlCommands(t, mr), "the starting manager launches the agents")
			agent, err := db.GetAgent(guildID, guildID+"#a-0")
			require.NoError(t, err)
			assert.Empty(t, agent.LastError)
			assert.Equal(t, store.AgentStatusPendingLaunch, agent.Status)
		})
		t.Run("stop/"+state, func(t *testing.T) {
			srv, mr, db, mux := setupGuildActionServer(t)
			const guildID = "stop-starting"
			createActionGuild(t, db, guildID)
			require.NoError(t, db.UpdateGuildStatus(guildID, store.GuildStatusStarting))
			setManagerStatus(t, mr, guildID, `{"state":"`+state+`","launch_id":"01JSTARTINGMANAGERLAUNCH00"}`)

			rr := postAction(t, mux, "/api/guilds/"+guildID+"/stop", StopGuildActionRequest{UserID: "user-1"})
			require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
			assert.Equal(t, "stopped", actionMode(t, rr))
			assert.Empty(t, systemTopicMessages(t, srv, guildID))
			stopped := map[string]bool{}
			for _, command := range controlCommands(t, mr) {
				require.Equal(t, "stop", command.Command)
				var stop protocol.StopRequest
				require.NoError(t, json.Unmarshal(command.Payload, &stop))
				stopped[stop.AgentID] = true
			}
			assert.True(t, stopped[guildID+"#manager_agent"], "the starting manager is stopped")
			model, err := db.GetGuild(guildID)
			require.NoError(t, err)
			assert.Equal(t, store.GuildStatusStopped, model.Status)
		})
	}
}

// The authenticated caller is the requester, whatever the body says; the body names the user
// only when the request has no auth context.
func TestGuildActions_IdentityComesFromTheAuthenticatedCaller(t *testing.T) {
	srv, mr, db, mux := setupGuildActionServer(t)
	const guildID = "identity-live"
	createActionGuild(t, db, guildID)
	setManagerStatus(t, mr, guildID, `{"state":"running"}`)

	// A body may name the caller, for older clients, but never another user (identity.go).
	rr := postActionAs(t, mux, "/api/guilds/"+guildID+"/retry", "user-1", RetryGuildRequest{RequestedBy: "user-2"})
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	rr = postActionAs(t, mux, "/api/guilds/"+guildID+"/stop", "user-1", StopGuildActionRequest{UserID: "user-2"})
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	rr = postActionAs(t, mux, "/api/guilds/"+guildID+"/retry", "user-1", RetryGuildRequest{RequestedBy: "user-1"})
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	rr = postActionAs(t, mux, "/api/guilds/"+guildID+"/retry", "user-1", map[string]any{})
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	rr = postActionAs(t, mux, "/api/guilds/"+guildID+"/stop", "user-1", map[string]any{})
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())

	msgs := systemTopicMessages(t, srv, guildID)
	require.Len(t, msgs, 3)
	assert.JSONEq(t, `{"requested_by":"user-1"}`, string(msgs[0].Payload))
	assert.JSONEq(t, `{"requested_by":"user-1"}`, string(msgs[1].Payload))
	assert.JSONEq(t, `{"guild_id":"identity-live","user_id":"user-1"}`, string(msgs[2].Payload))

	// Naming another user in the body is refused, so it can't reach their proxy.
	const downID = "identity-down"
	createActionGuild(t, db, downID)
	failAgent(t, db, downID, "upa-user-1")
	rr = postActionAs(t, mux, "/api/guilds/"+downID+"/retry", "user-2", RetryGuildRequest{RequestedBy: "user-1"})
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	proxy, err := db.GetAgent(downID, "upa-user-1")
	require.NoError(t, err)
	assert.NotEmpty(t, proxy.LastError, "user-2 cannot retry user-1's proxy by naming user-1 in the body")
}

// A guild whose status is running but whose manager is gone (Forge restarted) is not live: it
// starts again when relaunched. Without a status store Forge cannot tell.
func TestGuildListSaysWhetherAGuildIsLive(t *testing.T) {
	srv, _, db, mux := setupGuildActionServer(t)
	createActionGuild(t, db, "live-guild")
	createActionGuild(t, db, "idle-guild")
	createActionGuild(t, db, "starting-guild")
	for _, id := range []string{"live-guild", "idle-guild", "starting-guild"} {
		require.NoError(t, db.AddUserToGuild(id, "user-1"))
	}
	ctx := context.Background()
	require.NoError(t, testWriteStatus(ctx, srv.statusStore, "live-guild", "live-guild#manager_agent",
		&supervisor.AgentStatusJSON{State: "running", Timestamp: time.Now()}, time.Minute))
	require.NoError(t, testWriteStatus(ctx, srv.statusStore, "starting-guild", "starting-guild#manager_agent",
		&supervisor.AgentStatusJSON{State: "starting", Timestamp: time.Now()}, time.Minute))
	mux.HandleFunc("GET /catalog/organizations/{org_id}/guilds/", handleGetGuildsForOrg(db, srv.statusStore))
	mux.HandleFunc("GET /catalog/users/{user_id}/guilds/", handleGetGuildsForUser(db, nil))

	live := func(path string) map[string]string {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var list []map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &list))
		out := map[string]string{}
		for _, row := range list {
			var id string
			require.NoError(t, json.Unmarshal(row["id"], &id))
			out[id] = string(row["is_live"])
		}
		return out
	}

	assert.Equal(t, map[string]string{"live-guild": "true", "starting-guild": "true", "idle-guild": "false"},
		live("/catalog/organizations/org-1/guilds/"))
	assert.Equal(t, map[string]string{"live-guild": "null", "starting-guild": "null", "idle-guild": "null"},
		live("/catalog/users/user-1/guilds/"))
}
