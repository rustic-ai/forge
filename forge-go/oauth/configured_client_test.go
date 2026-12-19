package oauth

import (
	"context"
	"os"
	"strings"
	"testing"

	"golang.org/x/oauth2"
)

func configuredClientManager(t *testing.T) *Manager {
	t.Helper()
	m := NewManager(&ProvidersConfig{
		Providers: map[string]ProviderConfig{
			"native": {
				AuthURL:  "https://idp.example.com/authorize",
				TokenURL: "https://idp.example.com/token",
				Scopes:   []string{"openid"},
				ClientID: "configured-cid",
			},
		},
	})
	m.CheckAndUpdateProvider("native", nil)
	return m
}

func TestConfiguredClient_NeedsNoCallerCredentials(t *testing.T) {
	m := configuredClientManager(t)
	if m.RequiresClientCredentials("", "native") {
		t.Error("RequiresClientCredentials = true, want false for a configured client_id")
	}
	providers, err := m.ListProviders("org1", "", "https://forge.example.com")
	if err != nil {
		t.Fatalf("ListProviders failed: %v", err)
	}
	if len(providers) != 1 || providers[0].RequiresClientCredentials {
		t.Errorf("listed providers = %+v, want native without requiresClientCredentials", providers)
	}

	if err := m.CheckClientCredentials("", "native", "", ""); err != nil {
		t.Errorf("no credentials sent: unexpected error %v", err)
	}
	for _, sent := range [][2]string{{"cid", ""}, {"", "csecret"}, {"cid", "csecret"}} {
		err := m.CheckClientCredentials("", "native", sent[0], sent[1])
		if err == nil || !strings.Contains(err.Error(), "client is configured") {
			t.Errorf("credentials %q sent: error = %v, want one saying the client is configured", sent, err)
		}
	}
}

func TestConfiguredClient_UsedAsPublicClient(t *testing.T) {
	m := configuredClientManager(t)

	authURL, state, err := m.GetAuthURL(context.Background(), "org1", "native", "", "", "https://example.com/cb")
	if err != nil {
		t.Fatalf("GetAuthURL failed: %v", err)
	}
	if got := queryParam(t, authURL, "client_id"); got != "configured-cid" {
		t.Errorf("client_id = %q, want the configured one", got)
	}
	if queryParam(t, authURL, "code_challenge") == "" {
		t.Error("authorization request has no code_challenge; a configured public client needs PKCE")
	}

	m.mu.Lock()
	flow := m.pendingFlows[state]
	m.mu.Unlock()
	if flow == nil {
		t.Fatal("expected a pending flow")
	}
	if flow.clientID != "configured-cid" || flow.clientSecret != "" {
		t.Errorf("flow client = %q / %q, want the configured client with no secret", flow.clientID, flow.clientSecret)
	}
	if flow.endpoint.AuthStyle != oauth2.AuthStyleInParams {
		t.Errorf("auth style = %v, want AuthStyleInParams", flow.endpoint.AuthStyle)
	}
}

func TestLoadProvidersConfig_ClientID(t *testing.T) {
	load := func(t *testing.T, yaml string) (*ProvidersConfig, error) {
		t.Helper()
		path := t.TempDir() + "/providers.yaml"
		if err := os.WriteFile(path, []byte(yaml), 0644); err != nil {
			t.Fatal(err)
		}
		return LoadProvidersConfig(path)
	}

	t.Run("interpolates and trims", func(t *testing.T) {
		t.Setenv("TEST_OAUTH_CLIENT_ID", " env-cid ")
		cfg, err := load(t, `providers:
  native:
    auth_url: https://idp.example.com/authorize
    token_url: https://idp.example.com/token
    client_id: ${TEST_OAUTH_CLIENT_ID}`)
		if err != nil {
			t.Fatalf("LoadProvidersConfig failed: %v", err)
		}
		if got := cfg.Providers["native"].ClientID; got != "env-cid" {
			t.Errorf("client_id = %q, want env-cid", got)
		}
	})

	t.Run("an unset variable leaves the client to the caller", func(t *testing.T) {
		cfg, err := load(t, `providers:
  native:
    auth_url: https://idp.example.com/authorize
    token_url: https://idp.example.com/token
    client_id: ${TEST_OAUTH_CLIENT_ID_UNSET}`)
		if err != nil {
			t.Fatalf("LoadProvidersConfig failed: %v", err)
		}
		if !cfg.Providers["native"].RequiresClientCredentials() {
			t.Error("RequiresClientCredentials = false, want true when client_id resolves to nothing")
		}
	})

	for _, tc := range []struct{ name, yaml, wantErr string }{
		{"without pkce", `providers:
  native:
    auth_url: https://idp.example.com/authorize
    token_url: https://idp.example.com/token
    client_id: cid
    use_pkce: false`, "requires PKCE"},
		{"with dcr", `providers:
  mcp:
    resource_url: https://mcp.example.com/mcp
    use_dcrp: true
    client_id: cid`, "cannot be combined with use_dcrp"},
	} {
		t.Run("rejects client_id "+tc.name, func(t *testing.T) {
			_, err := load(t, tc.yaml)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want one containing %q", err, tc.wantErr)
			}
		})
	}
}
