package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/control"
	"github.com/rustic-ai/forge/forge-go/nodestate"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/version"
)

func TestStartClient_ConsumesNodeQueueAndLaunches(t *testing.T) {
	mr, err := miniredis.Run()
	require.NoError(t, err)
	defer mr.Close()

	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()

	mux := http.NewServeMux()
	mux.HandleFunc("POST /nodes/register", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("POST /nodes/{node_id}/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("DELETE /nodes/{node_id}", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	regYaml := `
entries:
  - id: TestAgent
    class_name: "rustic_ai.core.test.Agent"
    runtime: binary
    executable: "/bin/echo"
`
	regPath := filepath.Join(t.TempDir(), "reg.yaml")
	require.NoError(t, os.WriteFile(regPath, []byte(regYaml), 0644))
	t.Setenv("FORGE_AGENT_REGISTRY", regPath)

	nodeID := "client-node-1"
	cfg := &ClientConfig{
		ServerURL:   ts.URL,
		RedisURL:    mr.Addr(),
		DataDir:     t.TempDir(),
		NodeID:      nodeID,
		CPUs:        2,
		Memory:      1024,
		GPUs:        0,
		MetricsAddr: "127.0.0.1:0",
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- StartClient(ctx, cfg)
	}()

	time.Sleep(300 * time.Millisecond)

	// The node writes its own lease and inventory to the store, with a TTL the store enforces.
	leases := nodestate.NewRedisLeaseStore(rdb)
	var record *nodestate.NodeRecord
	require.Eventually(t, func() bool {
		record, err = leases.Get(context.Background(), nodeID)
		return err == nil && record != nil
	}, 5*time.Second, 50*time.Millisecond, "the node wrote no lease")
	assert.NotEmpty(t, record.Incarnation)
	assert.Equal(t, 2, record.Capacity.CPUs)
	assert.Positive(t, mr.TTL("forge:node:"+nodeID), "the store expires the lease")

	req := &protocol.SpawnRequest{
		RequestID: "spawn-client-test-1",
		GuildID:   "guild-client-test",
		AgentSpec: protocol.AgentSpec{
			ID:        "agent-client-test",
			ClassName: "rustic_ai.core.test.Agent",
		},
	}
	wrapper := map[string]interface{}{
		"command": "spawn",
		"payload": req,
	}
	wb, _ := json.Marshal(wrapper)
	nodeQueue := "forge:control:node:" + nodeID
	require.NoError(t, rdb.LPush(context.Background(), nodeQueue, wb).Err())

	respKey := "forge:control:response:spawn-client-test-1"
	res, err := rdb.BRPop(context.Background(), 5*time.Second, respKey).Result()
	require.NoError(t, err, "client did not process node queue spawn request")

	var spawnResp protocol.SpawnResponse
	require.NoError(t, json.Unmarshal([]byte(res[1]), &spawnResp))
	assert.True(t, spawnResp.Success)

	queueLen, err := rdb.LLen(context.Background(), nodeQueue).Result()
	require.NoError(t, err)
	assert.Equal(t, int64(0), queueLen)

	stopReq := &protocol.StopRequest{
		RequestID: "stop-client-test-1",
		GuildID:   "guild-client-test",
		AgentID:   "agent-client-test",
	}
	stopWrapper := map[string]interface{}{
		"command": "stop",
		"payload": stopReq,
	}
	swb, _ := json.Marshal(stopWrapper)
	require.NoError(t, rdb.LPush(context.Background(), nodeQueue, swb).Err())

	stopRespKey := "forge:control:response:stop-client-test-1"
	stopRes, err := rdb.BRPop(context.Background(), 5*time.Second, stopRespKey).Result()
	require.NoError(t, err, "client did not process node queue stop request")

	var stopResp protocol.StopResponse
	require.NoError(t, json.Unmarshal([]byte(stopRes[1]), &stopResp))
	assert.True(t, stopResp.Success)

	cancel()
	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("client did not stop after cancel")
	}

	// prevent accidental import pruning checks for control key constants in this integration test file
	_ = control.ControlQueueRequestKey
}

func TestStartClient_ReRegistersWhenHeartbeatNodeMissing(t *testing.T) {
	mr, err := miniredis.Run()
	require.NoError(t, err)
	defer mr.Close()

	var registerCount atomic.Int32
	var missingNode atomic.Bool
	missingNode.Store(true)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /nodes/register", func(w http.ResponseWriter, r *http.Request) {
		registerCount.Add(1)
		missingNode.Store(false)
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("POST /nodes/{node_id}/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		if missingNode.Load() {
			http.Error(w, "unknown node", http.StatusNotFound)
			return
		}
		// Simulate server restart dropping node state after first heartbeat.
		missingNode.Store(true)
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("DELETE /nodes/{node_id}", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	regYaml := `
entries:
  - id: TestAgent
    class_name: "rustic_ai.core.test.Agent"
    runtime: binary
    executable: "/bin/echo"
`
	regPath := filepath.Join(t.TempDir(), "reg.yaml")
	require.NoError(t, os.WriteFile(regPath, []byte(regYaml), 0644))
	t.Setenv("FORGE_AGENT_REGISTRY", regPath)

	cfg := &ClientConfig{
		ServerURL:   ts.URL,
		RedisURL:    mr.Addr(),
		DataDir:     t.TempDir(),
		NodeID:      "client-node-reregister",
		CPUs:        2,
		Memory:      1024,
		GPUs:        0,
		MetricsAddr: "127.0.0.1:0",
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- StartClient(ctx, cfg)
	}()

	require.Eventually(t, func() bool {
		return registerCount.Load() >= 2
	}, 12*time.Second, 250*time.Millisecond, "expected client to re-register after heartbeat 404")

	cancel()
	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("client did not stop after cancel")
	}
}

func TestStartClient_DeregistersNodeOnShutdown(t *testing.T) {
	mr, err := miniredis.Run()
	require.NoError(t, err)
	defer mr.Close()

	var deregisterCount atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("POST /nodes/register", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("POST /nodes/{node_id}/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("DELETE /nodes/{node_id}", func(w http.ResponseWriter, r *http.Request) {
		deregisterCount.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	regYaml := `
entries:
  - id: TestAgent
    class_name: "rustic_ai.core.test.Agent"
    runtime: binary
    executable: "/bin/echo"
`
	regPath := filepath.Join(t.TempDir(), "reg.yaml")
	require.NoError(t, os.WriteFile(regPath, []byte(regYaml), 0644))
	t.Setenv("FORGE_AGENT_REGISTRY", regPath)

	cfg := &ClientConfig{
		ServerURL:   ts.URL,
		RedisURL:    mr.Addr(),
		DataDir:     t.TempDir(),
		NodeID:      "client-node-deregister",
		CPUs:        2,
		Memory:      1024,
		GPUs:        0,
		MetricsAddr: "127.0.0.1:0",
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- StartClient(ctx, cfg)
	}()

	time.Sleep(300 * time.Millisecond)
	cancel()

	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("client did not stop after cancel")
	}

	assert.Equal(t, int32(1), deregisterCount.Load())
}

// A node the server refuses as older keeps retrying, sending its Forge version, and starts once
// the server accepts it (agent-state-authority.md, "Upgrade order").
func TestStartClient_RetriesRegistrationRefusedAsOlder(t *testing.T) {
	mr, err := miniredis.Run()
	require.NoError(t, err)
	defer mr.Close()

	origInterval := registrationRetryInterval
	registrationRetryInterval = 50 * time.Millisecond
	t.Cleanup(func() { registrationRetryInterval = origInterval })

	var attempts atomic.Int32
	versions := make(chan string, 16)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /nodes/register", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		v, _ := body["forge_version"].(string)
		versions <- v
		if attempts.Add(1) <= 2 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUpgradeRequired)
			_, _ = w.Write([]byte(`{"detail":"Forge node 0.0.1 is older than this server (9.9.9). Upgrade nodes before servers."}`))
			return
		}
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("POST /nodes/{node_id}/heartbeat", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("DELETE /nodes/{node_id}", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	ts := httptest.NewServer(mux)
	defer ts.Close()

	regPath := filepath.Join(t.TempDir(), "reg.yaml")
	require.NoError(t, os.WriteFile(regPath, []byte("entries:\n  - id: TestAgent\n    class_name: \"rustic_ai.core.test.Agent\"\n    runtime: binary\n    executable: \"/bin/echo\"\n"), 0644))
	t.Setenv("FORGE_AGENT_REGISTRY", regPath)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- StartClient(ctx, &ClientConfig{
			ServerURL: ts.URL, RedisURL: mr.Addr(), DataDir: t.TempDir(), NodeID: "client-node-old",
			CPUs: 2, Memory: 1024, MetricsAddr: "127.0.0.1:0",
		})
	}()

	require.Eventually(t, func() bool { return attempts.Load() >= 3 }, 10*time.Second, 20*time.Millisecond,
		"a refused node must keep retrying its registration")
	select {
	case err := <-errCh:
		t.Fatalf("client exited after a refusal: %v", err)
	default:
	}
	for i := 0; i < 3; i++ {
		assert.Equal(t, version.Version, <-versions, "registration must carry the node's Forge version")
	}

	cancel()
	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("client did not stop after cancel")
	}
}

func TestBuiltInNodeID(t *testing.T) {
	assert.Equal(t, "", builtInNodeID(&ServerConfig{ClientNodeID: "desktop-node"}), "no built-in node without --with-client")
	assert.Equal(t, "desktop-node", builtInNodeID(&ServerConfig{WithClient: true, ClientNodeID: " desktop-node "}))
	hostname, _ := os.Hostname()
	assert.Equal(t, hostname, builtInNodeID(&ServerConfig{WithClient: true}), "--client-node-id defaults to the hostname")
}
