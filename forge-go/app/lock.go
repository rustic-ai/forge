package app

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/rustic-ai/forge/forge-go/helper/pluginspec"
	"github.com/rustic-ai/forge/forge-go/lockedenv"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// LockOptions configures Lock. Zero values pick Forge's defaults.
type LockOptions struct {
	// UV is the uv executable. Default: registry.ResolveUVCommand().
	UV string
	// Python is the interpreter version to resolve for. Default: registry.UVPython().
	Python string
	// Platform lists the host-provided requirements. Default:
	// registry.PlatformRequirements().
	Platform []string
	// Env is the environment uv runs with. Default: os.Environ().
	Env []string
	// Licenses installs each environment into a scratch venv to read package
	// licences (and prove the lock installs). Off, the SBOM has no licences.
	Licenses bool
	// Introspect installs each environment into a scratch venv and imports
	// its agent classes to read their needs and catalog entries.
	Introspect bool
	// Run runs a command; tests replace it. Default: exec.CommandContext.
	Run func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error)
}

// LockResult is what Lock adds to a package.
type LockResult struct {
	Set *LockSet
	// Files holds locks/*.txt and sbom.cdx.json by package path.
	Files    map[string][]byte
	Warnings []string
	// Read holds what was read from each non-platform agent class when
	// LockOptions.Introspect is set.
	Read map[string]IntrospectedClass
}

// agentEnvironment is one Python environment: the agents that share a
// requirement set.
type agentEnvironment struct {
	classes []string
	// agents are the names of the blueprint agents in this environment.
	agents []string
	// plugins are the plugin classes the agents' properties name.
	plugins      []string
	requirements []string
}

// lockedRequirement is one entry of a uv-exported requirements file.
type lockedRequirement = lockedenv.Requirement

// normalizePackageName applies PEP 503 normalization.
func normalizePackageName(name string) string {
	return lockedenv.NormalizeName(name)
}

// ValidateLockFile checks a lock file's contents: every entry pinned with ==
// and hashed, and nothing pip would follow elsewhere (index or find-links
// options, -r/-c/-e includes, URL, VCS or path requirements). Forge runs
// the same check before it installs or pins a lock.
func ValidateLockFile(data []byte) error {
	return lockedenv.ValidateLock(data)
}

// Lock resolves the Python packages each agent of pkg runs, writes one lock
// per environment without the host-provided platform packages, and builds
// the package's SBOM. host supplies registry entries the app doesn't define.
func Lock(ctx context.Context, pkg *Package, host *Host, opts LockOptions) (*LockResult, error) {
	opts = withLockDefaults(opts)
	plan, err := agentEnvironments(pkg, host)
	if err != nil {
		return nil, err
	}
	environments, images, warnings := plan.locked, plan.images, plan.warnings

	work, err := os.MkdirTemp("", "forge-app-lock-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(work) }()

	result := &LockResult{
		Set: &LockSet{
			Python:       opts.Python,
			Platform:     append([]string(nil), opts.Platform...),
			Environments: map[string]string{},
			Agents:       map[string]string{},
		},
		Files:    map[string][]byte{},
		Warnings: warnings,
		Read:     map[string]IntrospectedClass{},
	}
	sbom := newSBOMBuilder(pkg.Manifest)

	platformDir := filepath.Join(work, "platform")
	platform, _, err := resolveEnvironment(ctx, opts, platformDir, opts.Platform, false)
	if err != nil {
		return nil, fmt.Errorf("resolve platform packages: %w", err)
	}
	platformVersions := map[string]string{}
	for _, requirement := range platform {
		platformVersions[requirement.Name] = requirement.Version
	}

	usedNames := map[string]bool{}
	classLocks := map[string]map[string]bool{}
	for i, environment := range environments {
		dir := filepath.Join(work, fmt.Sprintf("env-%d", i))
		full, bom, err := resolveEnvironment(ctx, opts, dir, environment.requirements, true)
		if err != nil {
			return nil, fmt.Errorf("lock %s: %w", strings.Join(environment.classes, ", "), err)
		}
		var licenses map[string]string
		if opts.Licenses || opts.Introspect {
			venv, err := installEnvironment(ctx, opts, dir)
			if err != nil {
				return nil, fmt.Errorf("install %s: %w", strings.Join(environment.classes, ", "), err)
			}
			if opts.Licenses {
				if licenses, err = readLicenses(venv); err != nil {
					return nil, fmt.Errorf("read licences of %s: %w", strings.Join(environment.classes, ", "), err)
				}
			}
			if opts.Introspect {
				if err := introspectEnvironment(ctx, opts, dir, venv, environment, result.Read); err != nil {
					return nil, err
				}
			}
		}
		var app []lockedRequirement
		for _, requirement := range full {
			hostVersion, provided := platformVersions[requirement.Name]
			if !provided {
				app = append(app, requirement)
				continue
			}
			if hostVersion != requirement.Version {
				result.Warnings = append(result.Warnings, fmt.Sprintf(
					"%s needs %s %s, but the platform resolves %s; launch will check that they still fit",
					strings.Join(environment.classes, ", "), requirement.Name, requirement.Version, hostVersion))
			}
		}
		name := lockFileName(environment.classes, usedNames)
		result.Files[name] = renderLock(environment, opts.Platform, app)
		for _, agent := range environment.agents {
			result.Set.Agents[agent] = name
		}
		for _, class := range environment.classes {
			if classLocks[class] == nil {
				classLocks[class] = map[string]bool{}
			}
			classLocks[class][name] = true
		}
		if err := sbom.addEnvironment(bom, environment.classes, platformVersions, licenses); err != nil {
			return nil, fmt.Errorf("read the SBOM for %s: %w", strings.Join(environment.classes, ", "), err)
		}
	}
	// A class is looked up by name only when all its agents share one
	// environment; agents of a class with several are found by agent name.
	for class, names := range classLocks {
		if len(names) == 1 {
			for name := range names {
				result.Set.Environments[class] = name
			}
		}
	}
	if opts.Introspect {
		for i, environment := range plan.local {
			if err := introspectLocal(ctx, opts, filepath.Join(work, fmt.Sprintf("local-%d", i)), environment, result.Read); err != nil {
				return nil, err
			}
		}
	}
	for _, image := range images {
		if warning := sbom.addImage(image); warning != "" {
			result.Warnings = append(result.Warnings, warning)
		}
	}
	data, err := sbom.encode()
	if err != nil {
		return nil, err
	}
	result.Files[SBOMFile] = data
	return result, nil
}

// WithLocks returns a copy of an unsigned, in-memory package with the lock
// files and SBOM added and the manifest's hashes updated.
func (p *Package) WithLocks(result *LockResult) (*Package, error) {
	if p.manifestRaw != nil {
		return nil, fmt.Errorf("only a package being built can be locked")
	}
	extra := map[string][]byte{}
	for name, data := range p.files {
		if name != BlueprintFile {
			extra[name] = data
		}
	}
	for name, data := range result.Files {
		extra[name] = data
	}
	manifest := p.Manifest
	manifest.Locks = result.Set
	manifest.SBOM = SBOMFile
	locked, err := NewPackage(manifest, p.Blueprint, extra)
	if err != nil {
		return nil, err
	}
	if err := checkManifestFiles(&locked.Manifest, locked.files); err != nil {
		return nil, err
	}
	if err := locked.Manifest.Locks.Validate(locked.files); err != nil {
		return nil, err
	}
	return locked, nil
}

func withLockDefaults(opts LockOptions) LockOptions {
	if opts.UV == "" {
		opts.UV = registry.ResolveUVCommand()
	}
	if opts.Python == "" {
		opts.Python = registry.UVPython()
	}
	if len(opts.Platform) == 0 {
		opts.Platform = registry.PlatformRequirements()
	}
	if opts.Env == nil {
		opts.Env = os.Environ()
	}
	if opts.Run == nil {
		opts.Run = runCommand
	}
	return opts
}

func runCommand(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		message := strings.TrimSpace(stderr.String())
		if message == "" {
			message = err.Error()
		}
		return nil, fmt.Errorf("%s %s: %s", filepath.Base(name), strings.Join(args, " "), message)
	}
	return out, nil
}

// environmentPlan is how a blueprint's agents run: the uvx environments to
// lock, those with a local requirement (a path), which can't be locked but
// are still read, and the container images of its docker agents.
type environmentPlan struct {
	locked, local []agentEnvironment
	images        []string
	warnings      []string
}

// agentEnvironments groups the blueprint's uvx agents by requirement set and
// lists the container images of its docker agents.
func agentEnvironments(pkg *Package, host *Host) (environmentPlan, error) {
	var plan environmentPlan
	appEntries := map[string]registry.AgentRegistryEntry{}
	entries, err := pkg.RegistryEntries()
	if err != nil {
		return plan, err
	}
	for _, entry := range entries {
		appEntries[entry.ClassName] = entry
	}
	var hostEntries map[string]registry.AgentRegistryEntry
	if host != nil {
		hostEntries = host.Registry
	}

	locked, local := newEnvironmentGroups(), newEnvironmentGroups()
	seenImages := map[string]bool{}
	agents, _ := pkg.Blueprint.Spec["agents"].([]interface{})
	for _, raw := range agents {
		agent, _ := raw.(map[string]interface{})
		className, _ := agent["class_name"].(string)
		if className == "" {
			continue
		}
		entry, ok := appEntries[className]
		if !ok {
			entry, ok = hostEntries[className]
		}
		if !ok {
			return plan, fmt.Errorf("agent class %s is not in the app's registry.yaml or the host registry, so it can't be locked", className)
		}
		switch entry.Runtime {
		case registry.RuntimeDocker:
			if entry.Image != "" && !seenImages[entry.Image] {
				seenImages[entry.Image] = true
				plan.images = append(plan.images, entry.Image)
			}
			continue
		case registry.RuntimeBinary:
			plan.warnings = append(plan.warnings, fmt.Sprintf("%s runs a host executable; it isn't locked or listed in the SBOM", className))
			continue
		}
		requirements := registry.AgentRequirements(&entry, stringList(agent["forge_extra_deps"]))
		name, _ := agent["name"].(string)
		var plugins []string
		for _, plugin := range pluginspec.Find(agent["properties"]) {
			plugins = append(plugins, plugin.Kind)
		}
		if path := localRequirement(requirements); path != "" {
			plan.warnings = append(plan.warnings, fmt.Sprintf("%s uses a local dependency (%s), so it isn't locked", className, path))
			local.add(requirements, className, name, plugins)
			continue
		}
		locked.add(requirements, className, name, plugins)
	}
	plan.locked, plan.local = locked.list(), local.list()
	sort.Strings(plan.images)
	return plan, nil
}

// environmentGroups collects agents into environments by requirement set.
type environmentGroups struct {
	byKey map[string]*agentEnvironment
	keys  []string
}

func newEnvironmentGroups() *environmentGroups {
	return &environmentGroups{byKey: map[string]*agentEnvironment{}}
}

func (g *environmentGroups) add(requirements []string, className, agentName string, plugins []string) {
	normalized := uniqueSorted(requirements)
	key := strings.Join(normalized, "\x00")
	environment, ok := g.byKey[key]
	if !ok {
		environment = &agentEnvironment{requirements: normalized}
		g.byKey[key] = environment
		g.keys = append(g.keys, key)
	}
	if !contains(environment.classes, className) {
		environment.classes = append(environment.classes, className)
	}
	if name := strings.TrimSpace(agentName); name != "" {
		environment.agents = append(environment.agents, name)
	}
	for _, plugin := range plugins {
		if !contains(environment.plugins, plugin) {
			environment.plugins = append(environment.plugins, plugin)
		}
	}
}

func (g *environmentGroups) list() []agentEnvironment {
	sort.Strings(g.keys)
	out := make([]agentEnvironment, 0, len(g.keys))
	for _, key := range g.keys {
		environment := g.byKey[key]
		sort.Strings(environment.classes)
		sort.Strings(environment.plugins)
		out = append(out, *environment)
	}
	return out
}

// introspectEnvironment reads the non-platform classes of an environment
// installed in venv into read.
func introspectEnvironment(ctx context.Context, opts LockOptions, dir, venv string, environment agentEnvironment, read map[string]IntrospectedClass) error {
	var classes []string
	for _, class := range environment.classes {
		if !registry.IsPlatformClass(class) {
			classes = append(classes, class)
		}
	}
	var plugins []string
	for _, plugin := range environment.plugins {
		if !registry.IsPlatformClass(plugin) {
			plugins = append(plugins, plugin)
		}
	}
	found, err := introspect(ctx, opts, dir, venvPython(venv), classes, plugins)
	if err != nil {
		return err
	}
	for class, r := range found {
		read[class] = r
	}
	return nil
}

// introspectLocal installs an environment with a local requirement, unlocked
// and from the paths as given (relative to where pack runs), and reads its
// classes.
func introspectLocal(ctx context.Context, opts LockOptions, dir string, environment agentEnvironment, read map[string]IntrospectedClass) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	venv := filepath.Join(dir, "venv")
	if _, err := opts.Run(ctx, dir, opts.Env, opts.UV, "venv", "--quiet", "--python", opts.Python, venv); err != nil {
		return fmt.Errorf("install %s: %w", strings.Join(environment.classes, ", "), err)
	}
	args := append([]string{"pip", "install", "--quiet", "--python", venvPython(venv)}, environment.requirements...)
	if _, err := opts.Run(ctx, "", opts.Env, opts.UV, args...); err != nil {
		return fmt.Errorf("install %s from its local dependency: %w", strings.Join(environment.classes, ", "), err)
	}
	return introspectEnvironment(ctx, opts, dir, venv, environment, read)
}

// resolveEnvironment locks requirements in dir with uv and returns the
// exported requirements and, when sbom is set, uv's CycloneDX export.
func resolveEnvironment(ctx context.Context, opts LockOptions, dir string, requirements []string, sbom bool) ([]lockedRequirement, []byte, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "pyproject.toml"), []byte(pyproject(requirements, opts.Python)), 0o644); err != nil {
		return nil, nil, err
	}
	if _, err := opts.Run(ctx, dir, opts.Env, opts.UV, "lock", "--quiet"); err != nil {
		return nil, nil, err
	}
	exported, err := opts.Run(ctx, dir, opts.Env, opts.UV, "export", "--quiet", "--frozen", "--no-emit-project", "--format", "requirements.txt", "--no-header")
	if err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "requirements.txt"), exported, 0o644); err != nil {
		return nil, nil, err
	}
	parsed, err := parseLockedRequirements(exported)
	if err != nil {
		return nil, nil, err
	}
	if !sbom {
		return parsed, nil, nil
	}
	bom, err := opts.Run(ctx, dir, opts.Env, opts.UV, "export", "--quiet", "--frozen", "--no-emit-project", "--format", "cyclonedx1.5")
	if err != nil {
		return nil, nil, err
	}
	return parsed, bom, nil
}

func pyproject(requirements []string, python string) string {
	var b strings.Builder
	b.WriteString("[project]\nname = \"rustic-app-environment\"\nversion = \"0\"\n")
	fmt.Fprintf(&b, "requires-python = %q\n", pythonSpecifier(python))
	b.WriteString("dependencies = [\n")
	for _, requirement := range requirements {
		fmt.Fprintf(&b, "  %q,\n", requirement)
	}
	b.WriteString("]\n")
	return b.String()
}

// pythonSpecifier turns "3.13" into "==3.13.*" and "3.13.13" into "==3.13.13".
func pythonSpecifier(python string) string {
	python = strings.TrimSpace(python)
	if strings.Count(python, ".") >= 2 {
		return "==" + python
	}
	return "==" + python + ".*"
}

// parseLockedRequirements splits a uv-exported requirements file into
// entries and rejects anything that isn't a hashed, pinned package.
func parseLockedRequirements(data []byte) ([]lockedRequirement, error) {
	requirements, err := lockedenv.ParseLock(data)
	if err != nil {
		return nil, fmt.Errorf("exported requirements: %w", err)
	}
	return requirements, nil
}

func renderLock(environment agentEnvironment, platform []string, requirements []lockedRequirement) []byte {
	var b strings.Builder
	b.WriteString("# Locked by forge app pack. Do not edit.\n")
	fmt.Fprintf(&b, "# Agents: %s\n", strings.Join(environment.classes, ", "))
	fmt.Fprintf(&b, "# Requirements: %s\n", strings.Join(environment.requirements, ", "))
	fmt.Fprintf(&b, "# Provided by the host, not listed: %s\n", strings.Join(platform, ", "))
	for _, requirement := range requirements {
		b.WriteString(requirement.Text)
	}
	return []byte(b.String())
}

func lockFileName(classes []string, used map[string]bool) string {
	base := classes[0]
	if i := strings.LastIndex(base, "."); i >= 0 {
		base = base[i+1:]
	}
	base = camelToKebab(base)
	if base == "" {
		base = "agent"
	}
	name := LocksDir + base + ".txt"
	for i := 2; used[name]; i++ {
		name = fmt.Sprintf("%s%s-%d.txt", LocksDir, base, i)
	}
	used[name] = true
	return name
}

func camelToKebab(name string) string {
	var b strings.Builder
	for i, r := range name {
		switch {
		case r >= 'A' && r <= 'Z':
			if i > 0 {
				prev := rune(name[i-1])
				lowerPrev := prev >= 'a' && prev <= 'z' || prev >= '0' && prev <= '9'
				// The last capital of an acronym starts a new word: LLMAgent -> llm-agent.
				acronymEnd := prev >= 'A' && prev <= 'Z' && i+1 < len(name) && name[i+1] >= 'a' && name[i+1] <= 'z'
				if lowerPrev || acronymEnd {
					b.WriteByte('-')
				}
			}
			b.WriteRune(r + ('a' - 'A'))
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "-") {
				b.WriteByte('-')
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

// installEnvironment installs dir's exported requirements into a scratch
// venv with hashes checked, proving the lock installs, and returns the venv.
func installEnvironment(ctx context.Context, opts LockOptions, dir string) (string, error) {
	venv := filepath.Join(dir, "venv")
	if _, err := opts.Run(ctx, dir, opts.Env, opts.UV, "venv", "--quiet", "--python", opts.Python, venv); err != nil {
		return "", err
	}
	if _, err := opts.Run(ctx, dir, opts.Env, opts.UV, "pip", "install", "--quiet", "--python", venvPython(venv), "--require-hashes", "-r", filepath.Join(dir, "requirements.txt")); err != nil {
		return "", err
	}
	return venv, nil
}

// venvPython is the interpreter inside a virtual environment.
func venvPython(venv string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(venv, "Scripts", "python.exe")
	}
	return filepath.Join(venv, "bin", "python")
}

// readLicenses reads License-Expression, License or licence classifiers from
// every *.dist-info/METADATA in a venv's site-packages.
func readLicenses(venv string) (map[string]string, error) {
	patterns := []string{
		filepath.Join(venv, "lib", "python*", "site-packages", "*.dist-info", "METADATA"),
		filepath.Join(venv, "Lib", "site-packages", "*.dist-info", "METADATA"),
	}
	licenses := map[string]string{}
	for _, pattern := range patterns {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			return nil, err
		}
		for _, path := range matches {
			data, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			name, license := licenseFromMetadata(data)
			if name != "" && license != "" {
				licenses[normalizePackageName(name)] = license
			}
		}
	}
	return licenses, nil
}

// licenseFromMetadata returns the package name and its licence: the SPDX
// expression if given, else a short License field, else the classifiers.
func licenseFromMetadata(data []byte) (string, string) {
	var name, expression, field string
	var classifiers []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			break // the body starts after the first blank line
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok || strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			continue
		}
		value = strings.TrimSpace(value)
		switch strings.ToLower(key) {
		case "name":
			name = value
		case "license-expression":
			expression = value
		case "license":
			field = value
		case "classifier":
			if rest, ok := strings.CutPrefix(value, "License :: "); ok {
				parts := strings.Split(rest, " :: ")
				classifiers = append(classifiers, parts[len(parts)-1])
			}
		}
	}
	switch {
	case expression != "":
		return name, expression
	case field != "" && len(field) <= 80 && !strings.Contains(field, "\n") && !strings.EqualFold(field, "UNKNOWN"):
		return name, field
	case len(classifiers) > 0:
		return name, strings.Join(classifiers, " OR ")
	}
	return name, ""
}

func localRequirement(requirements []string) string {
	for _, requirement := range requirements {
		r := strings.TrimSpace(requirement)
		if strings.HasPrefix(r, "/") || strings.HasPrefix(r, ".") || strings.HasPrefix(r, "~") ||
			strings.Contains(r, "file:") || strings.Contains(r, "\\") || filepath.IsAbs(r) {
			return r
		}
	}
	return ""
}

func stringList(value interface{}) []string {
	items, _ := value.([]interface{})
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

func uniqueSorted(values []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" && !seen[value] {
			seen[value] = true
			out = append(out, value)
		}
	}
	sort.Strings(out)
	return out
}

func contains(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}
