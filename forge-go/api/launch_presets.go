package api

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// blueprintDetails is a blueprint's details with its launch presets, from
// the manifest of the app it was installed from, and its launch layout.
// With an organization, each dependency field also names the profile it
// takes when left empty (defaultProfileKey).
func blueprintDetails(s store.Store, bp *store.Blueprint, orgID string) BlueprintDetailsResponse {
	details := convertBlueprintToDetails(bp)
	install := appInstallForBlueprint(s, bp.ID)
	if manifest, ok := installManifest(install); ok {
		details.LaunchQuestion = manifest.Blueprint.LaunchQuestion
		details.LaunchPresets = manifest.Blueprint.LaunchPresets
	}
	details.LaunchLayout = blueprintLaunchLayout(bp)
	if orgID != "" {
		appID := ""
		if install != nil {
			appID = install.AppID
		}
		if catalog, err := dependencies.LoadCatalog(s, orgID); err == nil {
			details.Spec = withDefaultProfiles(details.Spec, catalog, appID)
		}
	}
	return details
}

// defaultProfileKey, in a dependency field's annotation, names the profile
// the field's need takes when the field is left empty: the app's binding,
// else the organization's default. The launch form shows it selected.
const defaultProfileKey = "default_profile"

// withDefaultProfiles returns a copy of the spec in which every dependency
// field that binds an agent's need names its default profile. The stored
// spec is not changed.
func withDefaultProfiles(spec store.JSONB, catalog *dependencies.Catalog, appID string) store.JSONB {
	schema, _ := spec["configuration_schema"].(map[string]interface{})
	properties, _ := schema["properties"].(map[string]interface{})
	if len(properties) == 0 {
		return spec
	}
	defaults := map[string]string{}
	for field, raw := range properties {
		property, _ := raw.(map[string]interface{})
		annotation, err := decodeDependencyAnnotation(property[dependencyAnnotationKey])
		if err != nil || annotation.Target.DependencyKey == "" {
			continue
		}
		need := registry.Need{
			Key:          annotation.Target.DependencyKey,
			Type:         annotation.RequiredType,
			Capabilities: annotation.Filters.Capabilities,
		}
		if profile := catalog.DefaultProfile(appID, need); profile != "" {
			defaults[field] = profile
		}
	}
	if len(defaults) == 0 {
		return spec
	}
	var copied store.JSONB
	raw, err := json.Marshal(spec)
	if err != nil || json.Unmarshal(raw, &copied) != nil {
		return spec
	}
	copiedProperties := copied["configuration_schema"].(map[string]interface{})["properties"].(map[string]interface{})
	for field, profile := range defaults {
		property := copiedProperties[field].(map[string]interface{})
		annotation := property[dependencyAnnotationKey].(map[string]interface{})
		annotation[defaultProfileKey] = profile
	}
	return copied
}

// blueprintLaunchLayout computes the layout on a copy of the spec with the
// stable agent ids a launch assigns, so dependency targets match.
func blueprintLaunchLayout(bp *store.Blueprint) []LaunchSection {
	data, err := json.Marshal(bp.Spec)
	if err != nil {
		return nil
	}
	spec := map[string]interface{}{}
	if err := json.Unmarshal(data, &spec); err != nil {
		return nil
	}
	assignStableBlueprintAgentIDs(bp, spec)
	return launchLayout(spec)
}

// resolveLaunchPreset finds the preset a launch names. Organization presets
// ("org:<id>") are not served yet.
func resolveLaunchPreset(install *store.AppInstall, id string) (*app.LaunchPreset, error) {
	if id == "" {
		return nil, nil
	}
	if strings.HasPrefix(id, "org:") {
		return nil, fmt.Errorf("launch preset %q: organization presets are not available", id)
	}
	manifest, ok := installManifest(install)
	if !ok {
		return nil, fmt.Errorf("launch preset %q: this blueprint has no presets", id)
	}
	preset, ok := manifest.FindLaunchPreset(id)
	if !ok {
		return nil, fmt.Errorf("launch preset %q is not one of this app's presets", id)
	}
	return &preset, nil
}

// differentFromProblems refuses launch values that x-rustic-field.different_from
// says must differ, once trimmed and compared without case: routes match
// agents by name, so two agents with one name would get each other's turns.
func differentFromProblems(schema, values map[string]interface{}) error {
	properties, _ := schema["properties"].(map[string]interface{})
	var problems []string
	for _, field := range sortedKeys(properties) {
		property, _ := properties[field].(map[string]interface{})
		other := fieldDisplay(property).DifferentFrom
		if other == "" {
			continue
		}
		a, aok := values[field].(string)
		b, bok := values[other].(string)
		if !aok || !bok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b)) {
			problems = append(problems, fmt.Sprintf("%s and %s must be different", field, other))
		}
	}
	if len(problems) == 0 {
		return nil
	}
	sort.Strings(problems)
	return fmt.Errorf("%s", strings.Join(problems, "; "))
}
