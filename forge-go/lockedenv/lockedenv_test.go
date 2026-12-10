package lockedenv

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rustic-ai/forge/forge-go/forgepath"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

const testLock = "# locked\nhttpx==0.28.1 \\\n    --hash=sha256:aaaa\nanyio==4.9.0 \\\n    --hash=sha256:bbbb\n"

type fakeUV struct {
	mu    sync.Mutex
	calls [][]string
	// checkErr fails the first pip check; checkAlwaysErr fails every one.
	checkErr       bool
	checkAlwaysErr bool
	checks         int
	failOn         string
	// failErr, when set, is the error of the call failOn matches.
	failErr string
	// block, when set, holds the venv step until it is closed.
	block chan struct{}
	// onFreeze runs before pip freeze answers.
	onFreeze func()
	// freeze, when set, is what pip freeze answers.
	freeze string
}

func (f *fakeUV) run(_ context.Context, _ string, args, _ []string) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, args)
	f.mu.Unlock()
	joined := strings.Join(args, " ")
	if f.failOn != "" && strings.Contains(joined, f.failOn) {
		if f.failErr != "" {
			return nil, errors.New(f.failErr)
		}
		return nil, errors.New("boom")
	}
	switch {
	case args[0] == "venv":
		if f.block != nil {
			<-f.block
		}
		return nil, os.MkdirAll(args[len(args)-1], 0o755)
	case args[0] == "pip" && args[1] == "check":
		f.mu.Lock()
		f.checks++
		failed := f.checkAlwaysErr || (f.checkErr && f.checks == 1)
		f.mu.Unlock()
		if failed {
			return []byte("anyio 4.9.0 needs sniffio"), errors.New("exit status 1")
		}
	case args[0] == "pip" && args[1] == "freeze":
		if f.onFreeze != nil {
			f.onFreeze()
		}
		if f.freeze != "" {
			return []byte(f.freeze), nil
		}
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
	t.Setenv("FORGE_UV_PYTHON", "3.13")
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
	if dir != Dir(lock, "example-chat") || !Ready(lock, "example-chat") {
		t.Fatalf("dir = %s, ready = %v", dir, Ready(lock, "example-chat"))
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
	if _, err := Ensure(context.Background(), lock, []string{"example-chat"}); err != nil {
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
	}, func(string) *Record { return nil })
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

func TestGuildSBOMUsesNodeRecordsAndAdmitsUnknown(t *testing.T) {
	lock, _ := setup(t, testLock)
	remote := &Record{Node: "node-b", Environment: Environment{
		App: lock.App, Version: lock.Version, LockHash: lock.SHA256, Status: StatusReResolved,
		Packages: []string{"remote-only==1.0"}, BuiltAt: "2026-01-01T00:00:00Z",
	}}
	agents := []protocol.AgentSpec{{ID: "far", ForgeLock: lock}, {ID: "nowhere", ForgeLock: lock}}
	data, err := GuildSBOM("g1", "Chat", agents, func(id string) *Record {
		if id == "far" {
			return remote
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, want := range []string{`"pkg:pypi/remote-only@1.0"`, `"rustic:node:far"`, `"node-b"`, `"re-resolved"`, `"not-built"`} {
		if !strings.Contains(text, want) {
			t.Errorf("SBOM lacks %s:\n%s", want, text)
		}
	}

	// Without a record store, an environment that isn't on this node is unknown.
	data, err = GuildSBOM("g1", "Chat", agents, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"unknown"`) || strings.Contains(string(data), `"not-built"`) {
		t.Errorf("SBOM without records:\n%s", data)
	}
}

func TestEnsureTrustedRefusesEnvironmentReResolvedUnderWarn(t *testing.T) {
	lock, fake := setup(t, testLock)
	fake.checkErr = true
	if _, err := Ensure(context.Background(), lock, []string{"example-chat"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv(registry.AppTrustModeEnv, registry.AppTrustTrusted)
	_, err := Ensure(context.Background(), lock, []string{"example-chat"})
	if err == nil || !strings.Contains(err.Error(), "re-resolved") || !strings.Contains(err.Error(), "trusted") {
		t.Fatalf("err = %v", err)
	}
}

func TestEnsureBuildsInTempFolderRelocatable(t *testing.T) {
	lock, fake := setup(t, testLock)
	envs := forgepath.Resolve("envs")
	stale := filepath.Join(envs, ".tmp-old-1")
	fresh := filepath.Join(envs, ".tmp-busy-2")
	for _, dir := range []string{stale, fresh} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	dir, err := Ensure(context.Background(), lock, nil)
	if err != nil {
		t.Fatal(err)
	}
	var venv string
	for _, call := range fake.joined() {
		if strings.HasPrefix(call, "venv") {
			venv = call
		}
	}
	if !strings.Contains(venv, "--relocatable") || !strings.Contains(venv, string(filepath.Separator)+".tmp-"+filepath.Base(dir)+"-") {
		t.Fatalf("venv call = %s", venv)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("a stale build folder was kept")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatal("a recent build folder was removed")
	}
	entries, _ := os.ReadDir(envs)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".tmp-"+filepath.Base(dir)) {
			t.Fatalf("the build folder was left behind: %s", entry.Name())
		}
	}
	files, _ := os.ReadDir(dir)
	for _, file := range files {
		if strings.HasPrefix(file.Name(), ".environment-") {
			t.Fatalf("a temporary marker was left behind: %s", file.Name())
		}
	}
}

func TestEnsureKeepsEnvironmentFinishedByAnotherBuild(t *testing.T) {
	lock, fake := setup(t, testLock)
	dir := Dir(lock)
	// Another process finishes the same environment while this build runs.
	fake.onFreeze = func() {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Error(err)
		}
		if err := writeMarker(dir, &Environment{App: lock.App, Version: lock.Version, LockHash: lock.SHA256, Status: StatusLocked, Packages: []string{"winner==1"}, BuiltAt: "x"}); err != nil {
			t.Error(err)
		}
	}
	got, err := Ensure(context.Background(), lock, nil)
	if err != nil || got != dir {
		t.Fatalf("dir = %s, err = %v", got, err)
	}
	record, err := Read(dir)
	if err != nil || len(record.Packages) != 1 || record.Packages[0] != "winner==1" {
		t.Fatalf("the finished environment was replaced: %+v, %v", record, err)
	}
}

func TestTruncatedMarkerIsNotReady(t *testing.T) {
	lock, fake := setup(t, testLock)
	dir := Dir(lock)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{`{"app": "ai.example.chat", "stat`, `{}`, `{"status": "locked"}`} {
		if err := os.WriteFile(filepath.Join(dir, MarkerFile), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if Ready(lock) {
			t.Fatalf("%q counts as ready", content)
		}
	}
	// Ensure replaces the unfinished folder with a complete build.
	if _, err := Ensure(context.Background(), lock, nil); err != nil {
		t.Fatal(err)
	}
	if !Ready(lock) || len(fake.joined()) == 0 {
		t.Fatal("the unfinished environment wasn't rebuilt")
	}
}

func TestEnsureCancelledWaiterDoesNotCancelBuild(t *testing.T) {
	lock, fake := setup(t, testLock)
	fake.block = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() {
		_, err := Ensure(ctx, lock, nil)
		first <- err
	}()
	second := make(chan error, 1)
	go func() {
		_, err := Ensure(context.Background(), lock, nil)
		second <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter: %v", err)
	}
	close(fake.block)
	if err := <-second; err != nil {
		t.Fatalf("the other waiter failed: %v", err)
	}
	if !Ready(lock) {
		t.Fatal("the build didn't finish")
	}
}

func TestEnsureLogsReResolve(t *testing.T) {
	lock, fake := setup(t, testLock)
	fake.checkErr = true
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	if _, err := Ensure(context.Background(), lock, []string{"example-chat"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "sniffio") {
		t.Fatalf("logs = %s", logs.String())
	}
}

func TestKeyIncludesRequirements(t *testing.T) {
	lock := &protocol.AgentLock{SHA256: "a"}
	if Key(lock, "x==1") == Key(lock, "x==2") {
		t.Fatal("requirements don't change the key")
	}
	if Key(lock, "b", "a") != Key(lock, "a", "b", "a") {
		t.Fatal("the key depends on requirement order")
	}
}

func TestPythonMismatchReResolvesOrRefuses(t *testing.T) {
	lock, fake := setup(t, testLock)
	lock.Python = "3.12"
	dir, err := Ensure(context.Background(), lock, []string{"example-chat"})
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range fake.joined() {
		if strings.Contains(call, "--require-hashes") {
			t.Fatalf("installed a lock for another Python: %s", call)
		}
	}
	record, err := Read(dir)
	if err != nil || record.Status != StatusReResolved || !strings.Contains(record.Problem, "Python 3.12") {
		t.Fatalf("record = %+v, %v", record, err)
	}

	lock2, _ := setup(t, testLock)
	lock2.Python = "3.12.4"
	t.Setenv(registry.AppTrustModeEnv, registry.AppTrustTrusted)
	if _, err := Ensure(context.Background(), lock2, []string{"example-chat"}); err == nil || !strings.Contains(err.Error(), "Python") {
		t.Fatalf("err = %v", err)
	}

	if pythonMismatch("3.13", "3.13.2") != "" || pythonMismatch("3.13", ">=3.12") != "" || pythonMismatch("", "3.13") != "" {
		t.Fatal("compatible or incomparable versions reported as a mismatch")
	}
}

func TestEnsureAndPinnedRejectInvalidLocks(t *testing.T) {
	bad := "--index-url https://evil.example/simple\nhttpx==0.28.1 \\\n    --hash=sha256:aaaa\n"
	lock, fake := setup(t, bad)
	if _, err := Ensure(context.Background(), lock, nil); err == nil || !strings.Contains(err.Error(), "options") {
		t.Fatalf("err = %v", err)
	}
	if len(fake.joined()) != 0 {
		t.Fatal("uv ran for an invalid lock")
	}
	if _, err := PinnedRequirements(lock); err == nil {
		t.Fatal("PinnedRequirements accepted an invalid lock")
	}
}

func TestPinnedRequirementsChecksHash(t *testing.T) {
	lock, _ := setup(t, testLock)
	lock.SHA256 = strings.Repeat("0", 64)
	if _, err := PinnedRequirements(lock); err == nil || !strings.Contains(err.Error(), "hash") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseLock(t *testing.T) {
	good := "# header\nhttpx==0.28.1 \\\n    --hash=sha256:12 \\\n    --hash=sha256:13\n    # via app\n" +
		"pydantic[email]==2.1.0 ; python_version >= \"3.9\" \\\n    --hash=sha256:14\nanyio==4.9.0 --hash=sha256:15\n"
	requirements, err := ParseLock([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	if len(requirements) != 3 || requirements[1].Name != "pydantic" || requirements[1].Version != "2.1.0" {
		t.Fatalf("requirements = %+v", requirements)
	}
	bad := map[string]string{
		"index url":       "--index-url https://x/simple\n",
		"extra index":     "--extra-index-url https://x/simple\n",
		"find links":      "-f https://x/\n",
		"find links long": "--find-links=/tmp\n",
		"trusted host":    "--trusted-host x\n",
		"include":         "-r other.txt\n",
		"constraint":      "-c c.txt\n",
		"editable":        "-e ./local\n",
		"no binary":       "--no-binary :all:\n",
		"no hashes":       "httpx==0.28.1\n",
		"unpinned":        "httpx>=0.28 \\\n    --hash=sha256:1\n",
		"wildcard":        "httpx==0.28.* \\\n    --hash=sha256:1\n",
		"url":             "httpx @ https://x/httpx.whl \\\n    --hash=sha256:1\n",
		"vcs":             "httpx @ git+https://x/httpx \\\n    --hash=sha256:1\n",
		"path":            "./httpx \\\n    --hash=sha256:1\n",
		"option on entry": "httpx==0.28.1 --index-url https://x \\\n    --hash=sha256:1\n",
		"option on hash":  "httpx==0.28.1 \\\n    --hash=sha256:1 --extra-index-url https://x\n",
		"stray continue":  "    --hash=sha256:1\n",
		"arbitrary equal": "httpx===0.28.1 \\\n    --hash=sha256:1\n",
	}
	for name, content := range bad {
		if _, err := ParseLock([]byte(content)); err == nil {
			t.Errorf("%s: accepted %q", name, content)
		}
	}
}

func TestEnsureInstallsResolversConstrainedByTheLock(t *testing.T) {
	lock, fake := setup(t, testLock)
	lock.Resolvers = []string{"example-resolver==1.5.1"}
	fake.freeze = "httpx==0.28.1\nanyio==4.9.0\nrusticai-core==1.5.0\n-e file:///src/local\n"
	dir, err := Ensure(context.Background(), lock, nil)
	if err != nil {
		t.Fatal(err)
	}
	constraints, err := os.ReadFile(filepath.Join(dir, installedConstraints))
	if err != nil {
		t.Fatal(err)
	}
	// The platform's installed packages are pinned as well as the lock's.
	if got := string(constraints); got != "anyio==4.9.0\nhttpx==0.28.1\nrusticai-core==1.5.0\n" {
		t.Fatalf("constraints = %q", got)
	}
	var constrained string
	for _, call := range fake.joined() {
		if strings.Contains(call, "example-resolver==1.5.1") {
			constrained = call
		}
	}
	if !strings.Contains(constrained, " -r ") || !strings.Contains(constrained, constraintsReference) {
		t.Fatalf("resolver not installed under the lock's constraints: %q", constrained)
	}

	// A resolver whose requirements clash with the lock fails the build and
	// says which packages don't fit.
	other, fake := setup(t, testLock)
	other.Resolvers = []string{"example-resolver==1.5.1"}
	fake.failOn = constraintsReference
	fake.failErr = "exit status 1: × No solution found when resolving dependencies: Because example-resolver==1.5.1 depends on httpx>=1 and you require httpx==0.28.1, we can conclude that your requirements are unsatisfiable."
	_, err = Ensure(context.Background(), other, nil)
	if err == nil || !strings.Contains(err.Error(), "don't fit the locked packages of ai.example.chat 1.0.0 or the platform") || !errors.Is(err, ErrResolversDontFit) {
		t.Fatalf("err = %v", err)
	}
	if _, statErr := os.Stat(Dir(other)); !os.IsNotExist(statErr) {
		t.Fatalf("a failed build left its folder: %v", statErr)
	}
}

func TestResolverInstallFailingOnTheNetworkIsNotAConflict(t *testing.T) {
	lock, fake := setup(t, testLock)
	lock.Resolvers = []string{"example-resolver==1.5.1"}
	fake.failOn = constraintsReference
	fake.failErr = "exit status 2: error: Failed to fetch: `https://pypi.org/simple/example-resolver/`: Could not connect, are you offline? (dns error: failed to lookup address information)"
	_, err := Ensure(context.Background(), lock, nil)
	if err == nil || errors.Is(err, ErrResolversDontFit) || !strings.Contains(err.Error(), "Could not connect") {
		t.Fatalf("a network failure must come back as it is, not as a conflict: %v", err)
	}
}

func TestPlatformConstraintsBuildOnceForConcurrentCallers(t *testing.T) {
	_, fake := setup(t, testLock)
	fake.block = make(chan struct{})
	// A caller that stops waiting doesn't stop the build for the others.
	ctx, cancel := context.WithCancel(context.Background())
	waiting := make(chan error, 1)
	go func() {
		_, err := PlatformConstraints(ctx)
		waiting <- err
	}()
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			_, err := PlatformConstraints(context.Background())
			results <- err
		}()
	}
	cancel()
	if err := <-waiting; !errors.Is(err, context.Canceled) {
		t.Fatalf("the canceled caller got %v", err)
	}
	close(fake.block)
	for i := 0; i < 2; i++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	venvs := 0
	for _, call := range fake.joined() {
		if strings.HasPrefix(call, "venv ") {
			venvs++
		}
	}
	if venvs != 1 {
		t.Fatalf("the platform environment was built %d times", venvs)
	}
}

func TestKeyChangesWithResolvers(t *testing.T) {
	lock, _ := setup(t, testLock)
	plain := Key(lock)
	withResolver := *lock
	withResolver.Resolvers = []string{"example-resolver==1.5.1"}
	reordered := withResolver
	reordered.Resolvers = []string{" example-resolver==1.5.1", "example-resolver==1.5.1"}
	if Key(&withResolver) == plain {
		t.Fatal("an environment with resolver packages shares the key of one without")
	}
	if Key(&reordered) != Key(&withResolver) {
		t.Fatal("the same resolver set gives different keys")
	}
}

func TestPythonMismatchKeepsTheLockPinsWithResolvers(t *testing.T) {
	// The lock isn't installed for another Python, so the resolvers are
	// re-resolved with the agent's requirements; the result must still hold
	// the lock's pins for the packages it shares with the lock.
	lock, fake := setup(t, testLock)
	lock.Python = "3.12"
	lock.Resolvers = []string{"example-resolver==1.5.1"}
	fake.freeze = "httpx==0.28.1\nanyio==4.9.0\nexample-resolver==1.5.1\n"
	dir, err := Ensure(context.Background(), lock, []string{"example-chat"})
	if err != nil {
		t.Fatal(err)
	}
	if record, err := Read(dir); err != nil || record.Status != StatusReResolved {
		t.Fatalf("record = %+v, %v", record, err)
	}

	moved, fake := setup(t, testLock)
	moved.Python = "3.12"
	moved.Resolvers = []string{"example-resolver==1.5.1"}
	fake.freeze = "httpx==0.27.0\nanyio==4.9.0\nexample-resolver==1.5.1\n"
	_, err = Ensure(context.Background(), moved, []string{"example-chat"})
	if !errors.Is(err, ErrResolversDontFit) || !strings.Contains(err.Error(), "httpx 0.28.1 -> 0.27.0") {
		t.Fatalf("err = %v", err)
	}

	// Without resolvers a re-resolve may move the lock's pins, as before.
	plain, fake := setup(t, testLock)
	plain.Python = "3.12"
	fake.freeze = "httpx==0.27.0\nanyio==4.9.0\n"
	if _, err := Ensure(context.Background(), plain, []string{"example-chat"}); err != nil {
		t.Fatal(err)
	}
}

func TestPlatformConstraintsPinThePlatformEnvironment(t *testing.T) {
	_, fake := setup(t, testLock)
	fake.freeze = "rusticai-core==1.5.0\npydantic==2.11.0\nrusticai-forge @ file:///src/forge\n"
	path, err := PlatformConstraints(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// It names the constraints file beside it, for uvx --with-requirements.
	reference, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(reference); got != "-c "+installedConstraints+"\n" {
		t.Fatalf("reference = %q", got)
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(path), installedConstraints))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(data); got != "pydantic==2.11.0\nrusticai-core==1.5.0\n" {
		t.Fatalf("constraints = %q", got)
	}
	if filepath.Dir(path) != PlatformDir() {
		t.Fatalf("path = %s, want it in %s", path, PlatformDir())
	}
	var installed bool
	for _, call := range fake.joined() {
		if strings.HasPrefix(call, "pip install") && strings.Contains(call, "rusticai-core") {
			installed = true
		}
	}
	if !installed {
		t.Fatalf("platform packages not installed: %v", fake.joined())
	}

	// The environment is built once.
	before := len(fake.joined())
	if again, err := PlatformConstraints(context.Background()); err != nil || again != path {
		t.Fatalf("again = %s, %v", again, err)
	}
	if len(fake.joined()) != before {
		t.Fatal("the platform environment was built again")
	}
}

func TestEnsureRefusesAReResolveThatBreaksThePlatform(t *testing.T) {
	lock, fake := setup(t, testLock)
	fake.checkAlwaysErr = true
	if _, err := Ensure(context.Background(), lock, []string{"example-chat"}); err == nil || !strings.Contains(err.Error(), "inconsistent") {
		t.Fatalf("err = %v", err)
	}
	if Ready(lock) {
		t.Fatal("an inconsistent environment is ready")
	}
}

func TestEnsureOverriddenPinsWhatThePlatformNeeds(t *testing.T) {
	lock, fake := setup(t, testLock)
	fake.freeze = "rusticai-core==1.0.0\npydantic==2.10.0\n"
	if _, err := EnsureOverridden(context.Background(), lock, []string{"example-chat==2"}); err != nil {
		t.Fatal(err)
	}
	constraints, err := os.ReadFile(filepath.Join(OverriddenDir(lock, "example-chat==2"), installedConstraints))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(constraints), "pydantic==2.10.0") {
		t.Fatalf("the platform's own dependencies aren't pinned:\n%s", constraints)
	}

	other, fake := setup(t, testLock)
	fake.checkAlwaysErr = true
	if _, err := EnsureOverridden(context.Background(), other, []string{"example-chat==2"}); err == nil || !strings.Contains(err.Error(), "inconsistent") {
		t.Fatalf("an override that breaks the platform was built: %v", err)
	}
}

// uv splits a -c or --constraints value on whitespace, so a FORGE_HOME with
// a space (macOS's "Application Support") must reach it through the
// reference file. Run against the real uv when it is installed: the
// conflicting pin is refused only if uv read the constraints.
func TestReferenceConstraintsSurvivesAPathWithASpace(t *testing.T) {
	uv, err := exec.LookPath("uv")
	if err != nil {
		t.Skip("uv not installed")
	}
	dir := filepath.Join(t.TempDir(), "Application Support", "envs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	constraints := filepath.Join(dir, installedConstraints)
	if err := os.WriteFile(constraints, []byte("idna==3.7\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reference, err := referenceConstraints(constraints)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := referenceConstraints(constraints); err != nil || again != reference {
		t.Fatalf("again = %s, %v", again, err)
	}
	requirements := filepath.Join(dir, "requirements.in")
	if err := os.WriteFile(requirements, []byte("idna==3.8\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	compile := func(args ...string) string {
		cmd := exec.Command(uv, append([]string{"pip", "compile", "--offline", "--no-header", "--quiet"}, args...)...)
		cmd.Env = append(os.Environ(), "UV_CACHE_DIR="+filepath.Join(t.TempDir(), "cache"))
		out, _ := cmd.CombinedOutput()
		return string(out)
	}
	if out := compile(reference, requirements); !strings.Contains(out, "unsatisfiable") {
		t.Fatalf("uv did not apply the constraints named by %s: %s", reference, out)
	}
}
