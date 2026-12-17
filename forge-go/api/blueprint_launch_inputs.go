package api

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/helper/pluginspec"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

const dependencyAnnotationKey = "x-rustic-profile"

type blueprintDependencyAnnotation struct {
	Selection    string                    `json:"selection"`
	RequiredType string                    `json:"required_type"`
	Filters      blueprintDependencyFilter `json:"filters"`
	Target       blueprintDependencyTarget `json:"target"`
}

type blueprintDependencyFilter struct {
	Capabilities []string `json:"capabilities"`
	Profiles     []string `json:"profiles"`
}

type blueprintDependencyTarget struct {
	Kind    string `json:"kind"`
	AgentID string `json:"agent_id"`
	// AgentIDs binds the same need of several agents from one field, such as
	// one memory store for two agents. A target names agent_id or agent_ids.
	AgentIDs      []string `json:"agent_ids,omitempty"`
	DependencyKey string   `json:"dependency_key"`
	CatalogKey    string   `json:"catalog_key"`
}

// Agents lists every agent the field binds: agent_ids, or agent_id alone.
func (t blueprintDependencyTarget) Agents() []string {
	if len(t.AgentIDs) > 0 {
		return t.AgentIDs
	}
	if t.AgentID != "" {
		return []string{t.AgentID}
	}
	return nil
}

func validateBlueprintDependencyAnnotations(s store.Store, bp *store.Blueprint) error {
	return validateBlueprintDependencyAnnotationsFor(s, bp, blueprintAppRef(s, bp))
}

// blueprintAppRef is the installed app version a stored blueprint comes
// from, or nil.
func blueprintAppRef(s store.Store, bp *store.Blueprint) *protocol.AppRef {
	if bp == nil || bp.ID == "" {
		return nil
	}
	if install := appInstallForBlueprint(s, bp.ID); install != nil {
		return &protocol.AppRef{ID: install.AppID, Version: install.Version}
	}
	return nil
}

// validateBlueprintDependencyAnnotationsFor checks a blueprint's launch
// fields against the catalog of the app version it comes from.
func validateBlueprintDependencyAnnotationsFor(s store.Store, bp *store.Blueprint, appRef *protocol.AppRef) error {
	rawSchema, ok := bp.Spec["configuration_schema"].(map[string]interface{})
	if !ok {
		return nil
	}
	properties, _ := rawSchema["properties"].(map[string]interface{})

	for fieldName, rawProperty := range properties {
		property, ok := rawProperty.(map[string]interface{})
		if !ok {
			continue
		}
		rawAnnotation, annotated := property[dependencyAnnotationKey]
		if !annotated {
			continue
		}
		annotation, err := decodeDependencyAnnotation(rawAnnotation)
		if err != nil {
			return fmt.Errorf("configuration field %q: %w", fieldName, err)
		}
		if err := validateDependencyAnnotation(s, bp, appRef, fieldName, property, annotation); err != nil {
			return err
		}
	}
	return nil
}

func materializeBlueprintDependencySelections(
	s store.Store,
	bp *store.Blueprint,
	spec *protocol.GuildSpec,
	configuration map[string]interface{},
	source profileSource,
) (map[string][]string, error) {
	agentProfiles := map[string][]string{}
	schema, _ := bp.Spec["configuration_schema"].(map[string]interface{})
	properties, _ := schema["properties"].(map[string]interface{})
	profiles, err := source.load()
	if err != nil {
		return nil, err
	}
	if spec.Properties == nil {
		spec.Properties = map[string]interface{}{}
	}
	if spec.DependencyMap == nil {
		spec.DependencyMap = map[string]protocol.DependencySpec{}
	}
	snapshots := map[string]interface{}{}
	limits := map[string]map[string]dependencies.FieldLimit{}
	var appRef *protocol.AppRef
	if len(properties) > 0 {
		appRef = blueprintAppRef(s, bp)
	}

	for fieldName, rawProperty := range properties {
		property, _ := rawProperty.(map[string]interface{})
		rawAnnotation, ok := property[dependencyAnnotationKey]
		if !ok {
			continue
		}
		annotation, err := decodeDependencyAnnotation(rawAnnotation)
		if err != nil {
			return nil, fmt.Errorf("configuration field %q: %w", fieldName, err)
		}
		if err := validateDependencyAnnotation(s, bp, appRef, fieldName, property, annotation); err != nil {
			return nil, err
		}
		value, present := configuration[fieldName]
		if !present {
			// A field that binds an agent's need, left out, follows the
			// default, required or not: the need resolves as any other
			// (dependency-defaults.md, "Launch"), and one nothing resolves
			// is the preflight's dependency requirement. A runtime catalog
			// has no default.
			if annotation.Target.Kind != "agent_dependency" && configurationFieldRequired(schema, fieldName) {
				return nil, fmt.Errorf("configuration field %q is required", fieldName)
			}
			// It follows only the defaults it allows: those its filters
			// list or ask for.
			if annotation.Target.Kind == "agent_dependency" && (len(annotation.Filters.Profiles) > 0 || len(annotation.Filters.Capabilities) > 0) {
				limit := dependencies.FieldLimit{Field: fieldName, Profiles: annotation.Filters.Profiles, Capabilities: annotation.Filters.Capabilities}
				for _, agentID := range annotation.Target.Agents() {
					if limits[agentID] == nil {
						limits[agentID] = map[string]dependencies.FieldLimit{}
					}
					limits[agentID][annotation.Target.DependencyKey] = limit
				}
			}
			continue
		}
		selected, err := selectedProfileKeys(value, annotation.Selection)
		if err != nil {
			return nil, fmt.Errorf("configuration field %q: %w", fieldName, err)
		}
		if annotation.Target.Kind == "agent_dependency" && len(selected) != 1 {
			return nil, fmt.Errorf("configuration field %q must select exactly one profile", fieldName)
		}

		profileMetadata := map[string]interface{}{}
		for index, key := range selected {
			profile, exists := profiles[key]
			if !exists || !profileMatchesAnnotation(key, profile, annotation) {
				return nil, fmt.Errorf("profile %q is not allowed for configuration field %q", key, fieldName)
			}
			runtimeSpec := profile.runtimeSpec()
			if annotation.Target.Kind == "agent_dependency" {
				for _, agentID := range annotation.Target.Agents() {
					agent := findAgent(spec, agentID)
					if agent == nil {
						return nil, fmt.Errorf("target agent %q not found", agentID)
					}
					if existing, exists := agent.DependencyMap[annotation.Target.DependencyKey]; exists && !reflect.DeepEqual(existing, runtimeSpec) {
						return nil, fmt.Errorf("dependency selection conflicts with existing binding for agent %q dependency %q", agentID, annotation.Target.DependencyKey)
					}
					if agent.DependencyMap == nil {
						agent.DependencyMap = map[string]protocol.DependencySpec{}
					}
					agent.DependencyMap[annotation.Target.DependencyKey] = runtimeSpec
					agentProfiles[agent.ID] = appendUniqueProfileKey(agentProfiles[agent.ID], key)
				}
			} else {
				internalKey := fmt.Sprintf("__selection_%s_%d", fieldName, index)
				spec.DependencyMap[internalKey] = runtimeSpec
				entry := profile.publicEntry(key)
				profileMetadata[key] = map[string]interface{}{
					"dependency_key": internalKey,
					"display_name":   entry.DisplayName,
					"aliases":        entry.Aliases,
				}
			}
		}
		if annotation.Target.Kind == "runtime_catalog" {
			fieldTitle, _ := property["title"].(string)
			if strings.TrimSpace(fieldTitle) == "" {
				fieldTitle = fieldName
			}
			snapshots[annotation.Target.CatalogKey] = map[string]interface{}{
				"field_title":    fieldTitle,
				"required_type":  annotation.RequiredType,
				"dependency_key": annotation.Target.DependencyKey,
				"profiles":       profileMetadata,
			}
		}
	}
	if len(snapshots) > 0 {
		spec.Properties["dependency_selections"] = snapshots
	}
	guild.SetDependencyLimits(spec, limits)
	return agentProfiles, nil
}

// profileSelectionTemplateValues returns the launch configuration as the
// blueprint's templates see it. Each multiple profile selection becomes a list
// of {key, display_name} objects, so a template can show the selected models
// by name. The configuration itself keeps the plain keys. A value that isn't a
// valid selection is left as it is: materializing the selections reports it.
func profileSelectionTemplateValues(bp *store.Blueprint, configuration map[string]interface{}, source profileSource) map[string]interface{} {
	schema, _ := bp.Spec["configuration_schema"].(map[string]interface{})
	properties, _ := schema["properties"].(map[string]interface{})
	if len(properties) == 0 || len(configuration) == 0 {
		return configuration
	}
	profiles, err := source.load()
	if err != nil {
		return configuration
	}
	view := make(map[string]interface{}, len(configuration))
	for key, value := range configuration {
		view[key] = value
	}
	for fieldName, rawProperty := range properties {
		property, _ := rawProperty.(map[string]interface{})
		rawAnnotation, ok := property[dependencyAnnotationKey]
		if !ok {
			continue
		}
		annotation, err := decodeDependencyAnnotation(rawAnnotation)
		if err != nil || annotation.Selection != "multiple" {
			continue
		}
		keys, err := selectedProfileKeys(configuration[fieldName], annotation.Selection)
		if err != nil {
			continue
		}
		entries := make([]interface{}, 0, len(keys))
		for _, key := range keys {
			displayName := key
			if profile, exists := profiles[key]; exists {
				displayName = profile.publicEntry(key).DisplayName
			}
			entries = append(entries, map[string]interface{}{"key": key, "display_name": displayName})
		}
		sortProfileEntries(entries)
		view[fieldName] = entries
	}
	return view
}

// sortProfileEntries orders {key, display_name} entries by name, ignoring case, so a
// template lists the selected models alphabetically whatever order they were picked in.
func sortProfileEntries(entries []interface{}) {
	sort.SliceStable(entries, func(i, j int) bool {
		left, _ := entries[i].(map[string]interface{})
		right, _ := entries[j].(map[string]interface{})
		leftName, _ := left["display_name"].(string)
		rightName, _ := right["display_name"].(string)
		if l, r := strings.ToLower(leftName), strings.ToLower(rightName); l != r {
			return l < r
		}
		leftKey, _ := left["key"].(string)
		rightKey, _ := right["key"].(string)
		return leftKey < rightKey
	})
}

func appendUniqueProfileKey(keys []string, key string) []string {
	if !containsFold(keys, key) {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func configurationFieldRequired(schema map[string]interface{}, fieldName string) bool {
	switch required := schema["required"].(type) {
	case []interface{}:
		for _, value := range required {
			if value == fieldName {
				return true
			}
		}
	case []string:
		for _, value := range required {
			if value == fieldName {
				return true
			}
		}
	}
	return false
}

func validateDependencyAnnotation(s store.Store, bp *store.Blueprint, appRef *protocol.AppRef, fieldName string, property map[string]interface{}, annotation blueprintDependencyAnnotation) error {
	if annotation.RequiredType == "" || annotation.Target.DependencyKey == "" {
		return fmt.Errorf("configuration field %q has incomplete dependency annotation", fieldName)
	}
	switch annotation.Selection {
	case "single":
		if property["type"] != "string" {
			return fmt.Errorf("configuration field %q single selection must be a string", fieldName)
		}
	case "multiple":
		if property["type"] != "array" || property["uniqueItems"] != true {
			return fmt.Errorf("configuration field %q multiple selection must be an array with uniqueItems", fieldName)
		}
	default:
		return fmt.Errorf("configuration field %q has unsupported selection %q", fieldName, annotation.Selection)
	}
	if annotation.Target.Kind == "runtime_catalog" {
		if annotation.Target.CatalogKey == "" {
			return fmt.Errorf("configuration field %q runtime catalog key is required", fieldName)
		}
		return nil
	}
	if annotation.Target.Kind != "agent_dependency" {
		return fmt.Errorf("configuration field %q has invalid agent dependency target", fieldName)
	}
	if annotation.Target.AgentID != "" && len(annotation.Target.AgentIDs) > 0 {
		return fmt.Errorf("configuration field %q names both agent_id and agent_ids; use one", fieldName)
	}
	targets := annotation.Target.Agents()
	if len(targets) == 0 {
		return fmt.Errorf("configuration field %q has invalid agent dependency target", fieldName)
	}
	seen := map[string]bool{}
	for _, agentID := range targets {
		if agentID == "" || strings.Contains(agentID, "{{") || seen[agentID] {
			return fmt.Errorf("configuration field %q has invalid agent dependency target", fieldName)
		}
		seen[agentID] = true
		if err := validateDependencyTargetAgent(s, bp, appRef, fieldName, annotation, agentID); err != nil {
			return err
		}
	}
	return nil
}

// validateDependencyTargetAgent checks that one target agent uses the need
// at agent scope, with the field's type, itself or through a plugin.
func validateDependencyTargetAgent(s store.Store, bp *store.Blueprint, appRef *protocol.AppRef, fieldName string, annotation blueprintDependencyAnnotation, agentID string) error {
	rawAgents, ok := bp.Spec["agents"].([]interface{})
	if !ok {
		return fmt.Errorf("configuration field %q cannot resolve agents from the blueprint", fieldName)
	}
	className := ""
	var targetAgent map[string]interface{}
	for _, rawAgent := range rawAgents {
		agent, _ := rawAgent.(map[string]interface{})
		if agent["id"] == agentID {
			targetAgent = agent
			className, _ = agent["class_name"].(string)
			break
		}
	}
	entry, err := catalogAgentFor(s, appRef, className)
	if err != nil {
		return fmt.Errorf("configuration field %q target agent is not registered", fieldName)
	}
	registeredKey := false
	for _, dependency := range catalogAgentToResponse(entry).AgentDependencies {
		requiredType := dependency.RequiredType
		if dependency.DependencyKey == annotation.Target.DependencyKey {
			registeredKey = true
			// A shared need is bound once for the guild, never per launch.
			if (dependency.GuildLevel != nil && *dependency.GuildLevel) || (dependency.OrgLevel != nil && *dependency.OrgLevel) {
				return fmt.Errorf("configuration field %q targets %s, which the agent uses at guild or organization scope; launch fields bind agent-scoped needs only", fieldName, dependency.DependencyKey)
			}
			if requiredType != nil && *requiredType == annotation.RequiredType {
				return nil
			}
		}
	}
	if !registeredKey && agentDeclaresNestedPluginDependency(targetAgent, annotation.Target.DependencyKey) {
		return nil
	}
	return fmt.Errorf("configuration field %q dependency type does not match registered agent metadata", fieldName)
}

func agentDeclaresNestedPluginDependency(agent map[string]interface{}, dependencyKey string) bool {
	return pluginspec.AgentDeclaresDependency(agent, dependencyKey)
}

func nestedPluginDependencyAnnotations(bp *store.Blueprint, agentID string) ([]blueprintDependencyAnnotation, error) {
	schema, _ := bp.Spec["configuration_schema"].(map[string]interface{})
	properties, _ := schema["properties"].(map[string]interface{})
	rawAgents, _ := bp.Spec["agents"].([]interface{})
	var targetAgent map[string]interface{}
	for _, rawAgent := range rawAgents {
		agent, _ := rawAgent.(map[string]interface{})
		if agent["id"] == agentID {
			targetAgent = agent
			break
		}
	}

	annotations := []blueprintDependencyAnnotation{}
	for fieldName, rawProperty := range properties {
		property, _ := rawProperty.(map[string]interface{})
		rawAnnotation, ok := property[dependencyAnnotationKey]
		if !ok {
			continue
		}
		annotation, err := decodeDependencyAnnotation(rawAnnotation)
		if err != nil {
			return nil, fmt.Errorf("configuration field %q: %w", fieldName, err)
		}
		if annotation.Target.Kind != "agent_dependency" || !containsString(annotation.Target.Agents(), agentID) {
			continue
		}
		if agentDeclaresNestedPluginDependency(targetAgent, annotation.Target.DependencyKey) {
			annotations = append(annotations, annotation)
		}
	}
	sort.Slice(annotations, func(i, j int) bool {
		return annotations[i].Target.DependencyKey < annotations[j].Target.DependencyKey
	})
	return annotations, nil
}

func decodeDependencyAnnotation(value interface{}) (blueprintDependencyAnnotation, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return blueprintDependencyAnnotation{}, err
	}
	var annotation blueprintDependencyAnnotation
	if err := json.Unmarshal(data, &annotation); err != nil {
		return blueprintDependencyAnnotation{}, err
	}
	return annotation, nil
}

func profileMatchesAnnotation(key string, profile configuredDependencyProfile, annotation blueprintDependencyAnnotation) bool {
	if profile.ProvidedType != annotation.RequiredType {
		return false
	}
	if len(annotation.Filters.Profiles) > 0 && !containsFold(annotation.Filters.Profiles, key) {
		return false
	}
	for _, capability := range annotation.Filters.Capabilities {
		if !containsFold(profile.Catalog.Capabilities, capability) {
			return false
		}
	}
	return true
}

func selectedProfileKeys(value interface{}, selection string) ([]string, error) {
	if selection == "single" {
		selected, ok := value.(string)
		if !ok || strings.TrimSpace(selected) == "" {
			return nil, fmt.Errorf("profile selection is required")
		}
		return []string{selected}, nil
	}
	values, ok := value.([]interface{})
	if !ok {
		return nil, fmt.Errorf("profile selections must be an array")
	}
	seen := map[string]bool{}
	selected := make([]string, 0, len(values))
	for _, value := range values {
		var key string
		switch typed := value.(type) {
		case string:
			key = strings.TrimSpace(typed)
		default:
			return nil, fmt.Errorf("profile selections must contain strings")
		}
		if key == "" {
			return nil, fmt.Errorf("profile selections must contain a non-empty key")
		}
		if seen[key] {
			return nil, fmt.Errorf("profile selections must contain unique keys")
		}
		seen[key] = true
		selected = append(selected, key)
	}
	return selected, nil
}

func findAgent(spec *protocol.GuildSpec, id string) *protocol.AgentSpec {
	for index := range spec.Agents {
		if spec.Agents[index].ID == id {
			if spec.Agents[index].DependencyMap == nil {
				spec.Agents[index].DependencyMap = map[string]protocol.DependencySpec{}
			}
			return &spec.Agents[index]
		}
	}
	return nil
}

func containsString(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}
