package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/logstore"
	"github.com/rustic-ai/forge/forge-go/nodestate"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

// Tests of launch-verdicts-and-agent-status.md, "Logs for one agent": lines read from the shared
// log store, by any replica.

type staticRecords []nodestate.NodeRecord

func (r staticRecords) LiveRecords() []nodestate.NodeRecord { return r }

type logFixture struct {
	srv  *Server
	db   store.Store
	logs *logstore.Store
	dir  string
}

// newLogFixture is a server reading a log store kept in a folder, as desktop's is and a shared
// mount is on hosted Forge.
func newLogFixture(t *testing.T, records ...nodestate.NodeRecord) *logFixture {
	t.Helper()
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
	dir := t.TempDir()
	f := &logFixture{db: db, dir: dir}
	f.srv = f.replica(t, nil, records...)
	f.logs = f.srv.logStore
	return f
}

// replica is another server reading the same store and database, as a replica or a restarted
// server does.
func (f *logFixture) replica(t *testing.T, leadership Leadership, records ...nodestate.NodeRecord) *Server {
	t.Helper()
	logs, err := logstore.Open(context.Background(), f.dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = logs.Close() })
	return (&Server{store: f.db}).WithAgentLog(staticRecords(records), logs).WithLeadership(leadership)
}

func getLog(t *testing.T, srv *Server, user, guildID, agentID, query string) (*httptest.ResponseRecorder, AgentLogResponse) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/guilds/"+guildID+"/agents/"+agentID+"/log"+query, nil)
	req.SetPathValue("guild_id", guildID)
	req.SetPathValue("agent_id", agentID)
	if user != "" {
		req.Header.Set(effectiveUserHeader, user)
	}
	rec := httptest.NewRecorder()
	srv.handleGetAgentLog(rec, req)
	var body AgentLogResponse
	if rec.Code == http.StatusOK {
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	}
	return rec, body
}

func (f *logFixture) get(t *testing.T, user, guildID, agentID, query string) (*httptest.ResponseRecorder, AgentLogResponse) {
	return getLog(t, f.srv, user, guildID, agentID, query)
}

// write writes a segment as a node does.
func (f *logFixture) write(t *testing.T, org, guildID, agentID, launchID, nodeID string, at time.Time, texts ...string) {
	t.Helper()
	prefix, err := logstore.LaunchPrefix(org, guildID, agentID, launchID)
	require.NoError(t, err)
	var lines []logstore.Line
	for i, text := range texts {
		lines = append(lines, logstore.Line{At: at.Add(time.Duration(i) * time.Millisecond), Source: "agent_stdout", Text: text, NodeID: nodeID})
	}
	_, err = f.logs.WriteSegment(context.Background(), prefix+logstore.SegmentName(at.UnixNano()), lines)
	require.NoError(t, err)
}

func runningRecord(nodeID, logStore string, caps []string, running ...nodestate.RunningLaunch) nodestate.NodeRecord {
	return nodestate.NodeRecord{NodeID: nodeID, Capabilities: caps, LogStore: logStore, Running: running}
}

func TestAgentLog_WhoMayRead(t *testing.T) {
	t.Setenv("FORGE_IDENTITY_MODE", "external")
	f := newLogFixture(t)
	require.NoError(t, f.db.AddUserToGuild("g1", "bob"))
	cases := []struct {
		user, guild, agent string
		want               int
	}{
		{"alice", "g1", "worker", http.StatusOK},          // the creator
		{"bob", "g1", "worker", http.StatusOK},            // a participant: a member of the guild
		{"bob", "g1", "upa-alice", http.StatusForbidden},  // another participant's own agent
		{"alice", "g1", "upa-alice", http.StatusOK},       // her own agent
		{"dave", "g1", "worker", http.StatusNotFound},     // an organization member who isn't in the chat
		{"", "g1", "worker", http.StatusForbidden},        // no caller
		{"alice", "g2", "worker", http.StatusNotFound},    // another person's guild
		{"alice", "g1", "elsewhere", http.StatusNotFound}, // not this guild's agent
		{"alice", "nope", "worker", http.StatusNotFound},  // no such guild
	}
	for _, c := range cases {
		rec, _ := f.get(t, c.user, c.guild, c.agent, "")
		assert.Equal(t, c.want, rec.Code, "%s reading %s/%s", c.user, c.guild, c.agent)
	}
}

// Any replica answers from the store: one that isn't leader, and a server just restarted, with no
// node running the launch any more. A retried launch's lines from its earlier node come too.
func TestAgentLog_AnyReplicaReadsTheStore(t *testing.T) {
	f := newLogFixture(t)
	t0 := time.Now().UTC()
	launchID := launchevents.NewLaunchIDAt(t0)
	f.write(t, "org1", "g1", "worker", launchID, "n1", t0, "first attempt failed")
	f.write(t, "org1", "g1", "worker", launchID, "n2", t0.Add(time.Second), "second attempt runs")

	follower := f.replica(t, fakeLeadership{leader: false, addr: "http://leader.invalid", live: true})
	restarted := f.replica(t, nil)
	for _, srv := range []*Server{f.srv, follower, restarted} {
		rec, body := getLog(t, srv, "alice", "g1", "worker", "")
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, launchID, body.LaunchID)
		require.Len(t, body.Lines, 2)
		assert.Equal(t, "first attempt failed", body.Lines[0].Text, "oldest first")
		assert.Equal(t, "n1", body.Lines[0].NodeID)
		assert.Equal(t, "second attempt runs", body.Lines[1].Text)
		assert.Empty(t, body.Reason)
	}
}

func TestAgentLog_LatestLaunchAndLimit(t *testing.T) {
	f := newLogFixture(t)
	t0 := time.Now().UTC()
	older := launchevents.NewLaunchIDAt(t0.Add(-time.Hour))
	newer := launchevents.NewLaunchIDAt(t0)
	f.write(t, "org1", "g1", "worker", older, "n1", t0.Add(-time.Hour), "old launch")
	f.write(t, "org1", "g1", "worker", newer, "n1", t0, "a", "b", "c")

	_, body := f.get(t, "alice", "g1", "worker", "?limit=2")
	assert.Equal(t, newer, body.LaunchID)
	require.Len(t, body.Lines, 2)
	assert.Equal(t, "b", body.Lines[0].Text)
	assert.Equal(t, "c", body.Lines[1].Text, "newest last")
	assert.Equal(t, 1, body.Dropped)

	_, body = f.get(t, "alice", "g1", "worker", "?launch_id="+older)
	require.Len(t, body.Lines, 1)
	assert.Equal(t, "old launch", body.Lines[0].Text, "an ended launch within retention")

	rec, _ := f.get(t, "alice", "g1", "worker", "?launch_id=..%2Fg2")
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
}

// Only the path's guild and agent are read: a launch of another guild's agent with the same id
// isn't reached through this guild's path.
func TestAgentLog_OnlyThisGuildsAgent(t *testing.T) {
	f := newLogFixture(t)
	t0 := time.Now().UTC()
	other := launchevents.NewLaunchIDAt(t0)
	f.write(t, "org1", "g2", "worker", other, "n1", t0, "carol's chat")
	_, body := f.get(t, "alice", "g1", "worker", "?launch_id="+other)
	assert.Empty(t, body.Lines)
	_, body = f.get(t, "alice", "g1", "worker", "")
	assert.Empty(t, body.Lines)
	assert.Equal(t, agentLogNoLaunch, body.Reason)
}

func TestAgentLog_SaysWhyThereAreNoLines(t *testing.T) {
	f := newLogFixture(t)
	_, body := f.get(t, "alice", "g1", "worker", "")
	assert.Equal(t, agentLogNoLaunch, body.Reason, "a waiting row has no launch")

	past := launchevents.NewLaunchIDAt(time.Now().Add(-logstore.Retention - time.Hour))
	_, body = f.get(t, "alice", "g1", "worker", "?launch_id="+past)
	assert.Equal(t, agentLogNotRetained, body.Reason)
	assert.Empty(t, body.Lines)

	fresh := launchevents.NewLaunchIDAt(time.Now())
	_, body = f.get(t, "alice", "g1", "worker", "?launch_id="+fresh)
	assert.Empty(t, body.Reason, "a launch with no segments yet")
	assert.Equal(t, fresh, body.LaunchID)

	running := nodestate.RunningLaunch{GuildID: "g1", AgentID: "worker", LaunchID: fresh, State: nodestate.StateRunning}
	older := f.replica(t, nil, runningRecord("old-node", "", []string{protocol.LaunchCausesCapability}, running))
	_, body = getLog(t, older, "alice", "g1", "worker", "?launch_id="+fresh)
	assert.Equal(t, agentLogUnsupported, body.Reason, "a node without log_store")
	_, body = getLog(t, older, "alice", "g1", "worker", "")
	assert.Equal(t, agentLogUnsupported, body.Reason, "the agent's current launch, from the node records")

	elsewhere := f.replica(t, nil, runningRecord("n9", "s3://other-bucket/logs", []string{protocol.LogStoreCapability}, running))
	_, body = getLog(t, elsewhere, "alice", "g1", "worker", "?launch_id="+fresh)
	assert.Equal(t, agentLogStoreMismatch, body.Reason, "a node writing another store")

	same := f.replica(t, nil, runningRecord("n1", f.logs.Location(), []string{protocol.LogStoreCapability}, running))
	_, body = getLog(t, same, "alice", "g1", "worker", "?launch_id="+fresh)
	assert.Empty(t, body.Reason)
}

// The leader sweeps the store hourly: a launch's segments and a preparation's files go 7 days
// after they end; a follower sweeps nothing.
func TestSweepLogStore_LeaderOnly(t *testing.T) {
	f := newLogFixture(t)
	t0 := time.Now().UTC()
	launchID := launchevents.NewLaunchIDAt(t0)
	f.write(t, "org1", "g1", "worker", launchID, "n1", t0, "x")
	key, err := logstore.PreparationKey("prep_1", "n1", "python_runtime")
	require.NoError(t, err)
	require.NoError(t, f.logs.WriteText(context.Background(), key, []string{"Prepared"}))

	follower := f.replica(t, fakeLeadership{leader: false})
	follower.sweepLogStore(context.Background(), t0.Add(logstore.Retention+time.Hour))
	_, found, _ := f.logs.ReadText(context.Background(), key)
	assert.True(t, found, "a follower doesn't sweep")

	f.srv.sweepLogStore(context.Background(), t0.Add(logstore.Retention-time.Hour))
	_, found, _ = f.logs.ReadText(context.Background(), key)
	assert.True(t, found, "within retention")

	f.srv.sweepLogStore(context.Background(), t0.Add(logstore.Retention+time.Hour))
	_, found, _ = f.logs.ReadText(context.Background(), key)
	assert.False(t, found)
	_, body := f.get(t, "alice", "g1", "worker", "?launch_id="+launchID)
	assert.Empty(t, body.Lines)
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
