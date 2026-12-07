package api

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// testOrgID is the organization test fixtures are stored for.
const testOrgID = "org-1"

// fileSystemType is the type of the guild filesystem Forge provides.
const fileSystemType = "fsspec.implementations.dirfs.DirFileSystem"

// testRegistryEntries are the agent classes api tests launch, added to the
// repository's registry.
var testRegistryEntries = func() string {
	out := "\n"
	for _, class := range []string{
		"rustic_ai.core.test.Agent", "rustic_ai.core.test.A", "rustic_ai.core.test.B", "rustic_ai.core.test.Echo", "rustic_ai.core.test.Plain", "rustic_ai.core.test.Worker",
		"rustic_ai.core.test.LLMAgent", "rustic_ai.core.test.SERPAgent", "rustic_ai.core.test.agents.SimpleAgentWithProps", "rustic_ai.core.test.NotTheManager",
	} {
		out += "  - id: " + class + "\n    class_name: " + class + "\n    runtime: uvx\n    package: test-agents\n"
	}
	// rustic_ai.core.test.FileAgent keeps files in its guild's filesystem.
	out += "  - id: rustic_ai.core.test.FileAgent\n    class_name: rustic_ai.core.test.FileAgent\n    runtime: uvx\n    package: test-agents\n" +
		"    needs:\n      - {key: filesystem, type: " + fileSystemType + ", scopes: [guild]}\n"
	return out
}()

// TestMain points the server at the repository's agent registry, with test
// classes added (they need nothing but rustic_ai.core.test.FileAgent's filesystem), and an empty FORGE_HOME, so no installed app or override on
// the machine is read.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "forge-api-test-")
	if err != nil {
		panic(err)
	}
	base, err := os.ReadFile(filepath.Join("..", "conf", "forge-agent-registry.yaml"))
	if err != nil {
		panic(err)
	}
	path := filepath.Join(home, "forge-agent-registry.yaml")
	if err := os.WriteFile(path, append(base, []byte(testRegistryEntries)...), 0o644); err != nil {
		panic(err)
	}
	_ = os.Setenv("FORGE_AGENT_REGISTRY", path)
	_ = os.Setenv("FORGE_HOME", home)
	_ = os.Setenv(registry.OverridesEnv, filepath.Join(home, "agent-overrides.yaml"))
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}

// newFixtureStore opens an empty store for a test.
func newFixtureStore(t *testing.T) store.Store {
	t.Helper()
	db, err := store.NewGormStore(store.DriverSQLite, filepath.Join(t.TempDir(), "fixtures.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}
