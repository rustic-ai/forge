package api

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

// readerHostRegistry gives the app's class a platform class_effects entry,
// as Forge's platform registry does for the Web Reader.
const readerHostRegistry = `class_effects:
  ` + testAppAgentClass + `:
    - id: browser-profile
      where: desktop
      summary: Reads web pages in its own browser on this computer.
    - id: browser-profile
      where: hosted
      summary: Reads web pages in a browser on the server.
entries: []
`

func (env *appTestEnv) uploadAs(t *testing.T, path string, version string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	data, err := buildTestApp(t, testAppOptions{version: version}).Pack()
	require.NoError(t, err)
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, _ := writer.CreateFormFile("file", "app.rustic")
	_, _ = part.Write(data)
	_ = writer.Close()
	req := httptest.NewRequest(http.MethodPost, path, &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	env.mux.ServeHTTP(rr, req)
	return rr
}

func appLaunchStatus(t *testing.T, db store.Store, owner, version string) string {
	t.Helper()
	srv := NewServer(db, nil, nil, nil, nil, ":0")
	spec := &protocol.GuildSpec{ID: "g-echo", Name: "Echo", Agents: []protocol.AgentSpec{{
		ID: "g-echo#echo", Name: "Echo", ClassName: testAppAgentClass, ForgeApp: &protocol.AppRef{ID: "com.example.echo", Version: version},
	}}}
	reg, err := srv.agentRegistry()
	require.NoError(t, err)
	requirements, err := launchEffectRequirements(db, reg, srv.Deployment(), spec, nil, nil, "org-1", effectContext{ownerID: owner})
	require.NoError(t, err)
	require.Len(t, requirements, 1, "%+v", requirements)
	assert.Equal(t, "com.example.echo:"+testAppAgentClass, requirements[0].Effect.SourceID)
	return requirements[0].Status
}

func TestInstallByAnOrganizationAdminAgreesForEveryone(t *testing.T) {
	env := newAppTestEnv(t, readerHostRegistry)
	t.Setenv("FORGE_IDENTITY_MODE", "local")

	// The review shows the agents' effects, on this deployment, and the scope
	// installing records.
	inspect := decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", buildTestApp(t, testAppOptions{}), installFields))
	require.Len(t, inspect.Effects, 1, "%+v", inspect.Effects)
	effect := inspect.Effects[0]
	assert.Equal(t, "browser-profile", effect.ID)
	assert.Equal(t, "com.example.echo:"+testAppAgentClass, effect.SourceID)
	assert.Equal(t, []string{"Echo"}, effect.AgentNames)
	assert.False(t, effect.Agreed)
	assert.Equal(t, store.EffectScopeOrg, inspect.EffectAgreementScope, "the local user is an organization admin")

	rr := env.upload(t, "/catalog/apps", buildTestApp(t, testAppOptions{}), installFields)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	rows, err := env.db.ListEffectAgreementsForSource("org-1", "agent", "com.example.echo:"+testAppAgentClass)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, store.EffectScopeOrg, rows[0].Scope)
	assert.Equal(t, "user-1", rows[0].AgreedBy)

	// Every user's launch is covered.
	assert.Equal(t, "configured", appLaunchStatus(t, env.db, "user-1", "1.0.0"))
	assert.Equal(t, "configured", appLaunchStatus(t, env.db, "someone-else", "1.0.0"))

	// An update whose effects are all agreed has none to agree.
	next := decodeJSON[AppInspectResponse](t, env.upload(t, "/catalog/apps/inspect", buildTestApp(t, testAppOptions{version: "1.1.0"}), installFields))
	require.NotNil(t, next.Upgrade)
	assert.Empty(t, next.Upgrade.EffectsToAgree)
	assert.True(t, next.Effects[0].Agreed)
}

// A member who isn't an organization admin reviews an app as themselves, and
// can't install it: install needs org.services.share, the organization admin
// role's (service-at-install.md, "Who may share"), so nothing is installed or
// agreed.
func TestInstallByAMemberIsRefusedAndAgreesToNothing(t *testing.T) {
	env := newAppTestEnv(t, readerHostRegistry)
	t.Setenv("FORGE_IDENTITY_MODE", "header")
	member := map[string]string{effectiveUserHeader: "user-1", effectiveOrgHeader: "org-1"}

	inspect := decodeJSON[AppInspectResponse](t, env.uploadAs(t, "/catalog/apps/inspect", "1.0.0", member))
	assert.Equal(t, store.EffectScopeUser, inspect.EffectAgreementScope)
	require.Len(t, inspect.Effects, 1)
	assert.Contains(t, inspect.Effects[0].Summary, "on the server", "a Forge without its built-in node is hosted")

	rr := env.uploadAs(t, "/catalog/apps", "1.0.0", member)
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	assert.Equal(t, PermissionOrgServicesShare, refusedPermission(t, rr))
	rows, err := env.db.ListEffectAgreementsForSource("org-1", "agent", "com.example.echo:"+testAppAgentClass)
	require.NoError(t, err)
	assert.Empty(t, rows)
	installs, err := env.db.ListAppInstalls()
	require.NoError(t, err)
	assert.Empty(t, installs)
}
