package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/registry"
)

// packagedAppLLMImplementation binds the chat template's llm need to LiteLLM,
// as the store's implementation does. Its package isn't in the app's locks,
// so a launch installs it on top of the locked packages, under constraints.
// The preset needs no API key: the test starts the agents and sends nothing.
const packagedAppLLMImplementation = `id: com.example.e2e-litellm-chat
version: 1.0.0
display_name: LiteLLM chat model
publisher: Forge e2e
description: Chat models through LiteLLM, for the packaged app test.
class_name: rustic_ai.litellm.agent_ext.llm.LiteLLMResolver
provided_type: rustic_ai.core.guild.agent_ext.depends.llm.llm.LLM
package: rusticai-litellm==1.5.2
capabilities:
- chat
properties_schema:
  type: object
  properties:
    model:
      type: string
  required: [model]
presets:
- id: llm
  display_name: E2E chat model
  provider: openai
  capabilities:
  - chat
  properties:
    model: openai/gpt-4o-mini
`

// packagedAppFilesystemImplementation serves the assistant's filesystem
// need from the local disk, as the store's implementation does.
const packagedAppFilesystemImplementation = `id: com.example.e2e-filesystem-local
version: 1.0.0
display_name: Local filesystem
publisher: Forge e2e
description: Files in a folder on this computer, for the packaged app test.
class_name: rustic_ai.core.guild.agent_ext.depends.filesystem.FileSystemResolver
provided_type: fsspec.implementations.dirfs.DirFileSystem
capabilities:
- filesystem
properties_schema:
  type: object
  properties:
    path_base:
      type: string
    protocol:
      type: string
    storage_options:
      type: object
    asynchronous:
      type: boolean
  required: [path_base, protocol, storage_options]
presets:
- id: filesystem
  display_name: Local filesystem
  provider: builtin
  capabilities:
  - filesystem
  properties:
    path_base: /
    protocol: file
    storage_options:
      auto_mkdir: true
    asynchronous: true
`

// TestE2E_PackagedAppWithResolverLaunches packs the chat template with its
// locks, installs it into a Forge whose home has a space in its path (as
// Studio's does on macOS) and launches a guild from it. The assistant's llm
// need brings a resolver package, so its locked environment installs that
// package under constraints: the path Studio 0.11.0's launches failed on.
func TestE2E_PackagedAppWithResolverLaunches(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping packaged app e2e test in short mode")
	}
	binPath := requireE2EForgeBin(t)
	cwd, err := os.Getwd()
	require.NoError(t, err)
	forgeRoot := filepath.Clean(filepath.Join(cwd, "..", ".."))

	home, err := os.UserHomeDir()
	require.NoError(t, err)
	require.Contains(t, home, " ", "Forge's home must have a space in its path for this test")

	work := filepath.Join(t.TempDir(), "packaged app")
	implementations := filepath.Join(work, "implementations")
	require.NoError(t, os.MkdirAll(implementations, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(implementations, "com.example.e2e-litellm-chat.yaml"), []byte(packagedAppLLMImplementation), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(implementations, "com.example.e2e-filesystem-local.yaml"), []byte(packagedAppFilesystemImplementation), 0o644))

	forgeCLI := func(timeout time.Duration, args ...string) []byte {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, binPath, args...)
		cmd.Dir = work
		cmd.Env = append(os.Environ(), "FORGE_IMPLEMENTATIONS_DIR="+implementations)
		out, err := cmd.Output()
		stderr := ""
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			stderr = string(exitErr.Stderr)
		}
		require.NoError(t, err, "forge %s\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), out, stderr)
		return out
	}

	// This commit's forge-python, built as a wheel, serves rusticai-forge at
	// this Forge's version, so the test runs the code under test and works
	// before that version is published. Pack locks the platform packages
	// with hashes, which uv records only when the index gives them, so the
	// wheel is served from a flat index that does, as PyPI does.
	wheels := filepath.Join(work, "forge wheels")
	build := exec.Command(registry.ResolveUVCommand(), "build", "--wheel", "--quiet", "--out-dir", wheels)
	build.Dir = filepath.Join(forgeRoot, "forge-python")
	out, err := build.CombinedOutput()
	require.NoError(t, err, "build the forge-python wheel: %s", out)
	built, err := filepath.Glob(filepath.Join(wheels, "*.whl"))
	require.NoError(t, err)
	require.Len(t, built, 1)
	wheel, err := os.ReadFile(built[0])
	require.NoError(t, err)
	name := filepath.Base(built[0])
	index := fmt.Sprintf("<html><body><a href=\"%s#sha256=%x\">%s</a></body></html>\n", name, sha256.Sum256(wheel), name)
	require.NoError(t, os.WriteFile(filepath.Join(wheels, "index.html"), []byte(index), 0o644))
	wheelIndex := httptest.NewServer(http.FileServer(http.Dir(wheels)))
	t.Cleanup(wheelIndex.Close)
	t.Setenv("UV_FIND_LINKS", wheelIndex.URL+"/")

	source := filepath.Join(work, "chat app")
	forgeCLI(time.Minute, "app", "init", source, "--id", "com.example.e2e-chat", "--name", "E2E Chat")
	pkg := filepath.Join(work, "e2e chat.rustic")
	forgeCLI(10*time.Minute, "app", "pack", source, "--no-licenses", "--output", pkg)

	server := startSingleProcessForgeServer(t, binPath, forgeRoot, "", "--implementations-dir", implementations)
	installed := forgeCLI(2*time.Minute, "app", "install", pkg, "--server", server.publicBase, "--json")
	var install struct {
		BlueprintID string `json:"blueprint_id"`
	}
	require.NoError(t, json.Unmarshal(installed, &install), "install response: %s", installed)
	require.NotEmpty(t, install.BlueprintID, "install response: %s", installed)

	// The organization's profiles and its filesystem binding, as Studio saves
	// them when the user picks a model and when Forge is set up.
	client := &http.Client{Timeout: 30 * time.Second}
	put := func(path string, payload interface{}) {
		t.Helper()
		encoded, err := json.Marshal(payload)
		require.NoError(t, err)
		request, err := http.NewRequest(http.MethodPut,
			fmt.Sprintf("%s%s?organization_id=%s", server.rusticBase, path, defaultOrganizationID), bytes.NewReader(encoded))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		response, err := client.Do(request)
		require.NoError(t, err)
		body, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		require.Contains(t, []int{http.StatusOK, http.StatusCreated}, response.StatusCode, "PUT %s: %s", path, body)
	}
	put("/catalog/dependency-profiles/llm", map[string]interface{}{
		"display_name":      "E2E chat model",
		"implementation_id": "com.example.e2e-litellm-chat",
		"preset":            "llm",
	})
	put("/catalog/dependency-profiles/filesystem", map[string]interface{}{
		"display_name":      "Local filesystem",
		"implementation_id": "com.example.e2e-filesystem-local",
		"preset":            "filesystem",
		"properties": map[string]interface{}{
			"path_base":       filepath.Join(work, "agent files"),
			"protocol":        "file",
			"storage_options": map[string]interface{}{"auto_mkdir": true},
			"asynchronous":    true,
		},
	})
	put("/catalog/dependency-bindings", map[string]interface{}{
		"level":         "org",
		"key":           "filesystem",
		"provided_type": "fsspec.implementations.dirfs.DirFileSystem",
		"profile_id":    "filesystem",
	})
	// The chat template's model field is left empty, so the assistant takes
	// the organization's default model.
	put("/catalog/dependency-bindings", map[string]interface{}{
		"level":         "org",
		"key":           "llm",
		"provided_type": "rustic_ai.core.guild.agent_ext.depends.llm.llm.LLM",
		"profile_id":    "llm",
	})

	guildID := launchGuildFromBlueprint(t, client, server.rusticBase, install.BlueprintID, "Packaged Chat")

	// The manager and the assistant must both start; the assistant runs from
	// its locked environment with the resolver package installed on top.
	rdb := redis.NewClient(&redis.Options{Addr: server.redisAddr})
	defer func() { _ = rdb.Close() }()
	var statuses map[string]agentStatusSnapshot
	failed := ""
	err = waitFor(10*time.Minute, time.Second, func() error {
		var err error
		statuses, err = loadGuildAgentStatuses(context.Background(), rdb, guildID)
		if err != nil {
			return err
		}
		manager, assistant := false, false
		for agentID, status := range statuses {
			if status.State == "failed" {
				failed = agentID
				return nil
			}
			if status.State != "running" || status.PID <= 0 {
				continue
			}
			switch {
			case agentID == guildID+"#manager_agent":
				manager = true
			case strings.Contains(agentID, "assistant"):
				assistant = true
			}
		}
		if !manager || !assistant {
			return fmt.Errorf("agents not yet running: %v", statuses)
		}
		return nil
	})
	require.NoError(t, err)
	require.Empty(t, failed, "agent %s failed to start: %v", failed, statuses)
	for _, status := range statuses {
		if group, err := syscall.Getpgid(status.PID); err == nil {
			server.agentProcessGroups = append(server.agentProcessGroups, group)
		}
	}
}
