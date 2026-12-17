package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/agentlog"
	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/infraevents"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/lockedenv"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/secrets"
	"github.com/rustic-ai/forge/forge-go/uvfailure"
)

// The recorded uv outputs (uvfailure/testdata) and the cause each shows.
var uvFixtures = map[string]launchevents.Cause{
	"not_found":           launchevents.CauseDependencyUnresolvable,
	"no_matching_version": launchevents.CauseDependencyUnresolvable,
	"no_matching_range":   launchevents.CauseDependencyUnresolvable,
	"conflict":            launchevents.CauseDependencyUnresolvable,
	"build_failure":       launchevents.CauseDependencyUnresolvable,
	"hash_mismatch":       launchevents.CausePackageMismatch,
	"no_platform_wheel":   launchevents.CauseDependencyUnresolvable,
	"no_python_version":   launchevents.CauseDependencyUnresolvable,
	"disk_full":           launchevents.CauseDiskFull,
	"connection_refused":  launchevents.CauseNetwork,
	"dns":                 launchevents.CauseNetwork,
	"timeout":             launchevents.CauseTimeout,
	"service_unavailable": launchevents.CauseServiceError,
	"too_many_requests":   launchevents.CauseServiceError,
}

func readUVFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "uvfailure", "testdata", name+".txt"))
	require.NoError(t, err)
	return string(data)
}

// prepareHandler is a node whose uv fails as run says, with its response queue.
func prepareHandler(t *testing.T, registryYAML string, run func(context.Context, string, []string, []string) error, opts ...HandlerOption) (*ControlQueueHandler, *redis.Client) {
	t.Helper()
	mr, err := miniredis.Run()
	require.NoError(t, err)
	t.Cleanup(mr.Close)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	reg := loadTestRegistry(t, registryYAML)
	publisher, err := infraevents.NewPublisher(newRecordingEventBackend())
	require.NoError(t, err)
	prewarmer, err := dependencies.NewCoordinator(dependencies.Config{
		Context: ctx, Registry: reg, Publisher: publisher, NodeID: "node-a", Workers: 1,
		UVXPath: "uvx", UVPath: "uv", Python: "3.13", UVVersion: "uvx 1", Run: run,
	})
	require.NoError(t, err)
	handler := NewControlQueueHandler(
		NewRedisControlTransport(rdb), reg, secrets.NewEnvSecretProvider(), newOrderTrackingSupervisor(), nil,
		append([]HandlerOption{WithNodeID("node-a"), WithInfraEventPublisher(publisher), WithDependencyPrewarmer(prewarmer)}, opts...)...,
	)
	return handler, rdb
}

func prepareResponse(t *testing.T, rdb *redis.Client, requestID string) protocol.PrepareRuntimeResponse {
	t.Helper()
	res, err := rdb.BRPop(context.Background(), 2*time.Second, "forge:control:response:"+requestID).Result()
	require.NoError(t, err)
	var response protocol.PrepareRuntimeResponse
	require.NoError(t, json.Unmarshal([]byte(res[1]), &response))
	return response
}

const workerRegistry = `entries:
  - id: Worker
    class_name: "rustic_ai.core.test.Worker"
    runtime: uvx
    package: test-package
`

// Every recorded uv failure reaches the server with its cause, verdict, stage, message and uv's
// lines, and the error's text as before.
func TestPrepareRuntime_CarriesEachUVFailure(t *testing.T) {
	for name, cause := range uvFixtures {
		t.Run(name, func(t *testing.T) {
			output := readUVFixture(t, name)
			handler, rdb := prepareHandler(t, workerRegistry, func(_ context.Context, executable string, _ []string, _ []string) error {
				if executable == "uv" {
					return nil
				}
				return uvfailure.New(errors.New("exit status 1"), output, "tail", nil)
			})
			handler.handlePrepareRuntime(context.Background(), &protocol.PrepareRuntimeRequest{
				RequestID: "env-" + name, GuildID: "g1", Kind: protocol.PrepareRuntimeAgentEnvironment,
				AgentSpec: protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.core.test.Worker"},
			})
			response := prepareResponse(t, rdb, "env-"+name)
			assert.False(t, response.Success)
			assert.Contains(t, response.Error, "exit status 1", "the text an older server logs")
			failure := response.Failure
			require.NotNil(t, failure)
			assert.Equal(t, string(launchevents.ReasonDependencyInstall), failure.Reason)
			assert.Equal(t, string(cause), failure.Cause)
			assert.Equal(t, launchevents.Verdict(launchevents.ReasonDependencyInstall, cause), failure.Terminal)
			assert.True(t, strings.HasPrefix(failure.Message, uvfailure.StagePackages), failure.Message)
			assert.Contains(t, failure.Message, agentlog.Scrub(uvfailure.Classify(output).Line))
			assert.NotEmpty(t, failure.Lines)
		})
	}
}

// Python's unit names its own stage; output nothing names ends the message with its last line.
func TestPrepareRuntime_PythonStageAndFallbackMessage(t *testing.T) {
	handler, rdb := prepareHandler(t, workerRegistry, func(_ context.Context, executable string, _ []string, _ []string) error {
		if executable == "uv" {
			return uvfailure.New(errors.New("exit status 2"), "downloading cpython\nerror: the mirror sent garbage\n", "", nil)
		}
		return nil
	})
	handler.handlePrepareRuntime(context.Background(), &protocol.PrepareRuntimeRequest{RequestID: "py", Kind: protocol.PrepareRuntimePython})
	failure := prepareResponse(t, rdb, "py").Failure
	require.NotNil(t, failure)
	assert.Equal(t, string(launchevents.CauseUnknown), failure.Cause)
	assert.Equal(t, "Installing Python: the mirror sent garbage", failure.Message)
	assert.Equal(t, []string{"downloading cpython", "error: the mirror sent garbage"}, failure.Lines)
}

// An app version this machine has no copy of is forge_misconfigured and final, whether the
// registry misses it or the lock is missing or isn't the installed one. A missing uv binary isn't.
func TestPrepareFailure_MissingAppIsForgeMisconfigured(t *testing.T) {
	t.Run("registry miss", func(t *testing.T) {
		handler, rdb := prepareHandler(t, workerRegistry, func(context.Context, string, []string, []string) error { return nil })
		handler.handlePrepareRuntime(context.Background(), &protocol.PrepareRuntimeRequest{
			RequestID: "miss", GuildID: "g1", Kind: protocol.PrepareRuntimeAgentEnvironment,
			AgentSpec: protocol.AgentSpec{ID: "a1", ClassName: "echo.EchoAgent", ForgeApp: &protocol.AppRef{ID: "ai.example.echo", Version: "1.2.0"}},
		})
		response := prepareResponse(t, rdb, "miss")
		require.NotNil(t, response.Failure)
		assert.Equal(t, string(launchevents.CauseForgeMisconfigured), response.Failure.Cause)
		assert.Equal(t, string(launchevents.ReasonInternalError), response.Failure.Reason)
		assert.True(t, response.Failure.Terminal)
		assert.Equal(t, "This machine has no copy of ai.example.echo 1.2.0", response.Failure.Message)
		assert.Contains(t, response.Error, "agent class not found in registry for ai.example.echo@1.2.0")
	})

	t.Run("missing lock", func(t *testing.T) {
		lock, _ := lockedTestSetup(t, false)
		path, err := lockedenv.LockPath(lock)
		require.NoError(t, err)
		require.NoError(t, os.Remove(path))
		_, err = lockedenv.Ensure(context.Background(), lock, nil)
		failure := prepareFailure(protocol.PrepareRuntimeAgentEnvironment, &dependencies.PreparationError{Err: err})
		assert.Equal(t, string(launchevents.CauseForgeMisconfigured), failure.Cause)
		assert.True(t, failure.Terminal)
		assert.Equal(t, "This machine has no copy of ai.example.chat 1.0.0", failure.Message)
	})

	t.Run("lock mismatch", func(t *testing.T) {
		lock, _ := lockedTestSetup(t, false)
		path, err := lockedenv.LockPath(lock)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, []byte("httpx==0.27.0 \\\n    --hash=sha256:bbbb\n"), 0o644))
		_, err = lockedenv.Ensure(context.Background(), lock, nil)
		failure := prepareFailure(protocol.PrepareRuntimeAgentEnvironment, err)
		assert.Equal(t, string(launchevents.CauseForgeMisconfigured), failure.Cause)
		assert.Equal(t, "This machine's copy of ai.example.chat 1.0.0 doesn't match the installed one", failure.Message)
	})

	t.Run("missing uv binary", func(t *testing.T) {
		_, err := exec.Command(filepath.Join(t.TempDir(), "uv")).Output()
		require.Error(t, err)
		failure := prepareFailure(protocol.PrepareRuntimeAgentEnvironment, uvfailure.New(err, "", "", nil))
		assert.Equal(t, string(launchevents.CauseUnknown), failure.Cause)
		assert.NotEqual(t, string(launchevents.ReasonInternalError), failure.Reason)
	})
}

// Anything else is unknown: its message is the error's last line, its lines the error's text,
// scrubbed and capped to the newest 200 lines and 64 KB.
func TestPrepareFailure_UnknownErrorAndLineCaps(t *testing.T) {
	failure := prepareFailure(protocol.PrepareRuntimeAgentEnvironment, errors.New("first\npassword=hunter2hunter2\nthe end"))
	assert.Equal(t, string(launchevents.CauseUnknown), failure.Cause)
	assert.Equal(t, "the end", failure.Message)
	assert.Equal(t, []string{"first", "password=<secret>", "the end"}, failure.Lines)

	var many []string
	for i := 0; i < 300; i++ {
		many = append(many, fmt.Sprintf("line %d", i))
	}
	failure = prepareFailure(protocol.PrepareRuntimeAgentEnvironment, errors.New(strings.Join(many, "\n")))
	require.Len(t, failure.Lines, protocol.MaxPrepareLines)
	assert.Equal(t, "line 100", failure.Lines[0], "the oldest go first")

	long := strings.Repeat("x", 1000)
	var wide []string
	for i := 0; i < 150; i++ {
		wide = append(wide, fmt.Sprintf("%03d %s", i, long))
	}
	failure = prepareFailure(protocol.PrepareRuntimeAgentEnvironment, errors.New(strings.Join(wide, "\n")))
	total := 0
	for _, line := range failure.Lines {
		total += len(line)
	}
	assert.LessOrEqual(t, total, protocol.MaxPrepareLineBytes)
	assert.Equal(t, wide[len(wide)-1], failure.Lines[len(failure.Lines)-1], "the newest is kept")
}
