package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/rustic-ai/forge/forge-go/registry"
)

// NeedStatement is what rustic-app.yaml's needs: says about one need: its
// type, written as a plain string, or a mapping with the type and the
// capabilities the agent needs of the implementation. Scopes may be given
// for a docker or binary class, whose needs pack can't read.
type NeedStatement struct {
	Type         string   `json:"type"`
	Capabilities []string `json:"capabilities,omitempty"`
	Scopes       []string `json:"scopes,omitempty"`
}

// UnmarshalJSON accepts a type string or a {type, capabilities, scopes}
// mapping.
func (n *NeedStatement) UnmarshalJSON(data []byte) error {
	var typeName string
	if err := json.Unmarshal(data, &typeName); err == nil {
		*n = NeedStatement{Type: typeName}
		return nil
	}
	type plain NeedStatement
	var statement plain
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&statement); err != nil {
		return fmt.Errorf("a need is a type name or a mapping with type, capabilities and scopes: %w", err)
	}
	*n = NeedStatement(statement)
	return nil
}

// MarshalJSON writes a statement with only a type as the plain string.
func (n NeedStatement) MarshalJSON() ([]byte, error) {
	if len(n.Capabilities) == 0 && len(n.Scopes) == 0 {
		return json.Marshal(n.Type)
	}
	type plain NeedStatement
	return json.Marshal(plain(n))
}

// NeedStatements are rustic-app.yaml's needs:, by class or blueprint agent
// name, then need key.
type NeedStatements map[string]map[string]NeedStatement

// stated returns the first owner's statement about key.
func (s NeedStatements) stated(key string, owners ...string) (NeedStatement, bool) {
	for _, owner := range owners {
		if statement, ok := s[owner][key]; ok && strings.TrimSpace(statement.Type) != "" {
			return statement, true
		}
	}
	return NeedStatement{}, false
}

// declared returns the needs stated for the first owner listed, and whether
// any owner is listed at all (an empty mapping says "no needs").
func (s NeedStatements) declared(owners ...string) (map[string]NeedStatement, bool) {
	for _, owner := range owners {
		if needs, ok := s[owner]; ok {
			return needs, true
		}
	}
	return nil, false
}

// validate checks every statement's type and scopes.
func (s NeedStatements) validate() []string {
	var problems []string
	for _, owner := range sortedNeedOwners(s) {
		for _, key := range slices.Sorted(maps.Keys(s[owner])) {
			need := s[owner][key].need(key, registry.ScopeAgent)
			if err := need.Validate(); err != nil {
				problems = append(problems, fmt.Sprintf("needs.%s: %v", owner, err))
			}
		}
	}
	return problems
}

// need turns a statement into a need; defaultScope applies when it names no
// scopes.
func (n NeedStatement) need(key, defaultScope string) registry.Need {
	scopes := append([]string(nil), n.Scopes...)
	if len(scopes) == 0 {
		scopes = []string{defaultScope}
	}
	sort.Strings(scopes)
	capabilities := append([]string(nil), n.Capabilities...)
	sort.Strings(capabilities)
	return registry.Need{Key: key, Type: strings.TrimSpace(n.Type), Scopes: scopes, Capabilities: capabilities}
}

func sortedNeedOwners(s NeedStatements) []string {
	owners := make([]string, 0, len(s))
	for owner := range s {
		owners = append(owners, owner)
	}
	sort.Strings(owners)
	return owners
}

// ResolvedNeeds lists the needs of the package's blueprint agents, by key
// and type: each agent's class needs, from the package's registry entry (a
// platform class's from host, when given), with its plugin needs from the
// manifest's agent_needs.
func (p *Package) ResolvedNeeds(host *Host) ([]registry.NeedUse, error) {
	entries, err := p.RegistryEntries()
	if err != nil {
		return nil, err
	}
	byClass := map[string]registry.AgentRegistryEntry{}
	for _, entry := range entries {
		byClass[entry.ClassName] = entry
	}
	var agents []registry.AgentNeedList
	for _, agent := range specAgents(p.Blueprint.Spec) {
		entry, ok := byClass[agent.className]
		if !ok && host != nil {
			entry = host.Registry[agent.className]
		}
		needs, err := registry.MergeNeeds(entry.Needs, p.Manifest.AgentNeeds[agent.name])
		if err != nil {
			return nil, fmt.Errorf("agent %s: %w", agent.name, err)
		}
		agents = append(agents, registry.AgentNeedList{AgentName: agent.name, Needs: needs})
	}
	return registry.GroupNeeds(agents), nil
}
