package guild

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rustic-ai/forge/forge-go/registry"
)

// TestMain points guild creation at the repository's agent registry and an
// empty FORGE_HOME, so no installed app or override on the machine is read.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "forge-guild-test-")
	if err != nil {
		panic(err)
	}
	path, err := filepath.Abs(filepath.Join("..", "conf", "forge-agent-registry.yaml"))
	if err != nil {
		panic(err)
	}
	_ = os.Setenv("FORGE_AGENT_REGISTRY", path)
	_ = os.Setenv("FORGE_HOME", home)
	_ = os.Setenv(registry.OverridesEnv, filepath.Join(home, "agent-overrides.yaml"))
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}
