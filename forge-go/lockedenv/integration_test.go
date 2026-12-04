//go:build integration

package lockedenv

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rustic-ai/forge/forge-go/protocol"
)

// TestEnsureWithRealUV builds a locked environment with real uv from a lock
// file given in FORGE_TEST_LOCK (for example an unpacked package's
// locks/llm-agent.txt). It needs network access or a warm uv cache:
//
//	FORGE_TEST_LOCK=/path/to/locks/llm-agent.txt go test -tags integration ./lockedenv/ -run RealUV -v
func TestEnsureWithRealUV(t *testing.T) {
	source := os.Getenv("FORGE_TEST_LOCK")
	if source == "" {
		t.Skip("FORGE_TEST_LOCK not set")
	}
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	t.Setenv("FORGE_HOME", home)
	if cache := os.Getenv("FORGE_TEST_UV_CACHE"); cache != "" {
		t.Setenv("FORGE_UV_CACHE_DIR", cache)
	}
	install := func(content []byte) *protocol.AgentLock {
		sum := sha256.Sum256(content)
		lock := &protocol.AgentLock{App: "ai.example.chat", Version: "1.0.0", File: "locks/agent.txt", SHA256: hex.EncodeToString(sum[:])}
		path, err := LockPath(lock)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0o644); err != nil {
			t.Fatal(err)
		}
		return lock
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	lock := install(data)
	dir, err := Ensure(ctx, lock, nil)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	record, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("status %s, %d packages", record.Status, len(record.Packages))
	if out, err := exec.Command(Python(dir), "-c", "import rustic_ai.forge.agent_runner").CombinedOutput(); err != nil {
		t.Fatalf("agent runner import failed: %v\n%s", err, out)
	}

	// A wrong hash in the lock must stop the build.
	tampered := replaceFirstHash(string(data))
	badLock := install([]byte(tampered))
	if _, err := Ensure(ctx, badLock, nil); err == nil {
		t.Fatal("a lock with a wrong hash built an environment")
	} else {
		t.Logf("wrong hash refused: %v", firstLine(err.Error()))
	}
	if Ready(badLock) {
		t.Fatal("a failed build left a complete environment")
	}
}

// replaceFirstHash swaps every hash of the first locked package for zeros.
func replaceFirstHash(lock string) string {
	lines := strings.Split(lock, "\n")
	inFirst := false
	for i, line := range lines {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !strings.HasPrefix(line, " ") {
			if inFirst {
				break
			}
			inFirst = true
			continue
		}
		if idx := strings.Index(line, "--hash=sha256:"); idx >= 0 && inFirst {
			lines[i] = line[:idx] + "--hash=sha256:" + strings.Repeat("0", 64) + strings.TrimLeft(line[idx+len("--hash=sha256:")+64:], "0123456789abcdef")
		}
	}
	return strings.Join(lines, "\n")
}

func firstLine(s string) string {
	if i := strings.Index(s, "\n"); i >= 0 {
		return s[:i]
	}
	return s
}
