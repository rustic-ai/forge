// Package pluginspec reads the plugins an agent spec configures in its
// properties: maps whose "kind" names a plugin class.
package pluginspec

import (
	"sort"
	"strings"
)

// Plugin is one plugin configured in an agent's properties.
type Plugin struct {
	// Kind is the plugin's class name.
	Kind string
	// Properties is the plugin's configuration, kind included.
	Properties map[string]interface{}
}

// Find lists the plugins configured anywhere in value, in document order.
func Find(value interface{}) []Plugin {
	var out []Plugin
	walk(value, func(plugin Plugin) { out = append(out, plugin) })
	return out
}

func walk(value interface{}, visit func(Plugin)) {
	switch typed := value.(type) {
	case map[string]interface{}:
		if kind, ok := typed["kind"].(string); ok && strings.TrimSpace(kind) != "" {
			visit(Plugin{Kind: strings.TrimSpace(kind), Properties: typed})
		}
		for _, key := range sortedKeys(typed) {
			if key == "depends_on" {
				continue
			}
			walk(typed[key], visit)
		}
	case []interface{}:
		for _, nested := range typed {
			walk(nested, visit)
		}
	}
}

// AgentDeclaresDependency reports whether an agent lists dependencyKey in
// its additional_dependencies and a plugin in its properties lists it in
// depends_on: the two places a plugin's need must be stated for launch to
// bind it.
func AgentDeclaresDependency(agent map[string]interface{}, dependencyKey string) bool {
	if agent == nil || !listContains(agent["additional_dependencies"], dependencyKey) {
		return false
	}
	for _, plugin := range Find(agent["properties"]) {
		if listContains(plugin.Properties["depends_on"], dependencyKey) {
			return true
		}
	}
	return false
}

func listContains(value interface{}, expected string) bool {
	switch typed := value.(type) {
	case []string:
		for _, item := range typed {
			if item == expected {
				return true
			}
		}
	case []interface{}:
		for _, item := range typed {
			if text, ok := item.(string); ok && text == expected {
				return true
			}
		}
	}
	return false
}

func sortedKeys(values map[string]interface{}) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
