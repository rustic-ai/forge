package api

import (
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// CredentialRequirementSource identifies the Forge-owned declaration that
// contributed a credential requirement. Storage keys and environment labels
// deliberately never appear in the public preflight representation.
//
// Origin "agent" and "profile" name the agent that needs the credential. Origin
// "catalog" names a model the guild's configuration lets members add later: no
// agent uses it yet, so CatalogKey and FieldTitle say where it was chosen.
type CredentialRequirementSource struct {
	AgentID     string `json:"agent_id,omitempty"`
	AgentName   string `json:"agent_name,omitempty"`
	Origin      string `json:"origin"`
	ProfileKey  string `json:"profile_key,omitempty"`
	ProfileName string `json:"profile_name,omitempty"`
	CatalogKey  string `json:"catalog_key,omitempty"`
	FieldTitle  string `json:"field_title,omitempty"`
}

type resolvedSecretRequirement struct {
	Need    protocol.SecretNeed
	Sources []CredentialRequirementSource
}

type resolvedOAuthRequirement struct {
	Need    protocol.OAuthNeed
	Sources []CredentialRequirementSource
}

type resolvedAgentCredentialRequirements struct {
	AgentID   string
	AgentName string
	Secrets   []resolvedSecretRequirement
	OAuth     []resolvedOAuthRequirement
}

func (r resolvedAgentCredentialRequirements) requirements() protocol.CredentialRequirements {
	out := protocol.NewCredentialRequirements()
	for _, secret := range r.Secrets {
		out.Secrets = append(out.Secrets, secret.Need)
	}
	for _, need := range r.OAuth {
		out.OAuth = append(out.OAuth, need.Need)
	}
	return out
}

func resolveGuildCredentialRequirements(
	spec *protocol.GuildSpec,
	dependencyProfiles map[string][]string,
	reg *registry.Registry,
	profiles map[string]configuredDependencyProfile,
	orgID string,
) ([]resolvedAgentCredentialRequirements, error) {
	return resolveGuildCredentialRequirementsAt(spec, dependencyProfiles, reg, profiles, nil, nil, orgID)
}

// resolveGuildCredentialRequirementsAt is resolveGuildCredentialRequirements
// with each agent's profiles at the implementation versions it is bound at
// (versions, by agent id then profile id; catalog builds them): a version's
// credential requirements are its own (implementation-version-per-launch.md).
func resolveGuildCredentialRequirementsAt(
	spec *protocol.GuildSpec,
	dependencyProfiles map[string][]string,
	reg *registry.Registry,
	profiles map[string]configuredDependencyProfile,
	versions map[string]map[string]string,
	catalog *dependencies.Catalog,
	orgID string,
) ([]resolvedAgentCredentialRequirements, error) {
	resolved := make([]resolvedAgentCredentialRequirements, 0, len(spec.Agents))
	for index := range spec.Agents {
		agent := &spec.Agents[index]
		agentRequirements, err := resolveAgentCredentialRequirements(agent, dependencyProfiles[agent.ID], reg, profilesAt(catalog, profiles, versions[agent.ID]), orgID)
		if err != nil {
			return nil, fmt.Errorf("agent %q: %w", spec.Agents[index].Name, err)
		}
		resolved = append(resolved, agentRequirements)
	}
	return resolved, nil
}

// errDependencyProfileMissing is an agent selecting a dependency profile the
// organization doesn't have. Its text completes "selected dependency profile
// %q ...".
var errDependencyProfileMissing = errors.New("does not exist")

// ResolveAgentCredentialRequirements resolves one agent against the supplied
// Forge registry and dependency profile configuration. Each profile is taken
// at the implementation version the agent's stored bindings record, in its
// own map or guildMap, the guild's (implementation-version-per-launch.md).
func ResolveAgentCredentialRequirements(agent *protocol.AgentSpec, guildMap map[string]protocol.DependencySpec, dependencyProfiles []string, reg *registry.Registry, db store.DependencyStore, orgID string) (protocol.CredentialRequirements, error) {
	profiles := map[string]configuredDependencyProfile{}
	var versions map[string]string
	var catalog *dependencies.Catalog
	if db != nil && strings.TrimSpace(orgID) != "" {
		var err error
		if catalog, err = dependencies.LoadCatalog(db, orgID); err != nil {
			return protocol.CredentialRequirements{}, fmt.Errorf("load dependency profiles: %w", err)
		}
		for id, profile := range catalog.Profiles {
			profiles[id] = configuredFromProfile(profile)
		}
		versions = guild.RecordedVersions(catalog, agent.DependencyMap, guildMap)
		for profileID, ver := range versions {
			if ver != "" && catalog.Lookup(profileID) != nil && ver != catalog.Lookup(profileID).ImplementationVersion {
				slog.Info("credentials read at a recorded implementation version", "agent_id", agent.ID, "profile", profileID, "implementation_version", ver)
			}
		}
	}
	resolved, err := resolveAgentCredentialRequirements(agent, dependencyProfiles, reg, profilesAt(catalog, profiles, versions), orgID)
	if err != nil {
		return protocol.CredentialRequirements{}, err
	}
	return resolved.requirements(), nil
}

// profilesAt is profiles with each profile versions names at another version
// of its implementation built at that version; a version that can't be built
// keeps the saved one.
func profilesAt(catalog *dependencies.Catalog, profiles map[string]configuredDependencyProfile, versions map[string]string) map[string]configuredDependencyProfile {
	if catalog == nil || len(versions) == 0 {
		return profiles
	}
	var out map[string]configuredDependencyProfile
	for id, ver := range versions {
		saved := catalog.Lookup(id)
		if saved == nil || ver == "" || ver == saved.ImplementationVersion {
			continue
		}
		profile := catalog.ProfileAt(id, ver)
		if profile == nil {
			continue
		}
		if out == nil {
			out = make(map[string]configuredDependencyProfile, len(profiles))
			for key, value := range profiles {
				out[key] = value
			}
		}
		out[id] = configuredFromProfile(profile)
	}
	if out == nil {
		return profiles
	}
	return out
}

// validateCredentialCatalogByOrg checks each organization's profiles, keyed
// "orgID/profileID" as allStoredProfiles keys them, with the agents'
// declarations, and returns the clash of each organization that has one.
func validateCredentialCatalogByOrg(reg *registry.Registry, profiles map[string]configuredDependencyProfile) map[string]error {
	byOrg := map[string]map[string]configuredDependencyProfile{}
	for key, profile := range profiles {
		orgID, _, _ := strings.Cut(key, "/")
		if byOrg[orgID] == nil {
			byOrg[orgID] = map[string]configuredDependencyProfile{}
		}
		byOrg[orgID][key] = profile
	}
	out := map[string]error{}
	if len(byOrg) == 0 {
		if err := validateCredentialCatalog(reg, nil); err != nil {
			out[""] = err
		}
	}
	for orgID, orgProfiles := range byOrg {
		if err := validateCredentialCatalog(reg, orgProfiles); err != nil {
			out[orgID] = err
		}
	}
	return out
}

func validateCredentialCatalog(reg *registry.Registry, profiles map[string]configuredDependencyProfile) error {
	secretLabels := map[string]string{}
	oauthLabels := map[string]string{}
	validate := func(owner string, requirements protocol.CredentialRequirements) error {
		for _, secret := range requirements.Secrets {
			if existing, exists := secretLabels[secret.Key]; exists && existing != secret.Label {
				return fmt.Errorf("%s uses label %q for secret %q; expected %q", owner, secret.Label, secret.Key, existing)
			}
			secretLabels[secret.Key] = secret.Label
		}
		for _, need := range requirements.OAuth {
			if existing, exists := oauthLabels[need.Provider]; exists && existing != need.Label {
				return fmt.Errorf("%s uses label %q for OAuth provider %q; expected %q", owner, need.Label, need.Provider, existing)
			}
			oauthLabels[need.Provider] = need.Label
		}
		return nil
	}
	for _, className := range reg.ClassNames() {
		entry, err := reg.Lookup(className)
		if err != nil {
			return err
		}
		if err := validate("agent "+className, entry.Requirements); err != nil {
			return err
		}
	}
	for key, profile := range profiles {
		if err := validate("dependency profile "+key, profile.Requirements); err != nil {
			return err
		}
	}
	return nil
}

func resolveAgentCredentialRequirements(
	agent *protocol.AgentSpec,
	dependencyProfiles []string,
	reg *registry.Registry,
	profiles map[string]configuredDependencyProfile,
	orgID string,
) (resolvedAgentCredentialRequirements, error) {
	if agent == nil {
		return resolvedAgentCredentialRequirements{}, fmt.Errorf("agent is required")
	}
	entry, err := reg.LookupFor(agent.ClassName, agent.AppFor(orgID))
	if err != nil {
		return resolvedAgentCredentialRequirements{}, err
	}

	out := resolvedAgentCredentialRequirements{AgentID: agent.ID, AgentName: agent.Name}
	secretByKey := map[string]int{}
	oauthByProvider := map[string]int{}
	add := func(requirements protocol.CredentialRequirements, source CredentialRequirementSource) error {
		requirements.Normalize()
		if err := requirements.Validate(); err != nil {
			return err
		}
		for _, secret := range requirements.Secrets {
			if existingIndex, exists := secretByKey[secret.Key]; exists {
				existing := &out.Secrets[existingIndex]
				if existing.Need.Env != secret.Env || existing.Need.Label != secret.Label {
					return fmt.Errorf("conflicting declarations for secret %q", secret.Key)
				}
				existing.Need.Optional = combinedOptional(existing.Need.Optional, secret.Optional)
				existing.Sources = appendSource(existing.Sources, source)
				continue
			}
			secretByKey[secret.Key] = len(out.Secrets)
			out.Secrets = append(out.Secrets, resolvedSecretRequirement{Need: secret, Sources: []CredentialRequirementSource{source}})
		}
		for _, need := range requirements.OAuth {
			if existingIndex, exists := oauthByProvider[need.Provider]; exists {
				existing := &out.OAuth[existingIndex]
				if existing.Need.Env != need.Env || existing.Need.Label != need.Label {
					return fmt.Errorf("conflicting declarations for OAuth provider %q", need.Provider)
				}
				existing.Need.Optional = combinedOptional(existing.Need.Optional, need.Optional)
				for _, scope := range need.Scopes {
					if !containsFold(existing.Need.Scopes, scope) {
						existing.Need.Scopes = append(existing.Need.Scopes, scope)
					}
				}
				sort.Strings(existing.Need.Scopes)
				existing.Sources = appendSource(existing.Sources, source)
				continue
			}
			sort.Strings(need.Scopes)
			oauthByProvider[need.Provider] = len(out.OAuth)
			out.OAuth = append(out.OAuth, resolvedOAuthRequirement{Need: need, Sources: []CredentialRequirementSource{source}})
		}
		return nil
	}

	agentSource := CredentialRequirementSource{
		AgentID: agent.ID, AgentName: agent.Name, Origin: "agent",
	}
	if err := add(entry.Requirements, agentSource); err != nil {
		return resolvedAgentCredentialRequirements{}, fmt.Errorf("agent registry requirements: %w", err)
	}
	profileKeys := append([]string(nil), dependencyProfiles...)
	sort.Strings(profileKeys)
	for _, key := range profileKeys {
		profile, exists := profiles[key]
		if !exists {
			return resolvedAgentCredentialRequirements{}, fmt.Errorf("selected dependency profile %q %w", key, errDependencyProfileMissing)
		}
		profileName := strings.TrimSpace(profile.Catalog.DisplayName)
		if profileName == "" {
			profileName = key
		}
		if err := add(profile.Requirements, CredentialRequirementSource{
			AgentID: agent.ID, AgentName: agent.Name, Origin: "profile", ProfileKey: key, ProfileName: profileName,
		}); err != nil {
			return resolvedAgentCredentialRequirements{}, fmt.Errorf("profile %q requirements: %w", key, err)
		}
	}

	sort.Slice(out.Secrets, func(i, j int) bool { return out.Secrets[i].Need.Key < out.Secrets[j].Need.Key })
	sort.Slice(out.OAuth, func(i, j int) bool { return out.OAuth[i].Need.Provider < out.OAuth[j].Need.Provider })
	return out, nil
}

// resolveCatalogCredentialRequirements resolves the credentials of the profiles a guild's
// configuration offers for adding later (spec.properties.dependency_selections). A guild
// launches only with every credential its configuration can use, so these count as much as
// an agent's own. A profile no longer configured is skipped: it can no longer be added.
func resolveCatalogCredentialRequirements(
	spec *protocol.GuildSpec,
	profiles map[string]configuredDependencyProfile,
) (resolvedAgentCredentialRequirements, error) {
	out := resolvedAgentCredentialRequirements{}
	catalogs, _ := spec.Properties["dependency_selections"].(map[string]interface{})
	catalogKeys := make([]string, 0, len(catalogs))
	for key := range catalogs {
		catalogKeys = append(catalogKeys, key)
	}
	sort.Strings(catalogKeys)
	secretByKey := map[string]int{}
	oauthByProvider := map[string]int{}
	for _, catalogKey := range catalogKeys {
		catalog, _ := catalogs[catalogKey].(map[string]interface{})
		fieldTitle, _ := catalog["field_title"].(string)
		if strings.TrimSpace(fieldTitle) == "" {
			fieldTitle = catalogKey
		}
		selected, _ := catalog["profiles"].(map[string]interface{})
		profileKeys := make([]string, 0, len(selected))
		for key := range selected {
			profileKeys = append(profileKeys, key)
		}
		sort.Strings(profileKeys)
		for _, profileKey := range profileKeys {
			profile, exists := profiles[profileKey]
			if !exists {
				continue
			}
			profileName := ""
			if metadata, ok := selected[profileKey].(map[string]interface{}); ok {
				profileName, _ = metadata["display_name"].(string)
			}
			if strings.TrimSpace(profileName) == "" {
				profileName = strings.TrimSpace(profile.Catalog.DisplayName)
			}
			if profileName == "" {
				profileName = profileKey
			}
			source := CredentialRequirementSource{
				Origin: "catalog", CatalogKey: catalogKey, FieldTitle: fieldTitle,
				ProfileKey: profileKey, ProfileName: profileName,
			}
			requirements := profile.Requirements
			requirements.Normalize()
			if err := requirements.Validate(); err != nil {
				return resolvedAgentCredentialRequirements{}, fmt.Errorf("profile %q requirements: %w", profileKey, err)
			}
			for _, secret := range requirements.Secrets {
				if index, exists := secretByKey[secret.Key]; exists {
					existing := &out.Secrets[index]
					existing.Need.Optional = combinedOptional(existing.Need.Optional, secret.Optional)
					existing.Sources = appendSource(existing.Sources, source)
					continue
				}
				secretByKey[secret.Key] = len(out.Secrets)
				out.Secrets = append(out.Secrets, resolvedSecretRequirement{Need: secret, Sources: []CredentialRequirementSource{source}})
			}
			for _, need := range requirements.OAuth {
				if index, exists := oauthByProvider[need.Provider]; exists {
					existing := &out.OAuth[index]
					existing.Need.Optional = combinedOptional(existing.Need.Optional, need.Optional)
					for _, scope := range need.Scopes {
						if !containsFold(existing.Need.Scopes, scope) {
							existing.Need.Scopes = append(existing.Need.Scopes, scope)
						}
					}
					sort.Strings(existing.Need.Scopes)
					existing.Sources = appendSource(existing.Sources, source)
					continue
				}
				need.Scopes = append([]string(nil), need.Scopes...)
				sort.Strings(need.Scopes)
				oauthByProvider[need.Provider] = len(out.OAuth)
				out.OAuth = append(out.OAuth, resolvedOAuthRequirement{Need: need, Sources: []CredentialRequirementSource{source}})
			}
		}
	}
	return out, nil
}

func combinedOptional(left, right *bool) *bool {
	optional := isOptional(left) && isOptional(right)
	return &optional
}

func isOptional(value *bool) bool {
	return value != nil && *value
}

func appendSource(sources []CredentialRequirementSource, source CredentialRequirementSource) []CredentialRequirementSource {
	for _, existing := range sources {
		if existing == source {
			return sources
		}
	}
	return append(sources, source)
}
