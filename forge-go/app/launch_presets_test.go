package app

import (
	"strings"
	"testing"
)

func presetManifest(presets ...LaunchPreset) Manifest {
	return Manifest{Blueprint: BlueprintSection{LaunchQuestion: "What would you like to do?", LaunchPresets: presets}}
}

func preset(id string) LaunchPreset {
	return LaunchPreset{ID: id, Title: "Put something on trial", Summary: "Two debaters argue its harms and its good."}
}

func TestLaunchPresetRules(t *testing.T) {
	cases := map[string]struct {
		section BlueprintSection
		want    string
	}{
		"valid":                   {presetManifest(preset("put-on-trial"), preset("test-belief")).Blueprint, ""},
		"no presets, no question": {BlueprintSection{}, ""},
		"bad id":                  {presetManifest(preset("Put_On_Trial")).Blueprint, "must match"},
		"duplicate id":            {presetManifest(preset("a"), preset("a")).Blueprint, "used by another preset"},
		"question missing":        {BlueprintSection{LaunchPresets: []LaunchPreset{preset("a")}}, "launch_question is required"},
		"question too long":       {BlueprintSection{LaunchQuestion: strings.Repeat("q", 81)}, "launch_question is longer"},
		"title too long": {presetManifest(LaunchPreset{ID: "a", Title: strings.Repeat("t", 41), Summary: "s"}).Blueprint,
			"title is longer"},
		"summary too long": {presetManifest(LaunchPreset{ID: "a", Title: "t", Summary: strings.Repeat("s", 81)}).Blueprint,
			"summary is longer"},
		"summary missing": {presetManifest(LaunchPreset{ID: "a", Title: "t"}).Blueprint, "summary is required"},
		"too many": {presetManifest(preset("a"), preset("b"), preset("c"), preset("d"), preset("e"), preset("f"), preset("g")).Blueprint,
			"at most 6"},
		"two recommended": {presetManifest(LaunchPreset{ID: "a", Title: "t", Summary: "s", Recommended: true},
			LaunchPreset{ID: "b", Title: "t", Summary: "s", Recommended: true}).Blueprint, "at most one preset"},
		"asked twice": {presetManifest(LaunchPreset{ID: "a", Title: "t", Summary: "s", Ask: []string{"x", "x"}}).Blueprint,
			"twice"},
	}
	for name, tc := range cases {
		problems := strings.Join(tc.section.validateLaunchPresets(), "; ")
		if tc.want == "" && problems != "" {
			t.Errorf("%s: unexpected problems: %s", name, problems)
		}
		if tc.want != "" && !strings.Contains(problems, tc.want) {
			t.Errorf("%s: problems %q do not mention %q", name, problems, tc.want)
		}
	}
}

func TestLaunchPresetTextLosesItsFinalNewline(t *testing.T) {
	presets := []LaunchPreset{{ID: "a", Values: map[string]any{"profile": "You argue.\n", "n": float64(3)}}}
	trimLaunchPresetText(presets)
	if presets[0].Values["profile"] != "You argue." || presets[0].Values["n"] != float64(3) {
		t.Fatalf("values = %v", presets[0].Values)
	}
}

func TestLaunchPresetsNeedAForgeThatServesThem(t *testing.T) {
	cases := []struct{ author, want string }{
		{"", ">=0.11.0"},
		{">=0.5.0", ">=0.11.0"},
		{">=0.5.0 <1.0.0", ">=0.11.0 <1.0.0"},
		{">=0.12.0", ">=0.11.0 >=0.12.0"},
		{"=0.9.0", ">=0.11.0"},
	}
	for _, tc := range cases {
		manifest := presetManifest(preset("a"))
		if tc.author != "" {
			manifest.Engines = map[string]string{EngineForge: tc.author}
		}
		requireLaunchPresetsSupport(&manifest, "0.11.0")
		if got := manifest.Engines[EngineForge]; got != tc.want {
			t.Errorf("author %q: engines.forge = %q, want %q", tc.author, got, tc.want)
		}
	}
	manifest := presetManifest(preset("a"))
	requireLaunchPresetsSupport(&manifest, "dev")
	if len(manifest.Engines) != 0 {
		t.Fatalf("a development build added %v", manifest.Engines)
	}
	manifest = Manifest{}
	requireLaunchPresetsSupport(&manifest, "0.11.0")
	if len(manifest.Engines) != 0 {
		t.Fatalf("a package without presets got %v", manifest.Engines)
	}
}
