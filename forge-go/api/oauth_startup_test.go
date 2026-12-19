package api

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zalando/go-keyring"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/dependencies/deptest"
	"github.com/rustic-ai/forge/forge-go/forgepath"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/secrets"
)

// A profile naming a provider the host file no longer defines, or a scope it
// no longer allows, doesn't stop Forge (oauth-providers.md §4): it is logged,
// and preflight refuses its launches naming the provider.
func TestStartupWithUnknownOAuthProviderInAProfile(t *testing.T) {
	keyring.MockInit()
	path := filepath.Join(t.TempDir(), "oauth-providers.yaml")
	require.NoError(t, os.WriteFile(path, []byte("providers:\n  shared:\n    auth_url: https://idp.example.com/a\n    token_url: https://idp.example.com/t\n    scopes: [read]\n  other:\n    auth_url: https://idp.example.com/a\n    token_url: https://idp.example.com/t\n    scopes: [read]\n"), 0o600))
	t.Setenv(forgepath.OAuthProvidersConfigEnv, path)

	db := newFixtureStore(t)
	deptest.Implementation(t, db, dependencies.Implementation{
		ID: "com.example.chat", Version: "1.0.0", ClassName: "chat.Resolver", ProvidedType: "test.Chat",
		CredentialSlots: []dependencies.CredentialSlot{{Env: "OPENAI_API_KEY"}, {Env: "SHARED_TOKEN"}},
	})
	deptest.Profile(t, db, testOrgID, "gone", "com.example.chat", nil, &protocol.CredentialRequirements{
		OAuth: []protocol.OAuthNeed{{Provider: "removed", Env: "OPENAI_API_KEY", Scopes: []string{}}},
	})
	deptest.Profile(t, db, testOrgID, "too-wide", "com.example.chat", nil, &protocol.CredentialRequirements{
		OAuth: []protocol.OAuthNeed{{Provider: "shared", Env: "SHARED_TOKEN", Scopes: []string{"admin"}}},
	})
	// A profile with a bad need still activates its other providers.
	deptest.Profile(t, db, testOrgID, "mixed", "com.example.chat", nil, &protocol.CredentialRequirements{
		OAuth: []protocol.OAuthNeed{
			{Provider: "removed", Env: "OPENAI_API_KEY", Scopes: []string{}},
			{Provider: "other", Env: "SHARED_TOKEN", Scopes: []string{"read"}},
		},
	})

	s := NewServer(db, nil, nil, nil, nil, ":0")
	require.NoError(t, s.WithSecureStores(secrets.NewCachedProvider(secrets.NewChainSecretProvider())))
	t.Cleanup(s.ClearSecureCaches)

	require.True(t, s.oauthManager.ProviderExists(testOrgID, "other"), "the profile's other provider is activated")

	requirement := LaunchRequirement{Kind: "oauth", provider: "removed"}
	require.NoError(t, s.setRequirementStatus(&requirement, testOrgID, "u1"))
	require.Equal(t, "provider_unavailable", requirement.Status)
	require.Equal(t, "No sign-in provider named removed.", requirement.Detail)
	requirement = LaunchRequirement{Kind: "oauth", provider: "shared", Scopes: []string{"admin"}}
	require.NoError(t, s.setRequirementStatus(&requirement, testOrgID, "u1"))
	require.Equal(t, "provider_unavailable", requirement.Status)
}
