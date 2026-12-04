package app

import "testing"

func TestReleaseNotesNeedAForgeThatKnowsThem(t *testing.T) {
	manifest := Manifest{Listing: Listing{ReleaseNotes: "Better answers"}}
	requireReleaseNotesSupport(&manifest, "0.9.0")
	if got := manifest.Engines[EngineForge]; got != ">=0.9.0" {
		t.Fatalf("engines.forge = %q", got)
	}
	manifest = Manifest{Listing: Listing{ReleaseNotes: "x"}, Engines: map[string]string{EngineForge: ">=0.5.0"}}
	requireReleaseNotesSupport(&manifest, "0.9.0")
	if got := manifest.Engines[EngineForge]; got != ">=0.5.0" {
		t.Fatalf("an author's range was replaced: %q", got)
	}
	manifest = Manifest{Listing: Listing{ReleaseNotes: "x"}}
	requireReleaseNotesSupport(&manifest, "dev")
	if len(manifest.Engines) != 0 {
		t.Fatalf("a development build added %v", manifest.Engines)
	}
	manifest = Manifest{}
	requireReleaseNotesSupport(&manifest, "0.9.0")
	if len(manifest.Engines) != 0 {
		t.Fatalf("a package without notes got %v", manifest.Engines)
	}
}
