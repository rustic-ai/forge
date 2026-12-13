package api

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/scheduler"
	"github.com/rustic-ai/forge/forge-go/telemetry"
	"github.com/rustic-ai/forge/forge-go/version"
)

func TestNodeHeartbeatHandler_UnknownNodeReturnsNotFound(t *testing.T) {
	orig := scheduler.GlobalNodeRegistry
	t.Cleanup(func() { scheduler.GlobalNodeRegistry = orig })
	scheduler.GlobalNodeRegistry = scheduler.NewNodeRegistry()

	req := httptest.NewRequest(http.MethodPost, "/nodes/node-missing/heartbeat", nil)
	req.SetPathValue("node_id", "node-missing")
	rr := httptest.NewRecorder()

	NodeHeartbeatHandler(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected status %d, got %d", http.StatusNotFound, rr.Code)
	}
}

func TestNodeHeartbeatHandler_UpdatesReadiness(t *testing.T) {
	orig := scheduler.GlobalNodeRegistry
	t.Cleanup(func() { scheduler.GlobalNodeRegistry = orig })
	scheduler.GlobalNodeRegistry = scheduler.NewNodeRegistry()
	scheduler.GlobalNodeRegistry.RegisterWithReadiness("node-1", scheduler.ResourceCapacity{CPUs: 2, Memory: 1024}, []string{"old"})

	req := httptest.NewRequest(http.MethodPost, "/nodes/node-1/heartbeat", bytes.NewBufferString(`{"ready_dependency_profiles":["new"]}`))
	req.Header.Set("Content-Type", "application/json")
	req.SetPathValue("node_id", "node-1")
	rr := httptest.NewRecorder()
	NodeHeartbeatHandler(rr, req)

	if rr.Code != http.StatusOK || !scheduler.GlobalNodeRegistry.AnyHealthyNodeReadyFor([]string{"new"}) || scheduler.GlobalNodeRegistry.AnyHealthyNodeReadyFor([]string{"old"}) {
		t.Fatalf("heartbeat did not replace readiness, status=%d nodes=%#v", rr.Code, scheduler.GlobalNodeRegistry.ListHealthy())
	}
}

func TestNodeHeartbeatHandler_RegisteredNodeReturnsOK(t *testing.T) {
	orig := scheduler.GlobalNodeRegistry
	t.Cleanup(func() { scheduler.GlobalNodeRegistry = orig })
	scheduler.GlobalNodeRegistry = scheduler.NewNodeRegistry()
	scheduler.GlobalNodeRegistry.Register("node-1", scheduler.ResourceCapacity{CPUs: 2, Memory: 1024})

	req := httptest.NewRequest(http.MethodPost, "/nodes/node-1/heartbeat", nil)
	req.SetPathValue("node_id", "node-1")
	rr := httptest.NewRecorder()

	NodeHeartbeatHandler(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d", http.StatusOK, rr.Code)
	}
}

func TestNodeDeregisterHandler_RemovesRegisteredNode(t *testing.T) {
	orig := scheduler.GlobalNodeRegistry
	t.Cleanup(func() { scheduler.GlobalNodeRegistry = orig })
	scheduler.GlobalNodeRegistry = scheduler.NewNodeRegistry()
	scheduler.GlobalNodeRegistry.Register("node-1", scheduler.ResourceCapacity{CPUs: 2, Memory: 1024})

	req := httptest.NewRequest(http.MethodDelete, "/nodes/node-1", nil)
	req.SetPathValue("node_id", "node-1")
	rr := httptest.NewRecorder()

	NodeDeregisterHandler(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Fatalf("expected status %d, got %d", http.StatusNoContent, rr.Code)
	}
	if scheduler.GlobalNodeRegistry.IsHealthy("node-1") {
		t.Fatal("expected node-1 to be deregistered")
	}
}

func useNodeRegistry(t *testing.T) {
	orig := scheduler.GlobalNodeRegistry
	t.Cleanup(func() { scheduler.GlobalNodeRegistry = orig })
	scheduler.GlobalNodeRegistry = scheduler.NewNodeRegistry()
	resetNodeVersionRefusals()
}

func useServerVersion(t *testing.T, v string) {
	orig := version.Version
	t.Cleanup(func() { version.Version = orig })
	version.Version = v
}

func registerNodeRequest(body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/nodes/register", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	RegisterNodeHandler(rr, req)
	return rr
}

func TestRegisterNodeHandler_AcceptsNodeOfSameOrNewerVersion(t *testing.T) {
	useServerVersion(t, "0.11.0")
	for _, v := range []string{"0.11.0", "0.11.1"} {
		useNodeRegistry(t)
		rr := registerNodeRequest(`{"node_id":"node-1","capacity":{"cpus":2,"memory":1024},"forge_version":"` + v + `"}`)
		require.Equal(t, http.StatusCreated, rr.Code, "node %s: %s", v, rr.Body.String())
		require.Len(t, scheduler.GlobalNodeRegistry.ListHealthy(), 1)
	}
}

func TestRegisterNodeHandler_RefusesOlderNodeNamingBothVersions(t *testing.T) {
	useServerVersion(t, "0.11.0")
	for v, named := range map[string]string{"0.10.1": "0.10.1", "": "with no version"} {
		useNodeRegistry(t)
		body := `{"node_id":"node-1","capacity":{"cpus":2,"memory":1024}`
		if v != "" {
			body += `,"forge_version":"` + v + `"`
		}
		rr := registerNodeRequest(body + `}`)

		require.Equal(t, http.StatusUpgradeRequired, rr.Code, "node %q", v)
		var reply map[string]string
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &reply))
		require.Equal(t, "Forge node "+named+" is older than this server (0.11.0). Upgrade nodes before servers.", reply["detail"])
		require.Empty(t, scheduler.GlobalNodeRegistry.ListHealthy(), "a refused node must not be placed on")
	}
}

func TestRegisterNodeHandler_LogsARefusalOncePerNodeAndCountsEach(t *testing.T) {
	useServerVersion(t, "0.11.0")
	useNodeRegistry(t)
	var logs bytes.Buffer
	orig := slog.Default()
	t.Cleanup(func() { slog.SetDefault(orig) })
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	before := nodeVersionRefusalCount(t)

	for i := 0; i < 3; i++ {
		registerNodeRequest(`{"node_id":"node-old","capacity":{"cpus":2,"memory":1024},"forge_version":"0.10.1"}`)
	}
	registerNodeRequest(`{"node_id":"node-other","capacity":{"cpus":2,"memory":1024},"forge_version":"0.10.1"}`)

	require.Equal(t, 1, strings.Count(logs.String(), "node_id=node-old"), logs.String())
	require.Equal(t, 1, strings.Count(logs.String(), "node_id=node-other"), logs.String())
	require.Equal(t, before+4, nodeVersionRefusalCount(t))
}

// nodeVersionRefusalCount reads forge_node_version_refusals_total from the metrics endpoint.
func nodeVersionRefusalCount(t *testing.T) int {
	rec := httptest.NewRecorder()
	telemetry.PrometheusHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if strings.HasPrefix(line, "forge_node_version_refusals_total") {
			fields := strings.Fields(line)
			n, err := strconv.ParseFloat(fields[len(fields)-1], 64)
			require.NoError(t, err)
			return int(n)
		}
	}
	return 0
}
