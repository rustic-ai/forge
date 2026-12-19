package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/oauth"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// providerIdP is a TLS identity provider on a loopback address: /as publishes
// RFC 8414 metadata with a registration endpoint and S256, /oidc publishes an
// OpenID configuration with neither, /plain publishes nothing, and /token
// issues a token to anyone.
func providerIdP(t *testing.T) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("/.well-known/oauth-authorization-server/as", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]any{
			"issuer": srv.URL + "/as", "authorization_endpoint": srv.URL + "/authorize", "token_endpoint": srv.URL + "/token",
			"registration_endpoint": srv.URL + "/register", "scopes_supported": []string{"read", "write"},
			"code_challenge_methods_supported": []string{"S256"},
		})
	})
	mux.HandleFunc("/oidc/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]any{"issuer": srv.URL + "/oidc", "authorization_endpoint": srv.URL + "/authorize", "token_endpoint": srv.URL + "/token"})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]any{"access_token": "tok", "token_type": "Bearer"})
	})
	srv = httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// storedProvidersServer is a hosted-identity server whose OAuth manager reads
// the organization's providers from its database. Its host file defines
// "shared" and the per-person "dragonscale".
func storedProvidersServer(t *testing.T, idp *httptest.Server) (*Server, store.Store) {
	t.Helper()
	s, db := profileSchemaServer(t)
	opts := []oauth.ManagerOption{oauth.WithProviderStore(oauthProviderSource{db: db})}
	if idp != nil {
		opts = append(opts, oauth.WithAllowPrivateAddresses(true), oauth.WithStoredProviderTransport(idp.Client().Transport.(*http.Transport)))
	}
	s.oauthManager = oauth.NewManagerWithStore(&oauth.ProvidersConfig{Providers: map[string]oauth.ProviderConfig{
		"dragonscale": {DisplayName: "Dragonscale", SignIn: oauth.SignInPerson},
		"shared":      {DisplayName: "Shared", Scopes: []string{"read", "write"}},
	}}, oauth.NewInMemoryTokenStore(), opts...)
	return s, db
}

func providerPath(org string, rest ...string) (string, map[string]string) {
	values := map[string]string{"org_id": org}
	path := "/oauth/organizations/" + org + "/providers"
	if len(rest) > 0 {
		values["provider_id"] = rest[0]
		path += "/" + rest[0] + "/definition"
	}
	return path, values
}

func typedProvider(id string) map[string]any {
	return map[string]any{
		"id": id, "name": "Acme", "url": "https://idp.example.com", "scopes": []string{"read", "write"},
		"authUrl": "https://idp.example.com/authorize", "tokenUrl": "https://idp.example.com/token",
		"usePkce": false, "clientId": "acme-cid",
	}
}

func decodeDefinition(t *testing.T, rr *httptest.ResponseRecorder) OAuthProviderDefinition {
	t.Helper()
	var def OAuthProviderDefinition
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &def), rr.Body.String())
	return def
}

func TestOAuthProviderCRUD(t *testing.T) {
	s, _ := storedProvidersServer(t, nil)
	listPath, listValues := providerPath(testOrgID)
	create := func(body any, user string, admin bool) *httptest.ResponseRecorder {
		return callAsPerson(t, s.handleCreateOAuthProvider(), http.MethodPost, listPath, body, listValues, user, admin)
	}

	// Adding needs org.integrations.manage.
	rr := create(typedProvider("acme"), "member-1", false)
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	assert.Equal(t, PermissionOrgIntegrationsManage, refusedPermission(t, rr))

	rr = create(typedProvider("acme"), "admin-1", true)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	def := decodeDefinition(t, rr)
	assert.Equal(t, int64(1), def.Revision)
	assert.False(t, def.Discovered)
	assert.True(t, def.RequiresClientSecret, "a Client ID with PKCE off asks for the secret at each connect")
	assert.Equal(t, "admin-1", def.CreatedBy)

	// Taken ids: the host's and the organization's own.
	for _, id := range []string{"acme", "shared"} {
		rr = create(typedProvider(id), "admin-1", true)
		require.Equal(t, http.StatusConflict, rr.Code, id)
		assert.Contains(t, rr.Body.String(), `"provider_id_taken"`, id)
	}

	// Refused fields and invalid values.
	for field, value := range map[string]any{
		"redirectUrl": "https://evil.example.com", "authParams": map[string]string{"a": "b"}, "visibility": "private",
		"signIn": "person", "useDcrp": true, "resourceUrl": "https://x.example.com", "clientSecret": "s",
	} {
		body := typedProvider("other")
		body[field] = value
		rr = create(body, "admin-1", true)
		assert.Equal(t, http.StatusUnprocessableEntity, rr.Code, field)
	}
	for name, mutate := range map[string]func(map[string]any){
		"bad id":          func(b map[string]any) { b["id"] = "Not_OK" },
		"http url":        func(b map[string]any) { b["url"] = "http://idp.example.com" },
		"env reference":   func(b map[string]any) { b["tokenUrl"] = "https://${HOST}/token" },
		"private address": func(b map[string]any) { b["url"] = "https://10.1.2.3" },
		"no client id":    func(b map[string]any) { delete(b, "clientId") },
	} {
		body := typedProvider("other")
		mutate(body)
		rr = create(body, "admin-1", true)
		assert.Equal(t, http.StatusUnprocessableEntity, rr.Code, name)
	}

	// Anyone in the organization may read it; another organization may not.
	getPath, getValues := providerPath(testOrgID, "acme")
	rr = callAsPerson(t, s.handleGetOAuthProvider(), http.MethodGet, getPath, nil, getValues, "member-1", false)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	otherPath, otherValues := providerPath("org-2", "acme")
	rr = callAsPerson(t, s.handleGetOAuthProvider(), http.MethodGet, otherPath, nil, otherValues, "member-1", false)
	assert.Equal(t, http.StatusForbidden, rr.Code)

	// It is listed with the host's providers.
	rr = callAsPerson(t, s.handleOAuthListProviders(), http.MethodGet, listPath, nil, listValues, "member-1", false)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var list []oauth.ProviderStatus
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &list))
	require.Len(t, list, 1)
	assert.Equal(t, "acme", list[0].ID)
	assert.True(t, list[0].Stored)
	assert.True(t, list[0].RequiresClientSecret)
	assert.False(t, list[0].RequiresClientCredentials)
	assert.Equal(t, oauth.SignInOrganization, list[0].SignIn)

	update := func(body any) *httptest.ResponseRecorder {
		return callAsPerson(t, s.handleUpdateOAuthProvider(), http.MethodPut, getPath, body, getValues, "admin-1", true)
	}
	// A name-only edit keeps the revision; any other raises it.
	body := typedProvider("acme")
	body["name"] = "Acme Corp"
	rr = update(body)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, int64(1), decodeDefinition(t, rr).Revision)
	body["scopes"] = []string{"read", "write", "admin"}
	rr = update(body)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, int64(2), decodeDefinition(t, rr).Revision)
	body["id"] = "renamed"
	assert.Equal(t, http.StatusUnprocessableEntity, update(body).Code)
	rr = callAsPerson(t, s.handleUpdateOAuthProvider(), http.MethodPut, getPath, typedProvider("acme"), getValues, "member-1", false)
	assert.Equal(t, http.StatusForbidden, rr.Code)

	// Removing it, then adding it again, starts a higher revision.
	rr = callAsPerson(t, s.handleDeleteOAuthProvider(), http.MethodDelete, getPath, nil, getValues, "member-1", false)
	assert.Equal(t, http.StatusForbidden, rr.Code)
	rr = callAsPerson(t, s.handleDeleteOAuthProvider(), http.MethodDelete, getPath, nil, getValues, "admin-1", true)
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	rr = callAsPerson(t, s.handleGetOAuthProvider(), http.MethodGet, getPath, nil, getValues, "member-1", false)
	assert.Equal(t, http.StatusNotFound, rr.Code)
	rr = create(typedProvider("acme"), "admin-1", true)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	assert.Equal(t, int64(3), decodeDefinition(t, rr).Revision)
}

// A profile's requirements keep the provider and the scopes they use.
func TestOAuthProviderInUse(t *testing.T) {
	s, _ := storedProvidersServer(t, nil)
	listPath, listValues := providerPath(testOrgID)
	rr := callAsPerson(t, s.handleCreateOAuthProvider(), http.MethodPost, listPath, typedProvider("acme"), listValues, "admin-1", true)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())

	rr = callAsPerson(t, s.handleSaveDependencyProfile(), http.MethodPut, "/catalog/dependency-profiles/uses-acme?organization_id="+testOrgID,
		SaveDependencyProfileRequest{ImplementationID: "com.example.chat", Requirements: &protocol.CredentialRequirements{
			OAuth: []protocol.OAuthNeed{{Provider: "acme", Env: "OPENAI_API_KEY", Scopes: []string{"read"}}},
		}}, map[string]string{"profile_id": "uses-acme"}, "admin-1", true)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())

	getPath, getValues := providerPath(testOrgID, "acme")
	body := typedProvider("acme")
	body["scopes"] = []string{"write"}
	rr = callAsPerson(t, s.handleUpdateOAuthProvider(), http.MethodPut, getPath, body, getValues, "admin-1", true)
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	var refusal OAuthProviderRefusal
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &refusal))
	assert.Equal(t, "scope_in_use", refusal.Code)
	require.Len(t, refusal.RequiredBy, 1)
	assert.Equal(t, OAuthProviderNeeder{Kind: "profile", ID: "uses-acme", Name: "uses-acme"}, refusal.RequiredBy[0])

	rr = callAsPerson(t, s.handleDeleteOAuthProvider(), http.MethodDelete, getPath, nil, getValues, "admin-1", true)
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), `"provider_in_use"`)
	assert.Contains(t, rr.Body.String(), `"uses-acme"`)
}

func TestOAuthProviderDiscover(t *testing.T) {
	idp := providerIdP(t)
	s, _ := storedProvidersServer(t, idp)
	listPath, listValues := providerPath(testOrgID)
	discover := func(raw string) OAuthDiscoverResponse {
		t.Helper()
		rr := callAsPerson(t, s.handleDiscoverOAuthProvider(), http.MethodPost, listPath+"/discover", OAuthDiscoverRequest{URL: raw}, listValues, "admin-1", true)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var resp OAuthDiscoverResponse
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		return resp
	}

	found := discover(idp.URL + "/as")
	assert.Equal(t, "found", found.Status)
	assert.Equal(t, "authorization_server", found.Kind)
	assert.True(t, found.SupportsDCR)
	assert.True(t, found.SupportsPKCE)
	assert.False(t, found.NeedsEndpoints)
	assert.False(t, found.NeedsClientID)
	assert.Equal(t, []string{"read", "write"}, found.ScopesSupported)

	oidc := discover(idp.URL + "/oidc")
	assert.Equal(t, "found", oidc.Status)
	assert.True(t, oidc.NeedsClientID, "no registration endpoint")
	assert.True(t, oidc.RequiresClientSecret, "no S256")

	plain := discover(idp.URL + "/plain")
	assert.Equal(t, "no_metadata", plain.Status)
	assert.True(t, plain.NeedsEndpoints)
	assert.True(t, plain.NeedsClientID)
	assert.Equal(t, "unreachable", discover("https://127.0.0.1:1/").Status)

	// A member may not check URLs.
	rr := callAsPerson(t, s.handleDiscoverOAuthProvider(), http.MethodPost, listPath+"/discover", OAuthDiscoverRequest{URL: idp.URL + "/as"}, listValues, "member-1", false)
	assert.Equal(t, http.StatusForbidden, rr.Code)

	// A provider added from metadata takes PKCE from it and needs no
	// Client ID when it registers clients.
	rr = callAsPerson(t, s.handleCreateOAuthProvider(), http.MethodPost, listPath,
		map[string]any{"id": "acme", "name": "Acme", "url": idp.URL + "/as", "scopes": []string{"read"}}, listValues, "admin-1", true)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	def := decodeDefinition(t, rr)
	assert.True(t, def.Discovered)
	assert.True(t, def.UsePKCE)
	assert.False(t, def.RequiresClientSecret)
	// One without a registration endpoint needs one.
	rr = callAsPerson(t, s.handleCreateOAuthProvider(), http.MethodPost, listPath,
		map[string]any{"id": "oidc", "name": "OIDC", "url": idp.URL + "/oidc"}, listValues, "admin-1", true)
	assert.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())

	// Without FORGE_OAUTH_ALLOW_PRIVATE_ADDRESSES a loopback URL is refused.
	strict, _ := storedProvidersServer(t, nil)
	rr = callAsPerson(t, strict.handleDiscoverOAuthProvider(), http.MethodPost, listPath+"/discover", OAuthDiscoverRequest{URL: "https://127.0.0.1/as"}, listValues, "admin-1", true)
	assert.Equal(t, http.StatusUnprocessableEntity, rr.Code)
	// A name that resolves to one is refused when it is fetched.
	host := strings.Replace(idp.URL, "127.0.0.1", "localhost", 1)
	rr = callAsPerson(t, strict.handleDiscoverOAuthProvider(), http.MethodPost, listPath+"/discover", OAuthDiscoverRequest{URL: host + "/as"}, listValues, "admin-1", true)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), `"unreachable"`)
}

// Every OAuth route checks the path's organization against the caller's.
func TestOAuthRoutesRefuseAnotherOrganization(t *testing.T) {
	s, _ := storedProvidersServer(t, nil)
	values := map[string]string{"org_id": "org-2", "provider_id": "shared"}
	base := "/oauth/organizations/org-2/providers"
	for name, call := range map[string]func() *httptest.ResponseRecorder{
		"list": func() *httptest.ResponseRecorder {
			return callAsPerson(t, s.handleOAuthListProviders(), http.MethodGet, base, nil, values, "admin-1", true)
		},
		"status": func() *httptest.ResponseRecorder {
			return callAsPerson(t, s.handleOAuthStatus(), http.MethodGet, base+"/shared/status", nil, values, "admin-1", true)
		},
		"authorize": func() *httptest.ResponseRecorder {
			return callAsPerson(t, s.handleOAuthAuthorize(), http.MethodPost, base+"/shared/authorize", authorizeRequest{ClientID: "c"}, values, "admin-1", true)
		},
		"disconnect": func() *httptest.ResponseRecorder {
			return callAsPerson(t, s.handleOAuthDisconnect(), http.MethodDelete, base+"/shared", nil, values, "admin-1", true)
		},
		"add": func() *httptest.ResponseRecorder {
			return callAsPerson(t, s.handleCreateOAuthProvider(), http.MethodPost, base, typedProvider("acme"), values, "admin-1", true)
		},
		"discover": func() *httptest.ResponseRecorder {
			return callAsPerson(t, s.handleDiscoverOAuthProvider(), http.MethodPost, base+"/discover", OAuthDiscoverRequest{URL: "https://idp.example.com"}, values, "admin-1", true)
		},
		"get": func() *httptest.ResponseRecorder {
			return callAsPerson(t, s.handleGetOAuthProvider(), http.MethodGet, base+"/acme/definition", nil, map[string]string{"org_id": "org-2", "provider_id": "acme"}, "admin-1", true)
		},
		"update": func() *httptest.ResponseRecorder {
			return callAsPerson(t, s.handleUpdateOAuthProvider(), http.MethodPut, base+"/acme/definition", typedProvider("acme"), map[string]string{"org_id": "org-2", "provider_id": "acme"}, "admin-1", true)
		},
		"remove": func() *httptest.ResponseRecorder {
			return callAsPerson(t, s.handleDeleteOAuthProvider(), http.MethodDelete, base+"/acme/definition", nil, map[string]string{"org_id": "org-2", "provider_id": "acme"}, "admin-1", true)
		},
		"launch action": func() *httptest.ResponseRecorder {
			s.preflightCache().records["pf_other"] = launchPreflightRecord{
				UserID: "admin-1", OrgID: "org-2", ExpiresAt: time.Now().UTC().Add(time.Hour),
				Requirements: map[string]LaunchRequirement{"connect": {ID: "connect", Kind: "oauth", provider: "shared"}},
			}
			return callAsPerson(t, s.handleLaunchOAuthAction(), http.MethodPost, "/launch/preflights/pf_other/requirements/connect/authorize",
				authorizeRequest{ClientID: "c"}, map[string]string{"preflight_id": "pf_other", "requirement_id": "connect"}, "admin-1", true)
		},
	} {
		assert.Equal(t, http.StatusForbidden, call().Code, name)
	}
}

// The authorize body's redirectUrl is ignored, the callback page escapes the
// provider's name, and a failure shows only fixed text.
func TestOAuthAuthorizeAndCallbackPage(t *testing.T) {
	idp := providerIdP(t)
	s, _ := storedProvidersServer(t, idp)
	listPath, listValues := providerPath(testOrgID)
	body := map[string]any{
		"id": "acme", "name": "<script>alert(1)</script>", "url": idp.URL + "/plain",
		"authUrl": idp.URL + "/authorize", "tokenUrl": idp.URL + "/token", "clientId": "cid",
	}
	rr := callAsPerson(t, s.handleCreateOAuthProvider(), http.MethodPost, listPath, body, listValues, "admin-1", true)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())

	values := map[string]string{"org_id": testOrgID, "provider_id": "acme"}
	authorize := func(user string, admin bool) *httptest.ResponseRecorder {
		return callAsPerson(t, s.handleOAuthAuthorize(), http.MethodPost, "/oauth/organizations/"+testOrgID+"/providers/acme/authorize",
			map[string]string{"redirectUrl": "https://evil.example.com/steal"}, values, user, admin)
	}
	// An organization sign-in is an admin's to connect.
	rr = authorize("member-1", false)
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	assert.Equal(t, PermissionOrgIntegrationsManage, refusedPermission(t, rr))

	rr = authorize("admin-1", true)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var resp authorizeResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	authURL, err := url.Parse(resp.AuthURL)
	require.NoError(t, err)
	assert.NotContains(t, authURL.Query().Get("redirect_uri"), "evil")
	assert.True(t, strings.HasSuffix(authURL.Query().Get("redirect_uri"), "/oauth/callback"))

	// The authorize response binds the flow to this browser (hosted mode).
	cookies := rr.Result().Cookies()
	require.Len(t, cookies, 1)
	assert.True(t, cookies[0].HttpOnly)
	assert.Equal(t, http.SameSiteLaxMode, cookies[0].SameSite)
	assert.Equal(t, 600, cookies[0].MaxAge)
	assert.NotContains(t, cookies[0].Value, authURL.Query().Get("state"), "the cookie holds a hash of state")

	callback := func(query string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/oauth/callback?"+query, nil)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rr := httptest.NewRecorder()
		s.handleOAuthCallback()(rr, req)
		return rr
	}
	stateQuery := "state=" + url.QueryEscape(authURL.Query().Get("state")) + "&code=abc"
	// Another browser (one sent the provider link) can't complete the flow,
	// nor can a forged cookie, and the flow stays pending for its own.
	rr = callback(stateQuery)
	require.Equal(t, http.StatusBadRequest, rr.Code)
	rr = callback(stateQuery, &http.Cookie{Name: cookies[0].Name, Value: strings.Repeat("0", 64)})
	require.Equal(t, http.StatusBadRequest, rr.Code)
	connected, err := s.oauthManager.IsConnected(testOrgID, "acme")
	require.NoError(t, err)
	require.False(t, connected)

	rr = callback(stateQuery, cookies[0])
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.NotContains(t, rr.Body.String(), "<script>alert(1)</script>")
	assert.Contains(t, rr.Body.String(), "Connected to &lt;script&gt;")
	assert.Equal(t, "default-src 'none'", rr.Header().Get("Content-Security-Policy"))
	assert.Equal(t, "nosniff", rr.Header().Get("X-Content-Type-Options"))
	connected, err = s.oauthManager.IsConnected(testOrgID, "acme")
	require.NoError(t, err)
	assert.True(t, connected)

	for _, query := range []string{
		"error=" + url.QueryEscape("<img src=x onerror=alert(1)>") + "&error_description=bad",
		"state=unknown&code=abc",
	} {
		rr = callback(query)
		assert.Equal(t, http.StatusBadRequest, rr.Code)
		assert.Contains(t, rr.Body.String(), "Connection failed")
		assert.Contains(t, rr.Body.String(), "The connection failed. Close this tab and try again.")
		assert.NotContains(t, rr.Body.String(), "onerror")
		assert.NotContains(t, rr.Body.String(), "unknown or expired state")
	}
}

// A launch's per-person sign-in is the launching person's own (P4).
func TestLaunchOAuthActionUsesThePersonsSubject(t *testing.T) {
	token := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"access_token":"tok","token_type":"Bearer"}`)
	}))
	t.Cleanup(token.Close)
	s := NewServer(newFixtureStore(t), nil, nil, nil, nil, ":0")
	s.oauthManager = oauth.NewManager(&oauth.ProvidersConfig{Providers: map[string]oauth.ProviderConfig{
		"mine": {AuthURL: token.URL + "/authorize", TokenURL: token.URL + "/token", ClientID: "cid", SignIn: oauth.SignInPerson},
	}})
	s.oauthManager.CheckAndUpdateProvider("mine", nil)
	org := "org1"
	s.preflightCache().records["pf_person"] = launchPreflightRecord{
		UserID: "user1", OrgID: org, ExpiresAt: time.Now().UTC().Add(time.Hour),
		Requirements: map[string]LaunchRequirement{"connect": {ID: "connect", Kind: "oauth", provider: "mine"}},
	}
	rr := callHandler(t, s.handleLaunchOAuthAction(), http.MethodPost, "/launch/preflights/pf_person/requirements/connect/authorize",
		authorizeRequest{}, map[string]string{"preflight_id": "pf_person", "requirement_id": "connect"})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var resp authorizeResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	authURL, err := url.Parse(resp.AuthURL)
	require.NoError(t, err)
	_, err = s.oauthManager.ExchangeCode(t.Context(), "abc", authURL.Query().Get("state"))
	require.NoError(t, err)

	subject, err := s.oauthManager.Subject(org, "user1", "mine")
	require.NoError(t, err)
	person, err := s.oauthManager.IsConnected(subject, "mine")
	require.NoError(t, err)
	assert.True(t, person)
	shared, err := s.oauthManager.IsConnected(org, "mine")
	require.NoError(t, err)
	assert.False(t, shared, "the token is not the organization's")
}

// Preflight names the provider a launch can't use: one no one defines, or a
// scope it doesn't allow. A stored provider's connect action says what the
// caller sends and the permission it needs.
func TestPreflightOAuthRequirementStatus(t *testing.T) {
	s, _ := storedProvidersServer(t, nil)
	listPath, listValues := providerPath(testOrgID)
	rr := callAsPerson(t, s.handleCreateOAuthProvider(), http.MethodPost, listPath, typedProvider("acme"), listValues, "admin-1", true)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())

	status := func(provider string, scopes ...string) LaunchRequirement {
		requirement := LaunchRequirement{Kind: "oauth", provider: provider, Scopes: scopes}
		require.NoError(t, s.setRequirementStatus(&requirement, testOrgID, "member-1"))
		return requirement
	}
	unknown := status("nobody")
	assert.Equal(t, "provider_unavailable", unknown.Status)
	assert.Equal(t, "No sign-in provider named nobody.", unknown.Detail)
	undeclared := status("acme", "admin")
	assert.Equal(t, "provider_unavailable", undeclared.Status)
	assert.Equal(t, "The sign-in provider acme doesn't allow the scope admin.", undeclared.Detail)

	missing := status("acme", "read")
	assert.Equal(t, "missing", missing.Status)
	require.NotNil(t, missing.Action)
	assert.False(t, missing.Action.RequiresClientCredentials)
	require.NotNil(t, missing.Action.RequiresClientSecret)
	assert.True(t, *missing.Action.RequiresClientSecret)
	assert.Equal(t, PermissionOrgIntegrationsManage, missing.Action.Permission)
}

// A member connects a per-person host provider: the sign-in is their own,
// so no admin permission is needed.
func TestMemberConnectsAPerPersonProvider(t *testing.T) {
	s, _ := storedProvidersServer(t, nil)
	s.oauthManager = oauth.NewManager(&oauth.ProvidersConfig{Providers: map[string]oauth.ProviderConfig{
		"dragonscale": {DisplayName: "Dragonscale", SignIn: oauth.SignInPerson, AuthURL: "https://idp.example.com/a", TokenURL: "https://idp.example.com/t", ClientID: "cid"},
		"shared":      {DisplayName: "Shared", AuthURL: "https://idp.example.com/a", TokenURL: "https://idp.example.com/t", ClientID: "cid"},
	}})
	s.oauthManager.CheckAndUpdateProvider("dragonscale", nil)
	s.oauthManager.CheckAndUpdateProvider("shared", nil)
	authorize := func(provider string) *httptest.ResponseRecorder {
		return callAsPerson(t, s.handleOAuthAuthorize(), http.MethodPost, "/oauth/organizations/"+testOrgID+"/providers/"+provider+"/authorize",
			authorizeRequest{}, map[string]string{"org_id": testOrgID, "provider_id": provider}, "member-1", false)
	}
	rr := authorize("dragonscale")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	rr = authorize("shared")
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	assert.Equal(t, PermissionOrgIntegrationsManage, refusedPermission(t, rr))
}

// An edit of a discovered provider's URL reads the metadata again: PKCE
// follows it, and the revision rises.
func TestOAuthProviderEditFlipsPKCEFromMetadata(t *testing.T) {
	idp := providerIdP(t)
	s, _ := storedProvidersServer(t, idp)
	listPath, listValues := providerPath(testOrgID)
	rr := callAsPerson(t, s.handleCreateOAuthProvider(), http.MethodPost, listPath,
		map[string]any{"id": "acme", "name": "Acme", "url": idp.URL + "/as", "scopes": []string{"read"}}, listValues, "admin-1", true)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	before := decodeDefinition(t, rr)
	require.True(t, before.UsePKCE)

	getPath, getValues := providerPath(testOrgID, "acme")
	rr = callAsPerson(t, s.handleUpdateOAuthProvider(), http.MethodPut, getPath,
		map[string]any{"name": "Acme", "url": idp.URL + "/oidc", "scopes": []string{"read"}, "clientId": "cid"}, getValues, "admin-1", true)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	after := decodeDefinition(t, rr)
	assert.False(t, after.UsePKCE, "the OpenID configuration lists no S256")
	assert.True(t, after.RequiresClientSecret)
	assert.Equal(t, before.Revision+1, after.Revision)
}

func TestOAuthProviderDiscoverIsRateLimited(t *testing.T) {
	s, _ := storedProvidersServer(t, nil)
	listPath, listValues := providerPath(testOrgID)
	clock := time.Now()
	s.discoverLimits = newOrgRateLimiter(2, time.Minute)
	s.discoverLimits.now = func() time.Time { return clock }
	discover := func() int {
		return callAsPerson(t, s.handleDiscoverOAuthProvider(), http.MethodPost, listPath+"/discover",
			OAuthDiscoverRequest{URL: "https://127.0.0.1:1/"}, listValues, "admin-1", true).Code
	}
	// A literal private address is refused before the limit counts it.
	assert.Equal(t, http.StatusUnprocessableEntity, discover())
	s.oauthManager = oauth.NewManagerWithStore(&oauth.ProvidersConfig{}, oauth.NewInMemoryTokenStore(), oauth.WithAllowPrivateAddresses(true))
	assert.Equal(t, http.StatusOK, discover())
	assert.Equal(t, http.StatusOK, discover())
	assert.Equal(t, http.StatusTooManyRequests, discover())
	clock = clock.Add(time.Minute)
	assert.Equal(t, http.StatusOK, discover())

	big := `{"url":"https://idp.example.com/` + strings.Repeat("a", 70<<10) + `"}`
	req := httptest.NewRequest(http.MethodPost, listPath+"/discover", strings.NewReader(big))
	req.Header.Set(effectiveUserHeader, "admin-1")
	req.Header.Set(effectiveOrgHeader, testOrgID)
	req.Header.Set(effectiveRoleHeader, roleOrgAdmin)
	req.SetPathValue("org_id", testOrgID)
	rr := httptest.NewRecorder()
	s.handleDiscoverOAuthProvider()(rr, req)
	assert.Equal(t, http.StatusUnprocessableEntity, rr.Code)
}

// The callback binding defaults to the cookie in hosted mode and is off in
// local mode, where desktop Studio opens the provider in the system browser.
func TestOAuthCallbackBindingMode(t *testing.T) {
	t.Setenv("FORGE_IDENTITY_MODE", "local")
	t.Setenv(OAuthCallbackBindingEnv, "")
	assert.Equal(t, callbackBindingOff, callbackBinding())
	t.Setenv(OAuthCallbackBindingEnv, "cookie")
	assert.Equal(t, callbackBindingCookie, callbackBinding())
	t.Setenv("FORGE_IDENTITY_MODE", "external")
	t.Setenv(OAuthCallbackBindingEnv, "")
	assert.Equal(t, callbackBindingCookie, callbackBinding())
	t.Setenv(OAuthCallbackBindingEnv, "off")
	assert.Equal(t, callbackBindingOff, callbackBinding())

	// With the binding off, the callback needs no cookie and none is set.
	rr := httptest.NewRecorder()
	bindFlow(rr, httptest.NewRequest(http.MethodPost, "/oauth/x", nil), "state")
	assert.Empty(t, rr.Result().Cookies())
	assert.True(t, flowBound(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/oauth/callback", nil), "state"))
}

// A connection that can't start is reported in fixed text: no resolved
// address, provider text or response body reaches the caller.
func TestConnectFailureIsFixedText(t *testing.T) {
	for err, want := range map[error]string{
		fmt.Errorf("dial tcp 10.0.0.5:443: %w", oauth.ErrAddressRefused):                   "the provider's address is one this Forge does not connect to",
		fmt.Errorf("registering client: %w", fmt.Errorf("x: %w", oauth.ErrAddressRefused)): "the provider's address is one this Forge does not connect to",
		fmt.Errorf("%w: names another issuer", oauth.ErrNoMetadata):                        "the provider's URL no longer publishes usable OAuth metadata",
		oauth.ErrNoClientRegistration:                                                      "the provider no longer registers clients itself; an admin must add its Client ID",
		fmt.Errorf("registration failed: <html>secret</html>"):                             "failed to start the OAuth connection",
	} {
		got := connectFailure("acme", err)
		assert.Equal(t, want, got)
		assert.NotContains(t, got, "10.0.0.5")
	}
	assert.Len(t, []rune(logText(strings.Repeat("x", 1000))), maxLogText+3)
	assert.Equal(t, "a b", logText("a\nb"))
}

// A running chat whose agent class no installed app or host entry defines, or
// that selects a dependency profile the organization doesn't have, can't launch
// here, so it doesn't block removing a provider.
func TestOAuthProviderRemovalSkipsUnknownAgentClasses(t *testing.T) {
	s, db := storedProvidersServer(t, nil)
	registryPath := filepath.Join(t.TempDir(), "registry.yaml")
	require.NoError(t, os.WriteFile(registryPath, []byte("entries:\n  - id: Known\n    class_name: rustic_ai.core.test.KnownAgent\n    runtime: uvx\n"), 0o600))
	reg, err := registry.Load(registryPath, nil)
	require.NoError(t, err)
	s.credentialRegistry = reg
	listPath, listValues := providerPath(testOrgID)
	rr := callAsPerson(t, s.handleCreateOAuthProvider(), http.MethodPost, listPath, typedProvider("acme"), listValues, "admin-1", true)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())

	require.NoError(t, db.CreateGuild(&store.GuildModel{
		ID: "old-chat", Name: "Old chat", Description: "d", OrganizationID: testOrgID, CreatedBy: "admin-1",
		BackendConfig: store.JSONB{}, Status: store.GuildStatusRunning,
		Agents: []store.AgentModel{{ID: "gone", Name: "Gone", Description: "d", ClassName: "rustic_ai.gone.GoneAgent"}},
	}))
	require.NoError(t, db.CreateGuild(&store.GuildModel{
		ID: "old-profile", Name: "Old profile", Description: "d", OrganizationID: testOrgID, CreatedBy: "admin-1",
		BackendConfig: store.JSONB{}, Status: store.GuildStatusRunning,
		Agents: []store.AgentModel{{ID: "picks-gone", Name: "Picks gone", Description: "d", ClassName: "rustic_ai.core.test.KnownAgent",
			DependencyProfiles: store.JSONBStringList{"removed-profile"}}},
	}))

	getPath, getValues := providerPath(testOrgID, "acme")
	rr = callAsPerson(t, s.handleDeleteOAuthProvider(), http.MethodDelete, getPath, nil, getValues, "admin-1", true)
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
}
