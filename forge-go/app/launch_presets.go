package app

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// LaunchPreset is a named set of launch values an app offers when a chat
// starts ("Put something on trial"). Its values answer the app's own launch
// form; a preset adds no settings of its own.
type LaunchPreset struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Summary     string `json:"summary"`
	Recommended bool   `json:"recommended,omitempty"`
	// Values maps launch-form fields to the values this preset sets.
	Values map[string]any `json:"values,omitempty"`
	// Ask lists fields shown under the preset's card, in this order.
	Ask []string `json:"ask,omitempty"`
}

const (
	maxLaunchPresets        = 6
	maxLaunchPresetTitle    = 40
	maxLaunchPresetSummary  = 80
	maxLaunchQuestionLength = 80
)

var launchPresetIDPattern = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)

// validateLaunchPresets checks the rules a preset list must meet on its own,
// without the launch form: ids, lengths, how many, and one recommended.
func (b BlueprintSection) validateLaunchPresets() []string {
	var problems []string
	question := strings.TrimSpace(b.LaunchQuestion)
	if utf8.RuneCountInString(question) > maxLaunchQuestionLength {
		problems = append(problems, fmt.Sprintf("blueprint.launch_question is longer than %d characters", maxLaunchQuestionLength))
	}
	if len(b.LaunchPresets) == 0 {
		return problems
	}
	if question == "" {
		problems = append(problems, "blueprint.launch_question is required with launch_presets")
	}
	if len(b.LaunchPresets) > maxLaunchPresets {
		problems = append(problems, fmt.Sprintf("blueprint.launch_presets has %d presets; at most %d", len(b.LaunchPresets), maxLaunchPresets))
	}
	seen := map[string]bool{}
	recommended := 0
	for i, preset := range b.LaunchPresets {
		where := fmt.Sprintf("blueprint.launch_presets[%d]", i)
		if preset.ID != "" {
			where = fmt.Sprintf("blueprint.launch_presets.%s", preset.ID)
		}
		if !launchPresetIDPattern.MatchString(preset.ID) {
			problems = append(problems, fmt.Sprintf("%s: id %q must match [a-z0-9-]{1,40}", where, preset.ID))
		} else if seen[preset.ID] {
			problems = append(problems, fmt.Sprintf("%s: id is used by another preset", where))
		}
		seen[preset.ID] = true
		if strings.TrimSpace(preset.Title) == "" {
			problems = append(problems, where+": title is required")
		} else if utf8.RuneCountInString(preset.Title) > maxLaunchPresetTitle {
			problems = append(problems, fmt.Sprintf("%s: title is longer than %d characters", where, maxLaunchPresetTitle))
		}
		if strings.TrimSpace(preset.Summary) == "" {
			problems = append(problems, where+": summary is required")
		} else if utf8.RuneCountInString(preset.Summary) > maxLaunchPresetSummary {
			problems = append(problems, fmt.Sprintf("%s: summary is longer than %d characters", where, maxLaunchPresetSummary))
		}
		if preset.Recommended {
			recommended++
		}
		asked := map[string]bool{}
		for _, field := range preset.Ask {
			if asked[field] {
				problems = append(problems, fmt.Sprintf("%s: ask lists %q twice", where, field))
			}
			asked[field] = true
		}
	}
	if recommended > 1 {
		problems = append(problems, "blueprint.launch_presets: at most one preset can be recommended")
	}
	return problems
}

// FindLaunchPreset returns the preset with id, if the manifest has one.
func (m *Manifest) FindLaunchPreset(id string) (LaunchPreset, bool) {
	for _, preset := range m.Blueprint.LaunchPresets {
		if preset.ID == id {
			return preset, true
		}
	}
	return LaunchPreset{}, false
}

// trimLaunchPresetText drops the final newline that text pulled in with
// !code usually ends with, as the intro's is.
func trimLaunchPresetText(presets []LaunchPreset) {
	for i := range presets {
		for key, value := range presets[i].Values {
			if text, ok := value.(string); ok {
				presets[i].Values[key] = strings.TrimRight(text, "\r\n")
			}
		}
	}
}

// requireLaunchPresetsSupport makes a package with launch presets need a
// Forge that serves them. Older Forges refuse the manifest outright, so the
// range matters for newer ones: unlike release notes, an author's lower
// bound is raised, and an upper bound is kept. A development build adds none.
func requireLaunchPresetsSupport(manifest *Manifest, running string) {
	if len(manifest.Blueprint.LaunchPresets) == 0 {
		return
	}
	v, ok := runningVersion(running)
	if !ok {
		return
	}
	floor := fmt.Sprintf(">=%d.%d.%d", v.major, v.minor, v.patch)
	if manifest.Engines == nil {
		manifest.Engines = map[string]string{}
	}
	kept := []string{floor}
	for _, field := range strings.Fields(manifest.Engines[EngineForge]) {
		if strings.HasPrefix(field, "<") {
			kept = append(kept, field)
			continue
		}
		op := ">="
		if strings.HasPrefix(field, ">") && !strings.HasPrefix(field, ">=") {
			op = ">"
		}
		bound, err := parseSemver(strings.TrimLeft(field, "<>="))
		if err != nil {
			continue
		}
		// A lower bound above the floor stays.
		if bound.compare(v) > 0 || (op == ">" && bound.compare(v) == 0) {
			kept = append(kept, field)
		}
	}
	manifest.Engines[EngineForge] = strings.Join(kept, " ")
}
