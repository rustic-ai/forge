package oauth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"golang.org/x/oauth2"
)

func boolPtr(b bool) *bool { return &b }

func TestCheckClientCredentials(t *testing.T) {
	m := NewManager(&ProvidersConfig{
		Providers: map[string]ProviderConfig{
			// PKCE is on by default.
			"pkce":   {AuthURL: "https://example.com/authorize", TokenURL: "https://example.com/token"},
			"nopkce": {AuthURL: "https://example.com/authorize", TokenURL: "https://example.com/token", UsePKCE: boolPtr(false)},
			"dcr":    {ResourceURL: "https://mcp.example.com/mcp", UseDCRP: true},
		},
	})

	tests := []struct {
		name, provider, clientID, clientSecret string
		wantErr                                string
	}{
		{"pkce, confidential client", "pkce", "cid", "csecret", ""},
		{"pkce, public client", "pkce", "cid", "", ""},
		{"pkce, blank secret is a public client", "pkce", "cid", "  ", ""},
		{"pkce, no client id", "pkce", "", "csecret", "clientId is required"},
		{"pkce, blank client id", "pkce", "  ", "", "clientId is required"},
		{"no pkce, confidential client", "nopkce", "cid", "csecret", ""},
		{"no pkce, public client", "nopkce", "cid", "", "clientSecret is required"},
		{"no pkce, no client id", "nopkce", "", "", "clientId is required"},
		{"dcr, nothing sent", "dcr", "", "", ""},
		{"dcr, client id sent", "dcr", "cid", "", "dynamic client registration"},
		{"dcr, secret sent", "dcr", "", "csecret", "dynamic client registration"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := m.CheckClientCredentials("", tc.provider, tc.clientID, tc.clientSecret)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want one containing %q", err, tc.wantErr)
			}
		})
	}
}

// A public client has no secret, so the token request must carry client_id in
// the body and no HTTP Basic header, and PKCE must bind the code to it.
func TestPublicClient_ExchangeIdentifiesByClientIDInBody(t *testing.T) {
	var gotAuth string
	var gotForm url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if err := r.ParseForm(); err != nil {
			t.Errorf("parsing token request: %v", err)
		}
		gotForm = r.PostForm
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"access","token_type":"Bearer","expires_in":3600,"refresh_token":"refresh"}`))
	}))
	t.Cleanup(srv.Close)

	m := NewManager(&ProvidersConfig{
		Providers: map[string]ProviderConfig{
			"native": {AuthURL: srv.URL + "/authorize", TokenURL: srv.URL + "/token", Scopes: []string{"openid"}},
		},
	})
	m.CheckAndUpdateProvider("native", nil)

	authURL, state, err := m.GetAuthURL(context.Background(), "org1", "native", "public-cid", "", "https://example.com/cb")
	if err != nil {
		t.Fatalf("GetAuthURL failed: %v", err)
	}
	if got := queryParam(t, authURL, "code_challenge"); got == "" {
		t.Error("authorization request has no code_challenge; a public client needs PKCE")
	}
	if got := queryParam(t, authURL, "client_id"); got != "public-cid" {
		t.Errorf("client_id = %q, want public-cid", got)
	}

	if _, err := m.ExchangeCode(context.Background(), "the-code", state); err != nil {
		t.Fatalf("ExchangeCode failed: %v", err)
	}
	if gotAuth != "" {
		t.Errorf("Authorization header = %q, want none for a public client", gotAuth)
	}
	if got := gotForm.Get("client_id"); got != "public-cid" {
		t.Errorf("token request client_id = %q, want public-cid", got)
	}
	if _, sent := gotForm["client_secret"]; sent {
		t.Errorf("token request sent client_secret %q, want none", gotForm.Get("client_secret"))
	}
	if gotForm.Get("code_verifier") == "" {
		t.Error("token request has no code_verifier")
	}

	entry, ok, err := m.store.Load("org1", "native")
	if err != nil {
		t.Fatalf("loading the stored token: %v", err)
	}
	if !ok {
		t.Fatal("expected a stored token")
	}
	// Stored with the token, so refreshes authenticate the same way.
	if entry.endpoint.AuthStyle != oauth2.AuthStyleInParams {
		t.Errorf("stored auth style = %v, want AuthStyleInParams", entry.endpoint.AuthStyle)
	}
}

// A confidential client keeps x/oauth2's auto-detected auth style.
func TestConfidentialClient_KeepsAutoDetectedAuthStyle(t *testing.T) {
	m := NewManager(&ProvidersConfig{
		Providers: map[string]ProviderConfig{
			"web": {AuthURL: "https://example.com/authorize", TokenURL: "https://example.com/token"},
		},
	})
	m.CheckAndUpdateProvider("web", nil)

	_, state, err := m.GetAuthURL(context.Background(), "org1", "web", "cid", "csecret", "https://example.com/cb")
	if err != nil {
		t.Fatalf("GetAuthURL failed: %v", err)
	}
	m.mu.Lock()
	flow := m.pendingFlows[state]
	m.mu.Unlock()
	if flow == nil {
		t.Fatal("expected a pending flow")
	}
	if flow.endpoint.AuthStyle != oauth2.AuthStyleAutoDetect {
		t.Errorf("auth style = %v, want AuthStyleAutoDetect", flow.endpoint.AuthStyle)
	}
}
