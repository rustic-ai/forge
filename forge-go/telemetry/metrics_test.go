package telemetry

import (
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gocloud.dev/blob"
	"gocloud.dev/blob/fileblob"
	"gocloud.dev/blob/memblob"
)

func TestPrometheusHandlerExportsFacadeMetrics(t *testing.T) {
	RecordAPIRequest("GET", "/healthz", "200", 25*time.Millisecond)
	AddAPIInflight("GET", "/healthz", 1)
	SetQueueDepth("forge:control:global", 3)
	SetNodesRegistered(2)

	req := httptest.NewRequest("GET", "/metrics", nil)
	rec := httptest.NewRecorder()
	PrometheusHandler().ServeHTTP(rec, req)

	body, err := io.ReadAll(rec.Result().Body)
	if err != nil {
		t.Fatalf("read metrics body: %v", err)
	}
	text := string(body)

	for _, metricName := range []string{
		"forge_api_requests_total",
		"forge_api_request_duration_seconds",
		"forge_api_inflight_requests",
		"forge_queue_depth",
		"forge_nodes_registered_total",
	} {
		if !strings.Contains(text, metricName) {
			t.Fatalf("expected metric %q in output:\n%s", metricName, text)
		}
	}
}

// The counters of agent-state-authority.md, "What Forge records", are exported.
func TestPrometheusHandlerExportsAuthorityCounters(t *testing.T) {
	AddLaunchWithdrawal("dispatch_timeout")
	AddLaunchAdoption()
	AddLaunchStop(true)
	AddDuplicateLaunch()
	AddNodeLeaseLoss("n1")
	AddNodeFence("n1")
	AddNodeLeaseExpired("n1")
	AddLeaderChange(LeaderTakeover)
	AddLeaderlessSeconds(2)
	AddLeaderTokenRefusal()
	AddIntakeRedelivery()
	AddLeaderForward()
	AddPacedReplacement()
	AddNodeVersionRefusal()
	SetNodeInventorySize("n1", 3)

	rec := httptest.NewRecorder()
	PrometheusHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	body, err := io.ReadAll(rec.Result().Body)
	if err != nil {
		t.Fatalf("read metrics body: %v", err)
	}
	for _, name := range []string{
		"forge_launch_withdrawals_total", "forge_launch_adoptions_total", "forge_launch_stops_total",
		"forge_launch_duplicates_total", "forge_node_lease_losses_total", "forge_node_fences_total",
		"forge_node_leases_expired_total", "forge_leader_changes_total", "forge_leaderless_seconds_total",
		"forge_leader_token_refusals_total", "forge_intake_redeliveries_total", "forge_leader_forwards_total",
		"forge_replacements_paced_total", "forge_node_version_refusals_total", "forge_node_inventory_entries",
	} {
		if !strings.Contains(string(body), name) {
			t.Fatalf("expected metric %q in output", name)
		}
	}
}

// Two blob drivers in one process (a log store and a filesystem on different backends) don't break
// the metrics endpoint: their same-named metrics would collide without scope labels.
func TestPrometheusHandlerSurvivesTwoBlobDrivers(t *testing.T) {
	ctx := context.Background()
	mem := memblob.OpenBucket(nil)
	defer func() { _ = mem.Close() }()
	file, err := fileblob.OpenBucket(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	for _, bucket := range []*blob.Bucket{mem, file} {
		if err := bucket.WriteAll(ctx, "k", []byte("v"), nil); err != nil {
			t.Fatal(err)
		}
		if _, err := bucket.ReadAll(ctx, "k"); err != nil {
			t.Fatal(err)
		}
	}
	rec := httptest.NewRecorder()
	PrometheusHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != 200 {
		t.Fatalf("metrics answered %d: %s", rec.Code, rec.Body.String())
	}
}
