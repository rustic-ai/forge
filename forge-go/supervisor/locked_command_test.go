package supervisor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/forgepath"
	"github.com/rustic-ai/forge/forge-go/lockedenv"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

func installTestLock(t *testing.T, content string) *protocol.AgentLock {
	t.Helper()
	home := t.TempDir()
	t.Setenv("FORGE_HOME", home)
	t.Setenv("FORGE_APPS_DIR", filepath.Join(home, "apps"))
	forgepath.SetHome(home)
	t.Cleanup(func() { forgepath.SetHome("") })
	sum := sha256.Sum256([]byte(content))
	lock := &protocol.AgentLock{App: "ai.example.chat", Version: "1.0.0", File: "locks/agent.txt", SHA256: hex.EncodeToString(sum[:])}
	path, err := lockedenv.LockPath(lock)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return lock
}

func TestResolveContainerCommandPinsAndChecksLock(t *testing.T) {
	lock := installTestLock(t, "httpx==0.28.1 \\\n    --hash=sha256:aaaa\n")
	entry := &registry.AgentRegistryEntry{Runtime: registry.RuntimeUVX, Package: "example-chat"}
	spec := &protocol.AgentSpec{ID: "a1", ForgeLock: lock}

	cmd, err := resolveContainerCommand(entry, spec)
	require.NoError(t, err)
	require.Contains(t, strings.Join(cmd, " "), "httpx==0.28.1")

	// A lock that doesn't match the manifest hash stops the launch instead
	// of running unpinned.
	tampered := *lock
	tampered.SHA256 = strings.Repeat("0", 64)
	_, err = resolveContainerCommand(entry, &protocol.AgentSpec{ID: "a1", ForgeLock: &tampered})
	require.ErrorContains(t, err, "hash")
}

func TestResolveContainerCommandRejectsInvalidLock(t *testing.T) {
	lock := installTestLock(t, "--extra-index-url https://evil.example/simple\nhttpx==0.28.1 \\\n    --hash=sha256:aaaa\n")
	entry := &registry.AgentRegistryEntry{Runtime: registry.RuntimeUVX, Package: "example-chat"}
	_, err := resolveContainerCommand(entry, &protocol.AgentSpec{ID: "a1", ForgeLock: lock})
	require.Error(t, err)
}

func TestRunsInContainer(t *testing.T) {
	uvx := &registry.AgentRegistryEntry{Runtime: registry.RuntimeUVX}
	docker := &registry.AgentRegistryEntry{Runtime: registry.RuntimeDocker}
	process, container := &stubSupervisor{}, &stubSupervisor{}

	require.True(t, RunsInContainer(&DockerSupervisor{}, uvx))
	require.False(t, RunsInContainer(NewProcessSupervisor(nil, WithWorkDirBase(t.TempDir())), uvx))

	nodeDocker := NewDispatchingSupervisor("docker", "", process, container, nil)
	require.True(t, RunsInContainer(nodeDocker, uvx))

	byRuntime := NewDispatchingSupervisor("", "", process, container, nil)
	require.False(t, RunsInContainer(byRuntime, uvx))
	require.True(t, RunsInContainer(byRuntime, docker))
}

func TestRedisEnvironmentRecords(t *testing.T) {
	mr, err := miniredis.Run()
	require.NoError(t, err)
	defer mr.Close()
	store := NewRedisAgentStatusStore(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	ctx := context.Background()

	got, err := store.GetEnvironment(ctx, "g1", "a1")
	require.NoError(t, err)
	require.Nil(t, got)

	record := &lockedenv.Record{Node: "node-a", Environment: lockedenv.Environment{Status: lockedenv.StatusLocked, LockHash: "abc", Packages: []string{"httpx==0.28.1"}}}
	require.NoError(t, store.WriteEnvironment(ctx, "g1", "a1", record))
	got, err = store.GetEnvironment(ctx, "g1", "a1")
	require.NoError(t, err)
	require.Equal(t, record, got)
	require.Greater(t, mr.TTL("forge:agent:environment:g1:a1"), EnvironmentRecordTTL/2)
}

func TestNATSEnvironmentRecords(t *testing.T) {
	store, err := NewNATSAgentStatusStore(startNATSForSupervisor(t))
	require.NoError(t, err)
	ctx := context.Background()

	got, err := store.GetEnvironment(ctx, "g1", "a#1")
	require.NoError(t, err)
	require.Nil(t, got)

	record := &lockedenv.Record{Node: "node-b", Environment: lockedenv.Environment{Status: lockedenv.StatusReResolved, LockHash: "abc"}}
	require.NoError(t, store.WriteEnvironment(ctx, "g1", "a#1", record))
	got, err = store.GetEnvironment(ctx, "g1", "a#1")
	require.NoError(t, err)
	require.Equal(t, record, got)
}

func TestResolveAgentCommandConstrainsUnlockedExtraPackages(t *testing.T) {
	previous := platformConstraints
	t.Cleanup(func() { platformConstraints = previous })
	calls := 0
	platformConstraints = func(context.Context) (string, error) {
		calls++
		return "/forge/envs/platform-x/forge-constraints-ref.txt", nil
	}
	entry := &registry.AgentRegistryEntry{Runtime: registry.RuntimeUVX, Package: "example-chat"}

	// An unlocked agent's resolver packages come through its extra packages;
	// they resolve under the platform's installed versions.
	cmd, err := resolveAgentCommand(context.Background(), entry, &protocol.AgentSpec{ID: "a1", ForgeExtraDeps: []string{"example-resolver==1.5.1"}})
	require.NoError(t, err)
	require.Equal(t, []string{"--with-requirements", "/forge/envs/platform-x/forge-constraints-ref.txt"}, cmd[1:3])
	require.Contains(t, strings.Join(cmd, " "), "--with example-resolver==1.5.1")

	// Without extra packages nothing changes.
	cmd, err = resolveAgentCommand(context.Background(), entry, &protocol.AgentSpec{ID: "a2"})
	require.NoError(t, err)
	require.NotContains(t, cmd, "--with-requirements")
	require.Equal(t, 1, calls)
}
