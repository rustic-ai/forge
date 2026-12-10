package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/forgepath"
	"github.com/rustic-ai/forge/forge-go/lockedenv"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

// fitTestLock writes a lock for an installed app version and makes uv fail
// any install under constraints, as a resolver that clashes with the lock
// would.
func fitTestLock(t *testing.T, version string) protocol.AgentLock {
	t.Helper()
	home := t.TempDir()
	t.Setenv("FORGE_HOME", home)
	forgepath.SetHome(home)
	t.Cleanup(func() { forgepath.SetHome("") })
	t.Setenv("FORGE_APPS_DIR", filepath.Join(home, "apps"))
	t.Setenv("FORGE_UV_PYTHON", "3.13")
	content := "httpx==0.28.1 \\\n    --hash=sha256:aaaa\n"
	sum := sha256.Sum256([]byte(content))
	lock := protocol.AgentLock{App: "com.example.chat", Version: version, File: "locks/agent.txt", SHA256: hex.EncodeToString(sum[:])}
	path, err := lockedenv.LockPath(&lock)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	previous := lockedenv.Run
	lockedenv.Run = func(_ context.Context, _ string, args, _ []string) ([]byte, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "forge-constraints-ref.txt"):
			return []byte("No solution found when resolving dependencies: Because example-resolver needs httpx>=1, your requirements are unsatisfiable"), errors.New("exit status 1")
		case args[0] == "venv":
			return nil, os.MkdirAll(args[len(args)-1], 0o755)
		case args[0] == "pip" && args[1] == "freeze":
			return []byte("httpx==0.28.1\n"), nil
		}
		return nil, nil
	}
	t.Cleanup(func() { lockedenv.Run = previous })
	return lock
}

func TestFitCheckReportsResolversThatDontFitALock(t *testing.T) {
	lock := fitTestLock(t, "1.0.0")
	clashing := lock
	clashing.Resolvers = []string{"example-resolver==1.5.1"}
	jobs := []fitJob{
		{app: protocol.AppRef{ID: "com.example.chat", Version: "1.0.0"}, lock: clashing, agents: []string{"B", "A"}},
		{app: protocol.AppRef{ID: "com.example.chat", Version: "1.0.0"}, lock: lock, agents: []string{"C"}},
	}
	conflicts, timedOut := runFitJobs(context.Background(), jobs)
	require.False(t, timedOut)
	require.Len(t, conflicts, 1)
	require.Equal(t, []string{"A", "B"}, conflicts[0].AgentNames)
	require.Equal(t, []string{"example-resolver==1.5.1"}, conflicts[0].Resolvers)
	require.Contains(t, fitDetail("llm", conflicts), "com.example.chat 1.0.0")

	// A check that runs out of time says so rather than passing.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	other := lock
	other.Resolvers = []string{"something-else==1.0"}
	_, timedOut = runFitJobs(ctx, []fitJob{{app: protocol.AppRef{ID: "com.example.chat", Version: "1.0.0"}, lock: other, agents: []string{"D"}}})
	require.True(t, timedOut)
}

func TestFitCheckDoesNotHoldANetworkFailureAgainstAChange(t *testing.T) {
	lock := fitTestLock(t, "1.0.0")
	previous := lockedenv.Run
	lockedenv.Run = func(ctx context.Context, executable string, args, env []string) ([]byte, error) {
		if strings.Contains(strings.Join(args, " "), "forge-constraints-ref.txt") {
			return nil, errors.New("exit status 2: error: Failed to fetch: `https://pypi.org/simple/example-resolver/`: Could not connect, are you offline?")
		}
		return previous(ctx, executable, args, env)
	}
	t.Cleanup(func() { lockedenv.Run = previous })
	offline := lock
	offline.Resolvers = []string{"example-resolver==1.5.1"}
	conflicts, timedOut := runFitJobs(context.Background(), []fitJob{{app: protocol.AppRef{ID: "com.example.chat", Version: "1.0.0"}, lock: offline, agents: []string{"A"}}})
	require.False(t, timedOut)
	require.Empty(t, conflicts, "a build that fails to reach the index says nothing about whether the packages fit")
}
