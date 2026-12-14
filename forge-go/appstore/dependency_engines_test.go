package appstore

import (
	"strings"
	"testing"
)

func TestDependencyVersionEngines(t *testing.T) {
	plain := CatalogDependencyVersion{Version: "1.0.0"}
	if !plain.ForgeAccepts("0.11.0") {
		t.Fatal("a version without engines is refused")
	}
	future := CatalogDependencyVersion{Version: "2.0.0", Engines: map[string]string{"forge": ">=99.0.0"}}
	if future.ForgeAccepts("0.11.0") {
		t.Fatal("a version needing Forge 99 is accepted")
	}
	bad := CatalogDependencyVersion{Version: "2.0.0", URL: "x.rdep", SHA256: strings.Repeat("a", 64), Size: 1, ProvidedType: "t", Engines: map[string]string{"forge": "soon"}}
	if problem := checkDependencyVersion(bad); problem == "" {
		t.Fatal("an unreadable engines range was kept")
	}
}
