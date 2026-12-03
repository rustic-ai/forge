package lockedenv

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/rustic-ai/forge/forge-go/forgepath"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

const testLock = "# locked\nhttpx==0.28.1 \\\n    --hash=sha256:aaaa\nanyio==4.9.0 \\\n    --hash=sha256:bbbb\n"

type fakeUV struct {
	mu       sync.Mutex
	calls    [][]string
	checkErr bool
	failOn   string
}

func (f *fakeUV) run(_ context.Context, _ string, args, _ []string) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, args)
	f.mu.Unlock()
	joined := strings.Join(args, " ")
	if f.failOn != "" && strings.Contains(joined, f.failOn) {
		return nil, errors.New("boom")
	}
	switch {
	case args[0] == "venv":
		return nil, os.MkdirAll(args[len(args)-1], 0o755)
	case args[0] == "pip" && args[1] == "check" && f.checkErr:
		return []byte("anyio 4.9.0 needs sniffio"), errors.New("exit status 1")
	case args[0] == "pip" && args[1] == "freeze":
		return []byte("httpx==0.28.1\nanyio==4.9.0\n"), nil
	}
	return nil, nil
}

func (f *fakeUV) joined() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.calls))
	for i, c := range f.calls {
		out[i] = strings.Join(c, " ")
	}
	return out
}

func setup(t *testing.T, content string) (*protocol.AgentLock, *fakeUV) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("FORGE_HOME", home)
	forgepath.SetHome(home)
	t.Cleanup(func() { forgepath.SetHome("") })
	t.Setenv("FORGE_APPS_DIR", filepath.Join(home, "apps"))
	t.Setenv("FORGE_EXTRA_DEPS", "")
	t.Setenv(registry.AppTrustModeEnv, "")
	sum := sha256.Sum256([]byte(content))
	lock := &protocol.AgentLock{App: "ai.example.chat", Version: "1.0.0", File: "locks/agent.txt", SHA256: hex.EncodeToString(sum[:])}
	path, err := LockPath(lock)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	fake := &fakeUV{}
	previous := Run
	Run = fake.run
	t.Cleanup(func() { Run = previous })
	return lock, fake
}

func TestEnsureBuildsLockedEnvironment(t *testing.T) {
	lock, fake := setup(t, testLock)
	dir, err := Ensure(context.Background(), lock, []string{"example-chat"})
	if err != nil {
		t.Fatal(err)
	}
	if dir != Dir(lock) || !Ready(lock) {
		t.Fatalf("dir = %s, ready = %v", dir, Ready(lock))
	}
	calls := fake.joined()
	var sawHashes bool
	for _, call := range calls {
		if strings.Contains(call, "--require-hashes --no-deps -r") {
			sawHashes = true
		}
		if strings.Contains(call, "example-chat") {
			t.Fatalf("re-resolved although pip check passed: %s", call)
		}
	}
	if !sawHashes {
		t.Fatalf("lock not installed with hashes: %v", calls)
	}
	record, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	if record.Status != StatusLocked || len(record.Packages) != 2 || record.LockHash != lock.SHA256 {
		t.Fatalf("record = %+v", record)
	}

	// Built environments are reused.
	before := len(fake.joined())
	if _, err := Ensure(context.Background(), lock, nil); err != nil {
		t.Fatal(err)
	}
	if len(fake.joined()) != before {
		t.Fatal("a ready environment was rebuilt")
	}
}

func TestEnsureReResolvesInWarnMode(t *testing.T) {
	lock, fake := setup(t, testLock)
	fake.checkErr = true
	dir, err := Ensure(context.Background(), lock, []string{"example-chat"})
	if err != nil {
		t.Fatal(err)
	}
	record, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	if record.Status != StatusReResolved || !strings.Contains(record.Problem, "sniffio") {
		t.Fatalf("record = %+v", record)
	}
}

func TestEnsureRefusesDriftInTrustedMode(t *testing.T) {
	lock, fake := setup(t, testLock)
	fake.checkErr = true
	t.Setenv(registry.AppTrustModeEnv, registry.AppTrustTrusted)
	if _, err := Ensure(context.Background(), lock, []string{"example-chat"}); err == nil || !strings.Contains(err.Error(), "trusted") {
		t.Fatalf("err = %v", err)
	}
	if Ready(lock) {
		t.Fatal("a refused environment is ready")
	}
	if _, err := os.Stat(Dir(lock)); !os.IsNotExist(err) {
		t.Fatalf("a refused environment left its folder: %v", err)
	}
}

func TestEnsureChecksLockHash(t *testing.T) {
	lock, fake := setup(t, testLock)
	lock.SHA256 = strings.Repeat("0", 64)
	if _, err := Ensure(context.Background(), lock, nil); err == nil {
		t.Fatal("a lock with the wrong hash was used")
	}
	if len(fake.joined()) != 0 {
		t.Fatal("uv ran for a lock with the wrong hash")
	}
}

func TestEnsureCleansUpFailedInstall(t *testing.T) {
	lock, fake := setup(t, testLock)
	fake.failOn = "--require-hashes"
	if _, err := Ensure(context.Background(), lock, nil); err == nil {
		t.Fatal("expected an error")
	}
	if _, err := os.Stat(Dir(lock)); !os.IsNotExist(err) {
		t.Fatalf("a failed build left its folder: %v", err)
	}
}

func TestEnsureSharesConcurrentBuilds(t *testing.T) {
	lock, fake := setup(t, testLock)
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := Ensure(context.Background(), lock, nil); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	venvs := 0
	for _, call := range fake.joined() {
		if strings.HasPrefix(call, "venv") {
			venvs++
		}
	}
	if venvs != 1 {
		t.Fatalf("built %d times", venvs)
	}
}

func TestLockPathRejectsEscapes(t *testing.T) {
	t.Setenv("FORGE_HOME", t.TempDir())
	bad := []protocol.AgentLock{
		{App: "..", Version: "1", File: "locks/a.txt"},
		{App: "a", Version: "1/2", File: "locks/a.txt"},
		{App: "a", Version: "1", File: "locks/../x.txt"},
		{App: "a", Version: "1", File: "other/a.txt"},
		{App: "a", Version: "1", File: "locks/sub/a.txt"},
	}
	for _, lock := range bad {
		lock := lock
		if _, err := LockPath(&lock); err == nil {
			t.Errorf("accepted %+v", lock)
		}
	}
}

func TestKeyChangesWithLockAndExtras(t *testing.T) {
	t.Setenv("FORGE_EXTRA_DEPS", "")
	a := &protocol.AgentLock{SHA256: "a"}
	b := &protocol.AgentLock{SHA256: "b"}
	if Key(a) == Key(b) {
		t.Fatal("different locks share a key")
	}
	before := Key(a)
	t.Setenv("FORGE_EXTRA_DEPS", "debugpy")
	if Key(a) == before {
		t.Fatal("FORGE_EXTRA_DEPS doesn't change the key")
	}
}

func TestPinnedRequirements(t *testing.T) {
	lock, _ := setup(t, testLock)
	reqs, err := PinnedRequirements(lock)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(reqs, ",") != "httpx==0.28.1,anyio==4.9.0" {
		t.Fatalf("reqs = %v", reqs)
	}
}

func TestGuildSBOM(t *testing.T) {
	lock, _ := setup(t, testLock)
	if _, err := Ensure(context.Background(), lock, nil); err != nil {
		t.Fatal(err)
	}
	missing := &protocol.AgentLock{App: "ai.example.chat", Version: "1.0.0", File: "locks/other.txt", SHA256: "ff"}
	data, err := GuildSBOM("g1", "Chat", []protocol.AgentSpec{
		{ID: "chat", ForgeLock: lock},
		{ID: "helper", ForgeLock: lock},
		{ID: "unbuilt", ForgeLock: missing},
		{ID: "plain"},
	})
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, want := range []string{
		`"pkg:pypi/httpx@0.28.1"`, `"pkg:pypi/anyio@4.9.0"`, `"chat,helper"`,
		`"rustic:environment:chat"`, `"rustic:environment:unbuilt"`, `"not-built"`,
		`"rustic:not-locked"`, `"plain"`, `"specVersion": "1.5"`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("SBOM lacks %s:\n%s", want, text)
		}
	}
}
