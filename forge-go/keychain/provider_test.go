package keychain

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/rustic-ai/forge/forge-go/forgepath"
	"github.com/rustic-ai/forge/forge-go/oauth"
	"github.com/rustic-ai/forge/forge-go/secrets"
	"github.com/zalando/go-keyring"
)

func TestSecretProvider_PlainSecret(t *testing.T) {
	keyring.MockInit()

	if err := keyring.Set(forgepath.KeychainService(), "MY_API_KEY", "sk-abc123"); err != nil {
		t.Fatalf("seed: %v", err)
	}

	p := NewSecretProvider()
	val, err := p.Resolve(context.Background(), "MY_API_KEY")
	if err != nil {
		t.Fatalf("expected plain secret, got error: %v", err)
	}
	if val != "sk-abc123" {
		t.Errorf("expected sk-abc123, got %s", val)
	}
}

func TestSecretProvider_OAuthToken(t *testing.T) {
	keyring.MockInit()

	mgr := oauth.NewManager(&oauth.ProvidersConfig{})
	mgr.SeedToken("org1", "github", "ghp_test456")
	SetOAuthManager(mgr)
	t.Cleanup(func() { SetOAuthManager(nil) })

	p := NewSecretProvider()
	val, err := p.Resolve(context.Background(), "oauth:org1|github")
	if err != nil {
		t.Fatalf("expected OAuth token, got error: %v", err)
	}
	if val != "ghp_test456" {
		t.Errorf("expected ghp_test456, got %s", val)
	}
}

func TestSecretProvider_OAuthToken_NoManager_JSONFallback(t *testing.T) {
	keyring.MockInit()

	raw := `{"access_token":"ghp_fallback","token_type":"bearer","refresh_token":"","expiry":"0001-01-01T00:00:00Z"}`
	if err := keyring.Set(forgepath.KeychainService(), "oauth:org1|github", raw); err != nil {
		t.Fatalf("seed: %v", err)
	}

	p := NewSecretProvider()
	val, err := p.Resolve(context.Background(), "oauth:org1|github")
	if err != nil {
		t.Fatalf("expected token from JSON fallback, got error: %v", err)
	}
	if val != "ghp_fallback" {
		t.Errorf("expected ghp_fallback, got %s", val)
	}
}

func TestSecretProvider_OAuthToken_NoManager_InvalidJSON(t *testing.T) {
	keyring.MockInit()

	if err := keyring.Set(forgepath.KeychainService(), "oauth:org1|github", "not-json"); err != nil {
		t.Fatalf("seed: %v", err)
	}

	p := NewSecretProvider()
	_, err := p.Resolve(context.Background(), "oauth:org1|github")
	if !errors.Is(err, secrets.ErrSecretNotFound) {
		t.Errorf("expected ErrSecretNotFound for invalid JSON, got %v", err)
	}
}

func TestSecretProvider_NotFound(t *testing.T) {
	keyring.MockInit()

	p := NewSecretProvider()
	_, err := p.Resolve(context.Background(), "NONEXISTENT")
	if !errors.Is(err, secrets.ErrSecretNotFound) {
		t.Errorf("expected ErrSecretNotFound, got %v", err)
	}
}

func TestSecretProvider_UserIsolation(t *testing.T) {
	keyring.MockInit()

	mgr := oauth.NewManager(&oauth.ProvidersConfig{})
	mgr.SeedToken("alice", "github", "token-alice")
	mgr.SeedToken("bob", "github", "token-bob")
	SetOAuthManager(mgr)
	t.Cleanup(func() { SetOAuthManager(nil) })

	p := NewSecretProvider()
	ctx := context.Background()

	for _, tc := range []struct{ key, want string }{
		{"oauth:alice|github", "token-alice"},
		{"oauth:bob|github", "token-bob"},
	} {
		val, err := p.Resolve(ctx, tc.key)
		if err != nil || val != tc.want {
			t.Errorf("key %s: expected %s, got %q err=%v", tc.key, tc.want, val, err)
		}
	}
}

func TestSecretProvider_NonOAuthJSONReturnedRaw(t *testing.T) {
	keyring.MockInit()

	raw := `{"some_field":"some_value"}`
	if err := keyring.Set(forgepath.KeychainService(), "JSON_SECRET", raw); err != nil {
		t.Fatalf("seed: %v", err)
	}

	p := NewSecretProvider()
	val, err := p.Resolve(context.Background(), "JSON_SECRET")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if val != raw {
		t.Errorf("expected raw JSON, got %s", val)
	}
}

func TestSecretProvider_InExplicitProviderChain(t *testing.T) {
	keyring.MockInit()

	if err := keyring.Set(forgepath.KeychainService(), "CHAIN_KEY", "chain_value"); err != nil {
		t.Fatalf("seed: %v", err)
	}

	provider, _, _, err := secrets.NewProviderChain("keychain")
	if err != nil {
		t.Fatalf("construct provider chain: %v", err)
	}
	val, err := provider.Resolve(context.Background(), "CHAIN_KEY")
	if err != nil {
		t.Fatalf("expected explicit provider chain to resolve from keychain, got: %v", err)
	}
	if val != "chain_value" {
		t.Errorf("expected chain_value, got %s", val)
	}
}

// A launch's token must carry the provider revision its spawn request names
// or a newer one: an older one is deleted. A provider the spawn couldn't
// resolve has no token, and with no revision only a token without one is
// used.
func TestSecretProvider_OAuthToken_NoManager_Revision(t *testing.T) {
	keyring.MockInit()
	service := forgepath.KeychainService()
	p := NewSecretProvider()
	seed := func(revision int) {
		raw := fmt.Sprintf(`{"access_token":"tok","revision":%d}`, revision)
		if err := keyring.Set(service, "oauth:org1|acme", raw); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	at := func(revision int64) context.Context { return oauth.WithTokenRevision(context.Background(), revision) }

	seed(2)
	for _, want := range []int64{1, 2} {
		if val, err := p.Resolve(at(want), "oauth:org1|acme"); err != nil || val != "tok" {
			t.Fatalf("token at 2, spawn at %d: got %q, %v", want, val, err)
		}
	}
	if _, err := p.Resolve(context.Background(), "oauth:org1|acme"); !errors.Is(err, secrets.ErrSecretNotFound) {
		t.Fatalf("no revision in the context: expected not found, got %v", err)
	}
	if _, err := p.Resolve(at(oauth.UnknownProviderRevision), "oauth:org1|acme"); !errors.Is(err, secrets.ErrSecretNotFound) {
		t.Fatalf("unknown provider: expected not found, got %v", err)
	}
	if _, err := keyring.Get(service, "oauth:org1|acme"); err != nil {
		t.Fatalf("the token is kept: %v", err)
	}
	if _, err := p.Resolve(at(3), "oauth:org1|acme"); !errors.Is(err, secrets.ErrSecretNotFound) {
		t.Fatalf("older token: expected not found, got %v", err)
	}
	if _, err := keyring.Get(service, "oauth:org1|acme"); !errors.Is(err, keyring.ErrNotFound) {
		t.Fatalf("an older token is deleted, got %v", err)
	}

	// A host provider's token written before revisions existed still works.
	if err := keyring.Set(service, "oauth:org1|github", `{"access_token":"legacy","token_type":"bearer"}`); err != nil {
		t.Fatal(err)
	}
	for _, ctx := range []context.Context{context.Background(), at(0)} {
		if val, err := p.Resolve(ctx, "oauth:org1|github"); err != nil || val != "legacy" {
			t.Fatalf("legacy token: got %q, %v", val, err)
		}
	}
}
