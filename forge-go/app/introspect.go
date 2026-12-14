package app

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/rustic-ai/forge/forge-go/registry"
)

//go:embed introspect/introspect.py
var introspectScript []byte

// IntrospectedClass is what forge app pack reads from an agent class: its
// catalog entry (agents.json) and its needs, each with every scope a
// processor uses it at.
type IntrospectedClass struct {
	Catalog json.RawMessage `json:"entry"`
	Needs   map[string]struct {
		Scopes []string `json:"scopes"`
		Type   *string  `json:"type"`
	} `json:"needs"`
	// PluginSchema and PluginDependsOn are read from a plugin class, kept
	// under PluginKey(class): its JSON schema and its default depends_on.
	PluginSchema    map[string]interface{} `json:"plugin_schema,omitempty"`
	PluginDependsOn []string               `json:"plugin_depends_on,omitempty"`
	// Effects is the class's rustic_effects: what it does outside the chat
	// window. Pack copies it to the registry entry.
	Effects []registry.Effect `json:"effects,omitempty"`
	Error   string            `json:"error,omitempty"`
}

// PluginKey is where a plugin class's reading is kept among classes read.
func PluginKey(class string) string { return "plugin:" + class }

// IsPluginKey reports whether a key of the classes read holds a plugin.
func IsPluginKey(key string) bool { return strings.HasPrefix(key, "plugin:") }

// introspect imports classes in the environment whose interpreter is python
// and reads them.
func introspect(ctx context.Context, opts LockOptions, dir, python string, classes, plugins []string) (map[string]IntrospectedClass, error) {
	if len(classes) == 0 && len(plugins) == 0 {
		return map[string]IntrospectedClass{}, nil
	}
	script := filepath.Join(dir, "forge_introspect.py")
	if err := os.WriteFile(script, introspectScript, 0o644); err != nil {
		return nil, err
	}
	// The script writes its result to a file: agent modules may print
	// while they are imported, so stdout can't carry it.
	output := filepath.Join(dir, "forge_introspect.json")
	_ = os.Remove(output)
	args := append([]string{"-I", script, output}, classes...)
	if len(plugins) > 0 {
		args = append(append(args, "--plugins"), plugins...)
	}
	if _, err := opts.Run(ctx, dir, opts.Env, python, args...); err != nil {
		return nil, fmt.Errorf("read agent classes: %w", err)
	}
	out, err := os.ReadFile(output)
	if err != nil {
		return nil, fmt.Errorf("read agent classes: the introspection script wrote no result: %w", err)
	}
	read := map[string]IntrospectedClass{}
	if err := json.Unmarshal(out, &read); err != nil {
		return nil, fmt.Errorf("read agent classes: unexpected output: %w", err)
	}
	for _, class := range classes {
		result, ok := read[class]
		if !ok {
			return nil, fmt.Errorf("read agent classes: %s was not read", class)
		}
		if result.Error != "" {
			return nil, fmt.Errorf("read agent class %s: %s", class, result.Error)
		}
	}
	// A plugin that can't be read is left unchecked: launch reports it.
	for key, result := range read {
		if IsPluginKey(key) && result.Error != "" {
			delete(read, key)
		}
	}
	return read, nil
}

// classNeeds turns what was read from a class into typed needs. A need the
// class leaves untyped takes its type from the app source's needs: (by the
// class name, or the name of a blueprint agent of the class); without one it
// is refused. A statement's capabilities are kept.
func classNeeds(className string, read IntrospectedClass, sourceNeeds NeedStatements, agentNames []string) ([]registry.Need, error) {
	keys := make([]string, 0, len(read.Needs))
	for key := range read.Needs {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	owners := append([]string{className}, agentNames...)
	var needs []registry.Need
	var problems []string
	for _, key := range keys {
		found := read.Needs[key]
		statement, stated := sourceNeeds.stated(key, owners...)
		providedType := ""
		if found.Type != nil {
			providedType = strings.TrimSpace(*found.Type)
		}
		switch {
		case providedType == "" && !stated:
			problems = append(problems, fmt.Sprintf("%s needs %q with no type; state it under needs: in %s (by class or agent name)", className, key, SourceManifestFile))
			continue
		case stated && providedType != "" && strings.TrimSpace(statement.Type) != providedType:
			problems = append(problems, fmt.Sprintf("%s needs %q as %s, but %s states %s", className, key, providedType, SourceManifestFile, statement.Type))
			continue
		}
		need := statement.need(key, registry.ScopeAgent)
		need.Type = firstNonEmpty(providedType, need.Type)
		if len(found.Scopes) > 0 {
			need.Scopes = append([]string(nil), found.Scopes...)
			sort.Strings(need.Scopes)
		}
		needs = append(needs, need)
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("%s", strings.Join(problems, "; "))
	}
	return needs, nil
}

// statedNeeds lists the needs rustic-app.yaml states for a class pack can't
// read (a docker or binary agent): under its class name or the name of a
// blueprint agent of the class. An empty mapping states that it has none; no
// mapping at all is refused.
func statedNeeds(entry registry.AgentRegistryEntry, sourceNeeds NeedStatements, agentNames []string) ([]registry.Need, error) {
	stated, ok := sourceNeeds.declared(append([]string{entry.ClassName}, agentNames...)...)
	if !ok {
		return nil, fmt.Errorf("%s runs as %s, so pack can't read its needs; list them under needs.%s in %s (an empty mapping if it has none)", entry.ClassName, entry.Runtime, entry.ClassName, SourceManifestFile)
	}
	keys := make([]string, 0, len(stated))
	for key := range stated {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	needs := make([]registry.Need, 0, len(keys))
	for _, key := range keys {
		needs = append(needs, stated[key].need(key, registry.ScopeAgent))
	}
	return needs, nil
}

// sameNeeds reports whether two need lists say the same.
func sameNeeds(a, b []registry.Need) bool {
	left, errLeft := registry.MergeNeeds(a)
	right, errRight := registry.MergeNeeds(b)
	if errLeft != nil || errRight != nil || len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i].Key != right[i].Key || left[i].Type != right[i].Type || strings.Join(left[i].Scopes, ",") != strings.Join(right[i].Scopes, ",") ||
			strings.Join(left[i].Capabilities, ",") != strings.Join(right[i].Capabilities, ",") {
			return false
		}
	}
	return true
}

// WithIntrospection returns a copy of an unsigned, in-memory package whose
// registry entries carry the needs read from their classes (or, for docker
// and binary classes, stated in rustic-app.yaml) and whose agents.json holds
// their catalog entries. sourceNeeds is rustic-app.yaml's needs:; platform
// holds the host's platform entries, whose needs launch fields are checked
// against too. An entry that already lists needs must agree with its class.
func (p *Package) WithIntrospection(read map[string]IntrospectedClass, sourceNeeds NeedStatements, platform map[string]registry.AgentRegistryEntry) (*Package, error) {
	if p.manifestRaw != nil {
		return nil, fmt.Errorf("only a package being built can be introspected")
	}
	entries, err := p.RegistryEntries()
	if err != nil {
		return nil, err
	}
	agentsByClass := map[string][]string{}
	for _, agent := range specAgents(p.Blueprint.Spec) {
		agentsByClass[agent.className] = append(agentsByClass[agent.className], agent.name)
	}
	catalog := map[string]json.RawMessage{}
	var problems []string
	for i := range entries {
		entry := &entries[i]
		agentNames := agentsByClass[entry.ClassName]
		needs, raw, err := entryNeeds(*entry, read, sourceNeeds, agentNames)
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		if needs == nil && raw == nil {
			continue
		}
		if len(entry.Needs) > 0 && !sameNeeds(entry.Needs, needs) {
			problems = append(problems, fmt.Sprintf("%s lists needs in %s that differ from its class's; remove them, pack writes them", entry.ClassName, RegistryFile))
			continue
		}
		entry.Needs = needs
		if len(raw) > 0 {
			catalog[entry.ClassName] = raw
		}
		problems = append(problems, entryEffects(entry, read)...)
	}
	problems = append(problems, sharedLaunchFieldProblems(p.Blueprint.Spec, entries, platform)...)
	problems = append(problems, launchPropertyProblems(p.Blueprint.Spec, read)...)
	problems = append(problems, pluginDependencyProblems(p.Blueprint.Spec, entries, platform, read)...)
	agentNeeds, agentProblems := pluginNeeds(p.Blueprint.Spec, sourceNeeds)
	problems = append(problems, agentProblems...)
	if len(problems) > 0 {
		return nil, fmt.Errorf("%s", strings.Join(problems, "; "))
	}
	manifest := p.Manifest
	manifest.AgentNeeds = agentNeeds
	return p.withFiles(manifest, entries, catalog)
}

// entryEffects copies a class's rustic_effects to its entry, validated. An
// entry that already lists effects must agree with its class's; a class that
// declares none keeps the entry's (a docker or binary agent states its own).
func entryEffects(entry *registry.AgentRegistryEntry, read map[string]IntrospectedClass) []string {
	var problems []string
	if result, ok := read[entry.ClassName]; ok && result.Effects != nil {
		if len(entry.Effects) > 0 && !registry.SameEffects(entry.Effects, result.Effects) {
			return []string{fmt.Sprintf("%s lists effects in %s that differ from its class's rustic_effects; remove them, pack writes them", entry.ClassName, RegistryFile)}
		}
		entry.Effects = append([]registry.Effect(nil), result.Effects...)
	}
	for _, problem := range registry.ValidateEffects(entry.Effects) {
		problems = append(problems, fmt.Sprintf("%s: %s", entry.ClassName, problem))
	}
	return problems
}

// entryNeeds returns an entry's needs and catalog entry: read from its class
// for a uvx agent, stated in rustic-app.yaml for a docker or binary one. An
// entry no blueprint agent uses and that wasn't read gives nil, nil.
func entryNeeds(entry registry.AgentRegistryEntry, read map[string]IntrospectedClass, sourceNeeds NeedStatements, agentNames []string) ([]registry.Need, json.RawMessage, error) {
	if entry.Runtime == registry.RuntimeDocker || entry.Runtime == registry.RuntimeBinary {
		if len(agentNames) == 0 {
			return nil, nil, nil
		}
		needs, err := statedNeeds(entry, sourceNeeds, agentNames)
		if needs == nil && err == nil {
			needs = []registry.Need{}
		}
		return needs, nil, err
	}
	result, ok := read[entry.ClassName]
	if !ok {
		if len(agentNames) > 0 {
			return nil, nil, fmt.Errorf("%s was not read from its environment", entry.ClassName)
		}
		return nil, nil, nil
	}
	needs, err := classNeeds(entry.ClassName, result, sourceNeeds, agentNames)
	if needs == nil && err == nil {
		needs = []registry.Need{}
	}
	return needs, result.Catalog, err
}

// withFiles returns a copy of the package with its registry entries and
// catalog entries replaced.
func (p *Package) withFiles(manifest Manifest, entries []registry.AgentRegistryEntry, catalog map[string]json.RawMessage) (*Package, error) {
	registryYAML, err := yaml.Marshal(registry.RegistryConfig{Entries: entries})
	if err != nil {
		return nil, err
	}
	extra := map[string][]byte{}
	for name, data := range p.files {
		if name != BlueprintFile {
			extra[name] = data
		}
	}
	extra[RegistryFile] = registryYAML
	if err := raiseForgeFloor(&manifest, registryYAML, p.Blueprint.Spec); err != nil {
		return nil, err
	}
	if len(catalog) > 0 {
		agentsJSON, err := json.MarshalIndent(catalog, "", "  ")
		if err != nil {
			return nil, err
		}
		extra[AgentsFile] = append(agentsJSON, '\n')
	}
	return NewPackage(manifest, p.Blueprint, extra)
}

// pluginNeeds types each blueprint agent's additional_dependencies from
// rustic-app.yaml's needs: under the agent's name.
func pluginNeeds(spec map[string]interface{}, sourceNeeds NeedStatements) (map[string][]registry.Need, []string) {
	var out map[string][]registry.Need
	var problems []string
	for _, agent := range specAgents(spec) {
		var needs []registry.Need
		for _, ref := range agent.dependencies {
			key, scope := registry.ParseDependencyRef(ref)
			if key == "" {
				continue
			}
			statement, ok := sourceNeeds.stated(key, agent.name)
			if !ok {
				problems = append(problems, fmt.Sprintf("agent %s lists %q in additional_dependencies; state its type under needs.%s in %s", agent.name, ref, agent.name, SourceManifestFile))
				continue
			}
			need := statement.need(key, scope)
			need.Scopes = []string{scope}
			needs = append(needs, need)
		}
		if len(needs) == 0 {
			continue
		}
		merged, err := registry.MergeNeeds(needs)
		if err != nil {
			problems = append(problems, fmt.Sprintf("agent %s: %v", agent.name, err))
			continue
		}
		if out == nil {
			out = map[string][]registry.Need{}
		}
		out[agent.name] = merged
	}
	return out, problems
}

type specAgent struct {
	name      string
	className string
	// dependencies are the agent's additional_dependencies.
	dependencies  []string
	dependencyMap bool
}

// specAgents lists a spec's agents with what packaging checks.
func specAgents(spec map[string]interface{}) []specAgent {
	var out []specAgent
	agents, _ := spec["agents"].([]interface{})
	for _, raw := range agents {
		agent, _ := raw.(map[string]interface{})
		className, _ := agent["class_name"].(string)
		name, _ := agent["name"].(string)
		depMap, _ := agent["dependency_map"].(map[string]interface{})
		out = append(out, specAgent{
			name: strings.TrimSpace(name), className: strings.TrimSpace(className),
			dependencies: stringList(agent["additional_dependencies"]), dependencyMap: len(depMap) > 0,
		})
	}
	return out
}

// sharedLaunchFieldProblems refuses a launch field that binds a shared need
// (one an agent uses at guild or organization scope) for a single agent:
// shared needs are bound once for every agent. Launch refuses such a field
// too; pack says so first, where the class's scopes are known. entries are
// the app's own; platform holds the platform's, for platform agents.
func sharedLaunchFieldProblems(spec map[string]interface{}, entries []registry.AgentRegistryEntry, platform map[string]registry.AgentRegistryEntry) []string {
	schema, _ := spec["configuration_schema"].(map[string]interface{})
	properties, _ := schema["properties"].(map[string]interface{})
	if len(properties) == 0 {
		return nil
	}
	classByAgentID := map[string]string{}
	rawAgents, _ := spec["agents"].([]interface{})
	for _, raw := range rawAgents {
		agent, _ := raw.(map[string]interface{})
		id, _ := agent["id"].(string)
		className, _ := agent["class_name"].(string)
		if id != "" {
			classByAgentID[id] = className
		}
	}
	needsByClass := map[string][]registry.Need{}
	for className, entry := range platform {
		needsByClass[className] = entry.Needs
	}
	for _, entry := range entries {
		needsByClass[entry.ClassName] = entry.Needs
	}
	fields := make([]string, 0, len(properties))
	for field := range properties {
		fields = append(fields, field)
	}
	sort.Strings(fields)
	var problems []string
	for _, field := range fields {
		property, _ := properties[field].(map[string]interface{})
		annotation, _ := property["x-rustic-profile"].(map[string]interface{})
		target, _ := annotation["target"].(map[string]interface{})
		if kind, _ := target["kind"].(string); kind != "agent_dependency" {
			continue
		}
		key, _ := target["dependency_key"].(string)
		for _, agentID := range TargetAgents(target) {
			for _, need := range needsByClass[classByAgentID[agentID]] {
				if need.Key == key && need.Shared() {
					problems = append(problems, fmt.Sprintf("launch field %s binds %s for agent %s, but its class uses %s at guild or organization scope; a shared need is bound once for every agent, so remove the field", field, key, agentID, key))
				}
			}
		}
	}
	return problems
}
