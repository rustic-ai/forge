package app

import (
	"strings"
	"testing"
)

func TestManifestValidatesRequiresApps(t *testing.T) {
	base := func(apps ...AppRequirement) Manifest {
		return Manifest{Schema: SchemaVersion, ID: "com.example.council", Version: "1.0.0", Listing: Listing{Name: "Council"},
			Requires: Requires{Apps: apps}}
	}
	ok := base(AppRequirement{ID: "com.example.scholar", Version: ">=2.1.0 <3.0.0", Required: true})
	if err := ok.Validate(); err != nil {
		t.Fatalf("a valid requires.apps was refused: %v", err)
	}
	cases := map[string]Manifest{
		"must be an app id":             base(AppRequirement{ID: "Scholar", Version: ">=1.0.0"}),
		"can't require itself":          base(AppRequirement{ID: "com.example.council", Version: ">=1.0.0"}),
		"lists com.example.s twice":     base(AppRequirement{ID: "com.example.s", Version: ">=1.0.0"}, AppRequirement{ID: "com.example.s", Version: ">=1.0.0"}),
		"needs a version range":         base(AppRequirement{ID: "com.example.s"}),
		"requires.apps: com.example.s:": base(AppRequirement{ID: "com.example.s", Version: "^2"}),
	}
	for want, manifest := range cases {
		err := manifest.Validate()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
	if got := ok.Requires.RequiredApps(); len(got) != 1 || got[0].ID != "com.example.scholar" {
		t.Fatalf("RequiredApps: %v", got)
	}
}
