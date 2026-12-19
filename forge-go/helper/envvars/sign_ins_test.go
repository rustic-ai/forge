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

// revisionProvider answers a token only when the read carries the revision
// it expects.
type revisionProvider struct{ want int64 }

func (p revisionProvider) Resolve(ctx context.Context, key string) (string, error) {
	if revision, ok := oauth.TokenRevisionFrom(ctx); ok && revision == p.want {
		return "tok", nil
	}
	return "", errors.New("wrong revision")
}

// A launch reads its tokens at the provider revisions its spawn request
// names.
func TestSignInsForCarriesProviderRevisions(t *testing.T) {
	req := &protocol.SpawnRequest{SignInUser: "u1", PersonalSignIns: []string{"mine"}, OAuthProviders: []protocol.SpawnOAuthProvider{
		{ID: "acme", SignIn: oauth.SignInOrganization, Revision: 4},
		{ID: "mine", SignIn: oauth.SignInPerson},
	}}
	signIns := SignInsFor(req)
	if signIns.User != "u1" || len(signIns.Personal) != 1 || signIns.Revisions["acme"] != 4 {
		t.Fatalf("sign-ins: %+v", signIns)
	}
	requirements := protocol.CredentialRequirements{OAuth: []protocol.OAuthNeed{{Provider: "acme", Env: "ACME_TOKEN", Scopes: []string{}}}}
	guild := &protocol.GuildSpec{ID: "g1", Name: "G"}
	agent := &protocol.AgentSpec{ID: "a1", Name: "A", ClassName: "x.A"}
	if _, err := BuildAgentLaunch(context.Background(), "", guild, agent, requirements, revisionProvider{want: 4}, "org1", signIns); err != nil {
		t.Fatalf("build launch: %v", err)
	}
}
