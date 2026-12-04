package applayers

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.10.0", "1.9.0", 1},
		{"1.0.0", "1.0.0", 0},
		{"1.0.0-beta.2", "1.0.0-beta.10", -1},
		{"1.0.0-beta", "1.0.0", -1},
		{"2.0.0", "garbage", 1},
	}
	for _, c := range cases {
		if got := compareVersions(c.a, c.b); got != c.want {
			t.Errorf("compareVersions(%s, %s) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestInstalledNewestVersionFirst(t *testing.T) {
	root := t.TempDir()
	t.Setenv("FORGE_APPS_DIR", root)
	for _, version := range []string{"1.9.0", "1.10.0", "1.2.0"} {
		dir := filepath.Join(root, "com.example.app", version)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, MarkerFile), []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A folder without the marker is not active.
	if err := os.MkdirAll(filepath.Join(root, "com.example.app", "2.0.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	layers := Installed()
	var versions []string
	for _, layer := range layers {
		versions = append(versions, layer.Version)
	}
	if len(versions) != 3 || versions[0] != "1.10.0" || versions[1] != "1.9.0" || versions[2] != "1.2.0" {
		t.Fatalf("versions = %v", versions)
	}
}
