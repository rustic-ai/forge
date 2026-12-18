package app

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"

	"github.com/rustic-ai/forge/forge-go/helper/launchschema"
	"github.com/rustic-ai/forge/forge-go/helper/pluginspec"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// serviceFieldProblems checks a field marked x-rustic-service against the
// manifest (guild-dependencies.md, "Declaring a dependency"): its app must be
// listed under requires.apps, which gives the range and whether it is
// required. A field written for revision 2 may still carry version and
// required; they must then match the manifest's entry.
func serviceFieldProblems(manifest Manifest, field, appID string, annotation map[string]interface{}) []string {
	req, listed := manifest.Requires.App(appID)
	if !listed {
		return []string{fmt.Sprintf("launch field %s: x-rustic-service names %s, which requires.apps in rustic-app.yaml doesn't list", field, appID)}
	}
	var problems []string
	if raw, ok := annotation["version"]; ok {
		rangeText, _ := raw.(string)
		if strings.TrimSpace(rangeText) != strings.TrimSpace(req.Version) {
			problems = append(problems, fmt.Sprintf("launch field %s: x-rustic-service.version %q differs from requires.apps' %q for %s", field, rangeText, req.Version, appID))
		}
	}
	if raw, ok := annotation["required"]; ok {
		value, isBool := raw.(bool)
		switch {
		case !isBool:
			problems = append(problems, fmt.Sprintf("launch field %s: x-rustic-service.required must be true or false", field))
		case value != req.Required:
			problems = append(problems, fmt.Sprintf("launch field %s: x-rustic-service.required is %t, and requires.apps says %t for %s", field, value, req.Required, appID))
		}
	}
	return problems
}

// LaunchFormWarnings says what in an app's launch form still works but is no
// longer needed: an x-rustic-service field's version or required, which
// requires.apps now gives (guild-dependencies.md, "Declaring a dependency").
func LaunchFormWarnings(spec map[string]interface{}) []string {
	schema, _ := spec["configuration_schema"].(map[string]interface{})
	properties, _ := schema["properties"].(map[string]interface{})
	var warnings []string
	for _, field := range sortedFieldNames(properties) {
		property, _ := properties[field].(map[string]interface{})
		annotation, ok := property["x-rustic-service"].(map[string]interface{})
		if !ok {
			continue
		}
		for _, key := range []string{"version", "required"} {
			if _, has := annotation[key]; has {
				warnings = append(warnings, fmt.Sprintf("launch field %s: x-rustic-service.%s is no longer needed; requires.apps in rustic-app.yaml gives it", field, key))
			}
		}
	}
	return warnings
}

// LaunchFormProblems checks an app's launch form and presets: the rules
// `forge app validate` and `pack` hold a package to. Install doesn't run
// them, so packages built before a rule existed still install.
func LaunchFormProblems(manifest Manifest, spec map[string]interface{}) []string {
	schema, _ := spec["configuration_schema"].(map[string]interface{})
	properties, _ := schema["properties"].(map[string]interface{})
	var problems []string
	if len(properties) == 0 {
		if len(manifest.Blueprint.LaunchPresets) > 0 {
			problems = append(problems, "blueprint.launch_presets: the blueprint has no launch form (configuration_schema) for presets to fill in")
		}
		return append(problems, unservedAppProblems(manifest, nil)...)
	}
	defaults, _ := spec["configuration"].(map[string]interface{})
	agentIDs := map[string]bool{}
	for _, raw := range asList(spec["agents"]) {
		agent, _ := raw.(map[string]interface{})
		if id, _ := agent["id"].(string); id != "" {
			agentIDs[id] = true
		}
	}
	fields := sortedFieldNames(properties)
	servedApps := map[string]bool{}
	usedText := specTextWithoutLaunchForm(spec)
	routeLogic := routeJSONataText(spec["routes"])

	for _, field := range fields {
		property, _ := properties[field].(map[string]interface{})
		display := fieldAnnotation(property)
		_, isDependency := property["x-rustic-profile"]
		if display.Agent != "" && !agentIDs[display.Agent] {
			problems = append(problems, fmt.Sprintf("launch field %s: x-rustic-field.agent names %s, which is not an agent id in the blueprint", field, display.Agent))
		}
		if raw, ok := property["x-rustic-service"]; ok {
			annotation, _ := raw.(map[string]interface{})
			appID, _ := annotation["app"].(string)
			if strings.TrimSpace(appID) == "" {
				problems = append(problems, fmt.Sprintf("launch field %s: x-rustic-service needs the id of the app whose services it offers, as app", field))
			} else {
				servedApps[appID] = true
				problems = append(problems, serviceFieldProblems(manifest, field, appID, annotation)...)
			}
			if kind, _ := property["type"].(string); kind != "string" {
				problems = append(problems, fmt.Sprintf("launch field %s: x-rustic-service fields hold a guild id, so their type is string", field))
			}
		}
		if display.DifferentFrom != "" {
			if _, ok := properties[display.DifferentFrom]; !ok {
				problems = append(problems, fmt.Sprintf("launch field %s: different_from names %s, which is not a launch field", field, display.DifferentFrom))
			}
		}
		// A field that binds an agent's need takes its default from the
		// organization's defaults when left empty; one the app names would
		// be sent as a launch choice and override them
		// (dependency-defaults.md, "Launch").
		if isAgentDependencyField(property) {
			if _, ok := property["default"]; ok {
				problems = append(problems, fmt.Sprintf("launch field %s binds an agent's dependency, so it can't have a default: leave it empty and the organization's defaults apply", field))
			}
			if _, ok := defaults[field]; ok {
				problems = append(problems, fmt.Sprintf("configuration sets %s, which binds an agent's dependency: leave it out and the organization's defaults apply", field))
			}
		}
		if !isDependency && !fieldPattern(field).MatchString(usedText) {
			problems = append(problems, fmt.Sprintf("launch field %s is not used by the blueprint: no agent, route or property has {{%s}}", field, field))
		}
		if kind := propertyType(property); kind == "number" || kind == "integer" {
			_, hasMin := property["minimum"]
			_, hasMax := property["maximum"]
			if !hasMin || !hasMax {
				problems = append(problems, fmt.Sprintf("launch field %s is a number without its own minimum and maximum; the form is the only guard of what an agent gets", field))
			}
		}
		if !isDependency && fieldPattern(field).MatchString(routeLogic) {
			kind := propertyType(property)
			_, hasEnum := property["enum"]
			// A service field holds a guild id Forge sets at launch: one of
			// the person's services, the one it starts, or empty.
			_, isService := property["x-rustic-service"]
			if kind != "number" && kind != "integer" && kind != "boolean" && !hasEnum && !isService {
				problems = append(problems, fmt.Sprintf("launch field %s is used in a route's JSONata but is free text; only numbers, booleans and enums can go there", field))
			}
		}
	}
	problems = append(problems, typedRouteFieldProblems(spec["routes"])...)

	layout, _ := schema["x-rustic-layout"].(map[string]interface{})
	declared := map[string]bool{}
	for i, raw := range asList(layout["sections"]) {
		section, _ := raw.(map[string]interface{})
		id, _ := section["id"].(string)
		title, _ := section["title"].(string)
		switch {
		case strings.TrimSpace(id) == "":
			problems = append(problems, fmt.Sprintf("x-rustic-layout.sections[%d] has no id", i))
			continue
		case declared[id]:
			problems = append(problems, fmt.Sprintf("x-rustic-layout.sections lists %s twice", id))
		case strings.TrimSpace(title) == "":
			problems = append(problems, fmt.Sprintf("x-rustic-layout.sections.%s has no title", id))
		}
		declared[id] = true
		for _, raw := range asList(section["fields"]) {
			if field, _ := raw.(string); properties[field] == nil {
				problems = append(problems, fmt.Sprintf("x-rustic-layout.sections.%s.fields names %v, which is not a launch field", id, raw))
			}
		}
	}
	for _, field := range fields {
		property, _ := properties[field].(map[string]interface{})
		section := fieldAnnotation(property).Section
		if section != "" && (!declared[section] || agentIDs[section]) {
			problems = append(problems, fmt.Sprintf("launch field %s: x-rustic-field.section names %s, which x-rustic-layout.sections doesn't declare as a section of its own", field, section))
		}
	}
	for _, key := range []string{"order", "expanded", "collapsed"} {
		for _, raw := range asList(layout[key]) {
			id, _ := raw.(string)
			if !agentIDs[id] && !declared[id] {
				problems = append(problems, fmt.Sprintf("x-rustic-layout.%s names %s, which is neither an agent id in the blueprint nor a section in x-rustic-layout.sections", key, id))
			}
		}
	}

	for _, preset := range manifest.Blueprint.LaunchPresets {
		problems = append(problems, presetProblems(preset, schema, properties, defaults)...)
	}
	problems = append(problems, unservedAppProblems(manifest, servedApps)...)
	return problems
}

// unservedAppProblems names apps requires.apps lists that no launch field
// binds: a guild could never be given a service of them.
func unservedAppProblems(manifest Manifest, served map[string]bool) []string {
	var problems []string
	for _, req := range manifest.Requires.Apps {
		if !served[req.ID] {
			problems = append(problems, fmt.Sprintf("requires.apps lists %s, but no launch field marked x-rustic-service binds a service of it", req.ID))
		}
	}
	return problems
}

func presetProblems(preset LaunchPreset, schema, properties, defaults map[string]interface{}) []string {
	where := "blueprint.launch_presets." + preset.ID
	var problems []string
	for _, field := range sortedAnyKeys(preset.Values) {
		if _, ok := properties[field]; !ok {
			problems = append(problems, fmt.Sprintf("%s: values sets %s, which is not a launch field", where, field))
		}
		if containsMustache(preset.Values[field]) {
			problems = append(problems, fmt.Sprintf("%s: the value of %s contains {{ or }}, which would be read as a placeholder", where, field))
		}
	}
	asked := map[string]bool{}
	for _, field := range preset.Ask {
		asked[field] = true
		if _, ok := properties[field]; !ok {
			problems = append(problems, fmt.Sprintf("%s: ask lists %s, which is not a launch field", where, field))
		}
	}

	merged := map[string]interface{}{}
	for key, value := range defaults {
		merged[key] = value
	}
	for key, value := range preset.Values {
		merged[key] = value
	}
	// Fields left empty are filled in by the person: a field the preset sets
	// to "", and a required field nothing sets, but one that binds an
	// agent's need, which follows the defaults. Each must be asked for.
	var empty, followsDefault []string
	for _, field := range sortedAnyKeys(preset.Values) {
		if text, ok := preset.Values[field].(string); ok && text == "" {
			empty = append(empty, field)
		}
	}
	for _, raw := range asList(schema["required"]) {
		field, _ := raw.(string)
		if _, set := merged[field]; !set {
			property, _ := properties[field].(map[string]interface{})
			if isAgentDependencyField(property) {
				followsDefault = append(followsDefault, field)
				continue
			}
			empty = append(empty, field)
		}
	}
	for _, field := range empty {
		delete(merged, field)
		if !asked[field] {
			problems = append(problems, fmt.Sprintf("%s: %s is left empty, so the preset must ask for it (add it to ask)", where, field))
		}
	}
	if err := launchschema.Validate(launchschema.WithoutRequired(schema, append(empty, followsDefault...)...), merged); err != nil {
		problems = append(problems, fmt.Sprintf("%s: its values don't fit the launch form: %v", where, oneLine(err)))
	}

	for _, field := range sortedFieldNames(properties) {
		property, _ := properties[field].(map[string]interface{})
		other := fieldAnnotation(property).DifferentFrom
		if other == "" {
			continue
		}
		a, aok := merged[field].(string)
		b, bok := merged[other].(string)
		if aok && bok && strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b)) {
			problems = append(problems, fmt.Sprintf("%s: %s and %s hold the same value, but must differ", where, field, other))
		}
	}
	return problems
}

// typedRouteFieldProblems refuses placeholders in route fields that must
// parse as numbers.
func typedRouteFieldProblems(routes interface{}) []string {
	routeMap, _ := routes.(map[string]interface{})
	var problems []string
	for i, raw := range asList(routeMap["steps"]) {
		step, _ := raw.(map[string]interface{})
		for _, key := range []string{"route_times", "priority"} {
			if text, ok := step[key].(string); ok && strings.Contains(text, "{{") {
				problems = append(problems, fmt.Sprintf("routes.steps[%d].%s has a placeholder; it must be a number", i, key))
			}
		}
		if destination, ok := step["destination"].(map[string]interface{}); ok {
			if text, ok := destination["priority"].(string); ok && strings.Contains(text, "{{") {
				problems = append(problems, fmt.Sprintf("routes.steps[%d].destination.priority has a placeholder; it must be a number", i))
			}
		}
	}
	return problems
}

// routeJSONataText joins the JSONata of every route: transformers and state
// updates.
func routeJSONataText(routes interface{}) string {
	var parts []string
	var walk func(interface{})
	walk = func(value interface{}) {
		switch typed := value.(type) {
		case map[string]interface{}:
			for key, entry := range typed {
				if text, ok := entry.(string); ok && (key == "handler" || key == "expression" || key == "state_update") {
					parts = append(parts, text)
					continue
				}
				walk(entry)
			}
		case []interface{}:
			for _, entry := range typed {
				walk(entry)
			}
		}
	}
	walk(routes)
	return strings.Join(parts, "\n")
}

// specTextWithoutLaunchForm is the spec as JSON, without the launch form and
// its defaults, where placeholders are looked for.
func specTextWithoutLaunchForm(spec map[string]interface{}) string {
	rest := make(map[string]interface{}, len(spec))
	for key, value := range spec {
		if key != "configuration" && key != "configuration_schema" {
			rest[key] = value
		}
	}
	data, _ := json.Marshal(rest)
	return string(data)
}

type launchFieldAnnotation struct {
	Agent         string `json:"agent"`
	Section       string `json:"section"`
	DifferentFrom string `json:"different_from"`
}

func fieldAnnotation(property map[string]interface{}) launchFieldAnnotation {
	var annotation launchFieldAnnotation
	if raw, ok := property["x-rustic-field"]; ok {
		if data, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(data, &annotation)
		}
	}
	return annotation
}

func fieldPattern(field string) *regexp.Regexp {
	return regexp.MustCompile(`\{\{\{?\s*[#^/&]?\s*` + regexp.QuoteMeta(field) + `\s*\}?\}\}`)
}

func propertyType(property map[string]interface{}) string {
	kind, _ := property["type"].(string)
	return kind
}

func containsMustache(value interface{}) bool {
	switch typed := value.(type) {
	case string:
		return strings.Contains(typed, "{{") || strings.Contains(typed, "}}")
	case map[string]interface{}:
		for _, entry := range typed {
			if containsMustache(entry) {
				return true
			}
		}
	case []interface{}:
		for _, entry := range typed {
			if containsMustache(entry) {
				return true
			}
		}
	}
	return false
}

func asList(value interface{}) []interface{} {
	if list, ok := value.([]interface{}); ok {
		return list
	}
	if value == nil {
		return nil
	}
	if reflect.TypeOf(value).Kind() == reflect.Slice {
		v := reflect.ValueOf(value)
		out := make([]interface{}, v.Len())
		for i := range out {
			out[i] = v.Index(i).Interface()
		}
		return out
	}
	return nil
}

func sortedFieldNames(properties map[string]interface{}) []string {
	names := make([]string, 0, len(properties))
	for name := range properties {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func sortedAnyKeys(values map[string]any) []string {
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func oneLine(err error) string {
	return strings.Join(strings.Fields(err.Error()), " ")
}

var wholePlaceholderPattern = regexp.MustCompile(`^\s*\{\{\{?\s*&?\s*([A-Za-z0-9_.-]+)\s*\}?\}\}\s*$`)

// launchPropertyProblems checks launch fields substituted whole into an agent
// property, or into a property of a plugin the agent configures, against the
// property's schema from the agent or plugin class: the field's default must
// fit it, and the field may be no wider (type, bounds, enum), so the form
// refuses what the agent would. It runs at pack, once classes are read.
// Properties a class schema describes through $ref or anyOf are skipped, as
// are plugins pack could not read.
func launchPropertyProblems(spec map[string]interface{}, read map[string]IntrospectedClass) []string {
	schema, _ := spec["configuration_schema"].(map[string]interface{})
	fields, _ := schema["properties"].(map[string]interface{})
	if len(fields) == 0 {
		return nil
	}
	defaults, _ := spec["configuration"].(map[string]interface{})
	var problems []string
	for _, raw := range asList(spec["agents"]) {
		agent, _ := raw.(map[string]interface{})
		className, _ := agent["class_name"].(string)
		name, _ := agent["name"].(string)
		agentProperties, _ := agent["properties"].(map[string]interface{})
		problems = append(problems, propertyMapProblems(name+"'s", agentProperties, classPropertySchemas(read[className]), fields, defaults)...)
		for _, plugin := range pluginspec.Find(agentProperties) {
			pluginSchema := read[PluginKey(plugin.Kind)].PluginSchema
			pluginProperties, _ := pluginSchema["properties"].(map[string]interface{})
			where := fmt.Sprintf("%s's plugin %s's", name, shortClassName(plugin.Kind))
			problems = append(problems, propertyMapProblems(where, plugin.Properties, pluginProperties, fields, defaults)...)
		}
	}
	return problems
}

// propertyMapProblems checks the properties of one agent or plugin, owner
// naming it ("Debater's"), against its class's property schemas.
func propertyMapProblems(owner string, properties, classProperties, fields, defaults map[string]interface{}) []string {
	if len(properties) == 0 || len(classProperties) == 0 {
		return nil
	}
	var problems []string
	for _, key := range sortedFieldNames(properties) {
		text, ok := properties[key].(string)
		if !ok {
			continue
		}
		match := wholePlaceholderPattern.FindStringSubmatch(text)
		if match == nil {
			continue
		}
		field := match[1]
		fieldSchema, ok := fields[field].(map[string]interface{})
		if !ok {
			continue
		}
		if _, isDependency := fieldSchema["x-rustic-profile"]; isDependency {
			continue
		}
		propertySchema, ok := classProperties[key].(map[string]interface{})
		if !ok || hasComposition(propertySchema) {
			continue
		}
		where := fmt.Sprintf("launch field %s, substituted into %s %s", field, owner, key)
		problems = append(problems, widerFieldProblems(where, fieldSchema, propertySchema)...)
		value, hasDefault := defaults[field]
		if !hasDefault {
			value, hasDefault = fieldSchema["default"]
		}
		if hasDefault {
			wrapper := map[string]interface{}{"type": "object", "properties": map[string]interface{}{key: propertySchema}}
			if err := launchschema.Validate(wrapper, map[string]interface{}{key: value}); err != nil {
				problems = append(problems, fmt.Sprintf("%s: its default doesn't fit the property: %s", where, oneLine(err)))
			}
		}
	}
	return problems
}

func shortClassName(className string) string {
	if i := strings.LastIndex(className, "."); i >= 0 {
		return className[i+1:]
	}
	return className
}

// pluginDependencyProblems refuses a dependency launch field that binds a
// need the agent's class doesn't use, unless a plugin the agent configures
// uses it: listed in the agent's additional_dependencies and in the plugin's
// depends_on, which is what launch accepts. It runs at pack, where the
// classes' needs are known; agents whose class isn't known are skipped.
func pluginDependencyProblems(spec map[string]interface{}, entries []registry.AgentRegistryEntry, platform map[string]registry.AgentRegistryEntry, read map[string]IntrospectedClass) []string {
	schema, _ := spec["configuration_schema"].(map[string]interface{})
	properties, _ := schema["properties"].(map[string]interface{})
	if len(properties) == 0 {
		return nil
	}
	needsByClass := map[string][]registry.Need{}
	for className, entry := range platform {
		needsByClass[className] = entry.Needs
	}
	for _, entry := range entries {
		needsByClass[entry.ClassName] = entry.Needs
	}
	agentsByID := map[string]map[string]interface{}{}
	for _, raw := range asList(spec["agents"]) {
		agent, _ := raw.(map[string]interface{})
		if id, _ := agent["id"].(string); id != "" {
			agentsByID[id] = agent
		}
	}
	var problems []string
	for _, field := range sortedFieldNames(properties) {
		property, _ := properties[field].(map[string]interface{})
		annotation, _ := property["x-rustic-profile"].(map[string]interface{})
		target, _ := annotation["target"].(map[string]interface{})
		if kind, _ := target["kind"].(string); kind != "agent_dependency" {
			continue
		}
		key, _ := target["dependency_key"].(string)
		for _, agentID := range TargetAgents(target) {
			agent := agentsByID[agentID]
			className, _ := agent["class_name"].(string)
			needs, known := needsByClass[className]
			if agent == nil || !known || key == "" {
				continue
			}
			used := false
			for _, need := range needs {
				if need.Key == key {
					used = true
					break
				}
			}
			if used || pluginspec.AgentDeclaresDependency(agent, key) {
				continue
			}
			fix := "remove the field, or list the key in the agent's additional_dependencies and in the depends_on of the plugin that uses it"
			for _, plugin := range pluginspec.Find(agent["properties"]) {
				if contains(read[PluginKey(plugin.Kind)].PluginDependsOn, key) {
					fix = fmt.Sprintf("plugin %s uses it by default: list %s in its depends_on and in the agent's additional_dependencies", shortClassName(plugin.Kind), key)
					break
				}
			}
			problems = append(problems, fmt.Sprintf("launch field %s binds %s for agent %s, but neither its class nor a plugin it configures uses %s; %s", field, key, agentID, key, fix))
		}
	}
	return problems
}

func classPropertySchemas(class IntrospectedClass) map[string]interface{} {
	if len(class.Catalog) == 0 {
		return nil
	}
	var entry struct {
		Schema map[string]interface{} `json:"agent_props_schema"`
	}
	if err := json.Unmarshal(class.Catalog, &entry); err != nil {
		return nil
	}
	properties, _ := entry.Schema["properties"].(map[string]interface{})
	return properties
}

func hasComposition(schema map[string]interface{}) bool {
	for _, key := range []string{"$ref", "anyOf", "oneOf", "allOf"} {
		if _, ok := schema[key]; ok {
			return true
		}
	}
	return false
}

func widerFieldProblems(where string, field, property map[string]interface{}) []string {
	var problems []string
	fieldType, propertyType := propertyType(field), propertyType(property)
	if fieldType != "" && propertyType != "" && fieldType != propertyType && (fieldType != "integer" || propertyType != "number") {
		problems = append(problems, fmt.Sprintf("%s: the field is %s but the property is %s", where, fieldType, propertyType))
	}
	if limit, ok := number(property["minimum"]); ok {
		if own, has := number(field["minimum"]); !has || own < limit {
			problems = append(problems, fmt.Sprintf("%s: the field's minimum must be at least the property's (%v)", where, limit))
		}
	}
	if limit, ok := number(property["maximum"]); ok {
		if own, has := number(field["maximum"]); !has || own > limit {
			problems = append(problems, fmt.Sprintf("%s: the field's maximum must be at most the property's (%v)", where, limit))
		}
	}
	if allowed := asList(property["enum"]); len(allowed) > 0 {
		own := asList(field["enum"])
		if len(own) == 0 {
			problems = append(problems, fmt.Sprintf("%s: the property takes only %v, so the field needs an enum within it", where, allowed))
		}
		for _, value := range own {
			found := false
			for _, candidate := range allowed {
				if reflect.DeepEqual(value, candidate) {
					found = true
				}
			}
			if !found {
				problems = append(problems, fmt.Sprintf("%s: the field allows %v, which the property doesn't", where, value))
			}
		}
	}
	return problems
}

func number(value interface{}) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, true
	case int:
		return float64(typed), true
	case json.Number:
		f, err := typed.Float64()
		return f, err == nil
	}
	return 0, false
}

// TargetAgents lists the agents a dependency field's target binds: its
// agent_ids, or its agent_id alone.
func TargetAgents(target map[string]interface{}) []string {
	if ids := stringList(target["agent_ids"]); len(ids) > 0 {
		return ids
	}
	if id, _ := target["agent_id"].(string); id != "" {
		return []string{id}
	}
	return nil
}

// isAgentDependencyField reports whether a launch field binds an agent's
// dependency (an x-rustic-profile field targeting agent_dependency).
func isAgentDependencyField(property map[string]interface{}) bool {
	annotation, _ := property["x-rustic-profile"].(map[string]interface{})
	target, _ := annotation["target"].(map[string]interface{})
	kind, _ := target["kind"].(string)
	return kind == "agent_dependency"
}
