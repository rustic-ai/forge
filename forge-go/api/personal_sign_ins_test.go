package api

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/oauth"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

func TestSpawnSignIns(t *testing.T) {
	providers := &oauth.ProvidersConfig{Providers: map[string]oauth.ProviderConfig{
		"dragonscale": {DisplayName: "Dragonscale", SignIn: oauth.SignInPerson},
		"shared":      {DisplayName: "Shared"},
		"shiti":       {Visibility: oauth.VisibilityPrivate, Owner: "u1"},
	}}
	optional := true
	requirements := protocol.CredentialRequirements{OAuth: []protocol.OAuthNeed{
		{Provider: "dragonscale", Env: "OPENAI_API_KEY"},
		{Provider: "shared", Env: "SHARED"},
	}}
	chat := &store.GuildModel{OrganizationID: "org1", CreatedBy: "u1"}
	kept, user, personal, refusal := SpawnSignIns(chat, requirements, providers)
	assert.Empty(t, refusal)
	assert.Equal(t, "u1", user)
	assert.Equal(t, []string{"dragonscale"}, personal)
	assert.Len(t, kept.OAuth, 2)

	// A service has no one behind it.
	service := &store.GuildModel{OrganizationID: "org1", CreatedBy: "u1", Properties: map[string]interface{}{serviceProperty: true}}
	_, _, _, refusal = SpawnSignIns(service, requirements, providers)
	assert.Equal(t, "Dragonscale needs the sign-in of the person launching, and no one started this launch.", refusal)
	// An optional one is left out instead.
	optionalNeeds := protocol.CredentialRequirements{OAuth: []protocol.OAuthNeed{{Provider: "dragonscale", Env: "OPENAI_API_KEY", Optional: &optional}}}
	kept, _, personal, refusal = SpawnSignIns(service, optionalNeeds, providers)
	assert.Empty(t, refusal)
	assert.Empty(t, personal)
	assert.Empty(t, kept.OAuth)

	// Another person's private provider is out of sight.
	other := &store.GuildModel{OrganizationID: "org1", CreatedBy: "u2"}
	_, _, _, refusal = SpawnSignIns(other, protocol.CredentialRequirements{OAuth: []protocol.OAuthNeed{{Provider: "shiti", Env: "X"}}}, providers)
	assert.Equal(t, "No sign-in provider named shiti.", refusal)
}
