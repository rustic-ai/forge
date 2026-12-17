package api

import (
	"fmt"
	"slices"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/oauth"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

// SpawnSignIns says whose sign-ins a spawn uses (profile-schema.md, "Per-person
// sign-ins"): the person, the providers whose sign-in is that person's own, and
// a refusal when the spawn can't use one. A provider the guild's owner can't
// see is refused, and so is a per-person provider in a guild no one is behind
// (a service, or one with no owner): one person's sign-in never serves another
// person's launch. An optional per-person sign-in such a guild can't use is
// left out of the requirements it returns, so no one's token fills it.
func SpawnSignIns(gm *store.GuildModel, requirements protocol.CredentialRequirements, providers *oauth.ProvidersConfig) (kept protocol.CredentialRequirements, userID string, personal []string, refusal string) {
	kept = requirements
	if providers == nil {
		return kept, "", nil, ""
	}
	kept.OAuth = []protocol.OAuthNeed{}
	owner := gm.CreatedBy
	if isServiceGuild(gm.Properties) {
		owner = ""
	}
	for _, need := range requirements.OAuth {
		cfg, ok := providers.Providers[need.Provider]
		if !ok {
			kept.OAuth = append(kept.OAuth, need)
			continue
		}
		name := cfg.DisplayName
		if name == "" {
			name = need.Provider
		}
		if !cfg.VisibleTo(gm.OrganizationID, gm.CreatedBy) {
			return kept, "", nil, fmt.Sprintf("No sign-in provider named %s.", need.Provider)
		}
		if !cfg.PerPerson() {
			kept.OAuth = append(kept.OAuth, need)
			continue
		}
		if owner == "" {
			if need.Optional != nil && *need.Optional {
				continue
			}
			return kept, "", nil, fmt.Sprintf("%s %s.", name, oauth.ErrPersonRequired.Error())
		}
		kept.OAuth = append(kept.OAuth, need)
		if !slices.Contains(personal, need.Provider) {
			personal = append(personal, need.Provider)
		}
	}
	if len(personal) == 0 {
		return kept, "", nil, ""
	}
	slices.Sort(personal)
	return kept, owner, personal, ""
}

// privateSignIn is the first provider of requirements that is private to one
// person, or "".
func (s *Server) privateSignIn(requirements protocol.CredentialRequirements) string {
	if s.oauthManager == nil {
		return ""
	}
	for _, need := range requirements.OAuth {
		if s.oauthManager.ProviderPrivate(need.Provider) {
			return need.Provider
		}
	}
	return ""
}

// signInsVisible reports whether a person in an organization can see every
// configured provider requirements sign in with.
func (s *Server) signInsVisible(requirements protocol.CredentialRequirements, orgID, userID string) bool {
	if s.oauthManager == nil {
		return true
	}
	for _, need := range requirements.OAuth {
		if s.oauthManager.ProviderConfigured(need.Provider) && !s.oauthManager.ProviderVisible(need.Provider, orgID, userID) {
			return false
		}
	}
	return true
}
