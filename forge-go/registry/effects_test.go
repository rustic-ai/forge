package registry

import (
	"strings"
	"testing"
)

func TestValidateEffectsRefusesUnknownKindsAndDuplicates(t *testing.T) {
	ok := []Effect{
		{ID: EffectOpensWindow, Where: EffectWhereDesktop, When: map[string]interface{}{"headless": false}, Summary: "Opens a window."},
		{ID: EffectBrowserProfile, Where: EffectWhereDesktop, Summary: "Keeps cookies here."},
		{ID: EffectBrowserProfile, Where: EffectWhereHosted, Summary: "Keeps cookies on the server."},
	}
	if problems := ValidateEffects(ok); len(problems) != 0 {
		t.Fatalf("valid effects refused: %v", problems)
	}
	cases := map[string][]Effect{
		"not an effect kind":     {{ID: "reads-files", Summary: "x"}},
		"summary is required":    {{ID: EffectOpensWindow}},
		"must be desktop":        {{ID: EffectOpensWindow, Summary: "x", Where: "mobile"}},
		"more than once":         {{ID: EffectOpensWindow, Summary: "x"}, {ID: EffectOpensWindow, Summary: "y"}},
		"string, number":         {{ID: EffectOpensWindow, Summary: "x", When: map[string]interface{}{"a": []interface{}{1}}}},
		"effects[0].id is requi": {{Summary: "x"}},
	}
	for want, effects := range cases {
		problems := strings.Join(ValidateEffects(effects), "; ")
		if !strings.Contains(problems, want) {
			t.Errorf("%+v: problems %q don't say %q", effects, problems, want)
		}
	}
}

func TestEffectMatchesWithTypedDefaults(t *testing.T) {
	window := Effect{ID: EffectOpensWindow, Summary: "x", When: map[string]interface{}{"headless": false}}
	noDefault := func(string) (interface{}, bool) { return nil, false }
	headlessDefault := func(value interface{}) func(string) (interface{}, bool) {
		return func(name string) (interface{}, bool) { return value, name == "headless" }
	}
	if !window.Matches(map[string]interface{}{"headless": false}, noDefault) {
		t.Fatal("headless false didn't switch the window on")
	}
	if window.Matches(map[string]interface{}{"headless": true}, noDefault) {
		t.Fatal("headless true switched the window on")
	}
	// Unset, the schema's typed default decides.
	if !window.Matches(nil, headlessDefault(false)) || window.Matches(nil, headlessDefault(true)) {
		t.Fatal("the typed default wasn't used")
	}
	// A string is never the boolean.
	if window.Matches(map[string]interface{}{"headless": "false"}, noDefault) {
		t.Fatal(`"false" matched false`)
	}
	// Unset without a default doesn't match.
	if window.Matches(nil, noDefault) {
		t.Fatal("an unset property without a default matched")
	}
	always := Effect{ID: EffectBrowserProfile, Summary: "x"}
	if !always.Matches(nil, noDefault) {
		t.Fatal("an effect without when didn't apply")
	}
	if n := (Effect{ID: EffectOpensWindow, Summary: "x", When: map[string]interface{}{"n": 1}}); !n.Matches(map[string]interface{}{"n": 1.0}, noDefault) {
		t.Fatal("1 and 1.0 differ")
	}
}

func TestDeclarationHashCoversIDWhereAndSummary(t *testing.T) {
	base := Effect{ID: EffectBrowserProfile, Where: EffectWhereDesktop, Summary: "Keeps cookies."}
	same := base
	same.When = map[string]interface{}{"x": 1}
	if base.DeclarationSHA256() != same.DeclarationSHA256() {
		t.Fatal("when changed the declaration")
	}
	for _, other := range []Effect{
		{ID: EffectBrowserProfile, Where: EffectWhereHosted, Summary: "Keeps cookies."},
		{ID: EffectBrowserProfile, Where: EffectWhereDesktop, Summary: "Keeps cookies forever."},
		{ID: EffectOpensWindow, Where: EffectWhereDesktop, Summary: "Keeps cookies."},
	} {
		if other.DeclarationSHA256() == base.DeclarationSHA256() {
			t.Fatalf("%+v hashes as %+v", other, base)
		}
	}
	if len(base.DeclarationSHA256()) != 64 {
		t.Fatal("not a SHA-256")
	}
}

func TestHostFileClassEffects(t *testing.T) {
	data := []byte(`class_effects:
  example.Reader:
    - id: browser-profile
      summary: Keeps cookies.
entries:
  - id: Echo
    class_name: rustic_ai.core.agents.testutils.echo_agent.EchoAgent
    runtime: uvx
    package: rusticai-core
`)
	entries, classEffects, err := ParseHostFile(data, "host.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || len(classEffects["example.Reader"]) != 1 {
		t.Fatalf("entries %+v class effects %+v", entries, classEffects)
	}
	bad := []byte("class_effects:\n  example.Reader:\n    - id: reads-files\n      summary: x\nentries: []\n")
	if _, _, err := ParseHostFile(bad, "host.yaml"); err == nil || !strings.Contains(err.Error(), "reads-files") {
		t.Fatalf("an unknown kind in class_effects was accepted: %v", err)
	}
	// An app package's registry has no class_effects: it is refused there.
	if _, err := ParseEntries(data, "registry.yaml"); err == nil {
		t.Fatal("an app registry carrying class_effects was accepted")
	}
}

func TestAgentEffectSourceIDs(t *testing.T) {
	if got := AgentEffectSourceID("ai.rustic.scholar", "x.Reader"); got != "ai.rustic.scholar:x.Reader" {
		t.Fatal(got)
	}
	if got := AgentEffectSourceID("", "x.Reader"); got != "platform:x.Reader" {
		t.Fatal(got)
	}
}
