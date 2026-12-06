package applayers

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFilesForScopesToOneVersion(t *testing.T) {
	root := t.TempDir()
	t.Setenv("FORGE_APPS_DIR", root)
	for _, layer := range []string{"com.a/1.0.0", "com.a/2.0.0", "com.b/1.0.0"} {
		dir := filepath.Join(root, layer)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{MarkerFile, RegistryFile} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("{}"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	files := FilesFor(RegistryFile, "com.a", "1.0.0")
	if len(files) != 2 || files[0].Layer.AppID != "com.a" || files[0].Layer.Version != "1.0.0" || files[1].Layer.AppID != "com.b" {
		t.Fatalf("files = %+v", files)
	}
	if all := FilesFor(RegistryFile, "", ""); len(all) != 3 {
		t.Fatalf("unscoped files = %+v", all)
	}
}
