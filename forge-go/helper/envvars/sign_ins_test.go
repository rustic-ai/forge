package envvars

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/oauth"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

// A per-person sign-in is read from the launching person's own token, an
// organization sign-in from the organization's, and a per-person one with no
// person is refused.
func TestPersonalSignInsReadThePersonsToken(t *testing.T) {
	guild := &protocol.GuildSpec{ID: "g1", Name: "G"}
	agent := &protocol.AgentSpec{ID: "a1", Name: "A", ClassName: "x.A"}
	provider := &mockSecretProvider{secrets: map[string]string{
		oauth.StoreKey("org1", "shared"):                                 "org-token",
		oauth.StoreKey(oauth.PersonSubject("org1", "u1"), "dragonscale"): "u1-token",
		oauth.StoreKey(oauth.PersonSubject("org1", "u2"), "dragonscale"): "u2-token",
		oauth.StoreKey("org1", "dragonscale"):                            "org-dragonscale-token",
	}}
	requirements := protocol.CredentialRequirements{OAuth: []protocol.OAuthNeed{
		{Provider: "dragonscale", Env: "OPENAI_API_KEY", Label: "Dragonscale", Scopes: []string{}},
		{Provider: "shared", Env: "SHARED_TOKEN", Label: "Shared", Scopes: []string{}},
	}}
	env := func(signIns SignIns) map[string]string {
		launch, err := BuildAgentLaunch(context.Background(), "", guild, agent, requirements, provider, "org1", signIns)
		if err != nil {
			t.Fatalf("build launch: %v", err)
		}
		out := map[string]string{}
		for _, kv := range launch.Env {
			key, value, _ := strings.Cut(kv, "=")
			out[key] = value
		}
		return out
	}
	got := env(SignIns{User: "u1", Personal: []string{"dragonscale"}})
	if got["OPENAI_API_KEY"] != "u1-token" || got["SHARED_TOKEN"] != "org-token" {
		t.Fatalf("u1's launch got %q and %q", got["OPENAI_API_KEY"], got["SHARED_TOKEN"])
	}
	if got := env(SignIns{User: "u2", Personal: []string{"dragonscale"}}); got["OPENAI_API_KEY"] != "u2-token" {
		t.Fatalf("u2's launch got %q", got["OPENAI_API_KEY"])
	}
	_, err := BuildAgentLaunch(context.Background(), "", guild, agent, requirements, provider, "org1", SignIns{Personal: []string{"dragonscale"}})
	if !errors.Is(err, oauth.ErrPersonRequired) {
		t.Fatalf("a launch with no person: %v", err)
	}
}
