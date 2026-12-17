package app

import (
	"fmt"
	"os"
	"sort"

	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// Host is the configuration an app is checked against: the agent registry
// and the dependency implementations already available. A nil map means it
// wasn't checked.
type Host struct {
	Registry map[string]registry.AgentRegistryEntry
	// Resolvers maps the package name of each known dependency
	// implementation to the implementations it holds. An app may not
	// install one to supply its own resolver for a need.
	Resolvers map[string][]HostResolver
}

// HostResolver is a dependency implementation a host package holds.
type HostResolver struct {
	ID           string
	ProvidedType string
}

// LoadHost reads the host registry file, which holds platform entries
// only. A path that is empty or missing is skipped with a warning, and so is
// an entry for a class outside the platform.
func LoadHost(registryPath string) (*Host, []string) {
	host := &Host{}
	if registryPath == "" {
		return host, nil
	}
	data, err := os.ReadFile(registryPath)
	if err != nil {
		return host, []string{fmt.Sprintf("agent registry %s not read: %v", registryPath, err)}
	}
	// The host file may also list class_effects, which pack doesn't use.
	entries, _, err := registry.ParseHostFile(data, registryPath)
	if err != nil {
		return host, []string{err.Error()}
	}
	var warnings []string
	host.Registry = map[string]registry.AgentRegistryEntry{}
	for _, entry := range entries {
		if !registry.IsPlatformClass(entry.ClassName) {
			warnings = append(warnings, fmt.Sprintf("agent registry %s lists %s, which isn't a platform class; ignored, since an app ships its own entries", registryPath, entry.ClassName))
			continue
		}
		// First entry wins, as in the live registry.
		if _, exists := host.Registry[entry.ClassName]; !exists {
			host.Registry[entry.ClassName] = entry
		}
	}
	return host, warnings
}

// specAgentClasses lists the class names of a spec's agents, sorted and unique.
func specAgentClasses(spec map[string]interface{}) []string {
	seen := map[string]bool{}
	agents, _ := spec["agents"].([]interface{})
	for _, raw := range agents {
		agent, _ := raw.(map[string]interface{})
		if className, _ := agent["class_name"].(string); className != "" {
			seen[className] = true
		}
	}
	return sortedKeys(seen)
}

func sortedKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// requirementsBuilder merges credential requirements from several sources.
// A secret is optional only if every source marks it optional.
type requirementsBuilder struct {
	secrets map[string]protocol.SecretNeed
	oauth   map[string]protocol.OAuthNeed
}

func newRequirementsBuilder() *requirementsBuilder {
	return &requirementsBuilder{secrets: map[string]protocol.SecretNeed{}, oauth: map[string]protocol.OAuthNeed{}}
}

func (b *requirementsBuilder) add(req protocol.CredentialRequirements) {
	for _, secret := range req.Secrets {
		existing, ok := b.secrets[secret.Key]
		if !ok {
			b.secrets[secret.Key] = secret
			continue
		}
		if isOptional(existing.Optional) && !isOptional(secret.Optional) {
			existing.Optional = secret.Optional
		}
		b.secrets[secret.Key] = existing
	}
	for _, need := range req.OAuth {
		existing, ok := b.oauth[need.Provider]
		if !ok {
			b.oauth[need.Provider] = need
			continue
		}
		scopes := map[string]bool{}
		for _, scope := range append(existing.Scopes, need.Scopes...) {
			scopes[scope] = true
		}
		existing.Scopes = sortedKeys(scopes)
		if isOptional(existing.Optional) && !isOptional(need.Optional) {
			existing.Optional = need.Optional
		}
		b.oauth[need.Provider] = existing
	}
}

func (b *requirementsBuilder) build() protocol.CredentialRequirements {
	out := protocol.NewCredentialRequirements()
	for _, key := range sortedSecretKeys(b.secrets) {
		out.Secrets = append(out.Secrets, b.secrets[key])
	}
	providers := make([]string, 0, len(b.oauth))
	for provider := range b.oauth {
		providers = append(providers, provider)
	}
	sort.Strings(providers)
	for _, provider := range providers {
		out.OAuth = append(out.OAuth, b.oauth[provider])
	}
	return out
}

func sortedSecretKeys(m map[string]protocol.SecretNeed) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func isOptional(value *bool) bool {
	return value != nil && *value
}

// SpecAgentClasses lists the class names of a spec's agents, sorted and unique.
func SpecAgentClasses(spec map[string]interface{}) []string {
	return specAgentClasses(spec)
}
