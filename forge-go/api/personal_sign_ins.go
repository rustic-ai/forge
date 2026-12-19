package api

import (
	"fmt"
	"slices"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/oauth"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

// SpawnOAuthProviders resolves, for the guild's organization, the providers
// a spawn's OAuth needs name (oauth-providers.md §4, "Agent nodes get the
// provider in the spawn request"): the host file's, or the organization's
// stored ones. A provider the guild's owner can't see is a refusal; one no
// one defines carries a revision no token has, so the launch finds its
// sign-in missing.
func (s *Server) SpawnOAuthProviders(gm *store.GuildModel, requirements protocol.CredentialRequirements) ([]protocol.SpawnOAuthProvider, string) {
	if s.oauthManager == nil {
		return nil, ""
	}
	var out []protocol.SpawnOAuthProvider
	seen := map[string]bool{}
	for _, need := range requirements.OAuth {
		if seen[need.Provider] {
			continue
		}
		seen[need.Provider] = true
		provider, visible, ok := s.oauthManager.SpawnProviderFor(gm.OrganizationID, gm.CreatedBy, need.Provider)
		if !ok {
			// No token is used for it: the launch finds its sign-in missing,
			// which an optional need is allowed to be.
			out = append(out, protocol.SpawnOAuthProvider{ID: need.Provider, SignIn: oauth.SignInOrganization, Revision: oauth.UnknownProviderRevision})
			continue
		}
		if !visible {
			return nil, fmt.Sprintf("No sign-in provider named %s.", need.Provider)
		}
		out = append(out, protocol.SpawnOAuthProvider{
			ID: provider.ID, SignIn: provider.SignIn, DisplayName: provider.DisplayName, Revision: provider.Revision,
		})
	}
	return out, ""
}

// SpawnSignIns says whose sign-ins a spawn uses (profile-schema.md, "Per-person
// sign-ins"), from the providers the spawn request carries
// (SpawnOAuthProviders): the person, the providers whose sign-in is that
// person's own, and a refusal when the spawn can't use one. A per-person
// provider in a guild no one is behind (a service, or one with no owner) is
// refused: one person's sign-in never serves another person's launch. An
// optional per-person sign-in such a guild can't use is left out of the
// requirements it returns, so no one's token fills it.
func SpawnSignIns(gm *store.GuildModel, requirements protocol.CredentialRequirements, providers []protocol.SpawnOAuthProvider) (kept protocol.CredentialRequirements, userID string, personal []string, refusal string) {
	kept = requirements
	kept.OAuth = []protocol.OAuthNeed{}
	byID := make(map[string]protocol.SpawnOAuthProvider, len(providers))
	for _, provider := range providers {
		byID[provider.ID] = provider
	}
	owner := gm.CreatedBy
	if isServiceGuild(gm.Properties) {
		owner = ""
	}
	for _, need := range requirements.OAuth {
		provider, ok := byID[need.Provider]
		if !ok || provider.SignIn != oauth.SignInPerson {
			kept.OAuth = append(kept.OAuth, need)
			continue
		}
		if owner == "" {
			if need.Optional != nil && *need.Optional {
				continue
			}
			return kept, "", nil, fmt.Sprintf("%s %s.", firstNonBlank(provider.DisplayName, need.Provider), oauth.ErrPersonRequired.Error())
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
func (s *Server) privateSignIn(orgID string, requirements protocol.CredentialRequirements) string {
	if s.oauthManager == nil {
		return ""
	}
	for _, need := range requirements.OAuth {
		if s.oauthManager.ProviderPrivate(orgID, need.Provider) {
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
		if s.oauthManager.ProviderConfigured(orgID, need.Provider) && !s.oauthManager.ProviderVisible(need.Provider, orgID, userID) {
			return false
		}
	}
	return true
}
