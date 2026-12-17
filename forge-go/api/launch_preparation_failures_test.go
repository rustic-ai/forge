package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/control"
	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/scheduler"
)

// sentPrepare is one prepare command a node received.
type sentPrepare struct {
	node    string
	request protocol.PrepareRuntimeRequest
	at      time.Time
}

// scriptedPreparations is a control bus whose nodes answer as answer says: nil is a node that
// doesn't answer. n counts the commands so far for the same node, kind and class, from 1.
type scriptedPreparations struct {
	mu      sync.Mutex
	sent    []sentPrepare
	results map[string][]byte
	answer  func(node string, request protocol.PrepareRuntimeRequest, n int) []byte
}

func (s *scriptedPreparations) Push(_ context.Context, topic string, payload []byte) error {
	var wrapper control.ControlMessageWrapper
	if err := json.Unmarshal(payload, &wrapper); err != nil {
		return err
	}
	var request protocol.PrepareRuntimeRequest
	if err := json.Unmarshal(wrapper.Payload, &request); err != nil {
		return err
	}
	node := strings.TrimPrefix(topic, scheduler.NodeControlTopic(""))
	s.mu.Lock()
	n := 1
	for _, sent := range s.sent {
		if sent.node == node && sent.request.Kind == request.Kind && sent.request.AgentSpec.ClassName == request.AgentSpec.ClassName {
			n++
		}
	}
	s.sent = append(s.sent, sentPrepare{node: node, request: request, at: time.Now()})
	answer := s.answer
	s.mu.Unlock()
	result := answer(node, request, n)
	s.mu.Lock()
	s.results[request.RequestID] = result
	s.mu.Unlock()
	return nil
}

func (s *scriptedPreparations) Pop(context.Context, string, time.Duration) ([]byte, error) {
	return nil, nil
}
func (s *scriptedPreparations) QueueDepth(context.Context, string) (int64, error) { return 0, nil }
func (s *scriptedPreparations) PushResponse(context.Context, string, []byte, time.Duration) error {
	return nil
}

func (s *scriptedPreparations) WaitResponse(ctx context.Context, requestID string, timeout time.Duration) ([]byte, error) {
	s.mu.Lock()
	result := s.results[requestID]
	s.mu.Unlock()
	if result != nil {
		return result, nil
	}
	select {
	case <-ctx.Done():
	case <-time.After(timeout):
	}
	return nil, nil
}

func (s *scriptedPreparations) commands(match func(sentPrepare) bool) []sentPrepare {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []sentPrepare
	for _, sent := range s.sent {
		if match(sent) {
			out = append(out, sent)
		}
	}
	return out
}

func prepared(request protocol.PrepareRuntimeRequest) []byte {
	data, _ := json.Marshal(protocol.PrepareRuntimeResponse{RequestID: request.RequestID, Success: true})
	return data
}

func failedWith(request protocol.PrepareRuntimeRequest, failure protocol.PrepareFailure) []byte {
	data, _ := json.Marshal(protocol.PrepareRuntimeResponse{
		RequestID: request.RequestID, Error: "node text: " + failure.Message, Failure: &failure,
	})
	return data
}

// legacyFailure is a node built before failures were classified: its error's text only.
func legacyFailure(request protocol.PrepareRuntimeRequest, text string) []byte {
	data, _ := json.Marshal(protocol.ErrorResponse{RequestID: request.RequestID, Error: text})
	return data
}

var unresolvable = protocol.PrepareFailure{
	Reason: "dependency_install_failed", Cause: "dependency_unresolvable", Terminal: true,
	Message: "Installing packages: rustic-unpublished-probe was not found in the package registry",
	Lines:   []string{"× No solution found when resolving dependencies:", "╰─▶ Because rustic-unpublished-probe was not found in the package registry"},
}

const (
	workerClass = "rustic_ai.core.test.Worker"
	otherClass  = "rustic_ai.core.test.Other"
)

// preparationFixture is a server preparing on nodes (the first has the most room, so it is
// chosen first), with short retry waits.
func preparationFixture(t *testing.T, answer func(string, protocol.PrepareRuntimeRequest, int) []byte, nodes ...string) (*Server, *scriptedPreparations) {
	t.Helper()
	dir := t.TempDir()
	registryPath := filepath.Join(dir, "registry.yaml")
	registryYAML := "entries:\n" +
		"  - id: manager\n    class_name: " + guild.GuildManagerClassName + "\n    runtime: uvx\n    package: rusticai-forge\n" +
		"  - id: worker\n    class_name: " + workerClass + "\n    runtime: uvx\n    package: test-worker\n" +
		"  - id: other\n    class_name: " + otherClass + "\n    runtime: uvx\n    package: test-other\n"
	require.NoError(t, os.WriteFile(registryPath, []byte(registryYAML), 0o600))
	t.Setenv("FORGE_AGENT_REGISTRY", registryPath)

	previousRegistry := scheduler.GlobalNodeRegistry
	previousScheduler := scheduler.GlobalScheduler
	previousPlacements := scheduler.GlobalPreparedPlacementMap
	scheduler.GlobalNodeRegistry = scheduler.NewNodeRegistry()
	scheduler.GlobalScheduler = scheduler.NewScheduler(scheduler.GlobalNodeRegistry)
	scheduler.GlobalPreparedPlacementMap = scheduler.NewPreparedPlacementMap()
	t.Cleanup(func() {
		scheduler.GlobalNodeRegistry = previousRegistry
		scheduler.GlobalScheduler = previousScheduler
		scheduler.GlobalPreparedPlacementMap = previousPlacements
	})
	for i, node := range nodes {
		scheduler.GlobalNodeRegistry.RegisterWithCapabilities(node,
			scheduler.ResourceCapacity{CPUs: 16 - i, Memory: 8192},
			nil, []string{protocol.RuntimePreparationV1Capability})
	}
	stub := &scriptedPreparations{results: map[string][]byte{}, answer: answer}
	server := (&Server{}).WithLaunchPreparationControl(stub)
	cache := server.preparationStore()
	cache.retryWaits = []time.Duration{time.Millisecond, 2 * time.Millisecond, 3 * time.Millisecond, 4 * time.Millisecond}
	cache.staleEpochWait = time.Millisecond
	// Runs end before the scheduler's globals are restored.
	t.Cleanup(cache.runs.Wait)
	return server, stub
}

func preparationRequest(guildID string) LaunchGuildFromBlueprintRequest {
	return LaunchGuildFromBlueprintRequest{
		GuildID: &guildID, GuildName: "Prepared", UserID: "user", OrgID: "org",
		PreflightID: "preflight", Fingerprint: "fingerprint",
	}
}

func startPreparation(t *testing.T, server *Server, guildID string, agents ...protocol.AgentSpec) *launchPreparationRecord {
	t.Helper()
	record, created, err := server.createPreparationRecord("blueprint", preparationRequest(guildID),
		&protocol.GuildSpec{ID: guildID, Name: "Prepared", Agents: agents}, nil)
	require.NoError(t, err)
	require.True(t, created)
	return record
}

func waitForPreparation(t *testing.T, server *Server, record *launchPreparationRecord) LaunchPreparationResponse {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		snapshot := server.launchPreparationSnapshot(record)
		if snapshot.Status != "queued" && snapshot.Status != "preparing" {
			return snapshot
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("preparation still running: %#v", server.launchPreparationSnapshot(record))
	return LaunchPreparationResponse{}
}

func isClass(class string) func(sentPrepare) bool {
	return func(sent sentPrepare) bool { return sent.request.AgentSpec.ClassName == class }
}

// A final failure doesn't end the run: every unit is tried, every failed one listed once with the
// agents sharing it, and the placements are released at the first final failure.
func TestPreparationRun_CarriesOnAndListsEveryFailedUnit(t *testing.T) {
	releasedAtOther := make(chan bool, 1)
	server, stub := preparationFixture(t, func(_ string, request protocol.PrepareRuntimeRequest, _ int) []byte {
		switch request.AgentSpec.ClassName {
		case workerClass:
			return failedWith(request, unresolvable)
		case otherClass:
			releasedAtOther <- scheduler.GlobalNodeRegistry.ListHealthy()[0].UsedCapacity.CPUs == 0
			return failedWith(request, protocol.PrepareFailure{Reason: "dependency_install_failed", Cause: "disk_full", Terminal: true,
				Message: "Installing packages: No space left on device (os error 28)", Lines: []string{"No space left on device"}})
		}
		return prepared(request)
	}, "node-1")
	one := 1.0
	record := startPreparation(t, server, "guild-broken",
		protocol.AgentSpec{ID: "w1", Name: "Echo Agent", ClassName: workerClass, Resources: protocol.ResourceSpec{NumCPUs: &one}},
		protocol.AgentSpec{ID: "w2", Name: "Echo Twin", ClassName: workerClass},
		protocol.AgentSpec{ID: "o1", Name: "Other Agent", ClassName: otherClass},
	)

	snapshot := waitForPreparation(t, server, record)
	assert.Equal(t, "failed", snapshot.Status)
	assert.Equal(t, 4, snapshot.TotalUnits, "Python, the manager's and two agent environments")
	assert.Equal(t, 2, snapshot.CompletedUnits)
	assert.Equal(t, 2, snapshot.FailedUnits)
	require.NotNil(t, snapshot.Error)
	assert.Equal(t, "dependency_prepare_failed", snapshot.Error.Code)
	assert.Equal(t, unresolvable.Message, snapshot.Error.Message, "the first failed unit's message")
	require.NotNil(t, snapshot.Error.Terminal)
	assert.True(t, *snapshot.Error.Terminal)
	require.Len(t, snapshot.Error.Units, 2)
	unit := snapshot.Error.Units[0]
	assert.Equal(t, protocol.PrepareRuntimeAgentEnvironment, unit.Kind)
	assert.Equal(t, "node-1", unit.NodeID)
	assert.NotEmpty(t, unit.EnvKey)
	assert.NotContains(t, unit.EnvKey, "node-1")
	assert.Equal(t, []PreparationUnitAgent{{AgentID: "w1", AgentName: "Echo Agent"}, {AgentID: "w2", AgentName: "Echo Twin"}}, unit.Agents)
	assert.Equal(t, "dependency_unresolvable", unit.Cause)
	assert.Equal(t, unresolvable.Lines, unit.Lines, "lines once the run has failed")
	assert.Equal(t, []PreparationUnitAgent{{AgentID: "o1", AgentName: "Other Agent"}}, snapshot.Error.Units[1].Agents)
	assert.Len(t, stub.commands(isClass(workerClass)), 1, "a final cause isn't retried")
	assert.True(t, <-releasedAtOther, "the placements were released at the first final failure")
	_, held := scheduler.GlobalPreparedPlacementMap.Find("guild-broken", "w1")
	assert.False(t, held, "nothing is reserved")

	// A run that can't launch isn't reused: a new request starts a new one.
	again, created, err := server.createPreparationRecord("blueprint", preparationRequest("guild-broken"),
		&protocol.GuildSpec{ID: "guild-broken", Name: "Prepared"}, nil)
	require.NoError(t, err)
	assert.True(t, created)
	assert.NotEqual(t, record.response.ID, again.response.ID)
}

// A doomed run that is still running isn't reused either.
func TestPreparationRun_ANewRunStartsAfterADoomedOne(t *testing.T) {
	gate := make(chan struct{})
	server, _ := preparationFixture(t, func(_ string, request protocol.PrepareRuntimeRequest, _ int) []byte {
		switch request.AgentSpec.ClassName {
		case workerClass:
			return failedWith(request, unresolvable)
		case otherClass:
			<-gate
		}
		return prepared(request)
	}, "node-1")
	t.Cleanup(func() { close(gate) })
	record := startPreparation(t, server, "guild-doomed",
		protocol.AgentSpec{ID: "w1", ClassName: workerClass}, protocol.AgentSpec{ID: "o1", ClassName: otherClass})
	require.Eventually(t, func() bool { return server.launchPreparationSnapshot(record).FailedUnits == 1 }, 5*time.Second, time.Millisecond)
	snapshot := server.launchPreparationSnapshot(record)
	assert.Equal(t, "preparing", snapshot.Status, "the status stays preparing while the run carries on")
	require.NotNil(t, snapshot.Error)
	require.Len(t, snapshot.Error.Units, 1, "failed units appear while the run continues")
	assert.Empty(t, snapshot.Error.Units[0].Lines, "without their lines")

	again, created, err := server.createPreparationRecord("blueprint", preparationRequest("guild-doomed"),
		&protocol.GuildSpec{ID: "guild-doomed", Name: "Prepared"}, nil)
	require.NoError(t, err)
	assert.True(t, created)
	assert.NotEqual(t, record.response.ID, again.response.ID)
}

// A node whose Python fails isn't asked for its environments: they are listed as blocked.
func TestPreparationRun_PythonFailureBlocksItsNodesEnvironments(t *testing.T) {
	server, stub := preparationFixture(t, func(_ string, request protocol.PrepareRuntimeRequest, _ int) []byte {
		if request.Kind == protocol.PrepareRuntimePython {
			return failedWith(request, protocol.PrepareFailure{Reason: "dependency_install_failed", Cause: "disk_full", Terminal: true,
				Message: "Installing Python: No space left on device (os error 28)"})
		}
		return prepared(request)
	}, "node-1")
	record := startPreparation(t, server, "guild-python", protocol.AgentSpec{ID: "w1", Name: "Echo Agent", ClassName: workerClass})

	snapshot := waitForPreparation(t, server, record)
	assert.Equal(t, "failed", snapshot.Status)
	require.NotNil(t, snapshot.Error)
	assert.Equal(t, "python_download_failed", snapshot.Error.Code)
	require.Len(t, snapshot.Error.Units, 3)
	assert.Equal(t, protocol.PrepareRuntimePython, snapshot.Error.Units[0].Kind)
	assert.Empty(t, snapshot.Error.Units[0].Agents)
	for _, unit := range snapshot.Error.Units[1:] {
		assert.True(t, unit.Blocked)
		assert.Equal(t, "disk_full", unit.Cause)
	}
	assert.Equal(t, 3, snapshot.FailedUnits)
	assert.Empty(t, stub.commands(func(sent sentPrepare) bool { return sent.request.Kind == protocol.PrepareRuntimeAgentEnvironment }))
}

// Each temporary cause gets the launch schedule: five attempts with its waits, then a failure that
// retrying may still clear.
func TestPreparationRun_RetriesTemporaryCauses(t *testing.T) {
	for _, cause := range []launchevents.Cause{launchevents.CauseNetwork, launchevents.CauseTimeout, launchevents.CauseServiceError,
		launchevents.CauseResourcesExhausted, launchevents.CauseRuntimeUnreachable} {
		t.Run(string(cause), func(t *testing.T) {
			server, stub := preparationFixture(t, func(_ string, request protocol.PrepareRuntimeRequest, _ int) []byte {
				if request.AgentSpec.ClassName == workerClass {
					return failedWith(request, protocol.PrepareFailure{Reason: "dependency_install_failed", Cause: string(cause),
						Message: "Installing packages: the index didn't answer"})
				}
				return prepared(request)
			}, "node-1")
			waits := []time.Duration{20 * time.Millisecond, 30 * time.Millisecond, 40 * time.Millisecond, 50 * time.Millisecond}
			server.preparationStore().retryWaits = waits
			record := startPreparation(t, server, "guild-temp", protocol.AgentSpec{ID: "w1", ClassName: workerClass})

			require.Eventually(t, func() bool { return server.launchPreparationSnapshot(record).Retrying != nil }, 5*time.Second, time.Millisecond)
			retrying := server.launchPreparationSnapshot(record).Retrying
			assert.Equal(t, protocol.PrepareRuntimeAgentEnvironment, retrying.Kind)
			assert.Equal(t, string(cause), retrying.Cause)
			assert.Equal(t, preparationMaxAttempts, retrying.MaxAttempts)
			assert.GreaterOrEqual(t, retrying.Attempt, 2)

			snapshot := waitForPreparation(t, server, record)
			assert.Equal(t, "failed", snapshot.Status)
			assert.Nil(t, snapshot.Retrying)
			require.NotNil(t, snapshot.Error.Terminal)
			assert.False(t, *snapshot.Error.Terminal)
			assert.False(t, snapshot.Error.Units[0].Terminal)
			attempts := stub.commands(isClass(workerClass))
			require.Len(t, attempts, preparationMaxAttempts)
			for i := 1; i < len(attempts); i++ {
				assert.GreaterOrEqual(t, attempts[i].at.Sub(attempts[i-1].at), waits[i-1], "wait %d", i)
			}
		})
	}
}

// An unknown failure is tried once more: the same failure twice is final, two different ones aren't.
func TestPreparationRun_UnknownFailuresTwice(t *testing.T) {
	for name, second := range map[string]string{
		"identical": "Installing packages: the tool broke at 10:00:01",
		"different": "Installing packages: something else broke",
	} {
		t.Run(name, func(t *testing.T) {
			server, stub := preparationFixture(t, func(_ string, request protocol.PrepareRuntimeRequest, n int) []byte {
				if request.AgentSpec.ClassName != workerClass {
					return prepared(request)
				}
				message := "Installing packages: the tool broke at 09:59:59"
				if n > 1 {
					message = second
				}
				return failedWith(request, protocol.PrepareFailure{Reason: "dependency_install_failed", Cause: "unknown", Message: message})
			}, "node-1")
			record := startPreparation(t, server, "guild-unknown", protocol.AgentSpec{ID: "w1", ClassName: workerClass})
			snapshot := waitForPreparation(t, server, record)
			assert.Len(t, stub.commands(isClass(workerClass)), 2)
			require.NotNil(t, snapshot.Error.Terminal)
			assert.Equal(t, name == "identical", *snapshot.Error.Terminal)
		})
	}
}

// A node that doesn't answer fails the attempt at its deadline, as a timeout, rather than holding
// the run.
func TestPreparationRun_ASilentNodeFailsTheAttempt(t *testing.T) {
	server, stub := preparationFixture(t, func(_ string, request protocol.PrepareRuntimeRequest, _ int) []byte {
		if request.AgentSpec.ClassName == workerClass {
			return nil
		}
		return prepared(request)
	}, "node-1")
	server.preparationStore().attemptTimeout = 20 * time.Millisecond
	record := startPreparation(t, server, "guild-silent", protocol.AgentSpec{ID: "w1", ClassName: workerClass})
	snapshot := waitForPreparation(t, server, record)
	assert.Equal(t, "failed", snapshot.Status)
	assert.Equal(t, "timeout", snapshot.Error.Units[0].Cause)
	assert.Len(t, stub.commands(isClass(workerClass)), preparationMaxAttempts)
}

// The deadline moves while units finish: a run that progresses outlives the idle TTL, and none
// outlives the maximum age.
func TestPreparationRun_DeadlineMovesWithProgress(t *testing.T) {
	slow := func(delay time.Duration) func(string, protocol.PrepareRuntimeRequest, int) []byte {
		return func(_ string, request protocol.PrepareRuntimeRequest, _ int) []byte {
			time.Sleep(delay)
			return prepared(request)
		}
	}
	agents := []protocol.AgentSpec{
		{ID: "w1", ClassName: workerClass}, {ID: "o1", ClassName: otherClass},
	}

	server, _ := preparationFixture(t, slow(60*time.Millisecond), "node-1")
	server.preparationStore().idleTTL = 100 * time.Millisecond
	server.preparationStore().maxAge = time.Minute
	record := startPreparation(t, server, "guild-progress", agents...)
	snapshot := waitForPreparation(t, server, record)
	assert.Equal(t, "ready", snapshot.Status, "four units of 60ms outlive a 100ms TTL")

	server, _ = preparationFixture(t, slow(60*time.Millisecond), "node-1")
	server.preparationStore().idleTTL = 100 * time.Millisecond
	server.preparationStore().maxAge = 150 * time.Millisecond
	record = startPreparation(t, server, "guild-old", agents...)
	snapshot = waitForPreparation(t, server, record)
	assert.Equal(t, "failed", snapshot.Status)
	require.NotNil(t, snapshot.Error)
	assert.Equal(t, "preparation_expired", snapshot.Error.Code)
	assert.Empty(t, snapshot.Error.Units)
}

// Cancel during a retry wait stops the run; it isn't a unit failure.
func TestPreparationRun_CancelDuringARetryWait(t *testing.T) {
	server, stub := preparationFixture(t, func(_ string, request protocol.PrepareRuntimeRequest, _ int) []byte {
		if request.AgentSpec.ClassName == workerClass {
			return failedWith(request, protocol.PrepareFailure{Reason: "dependency_install_failed", Cause: "network", Message: "Installing packages: offline"})
		}
		return prepared(request)
	}, "node-1")
	server.preparationStore().retryWaits = []time.Duration{time.Hour}
	record := startPreparation(t, server, "guild-cancel", protocol.AgentSpec{ID: "w1", ClassName: workerClass})
	require.Eventually(t, func() bool { return server.launchPreparationSnapshot(record).Retrying != nil }, 5*time.Second, time.Millisecond)

	req := httptest.NewRequest(http.MethodDelete, "/catalog/launch-preparations/"+record.response.ID, nil)
	req.SetPathValue("preparation_id", record.response.ID)
	rec := httptest.NewRecorder()
	server.handleCancelLaunchPreparation()(rec, req)
	require.Equal(t, http.StatusNoContent, rec.Code)

	time.Sleep(20 * time.Millisecond)
	snapshot := server.launchPreparationSnapshot(record)
	assert.Equal(t, "canceled", snapshot.Status)
	assert.Equal(t, 0, snapshot.FailedUnits)
	assert.Nil(t, snapshot.Retrying)
	assert.Equal(t, "preparation_canceled", snapshot.Error.Code)
	assert.Len(t, stub.commands(isClass(workerClass)), 1)
}

// A stale-epoch refusal ran nothing: the command is sent again with a fresh stamp.
func TestPreparationRun_ResendsAStaleEpochRefusal(t *testing.T) {
	server, stub := preparationFixture(t, func(_ string, request protocol.PrepareRuntimeRequest, n int) []byte {
		if request.AgentSpec.ClassName == workerClass && n == 1 {
			return legacyFailure(request, staleEpochAnswer)
		}
		return prepared(request)
	}, "node-1")
	record := startPreparation(t, server, "guild-epoch", protocol.AgentSpec{ID: "w1", ClassName: workerClass})
	snapshot := waitForPreparation(t, server, record)
	assert.Equal(t, "ready", snapshot.Status)
	assert.Equal(t, 0, snapshot.FailedUnits)
	assert.Len(t, stub.commands(isClass(workerClass)), 2)
}

// A node without the app's files is skipped for another; with no node left, the unit fails
// forge_misconfigured.
func TestPreparationRun_SkipsANodeWithoutTheApp(t *testing.T) {
	missing := protocol.PrepareFailure{Reason: "internal_error", Cause: "forge_misconfigured", Terminal: true,
		Message: "This machine has no copy of ai.example.echo 1.0.0"}
	server, stub := preparationFixture(t, func(node string, request protocol.PrepareRuntimeRequest, _ int) []byte {
		if request.AgentSpec.ClassName == workerClass && node == "node-1" {
			return failedWith(request, missing)
		}
		return prepared(request)
	}, "node-1", "node-2")
	record := startPreparation(t, server, "guild-moved", protocol.AgentSpec{ID: "w1", ClassName: workerClass})
	snapshot := waitForPreparation(t, server, record)
	assert.Equal(t, "ready", snapshot.Status)
	assert.Equal(t, 4, snapshot.TotalUnits, "Python on the second node is a unit too")
	placement, ok := scheduler.GlobalPreparedPlacementMap.Find("guild-moved", "w1")
	require.True(t, ok)
	assert.Equal(t, "node-2", placement.NodeID)
	assert.Len(t, stub.commands(func(sent sentPrepare) bool {
		return sent.node == "node-2" && sent.request.Kind == protocol.PrepareRuntimePython
	}), 1)

	server, _ = preparationFixture(t, func(_ string, request protocol.PrepareRuntimeRequest, _ int) []byte {
		if request.AgentSpec.ClassName == workerClass {
			return failedWith(request, missing)
		}
		return prepared(request)
	}, "node-1", "node-2")
	record = startPreparation(t, server, "guild-nowhere", protocol.AgentSpec{ID: "w1", ClassName: workerClass})
	snapshot = waitForPreparation(t, server, record)
	assert.Equal(t, "failed", snapshot.Status)
	require.Len(t, snapshot.Error.Units, 1)
	assert.Equal(t, "forge_misconfigured", snapshot.Error.Units[0].Cause)
	assert.Equal(t, "node-2", snapshot.Error.Units[0].NodeID, "the last node tried")
	assert.Equal(t, missing.Message, snapshot.Error.Units[0].Message)
}

// A package that doesn't match its lock on one node may match on another, whose package index
// may differ: the unit moves to another capable node, and fails, final, only when none is left.
func TestPreparationRun_PackageMismatchTriesAnotherNode(t *testing.T) {
	mismatch := protocol.PrepareFailure{Reason: "dependency_install_failed", Cause: "package_mismatch", Terminal: true,
		Message: "Hash mismatch for `alpha==1.0`"}
	server, stub := preparationFixture(t, func(node string, request protocol.PrepareRuntimeRequest, _ int) []byte {
		if request.AgentSpec.ClassName == workerClass && node == "node-1" {
			return failedWith(request, mismatch)
		}
		return prepared(request)
	}, "node-1", "node-2")
	record := startPreparation(t, server, "guild-mismatch-moved", protocol.AgentSpec{ID: "w1", ClassName: workerClass})
	snapshot := waitForPreparation(t, server, record)
	assert.Equal(t, "ready", snapshot.Status)
	assert.Equal(t, 0, snapshot.FailedUnits)
	placement, ok := scheduler.GlobalPreparedPlacementMap.Find("guild-mismatch-moved", "w1")
	require.True(t, ok)
	assert.Equal(t, "node-2", placement.NodeID)
	assert.Len(t, stub.commands(func(sent sentPrepare) bool {
		return sent.node == "node-1" && sent.request.AgentSpec.ClassName == workerClass
	}), 1, "a final cause is not retried on the same node")

	server, _ = preparationFixture(t, func(_ string, request protocol.PrepareRuntimeRequest, _ int) []byte {
		if request.AgentSpec.ClassName == workerClass {
			return failedWith(request, mismatch)
		}
		return prepared(request)
	}, "node-1")
	record = startPreparation(t, server, "guild-mismatch-nowhere", protocol.AgentSpec{ID: "w1", ClassName: workerClass})
	snapshot = waitForPreparation(t, server, record)
	assert.Equal(t, "failed", snapshot.Status)
	require.Len(t, snapshot.Error.Units, 1)
	unit := snapshot.Error.Units[0]
	assert.Equal(t, "package_mismatch", unit.Cause)
	assert.True(t, unit.Terminal)
	assert.Equal(t, "node-1", unit.NodeID)
	assert.Equal(t, mismatch.Message, unit.Message)
}

// A node that sends no failure gives unknown, with its error's text, scrubbed, as the lines.
func TestPreparationRun_AnOlderNodesFailureIsUnknown(t *testing.T) {
	server, _ := preparationFixture(t, func(_ string, request protocol.PrepareRuntimeRequest, _ int) []byte {
		if request.AgentSpec.ClassName == workerClass {
			return legacyFailure(request, "dependency_preparation_failed: exit status 1:\nfetching https://user:hunter2@index.example.com/simple\nnosuchpkg was not found")
		}
		return prepared(request)
	}, "node-1")
	record := startPreparation(t, server, "guild-old-node", protocol.AgentSpec{ID: "w1", ClassName: workerClass})
	snapshot := waitForPreparation(t, server, record)
	unit := snapshot.Error.Units[0]
	assert.Equal(t, "unknown", unit.Cause)
	assert.Equal(t, "nosuchpkg was not found", unit.Message)
	assert.Equal(t, []string{"dependency_preparation_failed: exit status 1:", "fetching https://<secret>@index.example.com/simple", "nosuchpkg was not found"}, unit.Lines)
}

// The response stays within 512 KB: the oldest lines of the largest units go first.
func TestPreparationResponse_IsCapped(t *testing.T) {
	line := strings.Repeat("y", 300)
	var lines []string
	for i := 0; i < protocol.MaxPrepareLines; i++ {
		lines = append(lines, fmt.Sprintf("%03d %s", i, line))
	}
	record := &launchPreparationRecord{response: LaunchPreparationResponse{ID: "p", Status: "failed"}}
	for i := 0; i < 12; i++ {
		record.failures = append(record.failures, PreparationUnitFailure{
			Kind: protocol.PrepareRuntimeAgentEnvironment, Agents: []PreparationUnitAgent{}, Message: "m", Lines: lines,
		})
	}
	record.failures = append(record.failures, PreparationUnitFailure{Kind: protocol.PrepareRuntimeAgentEnvironment, Message: "small", Lines: []string{"keep"}})
	response := snapshotLocked(record, time.Now())
	data, err := json.Marshal(response)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(data), maxPreparationResponseBytes)
	units := response.Error.Units
	assert.Equal(t, []string{"keep"}, units[12].Lines, "the smallest unit keeps its lines")
	assert.Equal(t, lines[len(lines)-1], units[0].Lines[len(units[0].Lines)-1], "the newest lines are kept")
	assert.Len(t, record.failures[0].Lines, protocol.MaxPrepareLines, "the record keeps every line")
}

// The lines are read only by the identity that created the preparation.
func TestGetLaunchPreparation_RefusesAnotherIdentity(t *testing.T) {
	server := &Server{launchPreparations: newLaunchPreparationStore()}
	record := &launchPreparationRecord{
		response: LaunchPreparationResponse{ID: "prep-owned", Status: "failed", ExpiresAt: time.Now().Add(time.Minute)},
		userID:   "user", orgID: "org",
		failures: []PreparationUnitFailure{{Kind: protocol.PrepareRuntimeAgentEnvironment, Message: "m", Lines: []string{"uv said"}}},
	}
	server.launchPreparations.records[record.response.ID] = record
	get := func(user, org string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/catalog/launch-preparations/prep-owned", nil)
		req.SetPathValue("preparation_id", "prep-owned")
		req.Header.Set("X-Forge-Effective-User", user)
		req.Header.Set("X-Forge-Effective-Org", org)
		rec := httptest.NewRecorder()
		server.handleGetLaunchPreparation()(rec, req)
		return rec
	}
	assert.Equal(t, http.StatusForbidden, get("intruder", "org").Code)
	assert.Equal(t, http.StatusForbidden, get("user", "other-org").Code)
	rec := get("user", "org")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "uv said")
	assert.Contains(t, rec.Body.String(), `"generated_at"`)
}

// A snapshot is encoded safely while the run appends units (run with -race).
func TestPreparationSnapshot_EncodesWhileUnitsAreAppended(t *testing.T) {
	server := &Server{launchPreparations: newLaunchPreparationStore()}
	record := &launchPreparationRecord{
		response:  LaunchPreparationResponse{ID: "prep-race", Status: "preparing", ExpiresAt: time.Now().Add(time.Minute)},
		createdAt: time.Now(),
	}
	server.launchPreparations.records[record.response.ID] = record
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			server.recordUnitFailure(record, PreparationUnitFailure{
				Kind: protocol.PrepareRuntimeAgentEnvironment, Agents: []PreparationUnitAgent{{AgentID: "a"}},
				Message: "m", Lines: []string{"x"}, Cause: "network",
			})
			server.setRetrying(record, &preparationRetry{agents: []PreparationUnitAgent{{AgentID: "a"}}, at: time.Now()})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			_, err := json.Marshal(server.launchPreparationSnapshot(record))
			assert.NoError(t, err)
		}
	}()
	wg.Wait()
}

// The node call keeps its messages, the node's error text and the timeout's, and names the run and
// the unit so the node writes the unit's output to the log store.
func TestPrepareOnNodeFor_KeepsMessagesAndNamesTheUnit(t *testing.T) {
	var mu sync.Mutex
	var seen []protocol.PrepareRuntimeRequest
	server, _ := preparationFixture(t, func(_ string, request protocol.PrepareRuntimeRequest, _ int) []byte {
		mu.Lock()
		seen = append(seen, request)
		mu.Unlock()
		if request.AgentSpec.ClassName == workerClass {
			return failedWith(request, unresolvable)
		}
		if request.AgentSpec.ClassName == otherClass {
			return nil
		}
		return legacyFailure(request, "worker said no")
	}, "node-1")
	record := &launchPreparationRecord{response: LaunchPreparationResponse{ID: "prep_1"}, guildID: "g"}
	_, err := server.prepareOnNodeFor(context.Background(), record, "node-1", protocol.PrepareRuntimeAgentEnvironment, "0123abcd", protocol.AgentSpec{ClassName: workerClass}, time.Minute)
	assert.EqualError(t, err, "node text: "+unresolvable.Message)
	_, err = server.prepareOnNodeFor(context.Background(), record, "node-1", protocol.PrepareRuntimePython, "python_runtime", protocol.AgentSpec{}, time.Minute)
	assert.EqualError(t, err, "worker said no")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	_, err = server.prepareOnNodeFor(ctx, record, "node-1", protocol.PrepareRuntimeAgentEnvironment, "0123abcd", protocol.AgentSpec{ClassName: otherClass}, 10*time.Millisecond)
	assert.EqualError(t, err, "runtime preparation timed out")
	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, seen)
	assert.Equal(t, "prep_1", seen[0].PreparationID)
	assert.Equal(t, "0123abcd", seen[0].Unit)
}
