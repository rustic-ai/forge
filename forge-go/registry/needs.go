package registry

import (
	"fmt"
	"sort"
	"strings"
)

// Scopes a need is used at. They are rustic-ai's dependency scopes: an agent
// need resolves per agent, a guild need once per guild, an org need once per
// organization.
const (
	ScopeAgent = "agent"
	ScopeGuild = "guild"
	ScopeOrg   = "org"
)

// Need is a dependency an agent must have to start: the key it is injected
// under, the type it must provide, every scope the agent uses it at and the
// capabilities the bound profile must have (a model that can call tools).
type Need struct {
	Key          string   `yaml:"key" json:"key"`
	Type         string   `yaml:"type" json:"type"`
	Scopes       []string `yaml:"scopes,omitempty" json:"scopes,omitempty"`
	Capabilities []string `yaml:"capabilities,omitempty" json:"capabilities,omitempty"`
}

// Shared reports whether the need is used at guild or organization scope
// anywhere. A shared need is bound once for every agent, never per agent.
func (n Need) Shared() bool {
	for _, scope := range n.Scopes {
		if scope == ScopeGuild || scope == ScopeOrg {
			return true
		}
	}
	return false
}

// Validate checks a need's key, type and scopes.
func (n Need) Validate() error {
	if strings.TrimSpace(n.Key) == "" {
		return fmt.Errorf("need key is required")
	}
	if strings.TrimSpace(n.Type) == "" {
		return fmt.Errorf("need %q has no type", n.Key)
	}
	for _, scope := range n.Scopes {
		switch scope {
		case ScopeAgent, ScopeGuild, ScopeOrg:
		default:
			return fmt.Errorf("need %q has an unknown scope %q (agent, guild or org)", n.Key, scope)
		}
	}
	return nil
}

// ParseDependencyRef splits a rustic-ai dependency reference into its key and
// scope, as rustic-ai's AgentDependency.from_string reads it: "key";
// "key:guild" or "key:org" (any case), where any other second part names a
// variable; or "key:<var>:<scope>", where the scope is guild, org or the
// legacy "true" (guild), in any case, and anything else is agent scope.
func ParseDependencyRef(ref string) (key, scope string) {
	parts := strings.Split(strings.TrimSpace(ref), ":")
	key = parts[0]
	var named string
	switch {
	case len(parts) == 2:
		named = strings.ToLower(parts[1])
	case len(parts) >= 3:
		named = strings.ToLower(parts[2])
		if named == "true" {
			named = ScopeGuild
		}
	}
	switch named {
	case ScopeGuild, ScopeOrg:
		return key, named
	}
	return key, ScopeAgent
}

// MergeNeeds combines needs by key, joining their scopes and capabilities. A
// key given with two different types is an error. The result is sorted by
// key, scopes and capabilities sorted.
func MergeNeeds(needs ...[]Need) ([]Need, error) {
	byKey := map[string]*Need{}
	for _, list := range needs {
		for _, need := range list {
			existing, ok := byKey[need.Key]
			if !ok {
				copied := need
				copied.Scopes = append([]string(nil), need.Scopes...)
				copied.Capabilities = append([]string(nil), need.Capabilities...)
				byKey[need.Key] = &copied
				continue
			}
			if existing.Type == "" {
				existing.Type = need.Type
			} else if need.Type != "" && need.Type != existing.Type {
				return nil, fmt.Errorf("need %q is declared as %s and as %s", need.Key, existing.Type, need.Type)
			}
			existing.Scopes = appendMissing(existing.Scopes, need.Scopes...)
			existing.Capabilities = appendMissing(existing.Capabilities, need.Capabilities...)
		}
	}
	out := make([]Need, 0, len(byKey))
	for _, need := range byKey {
		sort.Strings(need.Scopes)
		sort.Strings(need.Capabilities)
		out = append(out, *need)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// HasCapabilities reports whether have includes every capability of want,
// ignoring case.
func HasCapabilities(have, want []string) bool {
	for _, capability := range want {
		found := false
		for _, candidate := range have {
			if strings.EqualFold(strings.TrimSpace(candidate), strings.TrimSpace(capability)) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func appendMissing(values []string, more ...string) []string {
	for _, value := range more {
		if !containsString(values, value) {
			values = append(values, value)
		}
	}
	return values
}

func containsString(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}

// Platform class and package prefixes. Studio alone supplies these: a package
// may neither define a platform class nor ship a platform package.
var (
	platformClassPrefixes = []string{"rustic_ai.core.", "rustic_ai.forge."}
	platformPackages      = []string{"rusticai-core", "rusticai-forge"}
)

// IsPlatformClass reports whether a class lives in a platform package.
func IsPlatformClass(className string) bool {
	for _, prefix := range platformClassPrefixes {
		if strings.HasPrefix(strings.TrimSpace(className), prefix) {
			return true
		}
	}
	return false
}

// RequirementName returns the normalized distribution name of a Python
// requirement such as "rusticai-litellm==1.5.2" or "pkg[extra]>=1".
func RequirementName(requirement string) string {
	name := strings.TrimSpace(requirement)
	if i := strings.IndexAny(name, " ;[<>=!~@("); i >= 0 {
		name = name[:i]
	}
	name = strings.ToLower(name)
	return strings.NewReplacer("_", "-", ".", "-").Replace(name)
}

// IsPlatformPackage reports whether a requirement names a platform package.
func IsPlatformPackage(requirement string) bool {
	name := RequirementName(requirement)
	for _, platform := range platformPackages {
		if name == platform {
			return true
		}
	}
	return false
}

// AgentNeedList is one agent's needs, for GroupNeeds.
type AgentNeedList struct {
	AgentName string
	Needs     []Need
}

// NeedUse is one need of an app version, by key and type, with every agent
// that has it: the scopes and capabilities they use it at, joined, and
// whether it is shared (used at guild or organization scope anywhere).
type NeedUse struct {
	Key          string   `json:"key"`
	Type         string   `json:"type"`
	Capabilities []string `json:"capabilities"`
	Scopes       []string `json:"scopes"`
	Shared       bool     `json:"shared"`
	AgentNames   []string `json:"agent_names"`
}

// GroupNeeds lists the distinct needs (key and type) of a set of agents,
// sorted by key then type. Needs without a type are left out.
func GroupNeeds(agents []AgentNeedList) []NeedUse {
	byID := map[string]*NeedUse{}
	for _, agent := range agents {
		for _, need := range agent.Needs {
			if strings.TrimSpace(need.Type) == "" {
				continue
			}
			id := need.Key + "\x00" + need.Type
			use, ok := byID[id]
			if !ok {
				use = &NeedUse{Key: need.Key, Type: need.Type, Capabilities: []string{}, Scopes: []string{}, AgentNames: []string{}}
				byID[id] = use
			}
			use.Capabilities = appendMissing(use.Capabilities, need.Capabilities...)
			use.Scopes = appendMissing(use.Scopes, need.Scopes...)
			if agent.AgentName != "" {
				use.AgentNames = appendMissing(use.AgentNames, agent.AgentName)
			}
		}
	}
	out := make([]NeedUse, 0, len(byID))
	for _, use := range byID {
		sort.Strings(use.Capabilities)
		sort.Strings(use.Scopes)
		sort.Strings(use.AgentNames)
		use.Shared = Need{Scopes: use.Scopes}.Shared()
		out = append(out, *use)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Key != out[j].Key {
			return out[i].Key < out[j].Key
		}
		return out[i].Type < out[j].Type
	})
	return out
}
