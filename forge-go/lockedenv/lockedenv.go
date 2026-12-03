// Package lockedenv builds Python environments for agents whose app package
// locks their packages.
//
// An app package carries one requirements file per agent environment, every
// line pinned with hashes, without the packages the host provides
// (rusticai-forge, rusticai-core and their dependencies). An environment is
// built once under FORGE_HOME/envs/<key>:
//
//  1. uv venv with the managed Python;
//  2. uv pip install of the platform packages, resolved as today;
//  3. uv pip install --require-hashes --no-deps of the app's lock, so every
//     app package is exactly the one that was packed;
//  4. uv pip check. If the platform has moved on and no longer fits the lock,
//     the agent's own requirements are re-resolved on top ("re-resolved"),
//     unless the app trust mode is "trusted", which refuses instead.
//
// environment.json records what was installed; its presence marks the
// environment complete. Agents then run as <env>/bin/python -m
// rustic_ai.forge.agent_runner instead of through uvx.
package lockedenv

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/applayers"
	"github.com/rustic-ai/forge/forge-go/forgepath"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// MarkerFile records an environment's contents and marks it complete.
const MarkerFile = "environment.json"

// Environment statuses.
const (
	StatusLocked     = "locked"
	StatusReResolved = "re-resolved"
)

// Environment is environment.json.
type Environment struct {
	App      string   `json:"app"`
	Version  string   `json:"version"`
	LockFile string   `json:"lock_file"`
	LockHash string   `json:"lock_sha256"`
	Status   string   `json:"status"`
	Python   string   `json:"python"`
	Platform []string `json:"platform"`
	// HostExtraDeps are FORGE_EXTRA_DEPS installed on top, not from the lock.
	HostExtraDeps []string `json:"host_extra_deps,omitempty"`
	// Packages is `uv pip freeze`: what the environment really holds.
	Packages []string `json:"packages"`
	Problem  string   `json:"problem,omitempty"`
	BuiltAt  string   `json:"built_at"`
}

// Runner runs uv; tests replace it.
type Runner func(ctx context.Context, executable string, args, env []string) ([]byte, error)

var (
	mu       sync.Mutex
	inflight = map[string]*build{}
	// Run is the command runner. Tests swap it.
	Run Runner = runUV
)

type build struct {
	done chan struct{}
	dir  string
	err  error
}

// LockPath returns the lock file's path on this node, checking that it stays
// inside the installed app's folder.
func LockPath(lock *protocol.AgentLock) (string, error) {
	if lock == nil {
		return "", errors.New("no lock")
	}
	for _, part := range []string{lock.App, lock.Version} {
		if part == "" || strings.ContainsAny(part, `/\`) || part == "." || part == ".." {
			return "", fmt.Errorf("invalid locked app %q %q", lock.App, lock.Version)
		}
	}
	clean := path.Clean(lock.File)
	if clean != lock.File || !strings.HasPrefix(clean, "locks/") || strings.Contains(clean, "..") || strings.Count(clean, "/") != 1 {
		return "", fmt.Errorf("invalid lock file path %q", lock.File)
	}
	return filepath.Join(applayers.Root(), lock.App, lock.Version, filepath.FromSlash(clean)), nil
}

// Key identifies an environment: the lock, the platform it sits on, the
// interpreter and the host's extra packages and package index.
func Key(lock *protocol.AgentLock) string {
	index := strings.Join([]string{
		os.Getenv("UV_INDEX"), os.Getenv("UV_INDEX_URL"), os.Getenv("UV_DEFAULT_INDEX"), os.Getenv("UV_EXTRA_INDEX_URL"),
	}, "\x00")
	material := strings.Join([]string{
		runtime.GOOS, runtime.GOARCH, registry.UVPython(),
		strings.Join(registry.PlatformRequirements(), ","),
		strings.Join(hostExtraDeps(), ","),
		index, lock.SHA256,
	}, "\x00")
	sum := sha256.Sum256([]byte(material))
	return hex.EncodeToString(sum[:16])
}

// Dir is where the environment for lock lives.
func Dir(lock *protocol.AgentLock) string {
	return filepath.Join(forgepath.Resolve("envs"), Key(lock))
}

// Python is the interpreter of an environment.
func Python(dir string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(dir, "Scripts", "python.exe")
	}
	return filepath.Join(dir, "bin", "python")
}

// Command is the command that runs an agent in a locked environment.
func Command(dir string) []string {
	return []string{Python(dir), "-m", "rustic_ai.forge.agent_runner"}
}

// Ready reports whether lock's environment is already built.
func Ready(lock *protocol.AgentLock) bool {
	_, err := os.Stat(filepath.Join(Dir(lock), MarkerFile))
	return err == nil
}

// Read returns an environment's environment.json.
func Read(dir string) (*Environment, error) {
	data, err := os.ReadFile(filepath.Join(dir, MarkerFile))
	if err != nil {
		return nil, err
	}
	var env Environment
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, err
	}
	return &env, nil
}

// Ensure builds lock's environment if it isn't built yet and returns its
// folder. requirements are the agent's own requirements, used only to
// re-resolve when the platform no longer fits the lock. Concurrent calls for
// the same environment share one build.
func Ensure(ctx context.Context, lock *protocol.AgentLock, requirements []string) (string, error) {
	dir := Dir(lock)
	if Ready(lock) {
		return dir, nil
	}
	mu.Lock()
	if b, ok := inflight[dir]; ok {
		mu.Unlock()
		select {
		case <-b.done:
			return b.dir, b.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	b := &build{done: make(chan struct{}), dir: dir}
	inflight[dir] = b
	mu.Unlock()

	b.err = create(ctx, lock, requirements, dir)
	mu.Lock()
	delete(inflight, dir)
	mu.Unlock()
	close(b.done)
	return dir, b.err
}

func create(ctx context.Context, lock *protocol.AgentLock, requirements []string, dir string) error {
	lockPath, err := LockPath(lock)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(lockPath)
	if err != nil {
		return fmt.Errorf("read lock %s: %w", lock.File, err)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != lock.SHA256 {
		return fmt.Errorf("lock %s of %s %s does not match the installed package's hash", lock.File, lock.App, lock.Version)
	}

	// A folder without the marker is a build that didn't finish.
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	fail := func(err error) error {
		_ = os.RemoveAll(dir)
		return err
	}

	uv := registry.ResolveUVCommand()
	env := RuntimeEnv()
	python := Python(dir)
	run := func(args ...string) ([]byte, error) { return Run(ctx, uv, args, env) }

	if _, err := run("venv", "--quiet", "--python", registry.UVPython(), dir); err != nil {
		return fail(fmt.Errorf("create environment: %w", err))
	}
	platform := registry.PlatformRequirements()
	if _, err := run(append([]string{"pip", "install", "--quiet", "--python", python}, platform...)...); err != nil {
		return fail(fmt.Errorf("install platform packages: %w", err))
	}
	if _, err := run("pip", "install", "--quiet", "--python", python, "--require-hashes", "--no-deps", "-r", lockPath); err != nil {
		return fail(fmt.Errorf("install locked packages (hashes checked): %w", err))
	}
	extras := hostExtraDeps()
	if len(extras) > 0 {
		if _, err := run(append([]string{"pip", "install", "--quiet", "--python", python}, extras...)...); err != nil {
			return fail(fmt.Errorf("install FORGE_EXTRA_DEPS: %w", err))
		}
	}

	status, problem := StatusLocked, ""
	if out, err := run("pip", "check", "--python", python); err != nil {
		problem = strings.TrimSpace(string(out) + " " + err.Error())
		if registry.AppTrustMode() == registry.AppTrustTrusted {
			return fail(fmt.Errorf("the locked packages of %s %s don't fit this Forge's platform packages, and app trust mode is trusted: %s", lock.App, lock.Version, problem))
		}
		if len(requirements) == 0 {
			return fail(fmt.Errorf("the locked packages don't fit this Forge's platform packages: %s", problem))
		}
		if _, err := run(append([]string{"pip", "install", "--quiet", "--python", python}, requirements...)...); err != nil {
			return fail(fmt.Errorf("re-resolve %s: %w", strings.Join(requirements, " "), err))
		}
		status = StatusReResolved
	}

	freeze, err := run("pip", "freeze", "--python", python)
	if err != nil {
		return fail(fmt.Errorf("list installed packages: %w", err))
	}
	record := Environment{
		App: lock.App, Version: lock.Version, LockFile: lock.File, LockHash: lock.SHA256,
		Status: status, Python: registry.UVPython(), Platform: platform, HostExtraDeps: extras,
		Packages: freezeLines(freeze), Problem: problem, BuiltAt: time.Now().UTC().Format(time.RFC3339),
	}
	encoded, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return fail(err)
	}
	if err := os.WriteFile(filepath.Join(dir, MarkerFile), append(encoded, '\n'), 0o644); err != nil {
		return fail(err)
	}
	return nil
}

// PinnedRequirements returns the lock's requirements without hashes, for
// runtimes that can't use a host environment (containers). Versions are
// pinned, but hashes are not enforced there.
func PinnedRequirements(lock *protocol.AgentLock) ([]string, error) {
	lockPath, err := LockPath(lock)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(lockPath)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			continue
		}
		out = append(out, strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(line), "\\")))
	}
	return out, nil
}

// RuntimeEnv is the environment uv runs with: Forge's own cache and managed
// Python, as for agent launches.
func RuntimeEnv() []string {
	env := os.Environ()
	values := map[string]string{
		"UV_CACHE_DIR":               forgepath.Resolve("uv_cache"),
		"UV_PYTHON_INSTALL_DIR":      forgepath.Resolve("python"),
		"UV_PYTHON_DOWNLOADS":        "automatic",
		"UV_MANAGED_PYTHON":          "1",
		"UV_PYTHON_INSTALL_REGISTRY": "0",
		"UV_NO_PROGRESS":             "1",
	}
	if cache := os.Getenv("FORGE_UV_CACHE_DIR"); cache != "" {
		values["UV_CACHE_DIR"] = cache
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		prefix := key + "="
		replaced := false
		for i := range env {
			if strings.HasPrefix(env[i], prefix) {
				env[i] = prefix + values[key]
				replaced = true
			}
		}
		if !replaced {
			env = append(env, prefix+values[key])
		}
	}
	return env
}

func hostExtraDeps() []string {
	var out []string
	for _, dep := range strings.Split(os.Getenv("FORGE_EXTRA_DEPS"), ",") {
		if dep = strings.TrimSpace(dep); dep != "" {
			out = append(out, dep)
		}
	}
	return out
}

func freezeLines(out []byte) []string {
	var lines []string
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			lines = append(lines, line)
		}
	}
	sort.Strings(lines)
	return lines
}

func runUV(ctx context.Context, executable string, args, env []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		if len(detail) > 2048 {
			detail = detail[len(detail)-2048:]
		}
		if detail != "" {
			return out, fmt.Errorf("%w: %s", err, detail)
		}
		return out, err
	}
	return out, nil
}
