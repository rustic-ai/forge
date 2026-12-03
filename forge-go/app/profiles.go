package app

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
	"gopkg.in/yaml.v3"
)

// Profile is a dependency profile, as in agent-dependencies.yaml. Forge's
// dependency resolver parses the same files strictly; this view keeps only
// what packaging needs and round-trips the rest.
type Profile struct {
	ClassName    string                          `yaml:"class_name" json:"class_name"`
	ProvidedType string                          `yaml:"provided_type" json:"provided_type"`
	Catalog      map[string]interface{}          `yaml:"catalog,omitempty" json:"catalog,omitempty"`
	Requirements protocol.CredentialRequirements `yaml:"requirements,omitempty" json:"requirements,omitempty"`
	Properties   map[string]interface{}          `yaml:"properties,omitempty" json:"properties,omitempty"`
}

// ParseProfiles parses a dependency profile file. Empty input gives no profiles.
func ParseProfiles(data []byte) (map[string]Profile, error) {
	profiles := map[string]Profile{}
	if len(bytes.TrimSpace(data)) == 0 {
		return profiles, nil
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&profiles); err != nil && err != io.EOF {
		return nil, fmt.Errorf("parse dependency profiles: %w", err)
	}
	for key, profile := range profiles {
		profile.Requirements.Normalize()
		if err := profile.Requirements.Validate(); err != nil {
			return nil, fmt.Errorf("profile %q requirements: %w", key, err)
		}
		profiles[key] = profile
	}
	return profiles, nil
}

// SameProfile reports whether two profiles have the same definition.
func SameProfile(a, b Profile) bool {
	left, errLeft := yaml.Marshal(a)
	right, errRight := yaml.Marshal(b)
	return errLeft == nil && errRight == nil && bytes.Equal(left, right)
}

// Host is the configuration an app is checked against: the agent registry and
// dependency profiles already available. A nil map means it wasn't checked.
type Host struct {
	Registry map[string]registry.AgentRegistryEntry
	Profiles map[string]Profile
}

// LoadHost reads the host registry file and dependency profile files, highest
// priority first. A path that is empty or missing is skipped with a warning.
func LoadHost(registryPath string, dependencyPaths ...string) (*Host, []string) {
	host := &Host{}
	var warnings []string
	if registryPath != "" {
		data, err := os.ReadFile(registryPath)
		if err == nil {
			entries, parseErr := registry.ParseEntries(data, registryPath)
			if parseErr != nil {
				warnings = append(warnings, parseErr.Error())
			} else {
				host.Registry = map[string]registry.AgentRegistryEntry{}
				// First entry wins, as in the live registry.
				for _, entry := range entries {
					if _, exists := host.Registry[entry.ClassName]; !exists {
						host.Registry[entry.ClassName] = entry
					}
				}
			}
		} else {
			warnings = append(warnings, fmt.Sprintf("agent registry %s not read: %v", registryPath, err))
		}
	}
	for _, path := range dependencyPaths {
		if path == "" {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			if !os.IsNotExist(err) {
				warnings = append(warnings, fmt.Sprintf("dependency config %s not read: %v", path, err))
			}
			continue
		}
		profiles, err := ParseProfiles(data)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("dependency config %s: %v", path, err))
			continue
		}
		if host.Profiles == nil {
			host.Profiles = map[string]Profile{}
		}
		for key, profile := range profiles {
			if _, exists := host.Profiles[key]; !exists {
				host.Profiles[key] = profile
			}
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

// defaultProfileSelections lists the profile keys a launch form selects by default.
func defaultProfileSelections(spec map[string]interface{}) []string {
	seen := map[string]bool{}
	schema, _ := spec["configuration_schema"].(map[string]interface{})
	properties, _ := schema["properties"].(map[string]interface{})
	configuration, _ := spec["configuration"].(map[string]interface{})
	for name, raw := range properties {
		field, _ := raw.(map[string]interface{})
		if _, annotated := field["x-rustic-profile"]; !annotated {
			continue
		}
		value := field["default"]
		if configured, ok := configuration[name]; ok && configured != nil {
			value = configured
		}
		switch value := value.(type) {
		case string:
			if value != "" {
				seen[value] = true
			}
		case []interface{}:
			for _, item := range value {
				if key, ok := item.(string); ok && key != "" {
					seen[key] = true
				}
			}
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

var (
	credentialKeyPattern   = regexp.MustCompile(`(?i)(api[_-]?key|secret|token|password|passwd|credential)s?$`)
	credentialValuePattern = regexp.MustCompile(`^(sk-[A-Za-z0-9_-]{16,}|AIza[0-9A-Za-z_-]{20,}|gh[pousr]_[A-Za-z0-9]{20,}|xox[abpr]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16})$`)
)

// credentialProblems finds profile properties that look like a real secret.
// Secrets belong in requirements, filled from the secret store at launch.
func credentialProblems(profiles map[string]Profile) []string {
	var problems []string
	for _, key := range sortedProfileKeys(profiles) {
		walkProperties(profiles[key].Properties, "profiles."+key+".properties", &problems)
	}
	return problems
}

func walkProperties(value interface{}, at string, problems *[]string) {
	switch typed := value.(type) {
	case map[string]interface{}:
		for _, key := range sortedInterfaceKeys(typed) {
			child := typed[key]
			where := at + "." + key
			if text, ok := child.(string); ok {
				if credentialValuePattern.MatchString(strings.TrimSpace(text)) ||
					(credentialKeyPattern.MatchString(key) && !strings.HasSuffix(strings.ToLower(key), "_env") && looksLikeLiteralSecret(text)) {
					*problems = append(*problems, where+" looks like a credential; declare it under requirements instead")
				}
				continue
			}
			walkProperties(child, where, problems)
		}
	case []interface{}:
		for i, item := range typed {
			walkProperties(item, fmt.Sprintf("%s[%d]", at, i), problems)
		}
	}
}

// looksLikeLiteralSecret is false for empty values, placeholders and
// environment references, which are safe to ship.
func looksLikeLiteralSecret(value string) bool {
	value = strings.TrimSpace(value)
	switch {
	case value == "", strings.EqualFold(value, "local"), strings.EqualFold(value, "none"):
		return false
	case strings.HasPrefix(value, "<"), strings.HasPrefix(value, "${"), strings.HasPrefix(value, "{{"):
		return false
	}
	return len(value) >= 8
}

func sortedProfileKeys(m map[string]Profile) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func sortedInterfaceKeys(m map[string]interface{}) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// SpecAgentClasses lists the class names of a spec's agents, sorted and unique.
func SpecAgentClasses(spec map[string]interface{}) []string {
	return specAgentClasses(spec)
}
