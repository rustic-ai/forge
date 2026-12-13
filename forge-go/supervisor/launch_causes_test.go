package supervisor

import (
	"context"
	"errors"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/launchevents"
)

// Tests of launch-verdicts-and-agent-status.md, "Classifying at the source".

func TestLaunchError_TerminalTakesTheCausesVerdict(t *testing.T) {
	assert.False(t, (&LaunchError{Reason: launchevents.ReasonExecFailed, Err: errors.New("x")}).Terminal())
	assert.True(t, (&LaunchError{Reason: launchevents.ReasonExecFailed, Cause: launchevents.CauseProgramNotRunnable, Err: errors.New("x")}).Terminal())
	assert.False(t, (&LaunchError{Reason: launchevents.ReasonInternalError, Cause: launchevents.CauseUnknown, Err: errors.New("x")}).Terminal())
}

func TestClassifyStartError_SetsTheErrnosCause(t *testing.T) {
	err := classifyStartError(&os.PathError{Op: "fork/exec", Path: "/nope", Err: syscall.ENOENT})
	assert.Equal(t, launchevents.ReasonExecFailed, LaunchFailureReason(err, ""))
	assert.Equal(t, launchevents.CauseProgramNotRunnable, LaunchFailureCause(err))
	err = classifyStartError(&os.PathError{Op: "fork/exec", Path: "/x", Err: syscall.EAGAIN})
	assert.Equal(t, launchevents.CauseResourcesExhausted, LaunchFailureCause(err))
}

func TestSiteErrors_CarryTheirCauses(t *testing.T) {
	assert.Equal(t, launchevents.CauseDiskFull, LaunchFailureCause(fileLaunchError(&os.PathError{Op: "write", Err: syscall.ENOSPC})))
	assert.Equal(t, launchevents.CauseForgeMisconfigured, LaunchFailureCause(misconfigured(errors.New("no backend"))))
	assert.Equal(t, launchevents.CauseNetwork, LaunchFailureCause(bridgeLaunchError(errors.New("dial: connection refused"))))
	assert.Equal(t, launchevents.CauseUnknown, LaunchFailureCause(bridgeLaunchError(errors.New("odd"))))
}

func TestFailedAgent_ListsCauseVerdictMessageAndFingerprint(t *testing.T) {
	agent := NewManagedAgent("g", "a")
	agent.Fail(launchevents.ReasonDependencyInstall, launchevents.CauseDependencyUnresolvable, "Installing packages: x was not found")
	info := agent.info()
	assert.Equal(t, launchevents.CauseDependencyUnresolvable, info.Cause)
	assert.True(t, info.Terminal)
	assert.Equal(t, "Installing packages: x was not found", info.Message)
	assert.Equal(t, launchevents.Fingerprint(launchevents.ReasonDependencyInstall, launchevents.CauseDependencyUnresolvable,
		"Installing packages: x was not found"), info.Fingerprint)
}

// A constructor exception (agent_init_failed with cause agent_error) ends the launch at once,
// instead of being restarted until crash_loop.
func TestProcessSupervisorStopsOnAConstructorException(t *testing.T) {
	backend := newRecordingInfraBackend()
	pub, err := launchevents.NewPublisher(backend)
	require.NoError(t, err)
	store := newMemStatusStore()
	sup := NewProcessSupervisor(store, WithWorkDirBase(t.TempDir()), WithLaunchEventPublisher(pub))
	guildID, agentID, launchID := "guild-ctor", "agent-ctor", launchevents.NewLaunchID()
	agent := startResultAgent(t, sup, guildID, agentID, launchID,
		`{"phase":"failed","reason":"agent_init_failed","cause":"agent_error","reported":true}`)

	require.Eventually(t, func() bool { return agent.GetState() == StateFailed }, 5*time.Second, 20*time.Millisecond)
	time.Sleep(1500 * time.Millisecond)
	assert.Equal(t, 0, agent.RestartCount, "no node restart")
	status, err := store.GetStatus(context.Background(), guildID, agentID)
	require.NoError(t, err)
	require.NotNil(t, status)
	assert.True(t, status.Terminal)
	assert.Equal(t, string(launchevents.CauseAgentError), status.Cause)
	assert.Equal(t, launchevents.CauseAgentError, agent.info().Cause)
}

// A startup failure whose cause is temporary is restarted by the node, and the event says it is
// a node restart.
func TestProcessSupervisorMarksNodeRestarts(t *testing.T) {
	backend := newRecordingInfraBackend()
	pub, err := launchevents.NewPublisher(backend)
	require.NoError(t, err)
	sup := NewProcessSupervisor(newMemStatusStore(), WithWorkDirBase(t.TempDir()), WithLaunchEventPublisher(pub))
	guildID, agentID, launchID := "guild-restart", "agent-restart", launchevents.NewLaunchID()
	startResultAgent(t, sup, guildID, agentID, launchID,
		`{"phase":"failed","reason":"agent_init_failed","cause":"network","reported":true}`)
	t.Cleanup(func() { _ = sup.Stop(context.Background(), guildID, agentID) })

	require.Eventually(t, func() bool { return len(launchEventsOf(t, backend, guildID)) > 0 }, 5*time.Second, 20*time.Millisecond)
	event := launchEventsOf(t, backend, guildID)[0]
	assert.Equal(t, launchevents.PhaseRetrying, event.Phase)
	assert.Equal(t, launchevents.ScopeNodeRestart, event.Detail[launchevents.DetailScope])
	require.NotNil(t, event.Cause)
	assert.Equal(t, launchevents.CauseNetwork, *event.Cause)
	require.NotNil(t, event.RetryInS)
}
