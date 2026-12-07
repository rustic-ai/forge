package dependencies

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSyncBuiltinsKeepsAStoredVersionWhoseContentChanged(t *testing.T) {
	db := newTestStore(t)
	dir := t.TempDir()
	write := func(name, version, display string) {
		t.Helper()
		data := "id: com.example.kv\nversion: " + version + "\ndisplay_name: " + display + "\nclass_name: kv.Resolver\nprovided_type: t.KV\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("kv.yaml", "1.0.0", "First")
	if _, err := SyncBuiltins(db, dir); err != nil {
		t.Fatal(err)
	}
	// Same version, other content: the stored one stays.
	write("kv.yaml", "1.0.0", "Changed")
	if _, err := SyncBuiltins(db, dir); err != nil {
		t.Fatal(err)
	}
	row, err := db.GetOrgDependencyImplementation("", "com.example.kv", "1.0.0")
	if err != nil || row.DisplayName != "First" {
		t.Fatalf("row = %+v, %v", row, err)
	}
	// A new version is added beside it.
	write("kv2.yaml", "1.1.0", "Second")
	if _, err := SyncBuiltins(db, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetOrgDependencyImplementation("", "com.example.kv", "1.1.0"); err != nil {
		t.Fatal(err)
	}
}
