package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zalando/go-keyring"
	"golang.org/x/oauth2"
)

// memProviders is an in-memory ProviderStore.
type memProviders struct {
	mu   sync.Mutex
	rows map[string]StoredProvider
}

func newMemProviders(rows ...StoredProvider) *memProviders {
	m := &memProviders{rows: map[string]StoredProvider{}}
	for _, row := range rows {
		m.put(row)
	}
	return m
}

func (m *memProviders) put(row StoredProvider) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if row.Revision == 0 {
		row.Revision = 1
	}
	m.rows[row.OrgID+"|"+row.ID] = row
}

func (m *memProviders) remove(orgID, id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.rows, orgID+"|"+id)
}

func (m *memProviders) GetOAuthProvider(orgID, id string) (*StoredProvider, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.rows[orgID+"|"+id]
	if !ok {
		return nil, ErrProviderNotFound
	}
	return &row, nil
}

func (m *memProviders) ListOAuthProviders(orgID string) ([]StoredProvider, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []StoredProvider
	for _, row := range m.rows {
		if row.OrgID == orgID {
			out = append(out, row)
		}
	}
	return out, nil
}

// fakeIdP is a TLS identity provider on a loopback address. It publishes:
//
//   - /mcp: a protected resource (RFC 9728) whose authorization server is /as;
//   - /as: an authorization server (RFC 8414, path inserted) that registers
//     clients and lists S256;
//   - /oidc: an OpenID Connect issuer (configuration appended to the path)
//     with no registration endpoint and no S256;
//   - /badoidc: an OpenID configuration naming another issuer;
//   - /plain: nothing.
type fakeIdP struct {
	srv *httptest.Server

	mu          sync.Mutex
	registered  []string
	tokenCalls  []url.Values
	registerErr bool
}

func newFakeIdP(t *testing.T) *fakeIdP {
	t.Helper()
	idp := &fakeIdP{}
	mux := http.NewServeMux()
	base := func() string { return idp.srv.URL }
	writeJSON := func(w http.ResponseWriter, status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"resource": base() + "/mcp", "authorization_servers": []string{base() + "/as"}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server/as", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"issuer":                                base() + "/as",
			"authorization_endpoint":                base() + "/as/authorize",
			"token_endpoint":                        base() + "/as/token",
			"registration_endpoint":                 base() + "/as/register",
			"scopes_supported":                      []string{"read", "write"},
			"code_challenge_methods_supported":      []string{"S256"},
			"token_endpoint_auth_methods_supported": []string{"none"},
		})
	})
	mux.HandleFunc("/oidc/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"issuer":                 base() + "/oidc",
			"authorization_endpoint": base() + "/oidc/authorize",
			"token_endpoint":         base() + "/oidc/token",
			"scopes_supported":       []string{"openid", "email"},
		})
	})
	mux.HandleFunc("/badoidc/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"issuer":                 "https://elsewhere.example.com",
			"authorization_endpoint": base() + "/badoidc/authorize",
			"token_endpoint":         base() + "/badoidc/token",
		})
	})
	mux.HandleFunc("/as/register", func(w http.ResponseWriter, _ *http.Request) {
		idp.mu.Lock()
		defer idp.mu.Unlock()
		if idp.registerErr {
			writeJSON(w, http.StatusInternalServerError, map[string]any{})
			return
		}
		id := fmt.Sprintf("client-%d", len(idp.registered)+1)
		idp.registered = append(idp.registered, id)
		writeJSON(w, http.StatusCreated, map[string]any{"client_id": id})
	})
	token := func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		idp.mu.Lock()
		idp.tokenCalls = append(idp.tokenCalls, r.PostForm)
		idp.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"access_token": "token-for-" + r.PostForm.Get("client_id"), "token_type": "Bearer"})
	}
	mux.HandleFunc("/as/token", token)
	mux.HandleFunc("/oidc/token", token)
	mux.HandleFunc("/typed/token", token)
	idp.srv = httptest.NewTLSServer(mux)
	t.Cleanup(idp.srv.Close)
	return idp
}

func (idp *fakeIdP) transport() *http.Transport {
	return idp.srv.Client().Transport.(*http.Transport)
}

// storedManager is a manager whose stored providers may be on the fake IdP's
// loopback address.
func storedManager(idp *fakeIdP, rows *memProviders) *Manager {
	return NewManagerWithStore(&ProvidersConfig{Providers: map[string]ProviderConfig{
		"github": {AuthURL: "https://github.com/login/oauth/authorize", TokenURL: "https://github.com/login/oauth/access_token", Scopes: []string{"repo"}},
	}}, NewInMemoryTokenStore(),
		WithProviderStore(rows),
		WithAllowPrivateAddresses(true),
		WithStoredProviderTransport(idp.transport()))
}

func TestDiscoverProviderOrder(t *testing.T) {
	idp := newFakeIdP(t)
	m := storedManager(idp, newMemProviders())
	ctx := context.Background()

	// A protected resource names its authorization server.
	d, err := m.DiscoverProvider(ctx, idp.srv.URL+"/mcp")
	require.NoError(t, err)
	assert.Equal(t, DiscoveryProtectedResource, d.Kind)
	assert.Equal(t, idp.srv.URL+"/as", d.Issuer)
	assert.True(t, d.SupportsDCR())
	assert.True(t, d.SupportsPKCE)

	// RFC 8414 at the URL, with the well-known part inserted ahead of the path.
	d, err = m.DiscoverProvider(ctx, idp.srv.URL+"/as")
	require.NoError(t, err)
	assert.Equal(t, DiscoveryAuthorizationServer, d.Kind)
	assert.Equal(t, idp.srv.URL+"/as/token", d.TokenEndpoint)
	assert.Equal(t, []string{"read", "write"}, d.ScopesSupported)

	// OpenID Connect discovery, appended to the path.
	d, err = m.DiscoverProvider(ctx, idp.srv.URL+"/oidc")
	require.NoError(t, err)
	assert.Equal(t, DiscoveryOpenIDConnect, d.Kind)
	assert.False(t, d.SupportsDCR())
	assert.False(t, d.SupportsPKCE)

	// An OpenID configuration naming another issuer is not used.
	_, err = m.DiscoverProvider(ctx, idp.srv.URL+"/badoidc")
	require.ErrorIs(t, err, ErrNoMetadata)
	assert.Contains(t, err.Error(), "issuer")

	// A URL that answers without metadata, and one that never answers.
	_, err = m.DiscoverProvider(ctx, idp.srv.URL+"/plain")
	require.ErrorIs(t, err, ErrNoMetadata)
	_, err = m.DiscoverProvider(ctx, "https://127.0.0.1:1/nothing")
	require.ErrorIs(t, err, ErrUnreachable)
}

func TestDiscoverProviderRefusesPrivateAddresses(t *testing.T) {
	idp := newFakeIdP(t)
	m := NewManagerWithStore(&ProvidersConfig{}, NewInMemoryTokenStore(),
		WithProviderStore(newMemProviders()), WithStoredProviderTransport(idp.transport()))
	require.False(t, m.AllowsPrivateAddresses())
	// The loopback address is refused at the dial, whatever the name says.
	_, err := m.DiscoverProvider(context.Background(), idp.srv.URL+"/as")
	require.ErrorIs(t, err, ErrAddressRefused)
	local := "https://localhost:" + idp.srv.Listener.Addr().(interface{ String() string }).String()[len("127.0.0.1:"):] + "/as"
	_, err = m.DiscoverProvider(context.Background(), local)
	require.ErrorIs(t, err, ErrAddressRefused)
	// A literal one is refused before any request.
	require.ErrorIs(t, CheckProviderURL("https://10.0.0.1/as", false), ErrAddressRefused)
	require.ErrorIs(t, CheckProviderURL("https://169.254.169.254/", false), ErrAddressRefused)
	require.NoError(t, CheckProviderURL("https://10.0.0.1/as", true))
	require.Error(t, CheckProviderURL("http://idp.example.com", true), "https only")
}

func TestAllowPrivateAddressesFromEnv(t *testing.T) {
	for value, want := range map[string]bool{"": false, "0": false, "1": true, "true": true, "yes": true, "no": false} {
		t.Setenv(AllowPrivateAddressesEnv, value)
		assert.Equal(t, want, AllowPrivateAddressesFromEnv(), value)
	}
}

func TestStoredProviderValidate(t *testing.T) {
	valid := StoredProvider{OrgID: "org1", ID: "acme", Name: "Acme", URL: "https://idp.example.com", Scopes: []string{"read"}}
	require.NoError(t, valid.Validate(false))

	cases := map[string]func(p *StoredProvider){
		"bad id":                 func(p *StoredProvider) { p.ID = "Acme_1" },
		"no name":                func(p *StoredProvider) { p.Name = " " },
		"http url":               func(p *StoredProvider) { p.URL = "http://idp.example.com" },
		"url with query":         func(p *StoredProvider) { p.URL = "https://idp.example.com/?a=1" },
		"env reference":          func(p *StoredProvider) { p.URL = "https://${IDP_HOST}/" },
		"auth url without token": func(p *StoredProvider) { p.AuthURL = "https://idp.example.com/a"; p.ClientID = "cid" },
		"typed endpoints, no cid": func(p *StoredProvider) {
			p.AuthURL, p.TokenURL = "https://idp.example.com/a", "https://idp.example.com/t"
		},
		"http token url": func(p *StoredProvider) {
			p.AuthURL, p.TokenURL, p.ClientID = "https://idp.example.com/a", "http://idp.example.com/t", "cid"
		},
		"scope with space": func(p *StoredProvider) { p.Scopes = []string{"a b"} },
		"private address":  func(p *StoredProvider) { p.URL = "https://192.168.1.10/" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			p := valid
			p.Scopes = append([]string{}, valid.Scopes...)
			mutate(&p)
			require.Error(t, p.Validate(false))
		})
	}

	// A Client ID without PKCE is allowed for a stored provider.
	typed := valid
	typed.AuthURL, typed.TokenURL, typed.ClientID, typed.UsePKCE = "https://idp.example.com/a", "https://idp.example.com/t", "cid", false
	require.NoError(t, typed.Validate(false))
}

func TestRequiresClientSecret(t *testing.T) {
	m := NewManagerWithStore(&ProvidersConfig{Providers: map[string]ProviderConfig{
		"static-pkce": {AuthURL: "https://a.example.com/a", TokenURL: "https://a.example.com/t"},
		"static":      {AuthURL: "https://a.example.com/a", TokenURL: "https://a.example.com/t", UsePKCE: boolPtr(false)},
		"dcr":         {ResourceURL: "https://mcp.example.com/mcp", UseDCRP: true},
	}}, NewInMemoryTokenStore(), WithProviderStore(newMemProviders(
		StoredProvider{OrgID: "org1", ID: "typed-secret", Name: "T", URL: "https://t.example.com", AuthURL: "https://t.example.com/a", TokenURL: "https://t.example.com/t", ClientID: "cid", UsePKCE: false},
		StoredProvider{OrgID: "org1", ID: "typed-pkce", Name: "T", URL: "https://t.example.com", AuthURL: "https://t.example.com/a", TokenURL: "https://t.example.com/t", ClientID: "cid", UsePKCE: true},
		StoredProvider{OrgID: "org1", ID: "discovered-dcr", Name: "D", URL: "https://d.example.com", UsePKCE: true},
	)))
	cases := []struct {
		id                string
		credentials, sec  bool
		cid, secret, fail string
	}{
		{id: "static-pkce", credentials: true},
		{id: "static", credentials: true, sec: true},
		{id: "dcr"},
		{id: "typed-secret", sec: true},
		{id: "typed-pkce"},
		{id: "discovered-dcr"},
	}
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			assert.Equal(t, tc.credentials, m.RequiresClientCredentials("org1", tc.id))
			assert.Equal(t, tc.sec, m.RequiresClientSecret("org1", tc.id))
		})
	}
	// A stored provider with a Client ID and no PKCE takes only the secret.
	require.NoError(t, m.CheckClientCredentials("org1", "typed-secret", "", "s3cret"))
	require.NoError(t, m.CheckClientCredentials("org1", "typed-secret", "cid", "s3cret"))
	require.Error(t, m.CheckClientCredentials("org1", "typed-secret", "", ""))
	require.Error(t, m.CheckClientCredentials("org1", "typed-secret", "other", "s3cret"))
	// Another organization doesn't see it.
	require.False(t, m.ProviderExists("org2", "typed-secret"))
}

// connect runs a stored provider's flow for subject to the end, with the
// fake IdP's token endpoint.
func connect(t *testing.T, m *Manager, subject, id string, clientID, clientSecret string) string {
	t.Helper()
	authURL, state, err := m.GetAuthURLForScopes(context.Background(), subject, id, clientID, clientSecret, "https://forge.example.com/oauth/callback", nil)
	require.NoError(t, err)
	u, err := url.Parse(authURL)
	require.NoError(t, err)
	_, err = m.ExchangeCode(context.Background(), "code", state)
	require.NoError(t, err)
	return u.Query().Get("client_id")
}

func TestStoredProviderListedAndConnectable(t *testing.T) {
	idp := newFakeIdP(t)
	rows := newMemProviders(StoredProvider{OrgID: "org1", ID: "acme", Name: "Acme", URL: idp.srv.URL + "/mcp", Scopes: []string{"read"}, UsePKCE: true})
	m := storedManager(idp, rows)

	list, err := m.ListProviders("org1", "u1", "https://forge.example.com")
	require.NoError(t, err)
	require.Len(t, list, 1, "the host provider isn't activated; the stored one always is")
	assert.Equal(t, "acme", list[0].ID)
	assert.True(t, list[0].Stored)
	assert.False(t, list[0].RequiresClientCredentials)
	assert.False(t, list[0].RequiresClientSecret)
	other, err := m.ListProviders("org2", "u1", "https://forge.example.com")
	require.NoError(t, err)
	assert.Empty(t, other)

	authURL, _, err := m.GetAuthURLForScopes(context.Background(), "org1", "acme", "", "", "https://forge.example.com/oauth/callback", nil)
	require.NoError(t, err)
	u, err := url.Parse(authURL)
	require.NoError(t, err)
	assert.Equal(t, idp.srv.URL+"/mcp", u.Query().Get("resource"), "RFC 8707: the resource is the protected resource's URL")
	assert.NotEmpty(t, u.Query().Get("code_challenge"))

	clientID := connect(t, m, "org1", "acme", "", "")
	assert.Equal(t, "client-1", clientID)
	token, err := m.GetAccessToken(context.Background(), "org1", "acme")
	require.NoError(t, err)
	assert.Equal(t, "token-for-client-1", token)
	// The resource parameter names the protected resource.
	assert.Equal(t, idp.srv.URL+"/mcp", idp.tokenCalls[0].Get("resource"))
}

// Two organizations adding the same URL get separate clients and tokens.
func TestStoredProvidersOfTwoOrganizationsAreSeparate(t *testing.T) {
	idp := newFakeIdP(t)
	rows := newMemProviders(
		StoredProvider{OrgID: "org1", ID: "acme", Name: "Acme", URL: idp.srv.URL + "/as", Scopes: []string{"read"}, UsePKCE: true},
		StoredProvider{OrgID: "org2", ID: "acme", Name: "Acme", URL: idp.srv.URL + "/as", Scopes: []string{"read"}, UsePKCE: true},
	)
	m := storedManager(idp, rows)
	assert.Equal(t, "client-1", connect(t, m, "org1", "acme", "", ""))
	assert.Equal(t, "client-2", connect(t, m, "org2", "acme", "", ""))
	// The registered client is reused within the organization.
	assert.Equal(t, "client-1", connect(t, m, "org1", "acme", "", ""))

	t1, err := m.GetAccessToken(context.Background(), "org1", "acme")
	require.NoError(t, err)
	t2, err := m.GetAccessToken(context.Background(), "org2", "acme")
	require.NoError(t, err)
	assert.NotEqual(t, t1, t2)

	// Forgetting one organization's client leaves the other's.
	m.ForgetStoredClient("org1", "acme")
	assert.Equal(t, "client-3", connect(t, m, "org1", "acme", "", ""))
	assert.Equal(t, "client-2", connect(t, m, "org2", "acme", "", ""))
}

func TestStoredProviderWithClientIDAndSecret(t *testing.T) {
	idp := newFakeIdP(t)
	rows := newMemProviders(StoredProvider{
		OrgID: "org1", ID: "typed", Name: "Typed", URL: idp.srv.URL + "/typed",
		AuthURL: idp.srv.URL + "/typed/authorize", TokenURL: idp.srv.URL + "/typed/token", ClientID: "admin-cid", UsePKCE: false,
	})
	m := storedManager(idp, rows)
	require.NoError(t, m.CheckClientCredentials("org1", "typed", "", "s3cret"))
	authURL, state, err := m.GetAuthURLForScopes(context.Background(), "org1", "typed", "", "s3cret", "https://forge.example.com/oauth/callback", nil)
	require.NoError(t, err)
	u, _ := url.Parse(authURL)
	assert.Equal(t, "admin-cid", u.Query().Get("client_id"))
	assert.Empty(t, u.Query().Get("code_challenge"), "PKCE is off")
	_, err = m.ExchangeCode(context.Background(), "code", state)
	require.NoError(t, err)
}

// An edit that raises the revision leaves the old token unused, and deletes
// it; a re-added provider starts at a higher revision.
func TestStoredProviderRevisions(t *testing.T) {
	idp := newFakeIdP(t)
	row := StoredProvider{OrgID: "org1", ID: "acme", Name: "Acme", URL: idp.srv.URL + "/as", Scopes: []string{"read"}, UsePKCE: true, Revision: 1}
	rows := newMemProviders(row)
	m := storedManager(idp, rows)
	connect(t, m, "org1", "acme", "", "")
	connected, err := m.IsConnected("org1", "acme")
	require.NoError(t, err)
	require.True(t, connected)

	row.Revision = 2
	rows.put(row)
	connected, err = m.IsConnected("org1", "acme")
	require.NoError(t, err)
	assert.False(t, connected)
	_, err = m.GetAccessToken(context.Background(), "org1", "acme")
	require.ErrorIs(t, err, ErrNotConnected)
	_, kept, _ := m.store.Load("org1", "acme")
	assert.False(t, kept, "a token from an older revision is deleted")

	// A flow started under one revision can't finish under another.
	_, state, err := m.GetAuthURLForScopes(context.Background(), "org1", "acme", "", "", "https://forge.example.com/oauth/callback", nil)
	require.NoError(t, err)
	row.Revision = 3
	rows.put(row)
	_, err = m.ExchangeCode(context.Background(), "code", state)
	require.ErrorIs(t, err, ErrProviderChanged)

	// A removed provider's token is not used by a re-added one.
	connect(t, m, "org1", "acme", "", "")
	rows.remove("org1", "acme")
	row.Revision = 4
	rows.put(row)
	connected, err = m.IsConnected("org1", "acme")
	require.NoError(t, err)
	assert.False(t, connected)
}

// A requirement naming a provider no one defines, or a scope its provider
// doesn't allow, is reported, so startup can log it and preflight refuse it.
func TestActivateProviderRequirements(t *testing.T) {
	rows := newMemProviders(StoredProvider{OrgID: "org1", ID: "acme", Name: "Acme", URL: "https://idp.example.com", Scopes: []string{"read"}, UsePKCE: true})
	m := NewManagerWithStore(&ProvidersConfig{Providers: map[string]ProviderConfig{
		"github": {AuthURL: "https://a.example.com/a", TokenURL: "https://a.example.com/t", Scopes: []string{"repo"}},
	}}, NewInMemoryTokenStore(), WithProviderStore(rows))

	require.True(t, errors.Is(m.ActivateProviderRequirements("org1", "nobody", nil), ErrUnknownProvider))
	require.ErrorIs(t, m.ActivateProviderRequirements("", "github", []string{"admin"}), ErrUndeclaredScope)
	require.False(t, m.ProviderExists("org1", "github"))
	require.NoError(t, m.ActivateProviderRequirements("", "github", []string{"repo"}))
	require.True(t, m.ProviderExists("org1", "github"))

	require.NoError(t, m.ActivateProviderRequirements("org1", "acme", []string{"read"}))
	require.ErrorIs(t, m.ActivateProviderRequirements("org1", "acme", []string{"write"}), ErrUndeclaredScope)
	assert.Equal(t, []string{"write"}, m.UndeclaredScopes("org1", "acme", []string{"read", "write"}))
	require.ErrorIs(t, m.ActivateProviderRequirements("org2", "acme", nil), ErrUnknownProvider)
}

// The host file wins on an id clash: the stored provider is listed as
// replaced.
func TestHostProviderReplacesStoredOne(t *testing.T) {
	rows := newMemProviders(StoredProvider{OrgID: "org1", ID: "github", Name: "Ours", URL: "https://idp.example.com", UsePKCE: true})
	m := NewManagerWithStore(&ProvidersConfig{Providers: map[string]ProviderConfig{
		"github": {DisplayName: "GitHub", AuthURL: "https://a.example.com/a", TokenURL: "https://a.example.com/t"},
	}}, NewInMemoryTokenStore(), WithProviderStore(rows))
	require.True(t, m.HostDefines("github"))
	list, err := m.ListProviders("org1", "u1", "https://forge.example.com")
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.True(t, list[0].Replaced)
	assert.True(t, list[0].Stored)
}

func TestSpawnProviderFor(t *testing.T) {
	rows := newMemProviders(StoredProvider{OrgID: "org1", ID: "acme", Name: "Acme", URL: "https://idp.example.com",
		AuthURL: "https://idp.example.com/a", TokenURL: "https://idp.example.com/t", ClientID: "cid", UsePKCE: true, Revision: 7})
	m := NewManagerWithStore(&ProvidersConfig{Providers: map[string]ProviderConfig{
		"mine": {AuthURL: "https://a.example.com/a", TokenURL: "https://a.example.com/t", SignIn: SignInPerson},
	}}, NewInMemoryTokenStore(), WithProviderStore(rows))

	sp, visible, ok := m.SpawnProviderFor("org1", "u1", "acme")
	require.True(t, ok)
	require.True(t, visible)
	assert.Equal(t, int64(7), sp.Revision)
	assert.Equal(t, SignInOrganization, sp.SignIn)

	sp, _, ok = m.SpawnProviderFor("org1", "u1", "mine")
	require.True(t, ok)
	assert.Equal(t, SignInPerson, sp.SignIn)

	_, _, ok = m.SpawnProviderFor("org2", "u1", "acme")
	assert.False(t, ok)
}

// Two nodes share the provider table and the client store, each with its own
// cache. An edit made through one raises the revision; the other neither
// uses the old token nor the client registered for the old revision.
func TestStoredProviderEditOnAnotherNode(t *testing.T) {
	idp := newFakeIdP(t)
	row := StoredProvider{OrgID: "org1", ID: "acme", Name: "Acme", URL: idp.srv.URL + "/as", Scopes: []string{"read"}, UsePKCE: true, Revision: 1}
	rows := newMemProviders(row)
	tokens := NewInMemoryTokenStore()
	clients := NewInMemoryClientCredentialsStore()
	node := func() *Manager {
		return NewManagerWithStores(&ProvidersConfig{}, tokens, NewCachedClientCredentialsStore(clients),
			WithProviderStore(rows), WithAllowPrivateAddresses(true), WithStoredProviderTransport(idp.transport()))
	}
	a, b := node(), node()

	assert.Equal(t, "client-1", connect(t, a, "org1", "acme", "", ""))
	connected, err := b.IsConnected("org1", "acme")
	require.NoError(t, err)
	require.True(t, connected)

	// The edit, as node b's handler writes it.
	row.Scopes, row.Revision = []string{"read", "write"}, 2
	rows.put(row)
	b.InvalidateStoredProviders("org1")

	connected, err = a.IsConnected("org1", "acme")
	require.NoError(t, err)
	assert.False(t, connected, "node a reads the revision from the table")
	// Node a's cache still holds client-1; it was registered for revision 1.
	assert.Equal(t, "client-2", connect(t, a, "org1", "acme", "", ""))
	assert.Equal(t, "client-2", connect(t, b, "org1", "acme", "", ""))
}

// A registration that finishes after an edit saves a client for the old
// revision, which the next connection replaces; a flow started before the
// edit can't finish after it.
func TestStoredProviderEditRacingAConnect(t *testing.T) {
	idp := newFakeIdP(t)
	row := StoredProvider{OrgID: "org1", ID: "acme", Name: "Acme", URL: idp.srv.URL + "/as", Scopes: []string{"read"}, UsePKCE: true, Revision: 1}
	rows := newMemProviders(row)
	m := storedManager(idp, rows)

	_, state, err := m.GetAuthURLForScopes(context.Background(), "org1", "acme", "", "", "https://forge.example.com/oauth/callback", nil)
	require.NoError(t, err)
	row.Revision = 2
	rows.put(row)
	_, err = m.ExchangeCode(context.Background(), "code", state)
	require.ErrorIs(t, err, ErrProviderChanged)
	connected, err := m.IsConnected("org1", "acme")
	require.NoError(t, err)
	assert.False(t, connected)
	assert.Equal(t, "client-2", connect(t, m, "org1", "acme", "", ""), "the client registered for revision 1 is replaced")
}

// A DCR client registered at another endpoint is replaced: the resource's
// authorization server changed.
func TestRegisteredClientFollowsTheRegistrationEndpoint(t *testing.T) {
	creds := &clientCredentials{ClientID: "c", RegistrationEndpoint: "https://a.example.com/register", Revision: 3}
	assert.True(t, creds.fits("https://a.example.com/register", 3))
	assert.False(t, creds.fits("https://b.example.com/register", 3))
	assert.False(t, creds.fits("https://a.example.com/register", 4))
	legacy := &clientCredentials{ClientID: "c"}
	assert.True(t, legacy.fits("https://a.example.com/register", 0), "a host provider's client saved before endpoints were recorded")
	assert.False(t, legacy.fits("https://a.example.com/register", 1))
}

// The token exchange and refresh of a stored provider go through the guarded
// client: a token URL on a refused address fails.
func TestStoredProviderTokenRequestsRefusePrivateAddresses(t *testing.T) {
	idp := newFakeIdP(t)
	port := idp.srv.URL[strings.LastIndex(idp.srv.URL, ":")+1:]
	local := "https://localhost:" + port
	rows := newMemProviders(StoredProvider{
		OrgID: "org1", ID: "typed", Name: "Typed", URL: "https://idp.example.com",
		AuthURL: local + "/typed/authorize", TokenURL: local + "/typed/token", ClientID: "cid", UsePKCE: true, Revision: 1,
	})
	m := NewManagerWithStore(&ProvidersConfig{}, NewInMemoryTokenStore(), WithProviderStore(rows), WithStoredProviderTransport(idp.transport()))

	_, state, err := m.GetAuthURLForScopes(context.Background(), "org1", "typed", "", "", "https://forge.example.com/oauth/callback", nil)
	require.NoError(t, err, "typed endpoints are not fetched to start a flow")
	_, err = m.ExchangeCode(context.Background(), "code", state)
	require.ErrorIs(t, err, ErrAddressRefused)

	require.NoError(t, m.store.Save("org1", "typed", &tokenEntry{
		token:    &oauth2.Token{AccessToken: "old", RefreshToken: "r", Expiry: time.Now().Add(-time.Hour)},
		clientID: "cid", endpoint: oauth2.Endpoint{TokenURL: local + "/typed/token", AuthStyle: oauth2.AuthStyleInParams},
		revision: 1,
	}))
	_, err = m.GetAccessToken(context.Background(), "org1", "typed")
	require.ErrorIs(t, err, ErrRefreshFailed)
	require.ErrorIs(t, err, ErrAddressRefused)
}

// A host provider's token written to the keychain before revisions existed
// (no revision field) still works.
func TestHostTokenWithoutRevisionStillWorks(t *testing.T) {
	keyring.MockInit()
	store := NewKeychainTokenStoreWithService("forge-test")
	raw := `{"access_token":"legacy","token_type":"Bearer","refresh_token":"","expiry":"0001-01-01T00:00:00Z","client_id":"cid","scopes":["repo"]}`
	require.NoError(t, keyring.Set("forge-test", StoreKey("org1", "github"), raw))
	m := NewManagerWithStore(&ProvidersConfig{Providers: map[string]ProviderConfig{
		"github": {AuthURL: "https://github.com/login/oauth/authorize", TokenURL: "https://github.com/login/oauth/access_token", Scopes: []string{"repo"}},
	}}, store, WithProviderStore(newMemProviders()))
	m.CheckAndUpdateProvider("github", nil)
	connected, err := m.IsConnected("org1", "github")
	require.NoError(t, err)
	assert.True(t, connected)
	token, err := m.GetAccessToken(context.Background(), "org1", "github")
	require.NoError(t, err)
	assert.Equal(t, "legacy", token)
}

func TestDiscoveryCacheIsBounded(t *testing.T) {
	d := newDiscoverer(nil)
	for i := 0; i < maxDiscoveryCache+50; i++ {
		d.put(fmt.Sprintf("url|https://p%d.example.com", i), &resolvedProvider{fetchedAt: time.Now()})
	}
	assert.Len(t, d.cache, maxDiscoveryCache)
	_, ok := d.get("url|https://p0.example.com")
	assert.False(t, ok, "the least recently used entry went first")
	_, ok = d.get(fmt.Sprintf("url|https://p%d.example.com", maxDiscoveryCache+49))
	assert.True(t, ok)

	d.put("url|old", &resolvedProvider{fetchedAt: time.Now().Add(-2 * discoveryTTL)})
	_, ok = d.get("url|old")
	assert.False(t, ok, "an expired entry is dropped")

	long := strings.Repeat("s", maxScopeLength+1)
	scopes := []string{"read", long, "bad scope"}
	for i := 0; i < maxScopesSupported+10; i++ {
		scopes = append(scopes, fmt.Sprintf("s%d", i))
	}
	capped := capScopes(scopes)
	assert.Len(t, capped, maxScopesSupported)
	assert.Equal(t, "read", capped[0])
	assert.NotContains(t, capped, long)
	assert.NotContains(t, capped, "bad scope")
}

func TestRefusedAddresses(t *testing.T) {
	for _, raw := range []string{
		"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1", "0.1.2.3",
		"192.0.0.8", "198.18.0.1", "198.19.255.255", "240.0.0.1", "255.255.255.255",
		"::1", "::", "fe80::1", "fc00::1", "fec0::1", "::ffff:10.0.0.1",
		"64:ff9b::a00:1", "64:ff9b::7f00:1", "64:ff9b:1::a00:1", "2002:a00:1::", "2002:7f00:1::",
		"2001::1", "::10.0.0.1", "::127.0.0.1",
	} {
		assert.True(t, refusedAddress(netip.MustParseAddr(raw)), raw)
	}
	for _, raw := range []string{"93.184.216.34", "8.8.8.8", "2606:4700::1111", "64:ff9b::808:808", "2002:808:808::", "2001:db8::1", "::ffff:8.8.8.8"} {
		assert.False(t, refusedAddress(netip.MustParseAddr(raw)), raw)
	}
}
