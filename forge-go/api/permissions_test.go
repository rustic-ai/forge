package api

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// guildRoutePermissions is every guild-scoped route the router mounts (the
// /rustic copies included, under the same key) and the permission it needs.
// A guild route the router mounts that isn't here fails
// TestPermissions_EveryGuildRouteNamesAPermission.
var guildRoutePermissions = map[string]Permission{
	"GET /api/guilds/:guild_id":                                     PermissionGuildOpen,
	"DELETE /api/guilds/:guild_id":                                  PermissionGuildDelete,
	"GET /api/guilds/:guild_id/agents/:agent_id/files/":             PermissionGuildOpen,
	"POST /api/guilds/:guild_id/agents/:agent_id/files/":            PermissionGuildFilesWrite,
	"DELETE /api/guilds/:guild_id/agents/:agent_id/files/:filename": PermissionGuildFilesWrite,
	"GET /api/guilds/:guild_id/agents/:agent_id/files/:filename":    PermissionGuildOpen,
	"GET /api/guilds/:guild_id/agents/:agent_id/log":                PermissionGuildOpen,
	"POST /api/guilds/:guild_id/agents/:agent_id/remove":            PermissionGuildAgentsManage,
	"GET /api/guilds/:guild_id/app":                                 PermissionGuildOpen,
	"GET /api/guilds/:guild_id/files/":                              PermissionGuildOpen,
	"POST /api/guilds/:guild_id/files/":                             PermissionGuildFilesWrite,
	"DELETE /api/guilds/:guild_id/files/:filename":                  PermissionGuildFilesWrite,
	"GET /api/guilds/:guild_id/files/:filename":                     PermissionGuildOpen,
	"POST /api/guilds/:guild_id/relaunch":                           PermissionGuildRelaunch,
	"POST /api/guilds/:guild_id/retry":                              PermissionGuildRetry,
	"GET /api/guilds/:guild_id/sbom":                                PermissionGuildOpen,
	"POST /api/guilds/:guild_id/stop":                               PermissionGuildStop,
	"POST /api/guilds/:guild_id/upgrade":                            PermissionGuildUpdate,
	"POST /api/guilds/:guild_id/upgrade/plan":                       PermissionGuildUpdate,
	"GET /api/guilds/:guild_id/upgrades":                            PermissionGuildOpen,
	"DELETE /api/guilds/:guild_id/upgrades/:upgrade_id":             PermissionGuildUpdate,
	"GET /api/guilds/:guild_id/upgrades/:upgrade_id":                PermissionGuildOpen,
	"POST /api/guilds/:guild_id/upgrades/:upgrade_id/apply":         PermissionGuildUpdate,
	"GET /api/guilds/:guild_id/:user_id/messages":                   PermissionGuildOpen,
	"GET /catalog/guilds/:guild_id/blueprints/":                     PermissionGuildOpen,
	"GET /catalog/guilds/:guild_id/users":                           PermissionGuildOpen,
	"POST /catalog/guilds/:guild_id/users/:user_id":                 PermissionGuildMembersManage,
	"DELETE /catalog/guilds/:guild_id/users/:user_id":               PermissionGuildMembersManage,
	"GET /addons/boards/":                                           PermissionGuildOpen,
	"POST /addons/boards/":                                          PermissionGuildBoardsWrite,
	"GET /addons/boards/:board_id/messages":                         PermissionGuildOpen,
	"POST /addons/boards/:board_id/messages":                        PermissionGuildBoardsWrite,
	"DELETE /addons/boards/:board_id/messages/:message_id":          PermissionGuildBoardsWrite,
	"GET /ws/guilds/:id/usercomms/:user_id/:user_name":              PermissionGuildOpen,
	"GET /ws/guilds/:id/syscomms/:user_id":                          PermissionGuildOpen,
	"GET /rustic/guilds/:guild_id/ws":                               PermissionGuildOpen,
	"GET /rustic/observe/guilds/:guild_id/messages/:msg_id/spans":   PermissionGuildOpen,
}

// guildScopedRoute reports whether a mounted route acts on one guild, and the
// key it has in guildRoutePermissions.
func guildScopedRoute(method, path string) (string, bool) {
	for _, outside := range []string{"/manager/", "/internal/", "/api/quotas/"} {
		if strings.HasPrefix(path, outside) {
			return "", false
		}
	}
	if !strings.Contains(path, "/guilds/:") && !strings.Contains(path, "/boards") {
		return "", false
	}
	key := strings.TrimPrefix(path, "/rustic")
	if strings.HasPrefix(path, "/rustic/guilds/") || strings.HasPrefix(path, "/rustic/observe/") {
		key = path
	}
	return method + " " + key, true
}

// routeRequest fills a mounted route's path for user against memberGuild and
// boardID, with the body the route reads.
func routeRequest(path, user, boardID string) (string, string) {
	replacer := strings.NewReplacer(
		":guild_id", memberGuild, ":id", memberGuild, ":agent_id", "worker", ":filename", "notes.txt",
		":upgrade_id", "u1", ":board_id", boardID, ":message_id", "m1", ":msg_id", "m1", ":user_name", "Someone",
	)
	filled := path
	if strings.HasPrefix(strings.TrimPrefix(path, "/rustic"), "/catalog/guilds/") {
		filled = strings.ReplaceAll(filled, ":user_id", "dave")
	}
	filled = replacer.Replace(strings.ReplaceAll(filled, ":user_id", user))
	body := "{}"
	switch {
	case strings.HasSuffix(filled, "/addons/boards/"):
		filled += "?guild_id=" + memberGuild
		body = `{"guild_id":"` + memberGuild + `","name":"Board"}`
	case strings.HasSuffix(filled, "/messages") && strings.Contains(filled, "/addons/boards/"):
		body = `{"message_id":"m1"}`
	case strings.HasSuffix(filled, "/ws"):
		filled += "?user=Someone"
	}
	// Some routes still take the caller in the query (the contract requires
	// it on the guild app and its updates); it may name only the caller.
	sep := "?"
	if strings.Contains(filled, "?") {
		sep = "&"
	}
	return filled + sep + "user_id=" + user + "&org_id=org-1", body
}

func (f *membershipFixture) send(user, method, path, body string, extra ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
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

func refusedPermission(t *testing.T, rr *httptest.ResponseRecorder) Permission {
	t.Helper()
	var body PermissionRefused
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body), rr.Body.String())
	assert.NotEmpty(t, body.Detail)
	return body.Permission
}

func (f *membershipFixture) createBoard(t *testing.T) string {
	t.Helper()
	board := &store.Board{GuildID: memberGuild, Name: "Board", CreatedBy: "alice"}
	require.NoError(t, f.db.CreateBoard(board))
	return board.ID
}

// Walks the router Forge serves (contract routes, sockets, /rustic copies),
// with a store, as a hosted front end would call it: every guild-scoped route
// names a permission; a caller who can't open the guild gets 404; a
// participant gets 403 naming each creator permission and through the rest;
// the creator gets through every one.
func TestPermissions_EveryGuildRouteNamesAPermission(t *testing.T) {
	t.Setenv("FORGE_IDENTITY_MODE", "external")
	f := newMembershipFixture(t)
	require.NoError(t, f.db.AddUserToGuild(memberGuild, "bob"))
	boardID := f.createBoard(t)

	seen := map[string]bool{}
	for _, route := range f.router.Routes() {
		key, ok := guildScopedRoute(route.Method, route.Path)
		if !ok {
			continue
		}
		permission, named := guildRoutePermissions[key]
		if !assert.True(t, named, "guild route %s %s names no permission in the test's table", route.Method, route.Path) {
			continue
		}
		seen[key] = true

		path, body := routeRequest(route.Path, "carol", boardID)
		rr := f.send("carol", route.Method, path, body)
		assert.Equal(t, http.StatusNotFound, rr.Code, "stranger %s %s: %s", route.Method, path, rr.Body.String())

		path, body = routeRequest(route.Path, "bob", boardID)
		rr = f.send("bob", route.Method, path, body)
		if roleHolds(RoleParticipant, permission) {
			assert.True(t, opened(rr), "participant %s %s: %d %s", route.Method, path, rr.Code, rr.Body.String())
		} else if assert.Equal(t, http.StatusForbidden, rr.Code, "participant %s %s: %s", route.Method, path, rr.Body.String()) {
			assert.Equal(t, permission, refusedPermission(t, rr), "%s %s", route.Method, path)
		}

		path, body = routeRequest(route.Path, "alice", boardID)
		rr = f.send("alice", route.Method, path, body)
		assert.True(t, opened(rr), "creator %s %s: %d %s", route.Method, path, rr.Code, rr.Body.String())
	}
	for key := range guildRoutePermissions {
		assert.True(t, seen[key], "the router no longer mounts %s", key)
	}
}

func guildPermissionsOf(t *testing.T, f *membershipFixture, user string) []Permission {
	t.Helper()
	rr := f.send(user, http.MethodGet, "/api/guilds/"+memberGuild, "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var body struct {
		Permissions []Permission `json:"permissions"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	require.NotNil(t, body.Permissions, rr.Body.String())
	return body.Permissions
}

// Hosted: a participant holds guild.open and the writes, and none of the
// creator's; the creator holds the rest that hosted Forge accepts, which
// leaves out guild.delete and guild.update (501 there).
func TestPermissions_Hosted_GuildPermissionsByRole(t *testing.T) {
	t.Setenv("FORGE_IDENTITY_MODE", "external")
	f := newMembershipFixture(t)
	require.NoError(t, f.db.AddUserToGuild(memberGuild, "bob"))

	participant := guildPermissionsOf(t, f, "bob")
	assert.Equal(t, []Permission{PermissionGuildOpen, PermissionGuildFilesWrite, PermissionGuildBoardsWrite}, participant)
	for _, permission := range rolePermissions[RoleCreator] {
		if !roleHolds(RoleParticipant, permission) {
			assert.NotContains(t, participant, permission)
		}
	}

	creator := guildPermissionsOf(t, f, "alice")
	assert.Equal(t, []Permission{
		PermissionGuildOpen, PermissionGuildFilesWrite, PermissionGuildBoardsWrite, PermissionGuildRelaunch,
		PermissionGuildRetry, PermissionGuildStop, PermissionGuildAgentsManage, PermissionGuildMembersManage,
	}, creator)
	assert.NotContains(t, creator, PermissionGuildDelete)
	assert.NotContains(t, creator, PermissionGuildUpdate)

	// The routes Forge refuses for everyone answer 501 to the creator, and
	// name the permission to a participant.
	rr := f.send("alice", http.MethodDelete, "/api/guilds/"+memberGuild, "")
	assert.Equal(t, http.StatusNotImplemented, rr.Code, rr.Body.String())
	rr = f.send("bob", http.MethodDelete, "/api/guilds/"+memberGuild, "")
	require.Equal(t, http.StatusForbidden, rr.Code)
	assert.Equal(t, PermissionGuildDelete, refusedPermission(t, rr))
	rr = f.send("alice", http.MethodPost, "/api/guilds/"+memberGuild+"/upgrade/plan?user_id=alice&org_id=org-1", "{}")
	assert.Equal(t, http.StatusNotImplemented, rr.Code, rr.Body.String())
}

// Local identity mode, as Studio runs Forge: the local user holds every guild
// permission this Forge accepts, and the organization's.
func TestPermissions_Local_HoldsEveryAcceptedPermission(t *testing.T) {
	t.Setenv("FORGE_IDENTITY_MODE", "local")
	setTestLocalIdentity(t)
	f := newMembershipFixture(t)

	for _, user := range []string{"", "carol"} {
		assert.Equal(t, rolePermissions[RoleCreator], guildPermissionsOf(t, f, user))
	}
	rr := f.send("", http.MethodGet, "/api/me/permissions", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.JSONEq(t, `{"permissions":["org.effects.manage","org.dependencies.manage","org.integrations.manage","org.services.share"]}`, rr.Body.String())

	// Delete takes the caller, not a query naming them.
	rr = f.send("", http.MethodDelete, "/api/guilds/"+memberGuild, "")
	assert.NotEqual(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	rr = f.send("", http.MethodDelete, "/api/guilds/"+memberGuild+"?user_id=carol&org_id=local-org-123", "")
	assert.Equal(t, http.StatusForbidden, rr.Code, "the query may name only the caller")
}

// GET /api/me/permissions: org.effects.manage for an organization admin the
// front end vouches for under FORGE_TRUST_ROLE_HEADER, nothing otherwise; a
// request without identity headers is refused.
func TestPermissions_Hosted_MyPermissions(t *testing.T) {
	t.Setenv("FORGE_IDENTITY_MODE", "external")
	f := newMembershipFixture(t)
	mine := func(extra ...string) *httptest.ResponseRecorder {
		return f.send("alice", http.MethodGet, "/api/me/permissions", "", extra...)
	}

	rr := mine(effectiveRoleHeader, roleOrgAdmin)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.JSONEq(t, `{"permissions":[]}`, rr.Body.String(), "the role header isn't honoured unless trusted")

	t.Setenv(trustRoleHeaderEnv, "1")
	assert.JSONEq(t, `{"permissions":["org.effects.manage","org.dependencies.manage","org.integrations.manage","org.services.share"]}`, mine(effectiveRoleHeader, roleOrgAdmin).Body.String())
	assert.JSONEq(t, `{"permissions":[]}`, mine().Body.String())
	assert.JSONEq(t, `{"permissions":["org.effects.manage","org.dependencies.manage","org.integrations.manage","org.services.share"]}`, f.send("alice", http.MethodGet, "/rustic/api/me/permissions", "", effectiveRoleHeader, roleOrgAdmin).Body.String())

	rr = f.send("", http.MethodGet, "/api/me/permissions", "")
	assert.Equal(t, http.StatusForbidden, rr.Code)
}

// Recording or withdrawing the organization's agreement without
// org.effects.manage is refused naming it.
func TestPermissions_Hosted_OrgAgreementNamesThePermission(t *testing.T) {
	t.Setenv("FORGE_IDENTITY_MODE", "external")
	f := newMembershipFixture(t)
	body := `{"scope":"org","source_kind":"implementation","source_id":"com.example.x","effect_id":"opens-window","declaration_sha256":"` + strings.Repeat("a", 64) + `"}`
	rr := f.send("alice", http.MethodPost, "/api/effect-agreements", body)
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	assert.Equal(t, PermissionOrgEffectsManage, refusedPermission(t, rr))
}

func uploadAs(t *testing.T, f *membershipFixture, user, path string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	part, err := writer.CreateFormFile("file", "notes.txt")
	require.NoError(t, err)
	_, err = part.Write([]byte("hello"))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	req := httptest.NewRequest(http.MethodPost, path, &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set(effectiveUserHeader, user)
	req.Header.Set(effectiveOrgHeader, "org-1")
	rr := httptest.NewRecorder()
	f.router.ServeHTTP(rr, req)
	return rr
}

// A participant uploads and deletes guild files and agent files, any
// member's included, and edits boards.
func TestPermissions_Hosted_ParticipantWritesFilesAndBoards(t *testing.T) {
	t.Setenv("FORGE_IDENTITY_MODE", "external")
	f := newMembershipFixture(t)
	const filesGuild = "files-guild"
	require.NoError(t, f.db.CreateGuild(&store.GuildModel{
		ID: filesGuild, Name: "Files", Description: "d", OrganizationID: "org-1", CreatedBy: "alice", BackendConfig: store.JSONB{},
		DependencyMap: store.JSONB{"filesystem": map[string]any{
			"class_name": "rustic_ai.core.guild.agent_ext.depends.filesystem.filesystem.FileSystemResolver",
			"properties": map[string]any{"path_base": t.TempDir(), "protocol": "file", "storage_options": map[string]any{"auto_mkdir": true}},
		}},
		Status: store.GuildStatusRunning,
	}))
	require.NoError(t, f.db.AddUserToGuild(filesGuild, "bob"))
	require.NoError(t, f.db.AddUserToGuild(memberGuild, "bob"))

	for _, files := range []string{"/api/guilds/" + filesGuild + "/files/", "/api/guilds/" + filesGuild + "/agents/worker/files/"} {
		rr := uploadAs(t, f, "alice", files)
		require.Less(t, rr.Code, 300, "creator upload %s: %s", files, rr.Body.String())
		rr = f.send("bob", http.MethodDelete, files+"notes.txt", "")
		require.Less(t, rr.Code, 300, "participant deletes the creator's file %s: %s", files, rr.Body.String())
		rr = uploadAs(t, f, "bob", files)
		require.Less(t, rr.Code, 300, "participant upload %s: %s", files, rr.Body.String())
	}

	rr := f.send("bob", http.MethodPost, "/addons/boards/", `{"guild_id":"`+memberGuild+`","name":"Notes"}`)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	var created map[string]string
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &created))
	board := "/addons/boards/" + created["id"] + "/messages"
	rr = f.send("bob", http.MethodPost, board, `{"message_id":"m1"}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	rr = f.send("bob", http.MethodDelete, board+"/m1", "")
	require.Less(t, rr.Code, 300, rr.Body.String())
}

func guildIDsIn(t *testing.T, rr *httptest.ResponseRecorder) []string {
	t.Helper()
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var rows []struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &rows))
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	slices.Sort(ids)
	return ids
}

// The guild lists take the caller: another user's id is refused, and the
// organization's list leaves out guilds the caller can't open.
func TestPermissions_Hosted_GuildListsTakeTheCaller(t *testing.T) {
	t.Setenv("FORGE_IDENTITY_MODE", "external")
	f := newMembershipFixture(t)
	require.NoError(t, f.db.CreateGuild(&store.GuildModel{
		ID: "carol-guild", Name: "Carol's", Description: "d", OrganizationID: "org-1", CreatedBy: "carol",
		BackendConfig: store.JSONB{}, DependencyMap: store.JSONB{}, Status: store.GuildStatusRunning,
	}))
	require.NoError(t, f.db.AddUserToGuild("carol-guild", "carol"))
	require.NoError(t, f.db.AddUserToGuild(memberGuild, "alice"))

	for _, prefix := range []string{"", "/rustic"} {
		rr := f.send("bob", http.MethodGet, prefix+"/catalog/users/alice/guilds/", "")
		assert.Equal(t, http.StatusForbidden, rr.Code, "another user's chats: %s", rr.Body.String())
		assert.Equal(t, []string{memberGuild}, guildIDsIn(t, f.send("alice", http.MethodGet, prefix+"/catalog/users/alice/guilds/", "")))
		rr = f.send("alice", http.MethodGet, prefix+"/catalog/users/alice/guilds/?org_id=org-2", "")
		assert.Equal(t, http.StatusForbidden, rr.Code, "another organization: %s", rr.Body.String())

		orgList := prefix + "/catalog/organizations/org-1/guilds/"
		assert.Equal(t, []string{memberGuild}, guildIDsIn(t, f.send("alice", http.MethodGet, orgList, "")))
		assert.Equal(t, []string{"carol-guild"}, guildIDsIn(t, f.send("carol", http.MethodGet, orgList, "")))
		assert.Empty(t, guildIDsIn(t, f.send("bob", http.MethodGet, orgList, "")))
		rr = f.send("alice", http.MethodGet, prefix+"/catalog/organizations/org-2/guilds/", "")
		assert.Equal(t, http.StatusForbidden, rr.Code, "another organization: %s", rr.Body.String())
	}

	require.NoError(t, f.db.AddUserToGuild(memberGuild, "bob"))
	assert.Equal(t, []string{memberGuild}, guildIDsIn(t, f.send("bob", http.MethodGet, "/catalog/organizations/org-1/guilds/", "")))
}

// Local identity mode: the user list takes only the local user, and the
// organization's list holds every guild.
func TestPermissions_Local_GuildLists(t *testing.T) {
	t.Setenv("FORGE_IDENTITY_MODE", "local")
	setTestLocalIdentity(t)
	f := newMembershipFixture(t)
	rr := f.send("", http.MethodGet, "/catalog/users/someone-else/guilds/", "")
	assert.Equal(t, http.StatusForbidden, rr.Code)
	rr = f.send("", http.MethodGet, "/catalog/users/local-user-123/guilds/", "")
	assert.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, []string{memberGuild}, guildIDsIn(t, f.send("", http.MethodGet, "/catalog/organizations/local-org-123/guilds/", "")))
}

// can_update and can_manage stay for one release, computed from the table.
func TestPermissions_LegacyFlagsStay(t *testing.T) {
	t.Setenv("FORGE_IDENTITY_MODE", "external")
	t.Setenv(trustRoleHeaderEnv, "1")
	f := newMembershipFixture(t)
	require.NoError(t, f.db.AddUserToGuild(memberGuild, "bob"))

	agreements := "/api/effect-agreements?source_kind=implementation&source_id=com.example.x"
	assert.Contains(t, f.send("alice", http.MethodGet, agreements, "", effectiveRoleHeader, roleOrgAdmin).Body.String(), `"can_manage":true`)
	assert.Contains(t, f.send("bob", http.MethodGet, agreements, "").Body.String(), `"can_manage":false`)

}

// can_update is guild.update: held by the local user, and by no one on hosted
// Forge, where chat updates answer 501.
func TestPermissions_CanUpdateFollowsGuildUpdate(t *testing.T) {
	env := newUpgradeTestEnv(t)
	v1 := env.install(t, buildUpgradeTestApp(t, "0.1.0", []string{"Assistant"}, "helper-1", ""))
	env.launch(t, v1, "perm-guild")

	info := decodeJSON[GuildAppResponse](t, env.call(t, http.MethodGet, "/api/guilds/perm-guild/app", nil))
	assert.True(t, info.CanUpdate)

	t.Setenv("FORGE_IDENTITY_MODE", "external")
	req := httptest.NewRequest(http.MethodGet, "/api/guilds/perm-guild/app", nil)
	req.Header.Set(effectiveUserHeader, "user-1")
	req.Header.Set(effectiveOrgHeader, "org-1")
	rr := httptest.NewRecorder()
	env.mux.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), `"can_update":false`, "the creator on hosted Forge")
}
