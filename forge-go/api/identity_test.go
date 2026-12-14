package api

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// identityRoute is a route that takes who is asking from a body.
type identityRoute struct {
	name string
	// send sends body fields with headers.
	send func(t *testing.T, fields map[string]string, headers map[string]string) *httptest.ResponseRecorder
}

// identityRefusal reports whether the identity rule refused the request, as
// opposed to the route answering for itself.
func identityRefusal(rr *httptest.ResponseRecorder) bool {
	body := rr.Body.String()
	return rr.Code == http.StatusForbidden &&
		(strings.Contains(body, "names another") || strings.Contains(body, "X-Forge-Effective"))
}

// identityRoutes are the routes the identity rule must hold for: launch,
// preflight, launch preparation, app install, install preparation and
// POST /api/guilds. Each body names the user as user_id and the organization
// as org_id or organization_id, as its route reads them.
func identityRoutes(t *testing.T) []identityRoute {
	t.Helper()
	env, _ := installRouteEnv(t, func(_ string, request protocol.PrepareRuntimeRequest, _ int) []byte {
		return prepared(request)
	})
	env.mux.HandleFunc("POST /catalog/blueprints/{blueprint_id}/guilds/preparations", env.srv.handleCreateLaunchPreparation())
	env.mux.HandleFunc("POST /api/guilds", env.srv.HandleCreateGuild)
	// The server reads its local identity when it is made, as NewServer does.
	if identity, err := loadLocalIdentityFromEnvironment(); err == nil {
		env.srv.localUI = newLocalUIState(identity)
	}
	pkg := buildUpgradeTestApp(t, "0.1.0", []string{"Assistant"}, "helper-1", "")

	jsonRoute := func(name, path, orgField string, extra map[string]any) identityRoute {
		return identityRoute{name: name, send: func(t *testing.T, fields, headers map[string]string) *httptest.ResponseRecorder {
			body := map[string]any{}
			for k, v := range extra {
				body[k] = v
			}
			if v, ok := fields["user"]; ok {
				body["user_id"] = v
			}
			if v, ok := fields["org"]; ok {
				body[orgField] = v
			}
			raw, err := json.Marshal(body)
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
			req.Header.Set("Content-Type", "application/json")
			for k, v := range headers {
				req.Header.Set(k, v)
			}
			rr := httptest.NewRecorder()
			env.mux.ServeHTTP(rr, req)
			return rr
		}}
	}
	launch := map[string]any{"guild_name": "Chat"}
	return []identityRoute{
		jsonRoute("launch", "/catalog/blueprints/no-such-blueprint/guilds", "org_id", launch),
		jsonRoute("preflight", "/catalog/blueprints/no-such-blueprint/guilds/preflight", "org_id", launch),
		jsonRoute("launch preparation", "/catalog/blueprints/no-such-blueprint/guilds/preparations", "org_id", launch),
		jsonRoute("install preparation", "/catalog/apps/"+upgradeTestApp+"/0.1.0/preparations", "organization_id", nil),
		jsonRoute("create guild", "/api/guilds", "org_id", map[string]any{"spec": map[string]any{
			"name": "G", "description": "d", "agents": []any{map[string]any{"name": "A", "description": "a", "class_name": "rustic_ai.core.test.Agent"}},
		}}),
		{name: "install", send: func(t *testing.T, fields, headers map[string]string) *httptest.ResponseRecorder {
			data, err := pkg.Pack()
			require.NoError(t, err)
			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			part, _ := writer.CreateFormFile("file", pkg.Manifest.PackageFileName())
			_, _ = part.Write(data)
			_ = writer.WriteField("approve_access", "true")
			if v, ok := fields["user"]; ok {
				_ = writer.WriteField("user_id", v)
			}
			if v, ok := fields["org"]; ok {
				_ = writer.WriteField("organization_id", v)
			}
			_ = writer.Close()
			req := httptest.NewRequest(http.MethodPost, "/catalog/apps", &body)
			req.Header.Set("Content-Type", writer.FormDataContentType())
			for k, v := range headers {
				req.Header.Set(k, v)
			}
			rr := httptest.NewRecorder()
			env.mux.ServeHTTP(rr, req)
			return rr
		}},
	}
}

func caller(user, org string) map[string]string {
	return map[string]string{effectiveUserHeader: user, effectiveOrgHeader: org}
}

// Hosted: a request without identity headers is refused, and so is a body
// naming another user or organization. One naming the caller, or no one, is
// accepted.
func TestIdentityRule_Hosted(t *testing.T) {
	routes := identityRoutes(t)
	t.Setenv("FORGE_IDENTITY_MODE", "external")
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			rr := route.send(t, map[string]string{"user": "alice", "org": "org-1"}, nil)
			assert.True(t, identityRefusal(rr), "no headers: %d %s", rr.Code, rr.Body.String())
			rr = route.send(t, map[string]string{}, map[string]string{effectiveUserHeader: "alice"})
			assert.True(t, identityRefusal(rr), "no organization header: %d %s", rr.Code, rr.Body.String())

			rr = route.send(t, map[string]string{"user": "bob", "org": "org-1"}, caller("alice", "org-1"))
			assert.Equal(t, http.StatusForbidden, rr.Code, "another user: %s", rr.Body.String())
			assert.Contains(t, rr.Body.String(), "names another user")
			rr = route.send(t, map[string]string{"user": "alice", "org": "org-2"}, caller("alice", "org-1"))
			assert.Equal(t, http.StatusForbidden, rr.Code, "another organization: %s", rr.Body.String())
			assert.Contains(t, rr.Body.String(), "names another organization")

			rr = route.send(t, map[string]string{"user": "alice", "org": "org-1"}, caller("alice", "org-1"))
			assert.False(t, identityRefusal(rr), "naming the caller: %d %s", rr.Code, rr.Body.String())
			rr = route.send(t, map[string]string{}, caller("alice", "org-1"))
			assert.False(t, identityRefusal(rr), "naming no one: %d %s", rr.Code, rr.Body.String())
		})
	}
}

// Local identity mode: headers are ignored, a body naming the local user and
// organization (or no one) is accepted, and one naming another is refused.
func TestIdentityRule_Local(t *testing.T) {
	setTestLocalIdentity(t)
	routes := identityRoutes(t)
	t.Setenv("FORGE_IDENTITY_MODE", "local")
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			rr := route.send(t, map[string]string{"user": "local-user-123", "org": "local-org-123"}, caller("mallory", "org-9"))
			assert.False(t, identityRefusal(rr), "headers are ignored: %d %s", rr.Code, rr.Body.String())
			rr = route.send(t, map[string]string{}, nil)
			assert.False(t, identityRefusal(rr), "naming no one: %d %s", rr.Code, rr.Body.String())

			rr = route.send(t, map[string]string{"user": "mallory", "org": "local-org-123"}, caller("mallory", "local-org-123"))
			assert.Equal(t, http.StatusForbidden, rr.Code, "another user, even with a matching header: %s", rr.Body.String())
			rr = route.send(t, map[string]string{"user": "local-user-123", "org": "org-9"}, nil)
			assert.Equal(t, http.StatusForbidden, rr.Code, "another organization: %s", rr.Body.String())
		})
	}
}

// A query and a body naming different organizations are refused.
func TestIdentityRule_QueryAndBodyMustAgree(t *testing.T) {
	t.Setenv("FORGE_IDENTITY_MODE", "external")
	srv := &Server{}
	req := httptest.NewRequest(http.MethodPost, "/x?organization_id=org-2", nil)
	req.Header.Set(effectiveUserHeader, "alice")
	req.Header.Set(effectiveOrgHeader, "org-1")
	rr := httptest.NewRecorder()
	_, ok := srv.requestOrg(rr, req, "org-1")
	assert.False(t, ok)
	assert.Equal(t, http.StatusForbidden, rr.Code)
}

func TestIsOrgAdmin(t *testing.T) {
	srv := &Server{}
	request := func(headers map[string]string) *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		return req
	}
	admin := map[string]string{effectiveUserHeader: "alice", effectiveOrgHeader: "org-1", effectiveRoleHeader: roleOrgAdmin}

	t.Setenv("FORGE_IDENTITY_MODE", "local")
	assert.True(t, srv.isOrgAdmin(request(nil)), "the local user administers the local organization")

	t.Setenv("FORGE_IDENTITY_MODE", "external")
	t.Setenv(trustRoleHeaderEnv, "")
	assert.False(t, srv.isOrgAdmin(request(admin)), "the role header isn't honoured unless trusted")

	t.Setenv(trustRoleHeaderEnv, "1")
	assert.True(t, srv.isOrgAdmin(request(admin)))
	assert.False(t, srv.isOrgAdmin(request(map[string]string{effectiveUserHeader: "alice", effectiveOrgHeader: "org-1", effectiveRoleHeader: "member"})))
	assert.False(t, srv.isOrgAdmin(request(map[string]string{effectiveRoleHeader: roleOrgAdmin})), "a role needs a user and organization")
	assert.False(t, srv.isOrgAdmin(request(map[string]string{effectiveUserHeader: "alice", effectiveOrgHeader: "org-1"})))
}

func TestDeployment(t *testing.T) {
	t.Setenv("FORGE_IDENTITY_MODE", "local")
	assert.Equal(t, DeploymentDesktop, (&Server{}).WithBuiltInNode(true).Deployment())
	assert.Equal(t, DeploymentHosted, (&Server{}).Deployment(), "local identity without the built-in node")
	t.Setenv("FORGE_IDENTITY_MODE", "external")
	assert.Equal(t, DeploymentHosted, (&Server{}).WithBuiltInNode(true).Deployment())
}
