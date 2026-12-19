package api

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/oauth"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

func TestSpawnSignIns(t *testing.T) {
	s := NewServer(newFixtureStore(t), nil, nil, nil, nil, ":0")
	s.oauthManager = oauth.NewManager(&oauth.ProvidersConfig{Providers: map[string]oauth.ProviderConfig{
		"dragonscale": {DisplayName: "Dragonscale", SignIn: oauth.SignInPerson},
		"shared":      {DisplayName: "Shared"},
		"shiti":       {Visibility: oauth.VisibilityPrivate, Owner: "u1"},
	}})
	// The server resolves the providers for the guild's organization, and
	// SpawnSignIns reads what it put in the spawn request.
	spawn := func(gm *store.GuildModel, requirements protocol.CredentialRequirements) (protocol.CredentialRequirements, string, []string, string) {
		providers, refusal := s.SpawnOAuthProviders(gm, requirements)
		if refusal != "" {
			return requirements, "", nil, refusal
		}
		return SpawnSignIns(gm, requirements, providers)
	}
	optional := true
	requirements := protocol.CredentialRequirements{OAuth: []protocol.OAuthNeed{
		{Provider: "dragonscale", Env: "OPENAI_API_KEY"},
		{Provider: "shared", Env: "SHARED"},
	}}
	chat := &store.GuildModel{OrganizationID: "org1", CreatedBy: "u1"}
	kept, user, personal, refusal := spawn(chat, requirements)
	assert.Empty(t, refusal)
	assert.Equal(t, "u1", user)
	assert.Equal(t, []string{"dragonscale"}, personal)
	assert.Len(t, kept.OAuth, 2)

	// A service has no one behind it.
	service := &store.GuildModel{OrganizationID: "org1", CreatedBy: "u1", Properties: map[string]interface{}{serviceProperty: true}}
	_, _, _, refusal = spawn(service, requirements)
	assert.Equal(t, "Dragonscale needs the sign-in of the person launching, and no one started this launch.", refusal)
	// An optional one is left out instead.
	optionalNeeds := protocol.CredentialRequirements{OAuth: []protocol.OAuthNeed{{Provider: "dragonscale", Env: "OPENAI_API_KEY", Optional: &optional}}}
	kept, _, personal, refusal = spawn(service, optionalNeeds)
	assert.Empty(t, refusal)
	assert.Empty(t, personal)
	assert.Empty(t, kept.OAuth)

	// Another person's private provider is out of sight.
	other := &store.GuildModel{OrganizationID: "org1", CreatedBy: "u2"}
	_, _, _, refusal = spawn(other, protocol.CredentialRequirements{OAuth: []protocol.OAuthNeed{{Provider: "shiti", Env: "X"}}})
	assert.Equal(t, "No sign-in provider named shiti.", refusal)
}

// A provider no one defines carries a revision no token has, so its token
// is never read; a known one carries its revision.
func TestSpawnOAuthProvidersMarksUnknownProviders(t *testing.T) {
	s := NewServer(newFixtureStore(t), nil, nil, nil, nil, ":0")
	s.oauthManager = oauth.NewManager(&oauth.ProvidersConfig{Providers: map[string]oauth.ProviderConfig{"shared": {}}})
	gm := &store.GuildModel{OrganizationID: "org1", CreatedBy: "u1"}
	providers, refusal := s.SpawnOAuthProviders(gm, protocol.CredentialRequirements{OAuth: []protocol.OAuthNeed{
		{Provider: "shared", Env: "A"}, {Provider: "gone", Env: "B"},
	}})
	assert.Empty(t, refusal)
	assert.Equal(t, []protocol.SpawnOAuthProvider{
		{ID: "shared", SignIn: oauth.SignInOrganization, DisplayName: "shared"},
		{ID: "gone", SignIn: oauth.SignInOrganization, Revision: oauth.UnknownProviderRevision},
	}, providers)
}
