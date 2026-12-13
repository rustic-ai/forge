package api

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/oauth"
)

func pkceOff() *bool { off := false; return &off }

// oauthTestServer has four providers: a static one using PKCE (the default),
// a static one without PKCE, one using Dynamic Client Registration, and one
// with a configured client_id.
func oauthTestServer(t *testing.T) *Server {
	t.Helper()
	s := NewServer(newFixtureStore(t), nil, nil, nil, nil, ":0")
	s.oauthManager = oauth.NewManager(&oauth.ProvidersConfig{
		Providers: map[string]oauth.ProviderConfig{
			"native":  {AuthURL: "https://idp.example.com/authorize", TokenURL: "https://idp.example.com/token", Scopes: []string{"openid"}},
			"slack":   {AuthURL: "https://slack.example.com/authorize", TokenURL: "https://slack.example.com/token", Scopes: []string{"chat:write"}, UsePKCE: pkceOff()},
			"mcp":     {ResourceURL: "https://mcp.example.com/mcp", UseDCRP: true},
			"bundled": {AuthURL: "https://idp.example.com/authorize", TokenURL: "https://idp.example.com/token", Scopes: []string{"openid"}, ClientID: "configured-cid"},
		},
	})
	for _, id := range []string{"native", "slack", "mcp", "bundled"} {
		s.oauthManager.CheckAndUpdateProvider(id, nil)
	}
	return s
}

// The cases both authorize endpoints share: the DCR provider is only checked
// for refusing credentials, since starting its flow needs discovery.
var clientCredentialCases = []struct {
	name     string
	provider string
	body     authorizeRequest
	want     int
	message  string
}{
	{"pkce provider, public client", "native", authorizeRequest{ClientID: "cid"}, http.StatusOK, ""},
	{"pkce provider, confidential client", "native", authorizeRequest{ClientID: "cid", ClientSecret: "csecret"}, http.StatusOK, ""},
	{"pkce provider, no client id", "native", authorizeRequest{ClientSecret: "csecret"}, http.StatusUnprocessableEntity, "clientId is required"},
	{"provider without pkce, public client", "slack", authorizeRequest{ClientID: "cid"}, http.StatusUnprocessableEntity, "clientSecret is required"},
	{"provider without pkce, confidential client", "slack", authorizeRequest{ClientID: "cid", ClientSecret: "csecret"}, http.StatusOK, ""},
	{"dcr provider, credentials sent", "mcp", authorizeRequest{ClientID: "cid"}, http.StatusUnprocessableEntity, "dynamic client registration"},
	{"configured client, nothing sent", "bundled", authorizeRequest{}, http.StatusOK, ""},
	{"configured client, credentials sent", "bundled", authorizeRequest{ClientID: "cid"}, http.StatusUnprocessableEntity, "client is configured"},
}

func TestOAuthAuthorize_ClientCredentials(t *testing.T) {
	s := oauthTestServer(t)
	for _, tc := range clientCredentialCases {
		t.Run(tc.name, func(t *testing.T) {
			rr := callHandler(t, s.handleOAuthAuthorize(), http.MethodPost,
				"/rustic/oauth/organizations/org1/providers/"+tc.provider+"/authorize", tc.body,
				map[string]string{"org_id": "org1", "provider_id": tc.provider})
			require.Equal(t, tc.want, rr.Code, rr.Body.String())
			if tc.message != "" {
				require.Contains(t, rr.Body.String(), tc.message)
			} else {
				require.Contains(t, rr.Body.String(), "authUrl")
			}
		})
	}
}

func TestLaunchOAuthAction_ClientCredentials(t *testing.T) {
	s := oauthTestServer(t)
	for _, tc := range clientCredentialCases {
		t.Run(tc.name, func(t *testing.T) {
			s.preflightCache().records["pf_test"] = launchPreflightRecord{
				UserID:    "user1",
				OrgID:     "org1",
				ExpiresAt: time.Now().UTC().Add(time.Hour),
				Requirements: map[string]LaunchRequirement{
					"connect": {ID: "connect", Kind: "oauth", provider: tc.provider},
				},
			}
			rr := callHandler(t, s.handleLaunchOAuthAction(), http.MethodPost,
				"/rustic/catalog/launch-preflights/pf_test/requirements/connect/oauth", tc.body,
				map[string]string{"preflight_id": "pf_test", "requirement_id": "connect"})
			require.Equal(t, tc.want, rr.Code, rr.Body.String())
			if tc.message != "" {
				require.Contains(t, rr.Body.String(), tc.message)
			} else {
				require.Contains(t, rr.Body.String(), "authUrl")
			}
		})
	}
}
