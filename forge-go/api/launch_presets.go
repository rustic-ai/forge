package api

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/guild/store"
)

// blueprintDetails is a blueprint's details with its launch presets, from
// the manifest of the app it was installed from, and its launch layout.
func blueprintDetails(s store.Store, bp *store.Blueprint) BlueprintDetailsResponse {
	details := convertBlueprintToDetails(bp)
	if manifest, ok := installManifest(appInstallForBlueprint(s, bp.ID)); ok {
		details.LaunchQuestion = manifest.Blueprint.LaunchQuestion
		details.LaunchPresets = manifest.Blueprint.LaunchPresets
	}
	details.LaunchLayout = blueprintLaunchLayout(bp)
	return details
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
