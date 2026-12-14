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
//  4. uv pip install of the resolver packages of the agent's dependency
//     bindings, constrained by every package already installed: the lock's
//     pins and the platform packages with their dependencies. One that would
//     change any of them fails the build; it is never re-resolved;
//  5. uv pip check. If the platform has moved on and no longer fits the lock,
//     the agent's own requirements are re-resolved on top ("re-resolved"),
//     unless the app trust mode is "trusted", which refuses instead.
//
// Lock files are validated before use (see ParseLock). A lock resolved for
// another Python minor version is treated like one that doesn't fit.
//
// An environment is built in envs/.tmp-<key>-<random> and renamed into
// place once its environment.json (written last, atomically) records what
// was installed, so envs/<key> only ever holds a finished environment.
// Agents then run as <env>/bin/python -m rustic_ai.forge.agent_runner
// instead of through uvx.
package lockedenv

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/agentlog"
	"github.com/rustic-ai/forge/forge-go/applayers"
	"github.com/rustic-ai/forge/forge-go/forgepath"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/uvfailure"
)

// MarkerFile records an environment's contents and marks it complete.
const MarkerFile = "environment.json"

// Environment statuses.
const (
	StatusLocked     = "locked"
	StatusReResolved = "re-resolved"
	// StatusOverridden marks an environment built from a Studio override
	// that changed a locked agent's packages: the lock no longer applies.
	StatusOverridden = "overridden"
)

// ErrResolversDontFit marks a build that failed because the resolver
// packages of the agent's bindings conflict with what the environment
// already holds (the lock and the platform).
var ErrResolversDontFit = errors.New("dependency packages don't fit")

// resolverConflict is uv's error for resolver packages that don't fit; it
// reads as uv's error and is ErrResolversDontFit. Only a real resolution
// failure is one (resolutionFailure): a network, index, auth or disk error
// says nothing about whether the packages fit, and is returned as it is.
type resolverConflict struct{ err error }

func (c resolverConflict) Error() string        { return c.err.Error() }
func (c resolverConflict) Unwrap() error        { return c.err }
func (c resolverConflict) Is(target error) bool { return target == ErrResolversDontFit }

// BuildTimeout bounds one environment build. A build runs on its own
// context: a caller that stops waiting doesn't cancel it for the others.
var BuildTimeout = 30 * time.Minute

// Unfinished builds live in envs/.tmp-<key>-<random> and are moved into
// place when complete. Ones older than staleBuildAge were left behind by a
// crash and are removed.
const (
	tempPrefix    = ".tmp-"
	staleBuildAge = time.Hour
	// installedLock is the copy of the validated lock the build installs
	// from, kept in the environment.
	installedLock = "forge-lock.txt"
	// installedConstraints pins the versions already installed (the lock's
	// and the platform's, without hashes) for installing resolver packages
	// on top of them.
	installedConstraints = "forge-constraints.txt"
	// constraintsReference is a requirements file holding only a -c line
	// that names installedConstraints beside it.
	constraintsReference = "forge-constraints-ref.txt"
)

// referenceConstraints writes, beside constraints, a requirements file whose
// only line constrains to it by its base name, and returns that file's path.
// uv splits the value of -c and --constraints on whitespace, as it splits
// UV_CONSTRAINT, so a path with a space (FORGE_HOME under macOS's
// "Application Support") names files that don't exist. A -c line inside a
// requirements file is read whole and resolved against that file's folder.
func referenceConstraints(constraints string) (string, error) {
	dir := filepath.Dir(constraints)
	reference := filepath.Join(dir, constraintsReference)
	content := []byte("-c " + filepath.Base(constraints) + "\n")
	if existing, err := os.ReadFile(reference); err == nil && bytes.Equal(existing, content) {
		return reference, nil
	}
	// Written aside and renamed, so a concurrent reader never sees it half
	// written.
	tmp, err := os.CreateTemp(dir, constraintsReference+".*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmp.Name(), reference); err != nil {
		return "", err
	}
	return reference, nil
}

// constraintsFor builds a constraints file from the lock's entries and the
// packages `uv pip freeze` lists as installed. Installed versions win; lines
// that aren't name==version (editable or local installs) can't be
// constraints and are left out.
func constraintsFor(requirements []Requirement, freeze []byte, keep func(name string) bool) []byte {
	pins := map[string]string{}
	for _, requirement := range requirements {
		pins[registry.RequirementName(requirement.Name)] = requirement.Version
	}
	for _, line := range freezeLines(freeze) {
		name, version, ok := strings.Cut(line, "==")
		if !ok || strings.ContainsAny(version, " ;@") {
			continue
		}
		pins[registry.RequirementName(name)] = strings.TrimSpace(version)
	}
	names := make([]string, 0, len(pins))
	for name := range pins {
		if keep == nil || keep(name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var b strings.Builder
	for _, name := range names {
		fmt.Fprintf(&b, "%s==%s\n", name, pins[name])
	}
	return []byte(b.String())
}

// Environment is environment.json.
type Environment struct {
	App      string `json:"app"`
	Version  string `json:"version"`
	LockFile string `json:"lock_file"`
	LockHash string `json:"lock_sha256"`
	// Key is the environment's folder name under FORGE_HOME/envs.
	Key    string `json:"key,omitempty"`
	Status string `json:"status"`
	Python string `json:"python"`
	// LockPython is the Python version the lock was resolved for.
	LockPython string   `json:"lock_python,omitempty"`
	Platform   []string `json:"platform"`
	// Requirements are the agent's own requirements, installed on top only
	// when the environment was re-resolved.
	Requirements []string `json:"requirements,omitempty"`
	// HostExtraDeps are FORGE_EXTRA_DEPS installed on top, not from the lock.
	HostExtraDeps []string `json:"host_extra_deps,omitempty"`
	// Resolvers are the dependency implementations' packages installed on
	// top, constrained by the lock.
	Resolvers []string `json:"resolvers,omitempty"`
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
	env  *Environment
	err  error
}

// ErrAppFilesMissing is a lock this machine has no copy of: the app version's files aren't in its
// apps folder. ErrAppFilesMismatch is a copy that isn't the installed one, as a stale copy in a
// shared folder is.
var (
	ErrAppFilesMissing  = errors.New("this machine has no copy of the app")
	ErrAppFilesMismatch = errors.New("this machine's copy of the app doesn't match the installed one")
)

// AppFilesError is ErrAppFilesMissing or ErrAppFilesMismatch for one app version; its text is the
// underlying error's.
type AppFilesError struct {
	App, Version string
	Kind         error
	Err          error
}

// Message is what a launch failure with this error says (cause
// forge_misconfigured).
func (e *AppFilesError) Message() string {
	if errors.Is(e.Kind, ErrAppFilesMismatch) {
		return fmt.Sprintf("This machine's copy of %s %s doesn't match the installed one", e.App, e.Version)
	}
	return fmt.Sprintf("This machine has no copy of %s %s", e.App, e.Version)
}

func (e *AppFilesError) Error() string        { return e.Err.Error() }
func (e *AppFilesError) Unwrap() error        { return e.Err }
func (e *AppFilesError) Is(target error) bool { return target == e.Kind }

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

// ReadLock reads lock's file, checks it against the hash from the package
// manifest and validates its contents (see ParseLock).
func ReadLock(lock *protocol.AgentLock) ([]byte, []Requirement, error) {
	lockPath, err := LockPath(lock)
	if err != nil {
		return nil, nil, err
	}
	data, err := os.ReadFile(lockPath)
	if err != nil {
		wrapped := fmt.Errorf("read lock %s: %w", lock.File, err)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, &AppFilesError{App: lock.App, Version: lock.Version, Kind: ErrAppFilesMissing, Err: wrapped}
		}
		return nil, nil, wrapped
	}
	sum := sha256.Sum256(data)
	if lock.SHA256 == "" || !strings.EqualFold(hex.EncodeToString(sum[:]), lock.SHA256) {
		mismatch := fmt.Errorf("lock %s of %s %s does not match the installed package's hash", lock.File, lock.App, lock.Version)
		if lock.SHA256 == "" {
			return nil, nil, mismatch
		}
		return nil, nil, &AppFilesError{App: lock.App, Version: lock.Version, Kind: ErrAppFilesMismatch, Err: mismatch}
	}
	requirements, err := ParseLock(data)
	if err != nil {
		return nil, nil, fmt.Errorf("lock %s of %s %s is not a valid lock: %w", lock.File, lock.App, lock.Version, err)
	}
	return data, requirements, nil
}

// Key identifies an environment: the lock, the platform it sits on, the
// interpreter, the host's extra packages and package index, and the agent's
// own requirements (they decide what a re-resolve installs).
func Key(lock *protocol.AgentLock, requirements ...string) string {
	index := strings.Join([]string{
		os.Getenv("UV_INDEX"), os.Getenv("UV_INDEX_URL"), os.Getenv("UV_DEFAULT_INDEX"), os.Getenv("UV_EXTRA_INDEX_URL"),
	}, "\x00")
	material := strings.Join([]string{
		runtime.GOOS, runtime.GOARCH, registry.UVPython(),
		strings.Join(registry.PlatformRequirements(), ","),
		strings.Join(hostExtraDeps(), ","),
		index, lock.SHA256, lock.Python,
		strings.Join(normalizeRequirements(requirements), "\x00"),
		strings.Join(normalizeRequirements(lock.Resolvers), ","),
	}, "\x00")
	sum := sha256.Sum256([]byte(material))
	return hex.EncodeToString(sum[:16])
}

// Dir is where the environment for lock and requirements lives.
func Dir(lock *protocol.AgentLock, requirements ...string) string {
	return filepath.Join(forgepath.Resolve("envs"), Key(lock, requirements...))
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

// Ready reports whether the environment for lock and requirements is built:
// its environment.json is complete and names this lock.
func Ready(lock *protocol.AgentLock, requirements ...string) bool {
	_, err := readReady(Dir(lock, requirements...), lock)
	return err == nil
}

// Read returns an environment's environment.json. A file that is truncated
// or lacks the fields every finished build writes is an error.
func Read(dir string) (*Environment, error) {
	data, err := os.ReadFile(filepath.Join(dir, MarkerFile))
	if err != nil {
		return nil, err
	}
	var env Environment
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("invalid %s in %s: %w", MarkerFile, dir, err)
	}
	if env.Status != StatusLocked && env.Status != StatusReResolved && env.Status != StatusOverridden {
		return nil, fmt.Errorf("invalid %s in %s: unknown status %q", MarkerFile, dir, env.Status)
	}
	if env.LockHash == "" || env.BuiltAt == "" {
		return nil, fmt.Errorf("invalid %s in %s: incomplete", MarkerFile, dir)
	}
	return &env, nil
}

// readReady returns dir's environment.json if it is valid and for lock.
func readReady(dir string, lock *protocol.AgentLock) (*Environment, error) {
	env, err := Read(dir)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(env.LockHash, lock.SHA256) {
		return nil, fmt.Errorf("%s holds lock %s, not %s", dir, env.LockHash, lock.SHA256)
	}
	return env, nil
}

// usable refuses an environment that was re-resolved when the app trust
// mode is trusted. Such an environment was built under a weaker mode; in
// trusted mode only exactly locked packages may run.
func usable(env *Environment, dir string) error {
	if env.Status == StatusReResolved && registry.AppTrustMode() == registry.AppTrustTrusted {
		return fmt.Errorf("the environment of %s %s (%s) was re-resolved because the lock didn't fit (%s), and app trust mode is trusted; remove %s to rebuild it from the lock",
			env.App, env.Version, env.LockFile, env.Problem, dir)
	}
	return nil
}

// Ensure builds lock's environment if it isn't built yet and returns its
// folder. requirements are the agent's own requirements, used to re-resolve
// when the platform no longer fits the lock. Concurrent calls for the same
// environment share one build, which runs on its own context with
// BuildTimeout: when ctx ends the caller stops waiting, but the build goes on
// for the others.
func Ensure(ctx context.Context, lock *protocol.AgentLock, requirements []string) (string, error) {
	return ensure(ctx, lock, requirements, false)
}

// EnsureOverridden builds the environment of an agent whose app version
// locked it, but whose class Studio overrides with other packages: the
// lock no longer describes the agent, so the override's requirements are
// resolved instead and the environment is recorded as overridden.
func EnsureOverridden(ctx context.Context, lock *protocol.AgentLock, requirements []string) (string, error) {
	return ensure(ctx, lock, requirements, true)
}

// OverriddenDir is the folder of an overridden environment.
func OverriddenDir(lock *protocol.AgentLock, requirements ...string) string {
	return Dir(lock, append(append([]string(nil), requirements...), overriddenMarker)...)
}

// overriddenMarker keeps an overridden environment's key apart from the
// locked one's.
const overriddenMarker = "forge-overridden"

func ensure(ctx context.Context, lock *protocol.AgentLock, requirements []string, overridden bool) (string, error) {
	if lock == nil {
		return "", errors.New("no lock")
	}
	dir := Dir(lock, requirements...)
	if overridden {
		dir = OverriddenDir(lock, requirements...)
	}
	if env, err := readReady(dir, lock); err == nil {
		return dir, usable(env, dir)
	}
	mu.Lock()
	if env, err := readReady(dir, lock); err == nil {
		mu.Unlock()
		return dir, usable(env, dir)
	}
	b, ok := inflight[dir]
	if !ok {
		b = &build{done: make(chan struct{})}
		inflight[dir] = b
		lockCopy := *lock
		reqs := append([]string(nil), requirements...)
		go func() {
			buildCtx, cancel := context.WithTimeout(context.Background(), BuildTimeout)
			defer cancel()
			env, err := create(buildCtx, &lockCopy, reqs, dir, overridden)
			mu.Lock()
			b.env, b.err = env, err
			delete(inflight, dir)
			mu.Unlock()
			close(b.done)
		}()
	}
	mu.Unlock()
	select {
	case <-b.done:
		if b.err != nil {
			return "", b.err
		}
		return dir, usable(b.env, dir)
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// create builds the environment in a temporary folder next to dir and moves
// it into place when complete, so dir only ever holds a finished
// environment. If another build (here or in another process) finished
// first, its environment is used and this one discarded.
func create(ctx context.Context, lock *protocol.AgentLock, requirements []string, dir string, overridden bool) (*Environment, error) {
	data, pinned, err := ReadLock(lock)
	if err != nil {
		return nil, err
	}
	envs := filepath.Dir(dir)
	if err := os.MkdirAll(envs, 0o755); err != nil {
		return nil, err
	}
	removeStaleBuilds(envs)
	tmp, err := os.MkdirTemp(envs, tempPrefix+filepath.Base(dir)+"-")
	if err != nil {
		return nil, err
	}
	published := false
	defer func() {
		if !published {
			_ = os.RemoveAll(tmp)
		}
	}()

	uv := registry.ResolveUVCommand()
	runEnv := RuntimeEnv()
	python := Python(tmp)
	run := func(args ...string) ([]byte, error) { return Run(ctx, uv, args, runEnv) }
	hostPython := registry.UVPython()

	// --relocatable: the folder is renamed into place once built.
	if _, err := run("venv", "--relocatable", "--quiet", "--python", hostPython, tmp); err != nil {
		return nil, fmt.Errorf("create environment: %w", err)
	}
	lockCopy := filepath.Join(tmp, installedLock)
	if err := os.WriteFile(lockCopy, data, 0o644); err != nil {
		return nil, err
	}
	platform := registry.PlatformRequirements()
	if _, err := run(append([]string{"pip", "install", "--quiet", "--python", python}, platform...)...); err != nil {
		return nil, fmt.Errorf("install platform packages: %w", err)
	}

	resolvers := normalizeRequirements(lock.Resolvers)
	if overridden {
		// The override replaces the lock, but neither it nor the resolvers
		// may move the platform packages or their dependencies: only those
		// are installed yet, so every installed package is a constraint.
		if packages := append(append([]string(nil), requirements...), resolvers...); len(packages) > 0 {
			if err := installConstrained(run, tmp, python, nil, nil, packages); err != nil {
				return nil, fmt.Errorf("install the overriding packages %s: %w", strings.Join(packages, " "), err)
			}
		}
		if extras := hostExtraDeps(); len(extras) > 0 {
			if _, err := run(append([]string{"pip", "install", "--quiet", "--python", python}, extras...)...); err != nil {
				return nil, fmt.Errorf("install FORGE_EXTRA_DEPS: %w", err)
			}
		}
		if err := pipCheck(run, python); err != nil {
			return nil, fmt.Errorf("the overriding packages leave the environment inconsistent: %w", err)
		}
		return finish(run, lock, requirements, resolvers, dir, tmp, python, hostPython, platform, StatusOverridden, "", &published)
	}

	// A lock resolved for another Python minor version would install wheels
	// built for it, or none; treat it like a lock that doesn't fit.
	problem := pythonMismatch(lock.Python, hostPython)
	pythonMismatched := problem != ""
	if problem == "" {
		if _, err := run("pip", "install", "--quiet", "--python", python, "--require-hashes", "--no-deps", "-r", lockCopy); err != nil {
			return nil, fmt.Errorf("install locked packages (hashes checked): %w", err)
		}
		if len(resolvers) > 0 {
			if err := installConstrained(run, tmp, python, pinned, nil, resolvers); err != nil {
				if resolutionFailure(err) {
					return nil, fmt.Errorf("the dependency packages %s don't fit the locked packages of %s %s or the platform: %w", strings.Join(resolvers, " "), lock.App, lock.Version, resolverConflict{err})
				}
				return nil, fmt.Errorf("install the dependency packages %s: %w", strings.Join(resolvers, " "), err)
			}
		}
	}
	extras := hostExtraDeps()
	if len(extras) > 0 {
		if _, err := run(append([]string{"pip", "install", "--quiet", "--python", python}, extras...)...); err != nil {
			return nil, fmt.Errorf("install FORGE_EXTRA_DEPS: %w", err)
		}
	}
	if problem == "" {
		if out, err := run("pip", "check", "--python", python); err != nil {
			problem = strings.TrimSpace(string(out) + " " + err.Error())
		}
	}

	status := StatusLocked
	if problem != "" {
		if registry.AppTrustMode() == registry.AppTrustTrusted {
			return nil, fmt.Errorf("the locked packages of %s %s don't fit this Forge, and app trust mode is trusted: %s", lock.App, lock.Version, problem)
		}
		if len(requirements) == 0 {
			return nil, fmt.Errorf("the locked packages of %s %s don't fit this Forge: %s", lock.App, lock.Version, problem)
		}
		slog.Warn("locked packages don't fit this Forge; re-resolving the agent's requirements instead, so the environment is not exactly what was packed",
			"app", lock.App, "version", lock.Version, "lock", lock.File, "problem", problem, "requirements", requirements)
		if err := installConstrained(run, tmp, python, nil, isPlatformName, append(append([]string(nil), requirements...), resolvers...)); err != nil {
			return nil, fmt.Errorf("re-resolve %s: %w", strings.Join(requirements, " "), err)
		}
		// The platform packages are pinned, but not what they need: a
		// re-resolved package may have moved one of those below them.
		if err := pipCheck(run, python); err != nil {
			return nil, fmt.Errorf("re-resolving %s for %s %s leaves the environment inconsistent: %w", strings.Join(requirements, " "), lock.App, lock.Version, err)
		}
		if pythonMismatched && len(resolvers) > 0 {
			// The lock was never installed, so the resolver packages were
			// resolved with the agent's requirements instead of checked
			// against the lock: the result must still hold the lock's pins.
			if err := checkLockPinsHeld(run, python, pinned); err != nil {
				if errors.Is(err, ErrResolversDontFit) {
					return nil, fmt.Errorf("the dependency packages %s don't fit the locked packages of %s %s: %w", strings.Join(resolvers, " "), lock.App, lock.Version, err)
				}
				return nil, err
			}
		}
		status = StatusReResolved
	}
	return finish(run, lock, requirements, resolvers, dir, tmp, python, hostPython, platform, status, problem, &published)
}

// pipCheck fails when an environment's installed packages don't satisfy
// each other's requirements.
func pipCheck(run func(args ...string) ([]byte, error), python string) error {
	if out, err := run("pip", "check", "--python", python); err != nil {
		return fmt.Errorf("%s", strings.TrimSpace(string(out)+" "+err.Error()))
	}
	return nil
}

// installConstrained installs packages into an environment without changing
// what it already holds: every installed package (those keep accepts, when
// keep is set) and the lock's pins become constraints.
func installConstrained(run func(args ...string) ([]byte, error), dir, python string, pinned []Requirement, keep func(string) bool, packages []string) error {
	freeze, err := run("pip", "freeze", "--python", python)
	if err != nil {
		return fmt.Errorf("list installed packages: %w", err)
	}
	constraints := filepath.Join(dir, installedConstraints)
	if err := os.WriteFile(constraints, constraintsFor(pinned, freeze, keep), 0o644); err != nil {
		return err
	}
	reference, err := referenceConstraints(constraints)
	if err != nil {
		return err
	}
	out, err := run(append([]string{"pip", "install", "--quiet", "--python", python, "-r", reference}, packages...)...)
	if err != nil && len(bytes.TrimSpace(out)) > 0 {
		// uv reports a resolution failure on stderr, which runUV puts in
		// the error; anything on stdout goes with it.
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return err
}

// checkLockPinsHeld fails when an environment holds a package the lock pins
// at another version. Packages the environment doesn't hold aren't checked.
func checkLockPinsHeld(run func(args ...string) ([]byte, error), python string, pinned []Requirement) error {
	freeze, err := run("pip", "freeze", "--python", python)
	if err != nil {
		return fmt.Errorf("list installed packages: %w", err)
	}
	if moved := movedPins(pinned, freeze); len(moved) > 0 {
		return resolverConflict{fmt.Errorf("re-resolving with them moved %s", strings.Join(moved, ", "))}
	}
	return nil
}

// resolutionMarkers are what uv and pip say when requirements can't be
// resolved together, as opposed to failing to reach an index or write files.
var resolutionMarkers = []string{
	"no solution found",
	"unsatisfiable",
	"conflicting dependencies",
	"conflicting requirements",
	"conflicts with",
	"resolutionimpossible",
}

// resolutionFailure reports whether an install failed because its
// requirements can't be satisfied together.
func resolutionFailure(err error) bool {
	text := strings.ToLower(err.Error())
	for _, marker := range resolutionMarkers {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// movedPins lists the lock's packages that `uv pip freeze` shows installed
// at another version, as "name lock-version -> installed-version".
func movedPins(pinned []Requirement, freeze []byte) []string {
	installed := map[string]string{}
	for _, line := range freezeLines(freeze) {
		name, version, ok := strings.Cut(line, "==")
		if !ok {
			continue
		}
		installed[registry.RequirementName(name)] = strings.TrimSpace(version)
	}
	var moved []string
	for _, requirement := range pinned {
		name := registry.RequirementName(requirement.Name)
		if version, ok := installed[name]; ok && version != requirement.Version {
			moved = append(moved, fmt.Sprintf("%s %s -> %s", name, requirement.Version, version))
		}
	}
	sort.Strings(moved)
	return moved
}

// isPlatformName reports whether a distribution name is a platform package.
func isPlatformName(name string) bool { return registry.IsPlatformPackage(name) }

// finish records what an environment holds and moves it into place.
func finish(run func(args ...string) ([]byte, error), lock *protocol.AgentLock, requirements, resolvers []string,
	dir, tmp, python, hostPython string, platform []string, status, problem string, published *bool) (*Environment, error) {
	freeze, err := run("pip", "freeze", "--python", python)
	if err != nil {
		return nil, fmt.Errorf("list installed packages: %w", err)
	}
	record := &Environment{
		App: lock.App, Version: lock.Version, LockFile: lock.File, LockHash: lock.SHA256, Key: filepath.Base(dir),
		Status: status, Python: hostPython, LockPython: lock.Python, Platform: platform,
		Requirements: normalizeRequirements(requirements), HostExtraDeps: hostExtraDeps(), Resolvers: resolvers,
		Packages: freezeLines(freeze), Problem: problem, BuiltAt: time.Now().UTC().Format(time.RFC3339),
	}
	if err := writeMarker(tmp, record); err != nil {
		return nil, err
	}

	if err := os.Rename(tmp, dir); err != nil {
		if existing, readErr := readReady(dir, lock); readErr == nil {
			return existing, nil // another build won; ours is discarded
		}
		// dir is an unfinished folder (an older Forge built in place).
		if err := os.RemoveAll(dir); err != nil {
			return nil, err
		}
		if err := os.Rename(tmp, dir); err != nil {
			if existing, readErr := readReady(dir, lock); readErr == nil {
				return existing, nil
			}
			return nil, fmt.Errorf("move the environment into place: %w", err)
		}
	}
	*published = true
	return record, nil
}

// writeMarker writes environment.json atomically: a reader sees the whole
// file or none.
func writeMarker(dir string, record *Environment) error {
	encoded, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".environment-*.json")
	if err != nil {
		return err
	}
	name := file.Name()
	if _, err := file.Write(append(encoded, '\n')); err != nil {
		_ = file.Close()
		_ = os.Remove(name)
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		_ = os.Remove(name)
		return err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Chmod(name, 0o644); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, filepath.Join(dir, MarkerFile)); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

// removeStaleBuilds removes unfinished build folders a crashed Forge left
// behind. Builds in progress are younger than BuildTimeout, well under
// staleBuildAge.
func removeStaleBuilds(envs string) {
	entries, err := os.ReadDir(envs)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), tempPrefix) {
			continue
		}
		info, err := entry.Info()
		if err != nil || time.Since(info.ModTime()) < staleBuildAge {
			continue
		}
		_ = os.RemoveAll(filepath.Join(envs, entry.Name()))
	}
}

var pythonMinorPattern = regexp.MustCompile(`^(\d+)\.(\d+)(?:\.|$)`)

// pythonMismatch describes a difference in Python minor version between the
// lock and this Forge, or returns "" when they match or either isn't a plain
// version (a constraint or an interpreter path can't be compared).
func pythonMismatch(lockPython, hostPython string) string {
	lockMatch := pythonMinorPattern.FindStringSubmatch(strings.TrimSpace(lockPython))
	hostMatch := pythonMinorPattern.FindStringSubmatch(strings.TrimSpace(hostPython))
	if lockMatch == nil || hostMatch == nil {
		return ""
	}
	if lockMatch[1] == hostMatch[1] && lockMatch[2] == hostMatch[2] {
		return ""
	}
	return fmt.Sprintf("the lock was resolved for Python %s, but this Forge runs Python %s", lockPython, hostPython)
}

// PinnedRequirements returns the lock's requirements without hashes, for
// runtimes that can't use a host environment (containers). The lock is
// checked against its hash and validated first. Versions are pinned, but
// hashes are not enforced there.
func PinnedRequirements(lock *protocol.AgentLock) ([]string, error) {
	_, requirements, err := ReadLock(lock)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(requirements))
	for _, requirement := range requirements {
		first, _, _ := strings.Cut(requirement.Text, "\n")
		first = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(first), `\`))
		var kept []string
		for _, token := range strings.Fields(first) {
			if !strings.HasPrefix(token, "--hash=") {
				kept = append(kept, token)
			}
		}
		out = append(out, strings.Join(kept, " "))
	}
	return out, nil
}

func normalizeRequirements(requirements []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, requirement := range requirements {
		requirement = strings.TrimSpace(requirement)
		if requirement != "" && !seen[requirement] {
			seen[requirement] = true
			out = append(out, requirement)
		}
	}
	sort.Strings(out)
	return out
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
		clean := scrubber(env)
		return out, uvfailure.New(err, stderr.String(), clean(detail), clean)
	}
	return out, nil
}

// scrubber removes secrets from uv's output: the values of env's secret variables, then the
// secret-like strings agentlog.Scrub finds, such as a token in an index URL. The Forge home and
// environment folders are named first (agentlog.ScrubOnNode), so their paths stay readable.
func scrubber(env []string) func(string) string {
	secrets := agentlog.SecretEnvValues(env)
	return func(text string) string { return agentlog.ScrubOnNode(agentlog.RemoveValues(text, secrets)) }
}

// platformPrefix names the folder of the platform-only environment under
// FORGE_HOME/envs.
const platformPrefix = "platform-"

// platformBuild is the platform-only environment's build in progress,
// shared by every caller (guarded by mu).
var platformBuild *build

// PlatformDir is the folder of the platform-only environment: the platform
// packages alone, for the interpreter and package index this host uses.
func PlatformDir() string {
	index := strings.Join([]string{
		os.Getenv("UV_INDEX"), os.Getenv("UV_INDEX_URL"), os.Getenv("UV_DEFAULT_INDEX"), os.Getenv("UV_EXTRA_INDEX_URL"),
	}, "\x00")
	material := strings.Join([]string{
		runtime.GOOS, runtime.GOARCH, registry.UVPython(), strings.Join(registry.PlatformRequirements(), ","), index,
	}, "\x00")
	sum := sha256.Sum256([]byte(material))
	return filepath.Join(forgepath.Resolve("envs"), platformPrefix+hex.EncodeToString(sum[:16]))
}

// PlatformConstraints returns a requirements file that constrains to the
// versions a platform-only environment installs (its `uv pip freeze`): the
// platform packages and their dependencies. It builds that environment the
// first time. An agent without a lock installs the resolver packages of its
// bindings under it, so they can't move the platform, as a locked agent's
// can't. Pass it as a requirements file (uvx --with-requirements), never as
// a constraints file: see referenceConstraints.
func PlatformConstraints(ctx context.Context) (string, error) {
	constraints, err := platformConstraintsFile(ctx)
	if err != nil {
		return "", err
	}
	return referenceConstraints(constraints)
}

// platformConstraintsFile returns the platform-only environment's
// constraints file, building that environment the first time.
func platformConstraintsFile(ctx context.Context) (string, error) {
	constraints := filepath.Join(PlatformDir(), installedConstraints)
	if _, err := os.Stat(constraints); err == nil {
		return constraints, nil
	}
	// As Ensure: one build, on its own context with BuildTimeout, shared by
	// every caller; a caller whose context ends stops waiting, not the build.
	mu.Lock()
	if _, err := os.Stat(constraints); err == nil {
		mu.Unlock()
		return constraints, nil
	}
	b := platformBuild
	if b == nil {
		b = &build{done: make(chan struct{})}
		platformBuild = b
		go func() {
			buildCtx, cancel := context.WithTimeout(context.Background(), BuildTimeout)
			defer cancel()
			err := buildPlatform(buildCtx)
			mu.Lock()
			b.err = err
			platformBuild = nil
			mu.Unlock()
			close(b.done)
		}()
	}
	mu.Unlock()
	select {
	case <-b.done:
		if b.err != nil {
			return "", b.err
		}
		return constraints, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// buildPlatform builds the platform-only environment and moves it into
// place.
func buildPlatform(ctx context.Context) error {
	dir := PlatformDir()
	constraints := filepath.Join(dir, installedConstraints)
	envs := filepath.Dir(dir)
	if err := os.MkdirAll(envs, 0o755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(envs, tempPrefix+filepath.Base(dir)+"-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	uv := registry.ResolveUVCommand()
	runEnv := RuntimeEnv()
	run := func(args ...string) ([]byte, error) { return Run(ctx, uv, args, runEnv) }
	python := Python(tmp)
	if _, err := run("venv", "--relocatable", "--quiet", "--python", registry.UVPython(), tmp); err != nil {
		return fmt.Errorf("create the platform environment: %w", err)
	}
	if _, err := run(append([]string{"pip", "install", "--quiet", "--python", python}, registry.PlatformRequirements()...)...); err != nil {
		return fmt.Errorf("install platform packages: %w", err)
	}
	freeze, err := run("pip", "freeze", "--python", python)
	if err != nil {
		return fmt.Errorf("list the platform's packages: %w", err)
	}
	if err := os.WriteFile(filepath.Join(tmp, installedConstraints), constraintsFor(nil, freeze, nil), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, dir); err != nil {
		if _, statErr := os.Stat(constraints); statErr == nil {
			return nil // another process finished first
		}
		return fmt.Errorf("move the platform environment into place: %w", err)
	}
	return nil
}
