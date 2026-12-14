package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// membershipFixture is a server, through its whole router, with one guild
// alice created in org-1.
type membershipFixture struct {
	srv    *Server
	db     store.Store
	router *gin.Engine
}

const memberGuild = "member-guild"

func newMembershipFixture(t *testing.T) *membershipFixture {
	t.Helper()
	t.Setenv("FORGE_ENABLE_PUBLIC_API", "true")
	t.Setenv("FORGE_ENABLE_UI_API", "true")
	gin.SetMode(gin.TestMode)
	srv, _, db, _, cleanup := setupTestServer(t)
	t.Cleanup(cleanup)
	guildID := memberGuild
	// In local identity mode the guild is the local organization's.
	org := "org-1"
	if local := os.Getenv(localOrganizationIDEnvVar); local != "" {
		org = local
	}
	require.NoError(t, db.CreateGuild(&store.GuildModel{
		ID: guildID, Name: "Chat", Description: "d", OrganizationID: org, CreatedBy: "alice",
		BackendConfig: store.JSONB{}, DependencyMap: store.JSONB{}, Status: store.GuildStatusRunning,
	}))
	for _, id := range []string{"worker", "upa-alice"} {
		require.NoError(t, db.CreateAgent(&store.AgentModel{
			ID: id, GuildID: &guildID, Name: id, ClassName: "rustic_ai.core.test.Agent", Status: store.AgentStatusRunning,
		}))
	}
	return &membershipFixture{srv: srv, db: db, router: srv.buildRouter()}
}

// as sends a request for user in org-1, as a hosted front end does. An empty
// user sends no identity headers.
func (f *membershipFixture) as(user, method, path string, extra ...string) *httptest.ResponseRecorder {
	var body *strings.Reader
	if method == http.MethodGet || method == http.MethodDelete {
		body = strings.NewReader("")
	} else {
		body = strings.NewReader("{}")
	}
	req := httptest.NewRequest(method, path, body)
	req.Header.Set("Content-Type", "application/json")
	if user != "" {
		req.Header.Set(effectiveUserHeader, user)
		req.Header.Set(effectiveOrgHeader, "org-1")
	}
	for i := 0; i+1 < len(extra); i += 2 {
		req.Header.Set(extra[i], extra[i+1])
	}
	rr := httptest.NewRecorder()
	f.router.ServeHTTP(rr, req)
	return rr
}

// memberRoutes open a guild: its creator and members may, anyone else gets 404.
var memberRoutes = []struct{ method, path string }{
	{http.MethodGet, "/api/guilds/" + memberGuild},
	{http.MethodGet, "/rustic/api/guilds/" + memberGuild},
	{http.MethodGet, "/api/guilds/" + memberGuild + "/files/"},
	{http.MethodGet, "/rustic/api/guilds/" + memberGuild + "/files/"},
	{http.MethodGet, "/api/guilds/" + memberGuild + "/agents/worker/files/"},
	{http.MethodGet, "/api/guilds/" + memberGuild + "/agents/worker/log"},
	{http.MethodGet, "/api/guilds/" + memberGuild + "/sbom"},
	{http.MethodGet, "/api/guilds/" + memberGuild + "/app?user_id={user}&org_id={org}"},
	{http.MethodGet, "/api/guilds/" + memberGuild + "/upgrades?user_id={user}&org_id={org}"},
	{http.MethodGet, "/catalog/guilds/" + memberGuild + "/users"},
	{http.MethodGet, "/catalog/guilds/" + memberGuild + "/blueprints/"},
	{http.MethodGet, "/rustic/guilds/" + memberGuild + "/ws?user=Someone"},
	{http.MethodGet, "/ws/guilds/" + memberGuild + "/syscomms/{user}"},
	{http.MethodGet, "/ws/guilds/" + memberGuild + "/usercomms/{user}/Someone"},
	{http.MethodGet, "/api/guilds/" + memberGuild + "/{user}/messages"},
}

// creatorRoutes act on a guild: a member gets 403, anyone else 404.
var creatorRoutes = []struct{ method, path string }{
	{http.MethodPost, "/api/guilds/" + memberGuild + "/relaunch"},
	{http.MethodPost, "/api/guilds/" + memberGuild + "/retry"},
	{http.MethodPost, "/api/guilds/" + memberGuild + "/stop"},
	{http.MethodPost, "/api/guilds/" + memberGuild + "/agents/worker/remove"},
	{http.MethodPost, "/api/guilds/" + memberGuild + "/upgrade/plan?user_id={user}&org_id={org}"},
	{http.MethodPost, "/api/guilds/" + memberGuild + "/upgrade?user_id={user}&org_id={org}"},
	{http.MethodPost, "/api/guilds/" + memberGuild + "/upgrades/u1/apply?user_id={user}&org_id={org}"},
	{http.MethodDelete, "/api/guilds/" + memberGuild + "/upgrades/u1?user_id={user}&org_id={org}"},
	{http.MethodPost, "/catalog/guilds/" + memberGuild + "/users/dave"},
	{http.MethodDelete, "/catalog/guilds/" + memberGuild + "/users/dave"},
	{http.MethodPost, "/rustic/catalog/guilds/" + memberGuild + "/users/dave"},
}

func forUser(path, user string) string {
	return strings.NewReplacer("{user}", user, "{org}", "org-1").Replace(path)
}

// forLocal fills a route for Forge's local identity.
func forLocal(path string) string {
	return strings.NewReplacer("{user}", "local-user-123", "{org}", "local-org-123").Replace(path)
}

// opened reports whether a request got past the membership check: the route
// then answers for itself (a guild with no blueprint answers 404 "blueprint
// not found", a socket without an upgrade 400).
func opened(rr *httptest.ResponseRecorder) bool {
	return rr.Code != http.StatusForbidden && !strings.Contains(rr.Body.String(), "guild not found")
}

// Hosted: A creates a chat and adds B. B opens it: its spec, history, files,
// agent logs and sockets. C, in the same organization, gets 404 on each.
func TestGuildMembership_Hosted_MembersOpenOthersGet404(t *testing.T) {
	t.Setenv("FORGE_IDENTITY_MODE", "external")
	f := newMembershipFixture(t)

	rr := f.as("bob", http.MethodPost, "/catalog/guilds/"+memberGuild+"/users/bob")
	assert.Equal(t, http.StatusNotFound, rr.Code, "a non-member can't add himself")
	rr = f.as("alice", http.MethodPost, "/catalog/guilds/"+memberGuild+"/users/bob")
	require.Less(t, rr.Code, 300, rr.Body.String())

	for _, route := range memberRoutes {
		for _, user := range []string{"alice", "bob"} {
			rr := f.as(user, route.method, forUser(route.path, user))
			assert.True(t, opened(rr), "%s %s %s: %d %s", user, route.method, route.path, rr.Code, rr.Body.String())
		}
		rr := f.as("carol", route.method, forUser(route.path, "carol"))
		assert.Equal(t, http.StatusNotFound, rr.Code, "carol %s %s", route.method, route.path)
		rr = f.as("", route.method, forUser(route.path, "carol"))
		assert.Equal(t, http.StatusForbidden, rr.Code, "no identity headers: %s %s", route.method, route.path)
	}

	// A path naming another user than the caller is refused, member or not.
	rr = f.as("bob", http.MethodGet, "/api/guilds/"+memberGuild+"/alice/messages")
	assert.Equal(t, http.StatusForbidden, rr.Code)
	rr = f.as("bob", http.MethodGet, "/ws/guilds/"+memberGuild+"/usercomms/alice/Alice")
	assert.Equal(t, http.StatusForbidden, rr.Code)

	// A guild that doesn't exist reads the same as one the caller isn't in.
	rr = f.as("carol", http.MethodGet, "/api/guilds/no-such-guild")
	assert.Equal(t, http.StatusNotFound, rr.Code)
}

// Hosted: a member gets 403 on every creator-only action; a non-member gets 404.
func TestGuildMembership_Hosted_CreatorOnlyActions(t *testing.T) {
	t.Setenv("FORGE_IDENTITY_MODE", "external")
	f := newMembershipFixture(t)
	require.NoError(t, f.db.AddUserToGuild(memberGuild, "bob"))

	for _, route := range creatorRoutes {
		rr := f.as("bob", route.method, forUser(route.path, "bob"))
		assert.Equal(t, http.StatusForbidden, rr.Code, "member %s %s: %s", route.method, route.path, rr.Body.String())
		rr = f.as("carol", route.method, forUser(route.path, "carol"))
		assert.Equal(t, http.StatusNotFound, rr.Code, "non-member %s %s", route.method, route.path)
	}
	// The creator gets past the check (each route then answers for itself).
	for _, path := range []string{"/relaunch", "/retry", "/stop", "/agents/worker/remove"} {
		rr := f.as("alice", http.MethodPost, "/api/guilds/"+memberGuild+path)
		assert.NotContains(t, []int{http.StatusNotFound, http.StatusForbidden}, rr.Code, "alice %s: %s", path, rr.Body.String())
	}
}

// The creator adds and removes members, and is never removed; GET members is
// open to members.
func TestGuildMembership_Hosted_Members(t *testing.T) {
	t.Setenv("FORGE_IDENTITY_MODE", "external")
	f := newMembershipFixture(t)

	require.Less(t, f.as("alice", http.MethodPost, "/catalog/guilds/"+memberGuild+"/users/bob").Code, 300)
	require.Less(t, f.as("alice", http.MethodPost, "/catalog/guilds/"+memberGuild+"/users/dave").Code, 300)

	rr := f.as("bob", http.MethodGet, "/catalog/guilds/"+memberGuild+"/users")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), "dave")

	rr = f.as("bob", http.MethodDelete, "/catalog/guilds/"+memberGuild+"/users/dave")
	assert.Equal(t, http.StatusForbidden, rr.Code, "a member can't remove another")
	rr = f.as("bob", http.MethodDelete, "/catalog/guilds/"+memberGuild+"/users/alice")
	assert.Equal(t, http.StatusForbidden, rr.Code)
	rr = f.as("alice", http.MethodDelete, "/catalog/guilds/"+memberGuild+"/users/alice")
	assert.Equal(t, http.StatusConflict, rr.Code, "the creator is never removed")
	rr = f.as("alice", http.MethodDelete, "/catalog/guilds/"+memberGuild+"/users/dave")
	require.Less(t, rr.Code, 300, rr.Body.String())

	rr = f.as("dave", http.MethodGet, "/api/guilds/"+memberGuild)
	assert.Equal(t, http.StatusNotFound, rr.Code, "a removed member no longer opens the chat")
}

// The organization admin role opens no one else's chat, trusted or not.
func TestGuildMembership_Hosted_RoleHeaderOpensNoChat(t *testing.T) {
	t.Setenv("FORGE_IDENTITY_MODE", "external")
	t.Setenv(trustRoleHeaderEnv, "1")
	f := newMembershipFixture(t)
	rr := f.as("carol", http.MethodGet, "/api/guilds/"+memberGuild, effectiveRoleHeader, roleOrgAdmin)
	assert.Equal(t, http.StatusNotFound, rr.Code)
	rr = f.as("carol", http.MethodPost, "/api/guilds/"+memberGuild+"/stop", effectiveRoleHeader, roleOrgAdmin)
	assert.Equal(t, http.StatusNotFound, rr.Code)
}

// The /rustic socket bootstrap's user is the caller on hosted Forge, not the
// display name a client sends.
func TestGuildMembership_Hosted_SocketBootstrapUserIsTheCaller(t *testing.T) {
	t.Setenv("FORGE_IDENTITY_MODE", "external")
	f := newMembershipFixture(t)
	require.NoError(t, f.db.AddUserToGuild(memberGuild, "bob"))

	rr := f.as("bob", http.MethodGet, "/rustic/guilds/"+memberGuild+"/ws?user=alice")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var body map[string]string
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	session, ok := f.srv.localUI.getWSSession(body["wsId"])
	require.True(t, ok)
	assert.Equal(t, "bob", session.userID)
	assert.Equal(t, "alice", session.user, "the display name is kept as given")
}

// Local identity mode, as Studio runs Forge: every request is the local user's,
// whatever headers it carries, and every guild-scoped route passes.
func TestGuildMembership_Local_EveryRoutePasses(t *testing.T) {
	t.Setenv("FORGE_IDENTITY_MODE", "local")
	setTestLocalIdentity(t)
	f := newMembershipFixture(t)

	for _, route := range memberRoutes {
		for _, user := range []string{"", "carol"} {
			rr := f.as(user, route.method, forLocal(route.path))
			assert.True(t, opened(rr), "%q %s %s: %d %s", user, route.method, route.path, rr.Code, rr.Body.String())
		}
	}
	for _, path := range []string{"/relaunch", "/retry", "/stop", "/agents/worker/remove"} {
		rr := f.as("carol", http.MethodPost, "/api/guilds/"+memberGuild+path)
		assert.NotContains(t, []int{http.StatusNotFound, http.StatusForbidden}, rr.Code, "%s: %s", path, rr.Body.String())
	}

	// The bootstrap's user is the local user, whatever header came with it.
	rr := f.as("carol", http.MethodGet, "/rustic/guilds/"+memberGuild+"/ws?user=Local")
	require.Equal(t, http.StatusOK, rr.Code)
	var body map[string]string
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	session, ok := f.srv.localUI.getWSSession(body["wsId"])
	require.True(t, ok)
	assert.Equal(t, "local-user-123", session.userID)
}
