package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const agentActivityUpdateFormat = "rustic_ai.core.guild.agent_ext.mixins.health.AgentActivityUpdate"

// dialAs opens a socket through the whole router as user, in org-1, as a hosted front end does.
func dialAs(t *testing.T, ts *httptest.Server, user, path string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	header := http.Header{}
	header.Set(effectiveUserHeader, user)
	header.Set(effectiveOrgHeader, "org-1")
	return websocket.DefaultDialer.Dial(strings.Replace(ts.URL, "http://", "ws://", 1)+path, header)
}

// readFormat reads the socket until a message whose format (canonical or proxy-compat) is want.
func readFormat(t *testing.T, conn *websocket.Conn, want string) map[string]interface{} {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		require.NoError(t, conn.SetReadDeadline(deadline))
		_, raw, err := conn.ReadMessage()
		require.NoError(t, err, "waiting for %s", want)
		var msg map[string]interface{}
		require.NoError(t, json.Unmarshal(raw, &msg))
		if msg["format"] == want {
			return msg
		}
	}
}

// Activity rides the syscomms socket, so it stays under guild.open: a member receives the
// manager's AgentActivityUpdate (agentActivity on the proxy-compat socket, data unchanged),
// and a non-member gets 404 on the socket as before (launch-verdicts-and-agent-status.md,
// "How the manager publishes it").
func TestSysCommsAgentActivity_MembersOnly(t *testing.T) {
	t.Setenv("FORGE_IDENTITY_MODE", "external")
	f := newMembershipFixture(t)
	require.NoError(t, f.db.AddUserToGuild(memberGuild, "bob"))
	ts := httptest.NewServer(f.router)
	defer ts.Close()

	canonical, _, err := dialAs(t, ts, "bob", "/ws/guilds/"+memberGuild+"/syscomms/bob")
	require.NoError(t, err)
	defer func() { _ = canonical.Close() }()
	readFormat(t, canonical, "rustic_ai.core.guild.agent_ext.mixins.health.HealthCheckRequest")

	rr := f.as("bob", http.MethodGet, "/rustic/guilds/"+memberGuild+"/ws?user=Bob")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var session struct {
		WSID string `json:"wsId"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &session))
	proxy, _, err := dialAs(t, ts, "bob", "/rustic/ws/"+session.WSID+"/syscomms")
	require.NoError(t, err)
	defer func() { _ = proxy.Close() }()
	readFormat(t, proxy, "HealthCheckRequest")

	conn, resp, err := dialAs(t, ts, "carol", "/ws/guilds/"+memberGuild+"/syscomms/carol")
	require.Error(t, err, "a non-member opened the socket")
	if conn != nil {
		_ = conn.Close()
	}
	require.NotNil(t, resp)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	rr = f.as("carol", http.MethodGet, "/rustic/guilds/"+memberGuild+"/ws?user=Carol")
	assert.Equal(t, http.StatusNotFound, rr.Code, "a non-member gets no proxy-compat session")

	payload := `{"activity":{"worker":{"kind":"working","since":"2026-12-14T10:00:00.123Z","reason":null}},"generated_at":"2026-12-14T10:00:01.000Z"}`
	gen, _ := protocol.NewGemstoneGenerator(0)
	id, _ := gen.Generate(protocol.PriorityNormal)
	require.NoError(t, f.srv.msgClient.PublishMessage(context.Background(), memberGuild, "guild_activity_topic", &protocol.Message{
		ID: id.ToInt(), Format: agentActivityUpdateFormat, Payload: json.RawMessage(payload),
	}))

	got := readFormat(t, canonical, agentActivityUpdateFormat)
	gotPayload, err := json.Marshal(got["payload"])
	require.NoError(t, err)
	assert.JSONEq(t, payload, string(gotPayload))

	shaped := readFormat(t, proxy, "agentActivity")
	gotData, err := json.Marshal(shaped["data"])
	require.NoError(t, err)
	assert.JSONEq(t, payload, string(gotData))
}
