package control

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gocloud.dev/blob/memblob"

	"github.com/rustic-ai/forge/forge-go/agentlog"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/logstore"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/supervisor"
	"github.com/rustic-ai/forge/forge-go/uvfailure"
)

const missingPackageOutput = "  × No solution found when resolving dependencies:\n" +
	"  ╰─▶ Because nosuchpkg was not found in the package registry and you require\n" +
	"      nosuchpkg, we can conclude that your requirements are unsatisfiable.\n"

func memLogStore(t *testing.T) *logstore.Store {
	t.Helper()
	bucket := memblob.OpenBucket(nil)
	t.Cleanup(func() { _ = bucket.Close() })
	return logstore.New(bucket, "mem://logs")
}

// A package that doesn't exist fails the launch on its first attempt with its cause and the line
// naming it, and uv's output is in the launch's lines, written to the log store under the chat's
// organization, since no process ran to say why.
func TestHandleSpawn_AFailedInstallNamesThePackageAndKeepsUvsOutput(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	uvErr := uvfailure.New(errors.New("exit status 1"), missingPackageOutput, "tail", nil)
	sup := &scriptedSupervisor{err: &supervisor.LaunchError{Reason: launchevents.ReasonDependencyInstall, Err: uvErr}}
	h := f.handler(sup)
	h.handleSpawn(context.Background(), &protocol.SpawnRequest{
		RequestID: "r-pkg", LaunchID: "L-pkg", GuildID: "g-pkg", OrganizationID: "org-pkg",
		AgentSpec: protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.core.test.Agent"},
	})

	var failed *launchevents.Event
	for _, e := range f.events(t, "g-pkg") {
		if e.Phase == launchevents.PhaseFailed {
			e := e
			failed = &e
		}
	}
	require.NotNil(t, failed)
	assert.True(t, failed.Terminal, "a package that doesn't exist fails for good")
	require.NotNil(t, failed.Cause)
	assert.Equal(t, launchevents.CauseDependencyUnresolvable, *failed.Cause)
	assert.Equal(t, "Installing packages: nosuchpkg was not found in the package registry", failed.Message)

	st := memLogStore(t)
	(&agentlog.Shipper{Book: agentlog.Default, Store: st, NodeID: "test-node"}).Flush(context.Background())
	lines, _, _, found, err := st.ReadLaunch(context.Background(), "org-pkg", "g-pkg", "a1", "L-pkg", 0)
	require.NoError(t, err)
	require.True(t, found, "written under the chat's organization")
	var text []string
	for _, l := range lines {
		text = append(text, l.Text)
		assert.Equal(t, "test-node", l.NodeID)
	}
	assert.Contains(t, strings.Join(text, "\n"), "nosuchpkg was not found in the package registry and you require")
	assert.Nil(t, agentlog.Default.Peek(agentlog.Key{GuildID: "g-pkg", AgentID: "a1", LaunchID: "L-pkg"}), "the ended launch's buffer is gone")

	// The record lists the failure with its cause, verdict and fingerprint.
	running, _ := h.Inventory()
	var listed bool
	for _, l := range running {
		if l.LaunchID == "L-pkg" {
			listed = true
			assert.Equal(t, string(launchevents.CauseDependencyUnresolvable), l.Cause)
			assert.True(t, l.Terminal)
			assert.NotEmpty(t, l.Fingerprint)
		}
	}
	assert.True(t, listed)
}

// A preparation unit's attempt writes uv's whole output, scrubbed, and its outcome to the log store;
// the node's answer keeps its cap, and the next attempt replaces the file.
func TestPrepareRuntime_WritesTheUnitsOutcomeToTheLogStore(t *testing.T) {
	var output strings.Builder
	for i := 0; i < 300; i++ {
		fmt.Fprintf(&output, "resolving line %d\n", i)
	}
	output.WriteString("using https://user:hunter2hunter2@pypi.example.com/simple\n")
	output.WriteString(missingPackageOutput)
	fail := true
	st := memLogStore(t)
	handler, rdb := prepareHandler(t, workerRegistry, func(_ context.Context, executable string, _ []string, _ []string) error {
		if executable == "uv" || !fail {
			return nil
		}
		return uvfailure.New(errors.New("exit status 1"), output.String(), "tail", nil)
	}, WithLogStore(st))
	request := &protocol.PrepareRuntimeRequest{
		RequestID: "env-1", GuildID: "g1", Kind: protocol.PrepareRuntimeAgentEnvironment,
		AgentSpec:     protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.core.test.Worker"},
		PreparationID: "prep_1", Unit: "0123abcd",
	}
	handler.handlePrepareRuntime(context.Background(), request)
	response := prepareResponse(t, rdb, "env-1")
	require.NotNil(t, response.Failure)
	assert.Len(t, response.Failure.Lines, protocol.MaxPrepareLines, "the node's answer keeps its cap")

	key, err := logstore.PreparationKey("prep_1", "node-a", "0123abcd")
	require.NoError(t, err)
	lines, found, err := st.ReadText(context.Background(), key)
	require.NoError(t, err)
	require.True(t, found)
	assert.Greater(t, len(lines), protocol.MaxPrepareLines, "the file holds the whole output")
	assert.Equal(t, "resolving line 0", lines[0])
	joined := strings.Join(lines, "\n")
	assert.NotContains(t, joined, "hunter2hunter2")
	assert.Contains(t, joined, "nosuchpkg was not found in the package registry")
	assert.Equal(t, "Failed (dependency_unresolvable): "+response.Failure.Message, lines[len(lines)-1])

	fail = false
	request.RequestID = "env-2"
	handler.handlePrepareRuntime(context.Background(), request)
	assert.True(t, prepareResponse(t, rdb, "env-2").Success)
	lines, _, err = st.ReadText(context.Background(), key)
	require.NoError(t, err)
	require.Len(t, lines, 1, "the next attempt replaces the file")
	assert.True(t, strings.HasPrefix(lines[0], "Prepared"), lines[0])
}
