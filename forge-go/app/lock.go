package app

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"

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
	// Run runs a command; tests replace it. Default: exec.CommandContext.
	Run func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error)
}

// LockResult is what Lock adds to a package.
type LockResult struct {
	Set *LockSet
	// Files holds locks/*.txt and sbom.cdx.json by package path.
	Files    map[string][]byte
	Warnings []string
}

// agentEnvironment is one Python environment: the agents that share a
// requirement set.
type agentEnvironment struct {
	classes      []string
	requirements []string
}

// lockedRequirement is one entry of a uv-exported requirements file.
type lockedRequirement struct {
	name    string // normalized
	version string
	text    string // the entry's lines, including hashes
}

var (
	requirementNamePattern = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._-]*)(\[[^\]]*\])?\s*(==\s*([^\s;\\]+))?`)
	nameNormalizer         = regexp.MustCompile(`[-_.]+`)
)

// normalizePackageName applies PEP 503 normalization.
func normalizePackageName(name string) string {
	return strings.ToLower(nameNormalizer.ReplaceAllString(name, "-"))
}

// Lock resolves the Python packages each agent of pkg runs, writes one lock
// per environment without the host-provided platform packages, and builds
// the package's SBOM. host supplies registry entries the app doesn't define.
func Lock(ctx context.Context, pkg *Package, host *Host, opts LockOptions) (*LockResult, error) {
	opts = withLockDefaults(opts)
	environments, images, warnings, err := agentEnvironments(pkg, host)
	if err != nil {
		return nil, err
	}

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
		},
		Files:    map[string][]byte{},
		Warnings: warnings,
	}
	sbom := newSBOMBuilder(pkg.Manifest)

	platformDir := filepath.Join(work, "platform")
	platform, _, err := resolveEnvironment(ctx, opts, platformDir, opts.Platform, false)
	if err != nil {
		return nil, fmt.Errorf("resolve platform packages: %w", err)
	}
	platformVersions := map[string]string{}
	for _, requirement := range platform {
		platformVersions[requirement.name] = requirement.version
	}

	usedNames := map[string]bool{}
	for i, environment := range environments {
		dir := filepath.Join(work, fmt.Sprintf("env-%d", i))
		full, bom, err := resolveEnvironment(ctx, opts, dir, environment.requirements, true)
		if err != nil {
			return nil, fmt.Errorf("lock %s: %w", strings.Join(environment.classes, ", "), err)
		}
		var licenses map[string]string
		if opts.Licenses {
			licenses, err = installedLicenses(ctx, opts, dir)
			if err != nil {
				return nil, fmt.Errorf("install %s to read licences: %w", strings.Join(environment.classes, ", "), err)
			}
		}
		var app []lockedRequirement
		for _, requirement := range full {
			hostVersion, provided := platformVersions[requirement.name]
			if !provided {
				app = append(app, requirement)
				continue
			}
			if hostVersion != requirement.version {
				result.Warnings = append(result.Warnings, fmt.Sprintf(
					"%s needs %s %s, but the platform resolves %s; launch will check that they still fit",
					strings.Join(environment.classes, ", "), requirement.name, requirement.version, hostVersion))
			}
		}
		name := lockFileName(environment.classes, usedNames)
		result.Files[name] = renderLock(environment, opts.Platform, app)
		for _, class := range environment.classes {
			result.Set.Environments[class] = name
		}
		if err := sbom.addEnvironment(bom, environment.classes, platformVersions, licenses); err != nil {
			return nil, fmt.Errorf("read the SBOM for %s: %w", strings.Join(environment.classes, ", "), err)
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

// agentEnvironments groups the blueprint's uvx agents by requirement set and
// lists the container images of its docker agents.
func agentEnvironments(pkg *Package, host *Host) ([]agentEnvironment, []string, []string, error) {
	appEntries := map[string]registry.AgentRegistryEntry{}
	entries, err := pkg.RegistryEntries()
	if err != nil {
		return nil, nil, nil, err
	}
	for _, entry := range entries {
		appEntries[entry.ClassName] = entry
	}
	var hostEntries map[string]registry.AgentRegistryEntry
	if host != nil {
		hostEntries = host.Registry
	}

	byKey := map[string]*agentEnvironment{}
	var keys, images, warnings []string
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
			return nil, nil, nil, fmt.Errorf("agent class %s is not in the app's registry.yaml or the host registry, so it can't be locked", className)
		}
		switch entry.Runtime {
		case registry.RuntimeDocker:
			if entry.Image != "" && !seenImages[entry.Image] {
				seenImages[entry.Image] = true
				images = append(images, entry.Image)
			}
			continue
		case registry.RuntimeBinary:
			warnings = append(warnings, fmt.Sprintf("%s runs a host executable; it isn't locked or listed in the SBOM", className))
			continue
		}
		requirements := registry.AgentRequirements(&entry, stringList(agent["forge_extra_deps"]))
		if local := localRequirement(requirements); local != "" {
			warnings = append(warnings, fmt.Sprintf("%s uses a local dependency (%s), so it isn't locked", className, local))
			continue
		}
		normalized := uniqueSorted(requirements)
		key := strings.Join(normalized, "\x00")
		environment, ok := byKey[key]
		if !ok {
			environment = &agentEnvironment{requirements: normalized}
			byKey[key] = environment
			keys = append(keys, key)
		}
		if !contains(environment.classes, className) {
			environment.classes = append(environment.classes, className)
		}
	}
	sort.Strings(keys)
	environments := make([]agentEnvironment, 0, len(keys))
	for _, key := range keys {
		environment := byKey[key]
		sort.Strings(environment.classes)
		environments = append(environments, *environment)
	}
	sort.Strings(images)
	return environments, images, warnings, nil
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
// entries. Each entry starts on an unindented line; hashes and comments
// that follow on indented lines belong to it.
func parseLockedRequirements(data []byte) ([]lockedRequirement, error) {
	var out []lockedRequirement
	var current *lockedRequirement
	flush := func() {
		if current != nil {
			current.text = strings.TrimRight(current.text, "\n") + "\n"
			out = append(out, *current)
			current = nil
		}
	}
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		indented := strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")
		if !indented && strings.HasPrefix(trimmed, "#") {
			flush()
			continue
		}
		if indented {
			if current != nil && !strings.HasPrefix(trimmed, "#") {
				current.text += line + "\n"
			}
			continue
		}
		flush()
		if strings.HasPrefix(trimmed, "-") {
			return nil, fmt.Errorf("unexpected option in exported requirements: %s", trimmed)
		}
		match := requirementNamePattern.FindStringSubmatch(trimmed)
		if match == nil || match[4] == "" {
			return nil, fmt.Errorf("exported requirement %q is not pinned with ==", trimmed)
		}
		current = &lockedRequirement{name: normalizePackageName(match[1]), version: match[4], text: line + "\n"}
	}
	flush()
	for _, requirement := range out {
		if !strings.Contains(requirement.text, "--hash=") {
			return nil, fmt.Errorf("exported requirement %s has no hashes", requirement.name)
		}
	}
	return out, nil
}

func renderLock(environment agentEnvironment, platform []string, requirements []lockedRequirement) []byte {
	var b strings.Builder
	b.WriteString("# Locked by forge app pack. Do not edit.\n")
	fmt.Fprintf(&b, "# Agents: %s\n", strings.Join(environment.classes, ", "))
	fmt.Fprintf(&b, "# Requirements: %s\n", strings.Join(environment.requirements, ", "))
	fmt.Fprintf(&b, "# Provided by the host, not listed: %s\n", strings.Join(platform, ", "))
	for _, requirement := range requirements {
		b.WriteString(requirement.text)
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

// installedLicenses installs dir's exported requirements into a scratch venv
// with hashes checked and reads each package's licence from its metadata.
func installedLicenses(ctx context.Context, opts LockOptions, dir string) (map[string]string, error) {
	venv := filepath.Join(dir, "venv")
	if _, err := opts.Run(ctx, dir, opts.Env, opts.UV, "venv", "--quiet", "--python", opts.Python, venv); err != nil {
		return nil, err
	}
	if _, err := opts.Run(ctx, dir, opts.Env, opts.UV, "pip", "install", "--quiet", "--python", venvPython(venv), "--require-hashes", "-r", filepath.Join(dir, "requirements.txt")); err != nil {
		return nil, err
	}
	return readLicenses(venv)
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
