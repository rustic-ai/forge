package app

import "testing"

func TestReleaseNotesNeedAForgeThatKnowsThem(t *testing.T) {
	manifest := Manifest{Listing: Listing{ReleaseNotes: "Better answers"}}
	if err := raiseForgeFloor(&manifest, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := manifest.Engines[EngineForge]; got != ">=0.9.0" {
		t.Fatalf("engines.forge = %q", got)
	}
	manifest = Manifest{Listing: Listing{ReleaseNotes: "x"}, Engines: map[string]string{EngineForge: ">=0.9.2"}}
	if err := raiseForgeFloor(&manifest, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := manifest.Engines[EngineForge]; got != ">=0.9.2" {
		t.Fatalf("an author's range that already needs the field was replaced: %q", got)
	}
}
