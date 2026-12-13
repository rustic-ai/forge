package control

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/agentlog"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/supervisor"
	"github.com/rustic-ai/forge/forge-go/uvfailure"
)

const missingPackageOutput = "  × No solution found when resolving dependencies:\n" +
	"  ╰─▶ Because nosuchpkg was not found in the package registry and you require\n" +
	"      nosuchpkg, we can conclude that your requirements are unsatisfiable.\n"

// A package that doesn't exist fails the launch on its first attempt with its cause and the line
// naming it, and uv's output is in the launch's lines, since no process ran to say why.
func TestHandleSpawn_AFailedInstallNamesThePackageAndKeepsUvsOutput(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	uvErr := uvfailure.New(errors.New("exit status 1"), missingPackageOutput, "tail", nil)
	sup := &scriptedSupervisor{err: &supervisor.LaunchError{Reason: launchevents.ReasonDependencyInstall, Err: uvErr}}
	h := f.handler(sup)
	h.handleSpawn(context.Background(), &protocol.SpawnRequest{
		RequestID: "r-pkg", LaunchID: "L-pkg", GuildID: "g-pkg",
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

	result, found := agentlog.Default.Lines(agentlog.Key{GuildID: "g-pkg", AgentID: "a1", LaunchID: "L-pkg"}, 0)
	require.True(t, found)
	var text []string
	for _, l := range result.Lines {
		text = append(text, l.Text)
	}
	joined := strings.Join(text, "\n")
	assert.Contains(t, joined, "nosuchpkg was not found in the package registry and you require")
	assert.True(t, result.Ended)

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

// The node answers a log request for a launch it holds, and stays silent for one it doesn't.
func TestHandleLog_AnswersOnlyForALaunchItHolds(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	h := f.handler(&scriptedSupervisor{})
	key := agentlog.Key{GuildID: "g-log", AgentID: "a1", LaunchID: "L-log"}
	agentlog.Default.Append(key, agentlog.SourceStdout, "hello OPENAI_API_KEY=sk-proj-abcdef1234567890")
	transport := NewRedisControlTransport(f.rdb)

	h.handleLog(context.Background(), &protocol.LogRequest{RequestID: "q1", GuildID: "g-log", AgentID: "a1", LaunchID: "L-log", ExpiresAt: time.Now().Add(time.Second)})
	raw, err := transport.WaitResponse(context.Background(), "q1", time.Second)
	require.NoError(t, err)
	var answer protocol.LogResponse
	require.NoError(t, json.Unmarshal(raw, &answer))
	assert.Equal(t, "test-node", answer.NodeID)
	require.Len(t, answer.Lines, 1)
	assert.Equal(t, "hello OPENAI_API_KEY=<secret>", answer.Lines[0].Text, "scrubbed before it leaves the node")

	// Another guild's path to the same agent id reaches nothing.
	h.handleLog(context.Background(), &protocol.LogRequest{RequestID: "q2", GuildID: "g-other", AgentID: "a1", LaunchID: "L-log", ExpiresAt: time.Now().Add(time.Second)})
	raw, err = transport.WaitResponse(context.Background(), "q2", 1500*time.Millisecond)
	require.NoError(t, err)
	assert.Empty(t, raw, "silent")
}
