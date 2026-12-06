package control

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rustic-ai/forge/forge-go/registry"
)

// TestMain points the handlers at an empty FORGE_HOME, so no installed app
// or agent override on the machine is read.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "forge-control-test-")
	if err != nil {
		panic(err)
	}
	_ = os.Setenv("FORGE_HOME", home)
	_ = os.Setenv("FORGE_APPS_DIR", filepath.Join(home, "apps"))
	_ = os.Setenv(registry.OverridesEnv, filepath.Join(home, "agent-overrides.yaml"))
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}
