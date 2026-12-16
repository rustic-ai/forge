package app

import (
	"fmt"
	"sort"
	"strings"
)

// DroppedFieldAgents warns, for an app's new version, of each agent a launch
// field of the previous version targets by id that the new version no
// longer has, or whose id it no longer states: agent defaults set for it
// stop applying (agent-and-personal-defaults.md, "Agent defaults").
func DroppedFieldAgents(previous, next *Package) []string {
	stated := map[string]bool{}
	for _, raw := range asList(next.Blueprint.Spec["agents"]) {
		agent, _ := raw.(map[string]interface{})
		if id, _ := agent["id"].(string); strings.TrimSpace(id) != "" {
			stated[strings.TrimSpace(id)] = true
		}
	}
	schema, _ := previous.Blueprint.Spec["configuration_schema"].(map[string]interface{})
	properties, _ := schema["properties"].(map[string]interface{})
	dropped := map[string][]string{}
	for _, field := range sortedFieldNames(properties) {
		property, _ := properties[field].(map[string]interface{})
		annotation, _ := property["x-rustic-profile"].(map[string]interface{})
		target, _ := annotation["target"].(map[string]interface{})
		if kind, _ := target["kind"].(string); kind != "agent_dependency" {
			continue
		}
		for _, agentID := range TargetAgents(target) {
			if !stated[agentID] && !containsString(dropped[agentID], field) {
				dropped[agentID] = append(dropped[agentID], field)
			}
		}
	}
	ids := make([]string, 0, len(dropped))
	for id := range dropped {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var warnings []string
	for _, id := range ids {
		warnings = append(warnings, fmt.Sprintf("agent %q, which launch field %s of %s targets, has no id: in this version; defaults set for that agent stop applying",
			id, strings.Join(dropped[id], ", "), previous.Manifest.Version))
	}
	return warnings
}

func containsString(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}
