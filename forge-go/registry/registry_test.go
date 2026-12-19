package registry

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/oauth"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/version"
	"github.com/stretchr/testify/require"
)

func TestParseRegistry(t *testing.T) {
	t.Setenv("FORGE_PYTHON_PKG", "")
	yml := `entries:
  - id: RouterAgent
    class_name: "rustic_ai.core.agents.system.router_agent.RouterAgent"
    description: "Handles dynamic message routing between agents"
    runtime: "uvx"
    package: "rusticai-core"
  - id: TestEchoAgent
    class_name: "rustic_ai.core.test.echo.EchoAgent"
    description: "Test binary entry"
    runtime: "binary"
    executable: "python"
    args: ["-m", "test.echo"]`

	tmp := t.TempDir()
	path := filepath.Join(tmp, "registry.yaml")
	if err := os.WriteFile(path, []byte(yml), 0644); err != nil {
		t.Fatal(err)
	}

	reg, err := Load(path, nil)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	// 1. Lookup known uvx class
	entry1, err := reg.Lookup("rustic_ai.core.agents.system.router_agent.RouterAgent")
	if err != nil {
		t.Fatalf("Expected to find entry1, got: %v", err)
	}
	if entry1.ID != "RouterAgent" || entry1.Runtime != RuntimeUVX || entry1.Package != "rusticai-core" {
		t.Errorf("Unexpected entry1 fields: %+v", entry1)
	}

	// 2. Resolve uvx command, pinned to the default Python
	t.Setenv("FORGE_UV_PYTHON", "")
	cmd1 := ResolveCommand(entry1, nil)
	if len(cmd1) != 10 || filepath.Base(cmd1[0]) != uvxExecutableName() || cmd1[1] != "--python" || cmd1[2] != DefaultUVPython || cmd1[3] != "--with" || cmd1[4] != "rusticai-forge=="+version.Version || cmd1[5] != "--with" || cmd1[6] != "rusticai-core" || cmd1[7] != "python" {
		t.Errorf("Unexpected uvx command resolution: %v", cmd1)
	}

	// 3. Lookup known binary class
	entry2, err := reg.Lookup("rustic_ai.core.test.echo.EchoAgent")
	if err != nil {
		t.Fatalf("Expected to find entry2, got: %v", err)
	}
	if entry2.Runtime != RuntimeBinary || entry2.Executable != "python" {
		t.Errorf("Unexpected entry2 fields: %+v", entry2)
	}

	// 4. Resolve binary command
	cmd2 := ResolveCommand(entry2, nil)
	if len(cmd2) != 3 || cmd2[0] != "python" || cmd2[1] != "-m" || cmd2[2] != "test.echo" {
		t.Errorf("Unexpected binary command resolution: %v", cmd2)
	}

	// 5. Lookup unknown class
	_, err = reg.Lookup("nonexistent.Agent")
	if err == nil {
		t.Fatal("Expected error looking up unknown class, got nil")
	}
}

// TestBundledRegistryIsPlatformOnlyWithNeeds checks Studio's host registry:
// platform classes only, each with the needs its class declares. The
// catalog (agents.json) lists the dependencies rustic-ai's AgentRegistry
// records per class; every one must be a need of the class's entry, with
// the same type and scope.
func TestBundledRegistryIsPlatformOnlyWithNeeds(t *testing.T) {
	t.Setenv(OverridesEnv, filepath.Join(t.TempDir(), "overrides.yaml"))
	t.Setenv("FORGE_APPS_DIR", t.TempDir())
	reg, err := Load(filepath.Join("..", "conf", "forge-agent-registry.yaml"), nil)
	if err != nil {
		t.Fatalf("Load bundled registry: %v", err)
	}
	entries := reg.PlatformEntries()
	if len(entries) == 0 {
		t.Fatal("the bundled registry has no platform entries")
	}
	data, err := os.ReadFile(filepath.Join("..", "conf", "agents.json"))
	if err != nil {
		t.Fatal(err)
	}
	var catalog map[string]struct {
		AgentDependencies []struct {
			Key          string `json:"dependency_key"`
			RequiredType string `json:"required_type"`
			GuildLevel   bool   `json:"guild_level"`
			OrgLevel     bool   `json:"org_level"`
		} `json:"agent_dependencies"`
	}
	if err := json.Unmarshal(data, &catalog); err != nil {
		t.Fatal(err)
	}
	for className, agent := range catalog {
		entry, ok := entries[className]
		if !ok {
			t.Errorf("%s is in agents.json but not in the registry", className)
			continue
		}
		for _, dep := range agent.AgentDependencies {
			scope := ScopeAgent
			switch {
			case dep.OrgLevel:
				scope = ScopeOrg
			case dep.GuildLevel:
				scope = ScopeGuild
			}
			found := false
			for _, need := range entry.Needs {
				if need.Key == dep.Key && need.Type == dep.RequiredType && containsString(need.Scopes, scope) {
					found = true
				}
			}
			if !found {
				t.Errorf("%s declares %s (%s, %s scope), but its registry entry's needs don't: %+v", className, dep.Key, dep.RequiredType, scope, entry.Needs)
			}
		}
	}
	for className := range entries {
		if _, ok := catalog[className]; !ok {
			t.Errorf("%s is in the registry but not in agents.json", className)
		}
	}
}

func TestLoadRefusesNonPlatformHostEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.yaml")
	yml := "entries:\n  - id: P\n    class_name: rustic_ai.core.agents.P\n    runtime: uvx\n" +
		"  - id: LLM\n    class_name: rustic_ai.llm_agent.llm_agent.LLMAgent\n    runtime: uvx\n    package: rusticai-llm-agent\n"
	if err := os.WriteFile(path, []byte(yml), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Load(path, nil)
	if err == nil || !strings.Contains(err.Error(), "platform entries only") || !strings.Contains(err.Error(), "rustic_ai.llm_agent.llm_agent.LLMAgent") {
		t.Fatalf("err = %v", err)
	}
}

func TestResolveUVXCommand_PrefersBundledBinary(t *testing.T) {
	origExecLookPath := execLookPath
	origCurrentExecutablePath := currentExecutablePath
	defer func() {
		execLookPath = origExecLookPath
		currentExecutablePath = origCurrentExecutablePath
	}()

	tmpDir := t.TempDir()
	bundledForge := filepath.Join(tmpDir, "forge")
	bundledUVX := filepath.Join(tmpDir, uvxExecutableName())
	if err := os.WriteFile(bundledUVX, []byte(""), 0755); err != nil {
		t.Fatal(err)
	}

	execLookPath = func(file string) (string, error) {
		return "", exec.ErrNotFound
	}
	currentExecutablePath = func() (string, error) {
		return bundledForge, nil
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("FORGE_UVX_PATH", filepath.Join(t.TempDir(), "missing-uvx"))

	if got := ResolveUVXCommand(); got != bundledUVX {
		t.Fatalf("expected bundled uvx path %q, got %q", bundledUVX, got)
	}
}

func TestResolveUVXCommand_UsesConfiguredFallback(t *testing.T) {
	origExecLookPath := execLookPath
	origCurrentExecutablePath := currentExecutablePath
	defer func() {
		execLookPath = origExecLookPath
		currentExecutablePath = origCurrentExecutablePath
	}()

	tmpDir := t.TempDir()
	configuredUVX := filepath.Join(tmpDir, "custom-uvx")
	if err := os.WriteFile(configuredUVX, []byte(""), 0755); err != nil {
		t.Fatal(err)
	}

	execLookPath = func(file string) (string, error) {
		return "", exec.ErrNotFound
	}
	currentExecutablePath = func() (string, error) {
		return filepath.Join(tmpDir, "forge"), nil
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("FORGE_UVX_PATH", configuredUVX)

	if got := ResolveUVXCommand(); got != configuredUVX {
		t.Fatalf("expected configured uvx path %q, got %q", configuredUVX, got)
	}
}

// A provider the host file doesn't define may be one an organization added
// (oauth-providers.md §4), so it no longer fails the load: launches check it
// at preflight. A scope a host provider doesn't allow is logged, not fatal.
func TestLoadKeepsEntriesWithUnknownOAuthProviderOrScope(t *testing.T) {
	yml := `entries:
  - id: AgentA
    class_name: "rustic_ai.core.test.AgentA"
    runtime: "binary"
    executable: "python"
    requirements:
      oauth:
        - provider: "github"
          env: "GITHUB_TOKEN"
          scopes: ["repo"]
  - id: AgentB
    class_name: "rustic_ai.core.test.AgentB"
    runtime: "binary"
    executable: "python"
    requirements:
      oauth:
        - provider: "dragonscale"
          env: "OPENAI_API_KEY"`

	tmp := t.TempDir()
	path := filepath.Join(tmp, "registry.yaml")
	if err := os.WriteFile(path, []byte(yml), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := &oauth.ProvidersConfig{
		Providers: map[string]oauth.ProviderConfig{
			"github": {},
		},
	}
	mgr := oauth.NewManager(cfg)
	reg, err := Load(path, mgr)
	require.NoError(t, err)
	for _, class := range []string{"rustic_ai.core.test.AgentA", "rustic_ai.core.test.AgentB"} {
		_, err := reg.Lookup(class)
		require.NoError(t, err, class)
	}
	// The host provider with an undeclared scope is not activated.
	require.False(t, mgr.ProviderExists("org1", "github"))
}

// One need with a scope its provider doesn't allow never hides another
// need's provider, whatever order the entries come in.
func TestValidateOAuthActivatesEveryValidNeed(t *testing.T) {
	cfg := &oauth.ProvidersConfig{Providers: map[string]oauth.ProviderConfig{
		"github": {Scopes: []string{"repo"}},
		"slack":  {Scopes: []string{"chat:write"}},
		"notion": {Scopes: []string{"read"}},
	}}
	for i := 0; i < 20; i++ {
		mgr := oauth.NewManager(cfg)
		err := validateOAuth(map[string]AgentRegistryEntry{
			"a.A": {ID: "A", Requirements: protocol.CredentialRequirements{OAuth: []protocol.OAuthNeed{{Provider: "github", Scopes: []string{"admin"}}}}},
			"b.B": {ID: "B", Requirements: protocol.CredentialRequirements{OAuth: []protocol.OAuthNeed{
				{Provider: "slack", Scopes: []string{"bad"}}, {Provider: "notion", Scopes: []string{"read"}},
			}}},
			"c.C": {ID: "C", Requirements: protocol.CredentialRequirements{OAuth: []protocol.OAuthNeed{{Provider: "slack", Scopes: []string{"chat:write"}}}}},
		}, mgr)
		require.Error(t, err)
		require.ErrorContains(t, err, `"A"`)
		require.ErrorContains(t, err, `"B"`)
		require.True(t, mgr.ProviderExists("org1", "notion"))
		require.True(t, mgr.ProviderExists("org1", "slack"))
		require.False(t, mgr.ProviderExists("org1", "github"))
	}
}

func TestLoadRejectsInvalidCredentialRequirementShapes(t *testing.T) {
	tests := []struct {
		name        string
		requirement string
		want        string
	}{
		{name: "scalar secret", requirement: "secrets: [OPENAI_API_KEY]", want: "must be an object"},
		{name: "unknown field", requirement: "secrets: [{key: OPENAI_API_KEY, target: OPENAI_API_KEY}]", want: `field "target" is not allowed`},
		{name: "invalid environment", requirement: "secrets: [{key: OPENAI_API_KEY, env: invalid-name}]", want: "not a valid environment variable name"},
		{name: "duplicate secret", requirement: "secrets: [{key: OPENAI_API_KEY}, {key: OPENAI_API_KEY}]", want: "duplicate key"},
		{name: "OAuth environment required", requirement: "oauth: [{provider: google}]", want: "not a valid environment variable name"},
		{name: "invalid OAuth scope", requirement: "oauth: [{provider: google, env: GOOGLE_TOKEN, scopes: ['scope with spaces']}]", want: "scopes[0] is invalid"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "registry.yaml")
			yml := "entries:\n  - id: Agent\n    class_name: rustic_ai.core.test.Agent\n    runtime: binary\n    requirements:\n      " + test.requirement + "\n"
			require.NoError(t, os.WriteFile(path, []byte(yml), 0o600))
			_, err := Load(path, nil)
			require.ErrorContains(t, err, test.want)
		})
	}
}

func TestValidate_NilManagerIsNoop(t *testing.T) {
	yml := `entries:
  - id: AgentA
    class_name: "rustic_ai.core.test.AgentA"
    runtime: "binary"
    executable: "python"
    requirements:
      oauth:
        - provider: "github"
          env: "GITHUB_TOKEN"`

	tmp := t.TempDir()
	path := filepath.Join(tmp, "registry.yaml")
	if err := os.WriteFile(path, []byte(yml), 0644); err != nil {
		t.Fatal(err)
	}

	reg, err := Load(path, nil)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	if _, err := reg.Lookup("rustic_ai.core.test.AgentA"); err != nil {
		t.Errorf("Load(nil) should be a no-op; AgentA should still be present: %v", err)
	}
}

func TestValidate_NoOAuthEntryUnaffected(t *testing.T) {
	yml := `entries:
  - id: AgentA
    class_name: "rustic_ai.core.test.AgentA"
    runtime: "binary"
    executable: "python"`

	tmp := t.TempDir()
	path := filepath.Join(tmp, "registry.yaml")
	if err := os.WriteFile(path, []byte(yml), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := &oauth.ProvidersConfig{}
	mgr := oauth.NewManager(cfg)
	reg, err := Load(path, mgr)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	if _, err := reg.Lookup("rustic_ai.core.test.AgentA"); err != nil {
		t.Errorf("Agent with no oauth needs should not be removed: %v", err)
	}
}

func TestGetUVReleaseURL(t *testing.T) {
	url, dir, err := getUVReleaseURL()
	if err != nil {
		// Only fail if we are on one of the supported archs
		t.Logf("getUVReleaseURL returned error (may be unsupported arch): %v", err)
	} else {
		if url == "" || dir == "" {
			t.Errorf("Expected non-empty URL and dir, got url=%q, dir=%q", url, dir)
		}
		t.Logf("URL: %s, Dir: %s", url, dir)
	}
}

// TestResolveCommand_ForgeExtraDeps covers the per-agent package requirements declared via
// AgentSpec.ForgeExtraDeps, including how they interact with the guild-wide
// FORGE_EXTRA_DEPS environment variable.
func TestResolveCommand_ForgeExtraDeps(t *testing.T) {
	t.Setenv("FORGE_PYTHON_PKG", "")
	entry := &AgentRegistryEntry{Runtime: RuntimeUVX, Package: "rusticai-core"}
	forgePkg := forgePythonPackage()

	withArgs := func(cmd []string) []string {
		var deps []string
		for i := 0; i < len(cmd)-1; i++ {
			if cmd[i] == "--with" {
				deps = append(deps, cmd[i+1])
			}
		}
		return deps
	}
	equal := func(a, b []string) bool {
		if len(a) != len(b) {
			return false
		}
		for i := range a {
			if a[i] != b[i] {
				return false
			}
		}
		return true
	}

	t.Run("nil is a no-op", func(t *testing.T) {
		t.Setenv("FORGE_EXTRA_DEPS", "")
		base := ResolveCommand(entry, nil)
		if got := ResolveCommand(entry, []string{}); !equal(base, got) {
			t.Errorf("empty slice changed the command: %v vs %v", base, got)
		}
		if want := []string{forgePkg, "rusticai-core"}; !equal(withArgs(base), want) {
			t.Errorf("unexpected baseline deps: %v", withArgs(base))
		}
	})

	t.Run("spec deps are installed", func(t *testing.T) {
		t.Setenv("FORGE_EXTRA_DEPS", "")
		cmd := ResolveCommand(entry, []string{"rusticai-pandas-analyst"})
		want := []string{forgePkg, "rusticai-pandas-analyst", "rusticai-core"}
		if got := withArgs(cmd); !equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})

	t.Run("entries are trimmed and comma-separated values split", func(t *testing.T) {
		t.Setenv("FORGE_EXTRA_DEPS", "")
		cmd := ResolveCommand(entry, []string{"  rusticai-pandas-analyst  ", "a, b ,, c", ""})
		want := []string{forgePkg, "rusticai-pandas-analyst", "a", "b", "c", "rusticai-core"}
		if got := withArgs(cmd); !equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})

	t.Run("env and spec deps coexist", func(t *testing.T) {
		t.Setenv("FORGE_EXTRA_DEPS", "rusticai-nats")
		cmd := ResolveCommand(entry, []string{"rusticai-pandas-analyst"})
		want := []string{forgePkg, "rusticai-nats", "rusticai-pandas-analyst", "rusticai-core"}
		if got := withArgs(cmd); !equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})

	t.Run("ignored for non-uvx runtimes", func(t *testing.T) {
		binEntry := &AgentRegistryEntry{Runtime: RuntimeBinary, Executable: "python", Args: []string{"-m", "x"}}
		cmd := ResolveCommand(binEntry, []string{"rusticai-pandas-analyst"})
		if len(withArgs(cmd)) != 0 {
			t.Errorf("binary runtime should not receive --with args: %v", cmd)
		}
	})
}

func TestForgePythonPackageUsesExactReleaseAndAllowsOverride(t *testing.T) {
	t.Setenv("FORGE_PYTHON_PKG", "")
	require.Equal(t, "rusticai-forge=="+version.Version, forgePythonPackage())

	localWheel := "/tmp/rusticai_forge-0.7.7-py3-none-any.whl"
	t.Setenv("FORGE_PYTHON_PKG", "  "+localWheel+"  ")
	require.Equal(t, localWheel, forgePythonPackage())
}

func TestDependencyRequirementsIncludesSystemBaselineAndAgentInputs(t *testing.T) {
	t.Setenv("FORGE_PYTHON_PKG", "rusticai-forge==1.2.3")
	t.Setenv("FORGE_EXTRA_DEPS", "global-a,global-b")
	entry := &AgentRegistryEntry{Runtime: RuntimeUVX, Package: "agent-package", WithDependencies: []string{"with-package"}}
	got := DependencyRequirements(entry, []string{"spec-a,spec-b"})
	want := []string{"rusticai-forge==1.2.3", "rusticai-core>=1.5.7", "with-package", "global-a", "global-b", "spec-a", "spec-b", "agent-package"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("requirements = %v, want %v", got, want)
	}
}

func TestPlatformRequirementsPinCoreFloor(t *testing.T) {
	want := "rusticai-core>=" + protocol.MaxCoreFieldFloor()
	if got := PlatformRequirements(); len(got) != 2 || got[1] != want {
		t.Fatalf("PlatformRequirements() = %v, want the core floor %s", got, want)
	}
}

// forge-python's core requirement carries the same floor as
// PlatformRequirements, so the runner never installs a core below it.
func TestForgePythonCoreFloorMatchesPlatformRequirements(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "forge-python", "pyproject.toml"))
	if err != nil {
		t.Fatal(err)
	}
	match := regexp.MustCompile(`"rusticai-core>=([0-9][0-9A-Za-z.]*)[,"]`).FindSubmatch(data)
	if match == nil {
		t.Fatal("forge-python/pyproject.toml has no rusticai-core>= requirement")
	}
	if got, want := string(match[1]), protocol.MaxCoreFieldFloor(); got != want {
		t.Fatalf("forge-python requires rusticai-core>=%s, PlatformRequirements requires >=%s", got, want)
	}
}

func TestUVPythonDefaultsToSupportedVersion(t *testing.T) {
	t.Setenv("FORGE_UV_PYTHON", "")
	if got := UVPython(); got != DefaultUVPython {
		t.Errorf("UVPython() with FORGE_UV_PYTHON unset = %q, want %q", got, DefaultUVPython)
	}

	t.Setenv("FORGE_UV_PYTHON", " >=3.13,<3.14 ")
	if got := UVPython(); got != ">=3.13,<3.14" {
		t.Errorf("UVPython() = %q, want the FORGE_UV_PYTHON value", got)
	}
}

func TestAddHostExtraDepsAppendsOnce(t *testing.T) {
	t.Setenv("FORGE_EXTRA_DEPS", "")
	AddHostExtraDeps("rusticai-redis")
	if got := os.Getenv("FORGE_EXTRA_DEPS"); got != "rusticai-redis" {
		t.Fatalf("FORGE_EXTRA_DEPS = %q, want rusticai-redis", got)
	}

	t.Setenv("FORGE_EXTRA_DEPS", "pandas, rusticai-redis")
	AddHostExtraDeps("rusticai-redis", "numpy")
	if got := os.Getenv("FORGE_EXTRA_DEPS"); got != "pandas, rusticai-redis,numpy" {
		t.Fatalf("FORGE_EXTRA_DEPS = %q, want pandas, rusticai-redis,numpy", got)
	}

	entry := &AgentRegistryEntry{Runtime: RuntimeUVX, Package: "rusticai-core"}
	found := false
	for _, requirement := range DependencyRequirements(entry, nil) {
		found = found || requirement == "rusticai-redis"
	}
	if !found {
		t.Fatalf("DependencyRequirements does not include the host's rusticai-redis")
	}
}
