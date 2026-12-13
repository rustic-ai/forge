package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/control"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/nodestate"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/scheduler"
)

// Tests of launch-verdicts-and-agent-status.md, "Logs for one agent".

type staticRecords []nodestate.NodeRecord

func (r staticRecords) LiveRecords() []nodestate.NodeRecord { return r }

// fakeLogNode answers log requests on its queue for the launches it holds, as a node's handler
// does: silent when it holds none.
func fakeLogNode(t *testing.T, ctx context.Context, cp *control.RedisControlTransport, nodeID string, lines map[string][]protocol.LogLine) {
	t.Helper()
	go func() {
		for ctx.Err() == nil {
			data, err := cp.Pop(ctx, scheduler.NodeControlTopic(nodeID), 100*time.Millisecond)
			if err != nil || data == nil {
				continue
			}
			var w control.ControlMessageWrapper
			if json.Unmarshal(data, &w) != nil || w.Command != "log" {
				continue
			}
			var req protocol.LogRequest
			if json.Unmarshal(w.Payload, &req) != nil || time.Now().After(req.ExpiresAt) {
				continue
			}
			held, ok := lines[req.GuildID+"/"+req.AgentID+"/"+req.LaunchID]
			if !ok {
				continue
			}
			answer, _ := json.Marshal(protocol.LogResponse{RequestID: req.RequestID, NodeID: nodeID, LaunchID: req.LaunchID, Lines: held})
			_ = cp.PushResponse(ctx, req.RequestID, answer, 10*time.Second)
		}
	}()
}

type logFixture struct {
	srv *Server
	db  store.Store
	cp  *control.RedisControlTransport
}

func newLogFixture(t *testing.T, records ...nodestate.NodeRecord) *logFixture {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	db, err := store.NewGormStore(store.DriverSQLite, filepath.Join(t.TempDir(), "log.db"))
	require.NoError(t, err)
	require.NoError(t, db.CreateGuild(&store.GuildModel{
		ID: "g1", Name: "G", Description: "d", OrganizationID: "org1", CreatedBy: "alice", BackendConfig: store.JSONB{},
		Agents: []store.AgentModel{
			{ID: "worker", Name: "Worker", Description: "w", ClassName: "c"},
			{ID: "upa-alice", Name: "Alice", Description: "u", ClassName: "proxy"},
			{ID: "upa-bob", Name: "Bob", Description: "u", ClassName: "proxy"},
		},
	}))
	require.NoError(t, db.CreateGuild(&store.GuildModel{
		ID: "g2", Name: "Other", Description: "d", OrganizationID: "org1", CreatedBy: "carol", BackendConfig: store.JSONB{},
		Agents: []store.AgentModel{{ID: "worker", Name: "Worker", Description: "w", ClassName: "c"}},
	}))
	cp := control.NewRedisControlTransport(rdb)
	srv := (&Server{store: db}).WithLaunchPreparationControl(cp).WithAgentLog(staticRecords(records))
	return &logFixture{srv: srv, db: db, cp: cp}
}

func (f *logFixture) get(t *testing.T, user, guildID, agentID, query string) (*httptest.ResponseRecorder, AgentLogResponse) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/guilds/"+guildID+"/agents/"+agentID+"/log"+query, nil)
	req.SetPathValue("guild_id", guildID)
	req.SetPathValue("agent_id", agentID)
	if user != "" {
		req.Header.Set(effectiveUserHeader, user)
	}
	rec := httptest.NewRecorder()
	f.srv.handleGetAgentLog(rec, req)
	var body AgentLogResponse
	if rec.Code == http.StatusOK {
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	}
	return rec, body
}

func (f *logFixture) placement(t *testing.T, row store.PlacementRow) {
	t.Helper()
	token, ok, err := f.db.AcquireLeader("r1", "", 15*time.Second)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, f.db.SavePlacement(token, row))
}

func logRecord(nodeID string, running ...nodestate.RunningLaunch) nodestate.NodeRecord {
	return nodestate.NodeRecord{NodeID: nodeID, Capabilities: []string{protocol.AgentLogCapability}, Running: running}
}

func TestAgentLog_WhoMayRead(t *testing.T) {
	f := newLogFixture(t)
	cases := []struct {
		user, guild, agent string
		want               int
	}{
		{"alice", "g1", "worker", http.StatusOK},          // the creator
		{"bob", "g1", "worker", http.StatusOK},            // a participant: his own agent is in the guild
		{"bob", "g1", "upa-alice", http.StatusForbidden},  // another participant's own agent
		{"alice", "g1", "upa-alice", http.StatusOK},       // her own agent
		{"dave", "g1", "worker", http.StatusForbidden},    // an organization member who isn't in the chat
		{"", "g1", "worker", http.StatusForbidden},        // no caller
		{"alice", "g2", "worker", http.StatusForbidden},   // another person's guild
		{"alice", "g1", "elsewhere", http.StatusNotFound}, // not this guild's agent
		{"alice", "nope", "worker", http.StatusNotFound},  // no such guild
	}
	for _, c := range cases {
		rec, _ := f.get(t, c.user, c.guild, c.agent, "")
		assert.Equal(t, c.want, rec.Code, "%s reading %s/%s", c.user, c.guild, c.agent)
	}
}

func TestAgentLog_ReturnsTheLinesOfEveryAttemptsNode(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	t0 := time.Now().UTC()
	f := newLogFixture(t, logRecord("n1"), logRecord("n2"))
	fakeLogNode(t, ctx, f.cp, "n1", map[string][]protocol.LogLine{
		"g1/worker/L1": {{At: t0, Source: "agent_stderr", Text: "first attempt failed"}},
	})
	fakeLogNode(t, ctx, f.cp, "n2", map[string][]protocol.LogLine{
		"g1/worker/L1": {{At: t0.Add(time.Second), Source: "agent_stdout", Text: "second attempt runs"}},
	})
	// The leader isn't asked: the row names both attempts' nodes, and any replica reads it.
	f.placement(t, store.PlacementRow{GuildID: "g1", AgentID: "worker", LaunchID: "L1", State: "running", NodeID: "n2", AttemptNodes: "n1,n2"})

	rec, body := f.get(t, "alice", "g1", "worker", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "L1", body.LaunchID)
	require.Len(t, body.Lines, 2)
	assert.Equal(t, "first attempt failed", body.Lines[0].Text, "oldest first")
	assert.Equal(t, "n1", body.Lines[0].NodeID)
	assert.Equal(t, "second attempt runs", body.Lines[1].Text)
	assert.Empty(t, body.Reason)
}

func TestAgentLog_AnEndedLaunchIsAskedOfEveryLiveNode(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := newLogFixture(t, logRecord("n1"), logRecord("n2"))
	fakeLogNode(t, ctx, f.cp, "n1", map[string][]protocol.LogLine{})
	fakeLogNode(t, ctx, f.cp, "n2", map[string][]protocol.LogLine{
		"g1/worker/Lold": {{At: time.Now(), Source: "forge", Text: "launch failed"}},
	})
	start := time.Now()
	rec, body := f.get(t, "alice", "g1", "worker", "?launch_id=Lold")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, body.Lines, 1)
	assert.Equal(t, "n2", body.Lines[0].NodeID)
	assert.LessOrEqual(t, time.Since(start), agentLogWait+time.Second, "a silent node doesn't hold the answer past the wait")
}

func TestAgentLog_SaysWhyThereAreNoLines(t *testing.T) {
	f := newLogFixture(t, logRecord("n1"))
	_, body := f.get(t, "alice", "g1", "worker", "")
	assert.Equal(t, agentLogNoLaunch, body.Reason, "a waiting row has no launch")

	f.placement(t, store.PlacementRow{GuildID: "g1", AgentID: "worker", LaunchID: "L9", State: "running", NodeID: "gone", AttemptNodes: "gone"})
	start := time.Now()
	_, body = f.get(t, "alice", "g1", "worker", "")
	assert.Equal(t, agentLogNodeGone, body.Reason)
	assert.Less(t, time.Since(start), time.Second, "a gone node isn't waited for")

	// A node that has lost the launch's lines stays silent: within the wait, no lines.
	f2 := newLogFixture(t, logRecord("n1"))
	f2.placement(t, store.PlacementRow{GuildID: "g1", AgentID: "worker", LaunchID: "L9", State: "running", NodeID: "n1", AttemptNodes: "n1"})
	start = time.Now()
	_, body = f2.get(t, "alice", "g1", "worker", "")
	assert.Equal(t, agentLogNotRetained, body.Reason)
	assert.LessOrEqual(t, time.Since(start), agentLogWait+time.Second)
}

func TestAgentLog_ANodeWithoutTheCapabilityIsNotAsked(t *testing.T) {
	old := nodestate.NodeRecord{NodeID: "n1"}
	f := newLogFixture(t, old)
	f.placement(t, store.PlacementRow{GuildID: "g1", AgentID: "worker", LaunchID: "L1", State: "running", NodeID: "n1", AttemptNodes: "n1"})
	_, body := f.get(t, "alice", "g1", "worker", "")
	assert.Equal(t, agentLogUnsupported, body.Reason)
	depth, _ := f.cp.QueueDepth(context.Background(), scheduler.NodeControlTopic("n1"))
	assert.Zero(t, depth, "nothing was sent to it")
}

func TestUserSocket_RefusesAPathUserWhoIsntTheCaller(t *testing.T) {
	srv := &Server{}
	reached := false
	handler := srv.onlyTheCaller(func(http.ResponseWriter, *http.Request) { reached = true })
	req := httptest.NewRequest(http.MethodGet, "/ws/guilds/g1/usercomms/bob/Bob", nil)
	req.SetPathValue("user_id", "bob")
	req.Header.Set(effectiveUserHeader, "alice")
	rec := httptest.NewRecorder()
	handler(rec, req)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.False(t, reached)

	req.Header.Set(effectiveUserHeader, "bob")
	rec = httptest.NewRecorder()
	handler(rec, req)
	assert.True(t, reached, "the caller's own socket")
}
