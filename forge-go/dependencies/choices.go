package dependencies

import (
	"sort"
	"strings"

	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/version"
)

// Kinds of choice for a need.
const (
	// ChoiceProfile is one of the organization's profiles.
	ChoiceProfile = "profile"
	// ChoicePreset is an implementation's preset not yet set up as a
	// profile.
	ChoicePreset = "preset"
	// ChoiceImplementation is an implementation without presets, set up as
	// a new profile.
	ChoiceImplementation = "implementation"
)

// Choice is something a need can be bound to.
type Choice struct {
	Kind             string `json:"kind"`
	ProfileID        string `json:"profile_id,omitempty"`
	ImplementationID string `json:"implementation_id"`
	// Version is the implementation version a preset or implementation is
	// set up at: the newest stored.
	Version string `json:"version,omitempty"`
	// Preset is the preset's profile id, for a preset.
	Preset      string `json:"preset,omitempty"`
	DisplayName string `json:"display_name"`
	// Preferred is set on the app's preferred implementation.
	Preferred bool `json:"preferred,omitempty"`
	// Ready is set on a profile whose credentials are all configured.
	Ready bool `json:"ready,omitempty"`
}

// Choices lists what a need can be bound to, in the order a person is offered
// them (dependency-defaults.md, "One answer from Forge"): the app's preferred
// implementation first, then the organization's profiles that are ready, then
// those missing credentials, then presets and implementations not set up yet,
// each group by name. Only choices of the need's type with every capability it
// asks for are listed, and only the newest stored version of an
// implementation. ready says whether a profile's credentials are configured.
func (c *Catalog) Choices(need registry.Need, preferred string, ready func(*Profile) bool) []Choice {
	fits := func(providedType string, capabilities []string) bool {
		return (need.Type == "" || providedType == need.Type) && registry.HasCapabilities(capabilities, need.Capabilities)
	}
	var choices []Choice
	taken := map[string]bool{}
	for id, profile := range c.Profiles {
		taken[id] = true
		if !fits(profile.ProvidedType, profile.Capabilities) {
			continue
		}
		choices = append(choices, Choice{
			Kind: ChoiceProfile, ProfileID: id, ImplementationID: profile.ImplementationID,
			DisplayName: profile.DisplayName, Ready: ready == nil || ready(profile),
		})
	}
	for id := range c.Problems {
		taken[id] = true
	}
	newest := map[string]*Implementation{}
	for _, impl := range c.Implementations {
		if have := newest[impl.ID]; have == nil || version.CompareVersions(impl.Version, have.Version) > 0 {
			newest[impl.ID] = impl
		}
	}
	for _, impl := range newest {
		if len(impl.Presets) == 0 {
			if fits(impl.ProvidedType, impl.Capabilities) {
				choices = append(choices, Choice{Kind: ChoiceImplementation, ImplementationID: impl.ID, Version: impl.Version, DisplayName: impl.DisplayName})
			}
			continue
		}
		for i := range impl.Presets {
			preset := &impl.Presets[i]
			id := preset.ProfileID(impl.ID)
			capabilities := append(append([]string{}, impl.Capabilities...), preset.Capabilities...)
			if taken[id] || !fits(impl.ProvidedType, capabilities) {
				continue
			}
			choices = append(choices, Choice{Kind: ChoicePreset, ImplementationID: impl.ID, Version: impl.Version, Preset: id, DisplayName: preset.DisplayName})
		}
	}
	for i := range choices {
		choices[i].Preferred = preferred != "" && choices[i].ImplementationID == preferred
	}
	group := func(choice Choice) int {
		switch {
		case choice.Kind == ChoiceProfile && choice.Ready:
			return 0
		case choice.Kind == ChoiceProfile:
			return 1
		}
		return 2
	}
	sort.SliceStable(choices, func(i, j int) bool {
		a, b := choices[i], choices[j]
		if a.Preferred != b.Preferred {
			return a.Preferred
		}
		if group(a) != group(b) {
			return group(a) < group(b)
		}
		if name := strings.Compare(strings.ToLower(a.DisplayName), strings.ToLower(b.DisplayName)); name != 0 {
			return name < 0
		}
		return a.ProfileID+a.ImplementationID+a.Preset < b.ProfileID+b.ImplementationID+b.Preset
	})
	return choices
}
