package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/nodestate"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

// Tests of launch-verdicts-and-agent-status.md, "Failure verdicts".

func (f *launchFixture) dispatched(t *testing.T, attempts int) {
	f.place(AgentPlacement{
		GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnDispatched, LaunchID: launchA, Generation: 1,
		DispatchedAt: time.Now().Add(-time.Second), Attempts: attempts, Payload: spawnPayload(t, "g1", "a1", launchA, attempts),
	})
}

func (f *launchFixture) failedStatus(reason launchevents.Reason, cause launchevents.Cause, message string, terminal bool) {
	fingerprint := ""
	if cause != "" || reason != "" {
		fingerprint = launchevents.Fingerprint(reason, cause, message)
	}
	f.status("g1", "a1", supervisor.AgentStatusJSON{
		State: "failed", NodeID: "n1", Timestamp: time.Now(), LaunchID: launchA, Generation: 1,
		Reason: string(reason), Cause: string(cause), Message: message, Terminal: terminal, Fingerprint: fingerprint,
	})
}

func TestVerdict_AFinalCauseEndsTheLaunchOnTheFirstAttempt(t *testing.T) {
	f := newLaunchFixture(DefaultReconcilerConfig())
	f.dispatched(t, 1)
	// The node's verdict for dependency_install_failed alone would be a retry: the cause decides.
	f.failedStatus(launchevents.ReasonDependencyInstall, launchevents.CauseDependencyUnresolvable,
		"Installing packages: nosuchpkg was not found in the package registry", false)

	f.r.reconcile(context.Background())

	entry := mustFind(t, f.pm, "g1", "a1")
	assert.Equal(t, SpawnFailed, entry.State)
	assert.Equal(t, string(launchevents.CauseDependencyUnresolvable), entry.LastCause)
	events := f.pub.Events()
	require.Len(t, events, 1, "one terminal event")
	assert.True(t, events[0].Terminal)
	require.NotNil(t, events[0].Cause)
	assert.Equal(t, launchevents.CauseDependencyUnresolvable, *events[0].Cause)
}

func TestVerdict_ATemporaryCauseIsRetriedToTheLimit(t *testing.T) {
	config := DefaultReconcilerConfig()
	config.RetryBackoff = []time.Duration{0}
	f := newLaunchFixture(config)
	message := "Installing packages: dns error: failed to lookup address information"
	for attempt := 1; attempt <= config.MaxAttempts; attempt++ {
		f.dispatched(t, attempt)
		f.failedStatus(launchevents.ReasonDependencyInstall, launchevents.CauseNetwork, message, false)
		entry := mustFind(t, f.pm, "g1", "a1")
		f.r.applyFailedStatus(context.Background(), entry, mustStatus(t, f))
		entry = mustFind(t, f.pm, "g1", "a1")
		if attempt < config.MaxAttempts {
			assert.Equal(t, SpawnAccepted, entry.State, "attempt %d: a repeated network failure keeps its retries", attempt)
			// The retry carries the cause, for the manager's row.
			events := f.pub.Events()
			last := events[len(events)-1]
			assert.Equal(t, launchevents.PhaseRetrying, last.Phase)
			require.NotNil(t, last.Cause)
			assert.Equal(t, launchevents.CauseNetwork, *last.Cause)
			require.NotNil(t, last.RetryInS)
		} else {
			assert.Equal(t, SpawnFailed, entry.State, "the budget spent ends it")
		}
	}
}

func mustStatus(t *testing.T, f *launchFixture) *supervisor.AgentStatusJSON {
	t.Helper()
	status, err := f.ss.GetStatus(context.Background(), "g1", "a1")
	require.NoError(t, err)
	require.NotNil(t, status)
	return status
}

func TestRepeatedFailure_TwoIdenticalUnknownFailuresEndTheLaunch(t *testing.T) {
	config := DefaultReconcilerConfig()
	config.RetryBackoff = []time.Duration{0}
	f := newLaunchFixture(config)
	f.dispatched(t, 1)
	f.failedStatus(launchevents.ReasonDependencyInstall, launchevents.CauseUnknown, "uv exited: something odd at 12:00:01", false)
	f.r.applyFailedStatus(context.Background(), mustFind(t, f.pm, "g1", "a1"), mustStatus(t, f))
	first := mustFind(t, f.pm, "g1", "a1")
	require.Equal(t, SpawnAccepted, first.State, "the first unknown failure is retried")
	require.NotEmpty(t, first.LastFailure)

	// The leader fails over: the next leader reads the row.
	f.pm = NewPlacementMap()
	restored := placementFromRow(placementRow(first))
	assert.Equal(t, first.LastFailure, restored.LastFailure, "the fingerprint survives a failover")
	restored.State, restored.NodeID, restored.Attempts = SpawnDispatched, "n1", 2
	restored.DispatchedAt = time.Now()
	f.r.placementMap = f.pm
	f.place(restored)

	// A dispatch timeout between them doesn't reset the rule.
	f.r.retryOrFail(context.Background(), restored, launchevents.ReasonDispatchTimeout, "no answer")
	afterSilence := mustFind(t, f.pm, "g1", "a1")
	assert.Equal(t, first.LastFailure, afterSilence.LastFailure, "silence leaves the fingerprint alone")

	afterSilence.State, afterSilence.NodeID = SpawnDispatched, "n1"
	f.place(afterSilence)
	// The same failure again, at another time: normalized, it is the same.
	f.status("g1", "a1", supervisor.AgentStatusJSON{
		State: "failed", NodeID: "n1", Timestamp: time.Now(), LaunchID: launchA, Generation: afterSilence.Generation,
		Reason: string(launchevents.ReasonDependencyInstall), Cause: string(launchevents.CauseUnknown),
		Message:     "uv exited: something odd at 12:07:44",
		Fingerprint: launchevents.Fingerprint(launchevents.ReasonDependencyInstall, launchevents.CauseUnknown, "uv exited: something odd at 12:07:44"),
	})
	f.r.applyFailedStatus(context.Background(), afterSilence, mustStatus(t, f))
	assert.Equal(t, SpawnFailed, mustFind(t, f.pm, "g1", "a1").State, "the second identical unknown failure is final")
}

func TestRepeatedFailure_TwoDifferentUnknownFailuresAreRetried(t *testing.T) {
	config := DefaultReconcilerConfig()
	config.RetryBackoff = []time.Duration{0}
	f := newLaunchFixture(config)
	f.dispatched(t, 1)
	f.failedStatus(launchevents.ReasonDependencyInstall, launchevents.CauseUnknown, "first problem", false)
	f.r.applyFailedStatus(context.Background(), mustFind(t, f.pm, "g1", "a1"), mustStatus(t, f))
	entry := mustFind(t, f.pm, "g1", "a1")
	entry.State, entry.NodeID, entry.Attempts = SpawnDispatched, "n1", 2
	f.place(entry)
	f.status("g1", "a1", supervisor.AgentStatusJSON{
		State: "failed", NodeID: "n1", Timestamp: time.Now(), LaunchID: launchA, Generation: entry.Generation,
		Reason: string(launchevents.ReasonDependencyInstall), Cause: string(launchevents.CauseUnknown), Message: "another problem",
		Fingerprint: launchevents.Fingerprint(launchevents.ReasonDependencyInstall, launchevents.CauseUnknown, "another problem"),
	})
	f.r.applyFailedStatus(context.Background(), entry, mustStatus(t, f))
	assert.Equal(t, SpawnAccepted, mustFind(t, f.pm, "g1", "a1").State, "a message that changes keeps its retries")
}

func TestRepeatedFailure_DoesNotApplyToANodeWithoutCauses(t *testing.T) {
	config := DefaultReconcilerConfig()
	config.RetryBackoff = []time.Duration{0}
	f := newLaunchFixture(config)
	for attempt := 1; attempt <= 2; attempt++ {
		f.dispatched(t, attempt)
		// An older node writes no cause and no fingerprint.
		f.failedStatus("", "", "", false)
		f.status("g1", "a1", supervisor.AgentStatusJSON{
			State: "failed", NodeID: "n1", Timestamp: time.Now(), LaunchID: launchA, Generation: 1,
			Reason: string(launchevents.ReasonDependencyInstall), Message: "uv failed",
		})
		f.r.applyFailedStatus(context.Background(), mustFind(t, f.pm, "g1", "a1"), mustStatus(t, f))
		assert.Equal(t, SpawnAccepted, mustFind(t, f.pm, "g1", "a1").State, "attempt %d keeps today's verdict", attempt)
	}
}

func TestVerdict_AFinalCauseInTheRecordEndsTheLaunchBeforeAnyStatus(t *testing.T) {
	f := newInventoryFixture(t)
	f.records.capabilities = map[string][]string{"n1": {protocol.LaunchCausesCapability}}
	f.placeOn(t, "n1", "i1", SpawnAcknowledged)
	failed := entry(launchA, 1, nodestate.StateFailed)
	failed.Reason = string(launchevents.ReasonExecFailed)
	failed.Cause = string(launchevents.CauseProgramNotRunnable)
	failed.Terminal = true
	failed.Message = "exec: python: not found"
	failed.Fingerprint = launchevents.Fingerprint(launchevents.ReasonExecFailed, launchevents.CauseProgramNotRunnable, failed.Message)
	f.warm("n1", "i1", []nodestate.RunningLaunch{failed})

	p := mustFind(t, f.pm, "g1", "a1")
	assert.Equal(t, SpawnFailed, p.State)
	assert.Equal(t, "exec: python: not found", p.LastMessage, "the node's message, not a made-up one")
	assert.Equal(t, string(launchevents.CauseProgramNotRunnable), p.LastCause)
}

func TestVerdict_ARecordFromANodeWithoutCausesKeepsTodaysVerdict(t *testing.T) {
	f := newInventoryFixture(t)
	f.placeOn(t, "n1", "i1", SpawnAcknowledged)
	failed := entry(launchA, 1, nodestate.StateFailed)
	failed.Reason = string(launchevents.ReasonExecFailed)
	// A cause from a node that doesn't advertise causes is not read.
	failed.Cause = string(launchevents.CauseProgramNotRunnable)
	f.warm("n1", "i1", []nodestate.RunningLaunch{failed})
	p := mustFind(t, f.pm, "g1", "a1")
	assert.Equal(t, SpawnAccepted, p.State, "exec_failed alone is retried")
	assert.Empty(t, p.LastCause)
}

func TestAttemptNodes_RecordEachAttemptsNode(t *testing.T) {
	nodes := withAttemptNode(nil, "n1")
	nodes = withAttemptNode(nodes, "n1")
	nodes = withAttemptNode(nodes, "n2")
	assert.Equal(t, []string{"n1", "n2"}, nodes)
	for i := 0; i < 20; i++ {
		nodes = withAttemptNode(nodes, string(rune('a'+i)))
	}
	assert.Len(t, nodes, maxAttemptNodes)
	row := placementRow(AgentPlacement{GuildID: "g", AgentID: "a", AttemptNodes: []string{"n1", "n2"}})
	assert.Equal(t, []string{"n1", "n2"}, placementFromRow(row).AttemptNodes)
}
