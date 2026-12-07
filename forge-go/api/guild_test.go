package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/control"
	"github.com/rustic-ai/forge/forge-go/dependencies/deptest"
	"github.com/rustic-ai/forge/forge-go/filesystem"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/infraevents"
	"github.com/rustic-ai/forge/forge-go/messaging"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

func setupTestServer(t *testing.T) (*Server, *miniredis.Miniredis, store.Store, *http.ServeMux, func()) {
	mr, err := miniredis.Run()
	require.NoError(t, err)

	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})

	dbPath := filepath.Join(t.TempDir(), "test.db")
	dbStore, err := store.NewGormStore(store.DriverSQLite, dbPath)
	require.NoError(t, err)
	require.NoError(t, dbStore.RegisterAgent(&store.CatalogAgentEntry{
		QualifiedClassName: "rustic_ai.core.test.Agent",
		AgentName:          "Test Agent",
	}))

	// Setup file store
	fsPath := filepath.Join(t.TempDir(), "files")
	resolver := filesystem.NewFileSystemResolver(fsPath)
	fileStore := filesystem.NewLocalFileStore(resolver)

	// Create a dummy config file for dependencies
	deptest.Legacy(t, dbStore, fmt.Sprintf(`
filesystem:
  class_name: rustic_ai.core.guild.agent_ext.depends.filesystem.filesystem.FileSystemResolver
  provided_type: fsspec.implementations.dirfs.DirFileSystem
  properties:
    path_base: %s
    protocol: file
    storage_options:
      auto_mkdir: true
`, fsPath), "org-1", "org-123", "org1", "org-fs", "org-s3", "org-gcs")

	// Setup messaging client
	msgClient := messaging.NewClient(rdb)

	srv := NewServer(dbStore, supervisor.NewRedisAgentStatusStore(rdb), control.NewRedisControlTransport(rdb), msgClient, fileStore, ":0")
	srv.WithDataDir(t.TempDir())

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/guilds", srv.HandleCreateGuild)
	mux.HandleFunc("GET /api/guilds/{id}", srv.HandleGetGuild)
	mux.HandleFunc("POST /api/guilds/{id}/relaunch", srv.HandleRelaunchGuild)
	mux.HandleFunc("POST /api/guilds/{id}/files/", srv.HandleFileUpload)
	mux.HandleFunc("GET /api/guilds/{id}/files/", srv.HandleFileList)
	mux.HandleFunc("GET /api/guilds/{id}/files/{filename}", srv.HandleFileDownload)
	mux.HandleFunc("DELETE /api/guilds/{id}/files/{filename}", srv.HandleFileDelete)
	mux.HandleFunc("POST /api/guilds/{id}/agents/{agent_id}/files/", srv.HandleAgentFileUpload)
	mux.HandleFunc("GET /api/guilds/{id}/agents/{agent_id}/files/", srv.HandleAgentFileList)
	mux.HandleFunc("GET /api/guilds/{id}/agents/{agent_id}/files/{filename}", srv.HandleAgentFileDownload)
	mux.HandleFunc("DELETE /api/guilds/{id}/agents/{agent_id}/files/{filename}", srv.HandleAgentFileDelete)

	cleanup := func() {
		_ = rdb.Close()
		mr.Close()
		_ = os.RemoveAll("conf")
	}

	return srv, mr, dbStore, mux, cleanup
}

func loadInfraEvents(t *testing.T, srv *Server, guildID string) []infraevents.Event {
	t.Helper()
	msgs, err := srv.msgClient.GetMessagesForTopic(context.Background(), guildID, infraevents.Topic)
	require.NoError(t, err)

	events := make([]infraevents.Event, 0, len(msgs))
	for _, msg := range msgs {
		var event infraevents.Event
		require.NoError(t, json.Unmarshal(msg.Payload, &event))
		events = append(events, event)
	}
	return events
}

func TestHandleCreateGuild(t *testing.T) {
	srv, _, dbStore, mux, cleanup := setupTestServer(t)
	defer cleanup()

	reqPayload := CreateGuildRequest{
		Spec: &protocol.GuildSpec{
			ID:          "test-guild",
			Name:        "Test Guild",
			Description: "A guild for API testing",
			Agents: []protocol.AgentSpec{
				{
					ID:        "agent-1",
					Name:      "Agent 1",
					ClassName: "rustic_ai.core.test.FileAgent",
				},
			},
		},
		OrganizationID: "org-123",
		UserID:         "user-123",
	}

	body, err := json.Marshal(reqPayload)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/api/guilds", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()

	mux.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusCreated, rr.Code)

	var resp map[string]interface{}
	err = json.Unmarshal(rr.Body.Bytes(), &resp)
	require.NoError(t, err)

	guildID := resp["id"].(string)
	assert.NotEmpty(t, guildID)

	// Verify in DB
	model, err := dbStore.GetGuild(guildID)
	require.NoError(t, err)
	assert.Equal(t, guildID, model.ID)
	assert.Equal(t, store.GuildStatusRequested, model.Status)

	events := loadInfraEvents(t, srv, guildID)
	require.Len(t, events, 4)
	assert.Equal(t, "guild.launch.requested", events[0].Kind)
	assert.Equal(t, "guild.launch.persisted", events[1].Kind)
	assert.Equal(t, "guild.launch.enqueue_requested", events[2].Kind)
	assert.Equal(t, "guild.launch.enqueued", events[3].Kind)
}

func TestHandleGetGuild(t *testing.T) {
	_, _, dbStore, mux, cleanup := setupTestServer(t)
	defer cleanup()

	// Seed DB
	spec := &protocol.GuildSpec{
		ID:          "test-get-guild",
		Name:        "Test Get Guild",
		Description: "A guild for testing GET",
		Agents: []protocol.AgentSpec{
			{ID: "agent-1"},
		},
		Properties: make(map[string]interface{}),
	}
	model := store.FromGuildSpec(spec, "org-456", "user-456")
	model.ID = "test-get-guild"
	model.Status = store.GuildStatus("running")
	err := dbStore.CreateGuild(model)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/api/guilds/test-get-guild", nil)
	rr := httptest.NewRecorder()

	mux.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)

	var resp map[string]interface{}
	err = json.Unmarshal(rr.Body.Bytes(), &resp)
	require.NoError(t, err)

	assert.Equal(t, "test-get-guild", resp["id"])
	assert.Equal(t, "Test Get Guild", resp["name"])
	assert.Equal(t, "running", resp["status"])
}

func TestHandleRelaunchGuild_EnqueuesWhenManagerNotRunning(t *testing.T) {
	srv, mr, dbStore, mux, cleanup := setupTestServer(t)
	defer cleanup()

	guildID := "relaunch-guild-1"
	guildModel := &store.GuildModel{
		ID:             guildID,
		Name:           "Relaunch Guild",
		Description:    "test",
		OrganizationID: "org-1",
		CreatedBy:      "user-1",
		BackendConfig:  store.JSONB{},
		DependencyMap:  store.JSONB{},
		Status:         store.GuildStatusRequested,
	}
	require.NoError(t, dbStore.CreateGuild(guildModel))
	require.NoError(t, dbStore.CreateAgent(&store.AgentModel{
		ID:        guildID + "#a-0",
		GuildID:   &guildID,
		Name:      "Echo Agent",
		ClassName: "rustic_ai.core.agents.testutils.echo_agent.EchoAgent",
		Status:    store.AgentStatusPendingLaunch,
	}))

	req := httptest.NewRequest(http.MethodPost, "/api/guilds/"+guildID+"/relaunch", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)

	var resp map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	assert.Equal(t, true, resp["is_relaunching"])

	items, err := mr.List("forge:control:requests")
	require.NoError(t, err)
	require.Len(t, items, 1)

	var wrapper struct {
		Command string                `json:"command"`
		Payload protocol.SpawnRequest `json:"payload"`
	}
	require.NoError(t, json.Unmarshal([]byte(items[0]), &wrapper))
	assert.Equal(t, "spawn", wrapper.Command)
	assert.Equal(t, guildID, wrapper.Payload.GuildID)
	assert.Equal(t, guildID+"#manager_agent", wrapper.Payload.AgentSpec.ID)

	events := loadInfraEvents(t, srv, guildID)
	require.Len(t, events, 2)
	assert.Equal(t, "guild.launch.enqueue_requested", events[0].Kind)
	assert.Equal(t, "guild.launch.enqueued", events[1].Kind)
}

func TestHandleRelaunchGuild_NoOpWhenManagerRunning(t *testing.T) {
	_, mr, dbStore, mux, cleanup := setupTestServer(t)
	defer cleanup()

	guildID := "relaunch-guild-2"
	guildModel := &store.GuildModel{
		ID:             guildID,
		Name:           "Relaunch Guild",
		Description:    "test",
		OrganizationID: "org-1",
		CreatedBy:      "user-1",
		BackendConfig:  store.JSONB{},
		DependencyMap:  store.JSONB{},
		Status:         store.GuildStatusRequested,
	}
	require.NoError(t, dbStore.CreateGuild(guildModel))

	statusKey := "forge:agent:status:" + guildID + ":" + guildID + "#manager_agent"
	require.NoError(t, mr.Set(statusKey, `{"state":"running"}`))

	req := httptest.NewRequest(http.MethodPost, "/api/guilds/"+guildID+"/relaunch", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)

	var resp map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	assert.Equal(t, false, resp["is_relaunching"])
	if !mr.Exists("forge:control:requests") {
		return
	}
	items, err := mr.List("forge:control:requests")
	require.NoError(t, err)
	assert.Len(t, items, 0)
}

func TestFileRoutesOfAGuildWithoutAFilesystem(t *testing.T) {
	_, _, dbStore, mux, cleanup := setupTestServer(t)
	defer cleanup()

	spec := &protocol.GuildSpec{ID: "no-fs-guild", Name: "No files", DependencyMap: map[string]protocol.DependencySpec{}}
	require.NoError(t, dbStore.CreateGuild(store.FromGuildSpec(spec, "org-without-fs", "user-1")))

	// It holds no files, so the listing is empty rather than an error.
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/guilds/no-fs-guild/files/", nil))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.JSONEq(t, `[]`, rr.Body.String())

	// A file it cannot hold is still not found.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/guilds/no-fs-guild/files/report.txt", nil))
	require.Equal(t, http.StatusNotFound, rr.Code)

	// An unknown guild is not found either.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/guilds/missing/files/", nil))
	require.Equal(t, http.StatusNotFound, rr.Code)
}
