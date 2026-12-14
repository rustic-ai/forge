package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/control"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/nodestate"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/scheduler"
	"github.com/rustic-ai/forge/forge-go/version"
)

func TestStartServer_EnrichesMessagingConfigForNodeDispatch(t *testing.T) {
	s, err := miniredis.Run()
	require.NoError(t, err)
	defer s.Close()

	rdb := redis.NewClient(&redis.Options{Addr: s.Addr()})
	defer func() { _ = rdb.Close() }()

	scheduler.GlobalNodeRegistry = scheduler.NewNodeRegistry()
	scheduler.GlobalPlacementMap = scheduler.NewPlacementMap()
	scheduler.GlobalScheduler = scheduler.NewScheduler(scheduler.GlobalNodeRegistry)

	port := getTestPort(9450, 0)
	cfg := &ServerConfig{
		DatabaseURL:   "file:testserverdispatch?mode=memory&cache=shared",
		RedisURL:      s.Addr(),
		ListenAddress: port,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		_ = StartServer(ctx, cfg)
	}()

	baseURL := "http://" + port
	deadline := time.Now().Add(5 * time.Second)
	for {
		if time.Now().After(deadline) {
			t.Fatal("server did not become ready")
		}
		resp, err := http.Get(baseURL + "/readyz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	registerDistributedTestEchoAgent(t, cfg.DatabaseURL)

	guildReq := map[string]interface{}{
		"org_id":  "test-org",
		"user_id": "test-user",
		"spec": map[string]interface{}{
			"id":          "guild-dispatch",
			"name":        "guild-dispatch",
			"description": "guild dispatch test",
			"agents": []map[string]interface{}{
				{
					"id":          "echo-agent",
					"name":        "Echo Agent",
					"description": "Echo",
					"class_name":  "rustic_ai.core.agents.testutils.echo_agent.EchoAgent",
				},
			},
		},
	}
	body, _ := json.Marshal(guildReq)
	resp, err := http.Post(baseURL+"/api/guilds", "application/json", bytes.NewBuffer(body))
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var launchResp map[string]interface{}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&launchResp))
	_ = resp.Body.Close()
	createdGuildID, ok := launchResp["id"].(string)
	require.True(t, ok)
	require.NotEmpty(t, createdGuildID)

	nodeReq := map[string]interface{}{
		"forge_version": version.Version,
		"node_id":       "node-dispatch-1",
		"capacity": map[string]interface{}{
			"cpus":   4,
			"memory": 4096,
			"gpus":   0,
		},
	}
	nodeBody, _ := json.Marshal(nodeReq)
	nResp, err := http.Post(baseURL+"/nodes/register", "application/json", bytes.NewBuffer(nodeBody))
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, nResp.StatusCode)
	_ = nResp.Body.Close()
	claimNodeRecord(t, rdb, "node-dispatch-1")

	spawnReq := protocol.SpawnRequest{
		RequestID:          "dispatch-spawn-1",
		OrganizationID:     "test-org",
		GuildID:            createdGuildID,
		DependencyProfiles: []string{"caller-supplied-profile"},
		AgentSpec: protocol.AgentSpec{
			ID:        "echo-agent",
			Name:      "Caller-supplied name",
			ClassName: "caller.supplied.Agent",
			Properties: protocol.JSONB{
				"_forge_dependency_profiles": []interface{}{"caller-supplied-profile"},
			},
		},
		ClientProperties: protocol.JSONB{
			"organization_id": "test-org",
		},
	}
	payload, _ := json.Marshal(map[string]interface{}{
		"command": "spawn",
		"payload": spawnReq,
	})
	require.NoError(t, rdb.LPush(context.Background(), control.ControlQueueRequestKey, payload).Err())

	respBytes, err := rdb.BRPop(context.Background(), 5*time.Second, "forge:control:response:dispatch-spawn-1").Result()
	require.NoError(t, err)
	var spawnResp protocol.SpawnResponse
	require.NoError(t, json.Unmarshal([]byte(respBytes[1]), &spawnResp))
	require.True(t, spawnResp.Success)
	assert.Equal(t, "spawn request accepted", spawnResp.Message)

	foundEcho := false
	for i := 0; i < 3; i++ {
		res, err := rdb.BRPop(context.Background(), 3*scheduler.RecordPollInterval, "forge:control:node:node-dispatch-1").Result()
		require.NoError(t, err)

		var wrapper control.ControlMessageWrapper
		require.NoError(t, json.Unmarshal([]byte(res[1]), &wrapper))
		require.Equal(t, "spawn", wrapper.Command)

		var dispatched protocol.SpawnRequest
		require.NoError(t, json.Unmarshal(wrapper.Payload, &dispatched))
		if dispatched.AgentSpec.ID == "echo-agent" {
			foundEcho = true
			assert.Empty(t, dispatched.DependencyProfiles, "caller-supplied dependency profiles must be replaced by persisted metadata")
			assert.Equal(t, "Echo Agent", dispatched.AgentSpec.Name)
			assert.Equal(t, "rustic_ai.core.agents.testutils.echo_agent.EchoAgent", dispatched.AgentSpec.ClassName)
			assert.NotContains(t, dispatched.AgentSpec.Properties, "_forge_dependency_profiles")
			if assert.NotNil(t, dispatched.MessagingConfig) {
				assert.NotEmpty(t, dispatched.MessagingConfig.BackendModule)
				assert.NotEmpty(t, dispatched.MessagingConfig.BackendClass)
			}
			assert.Equal(t, "test-org", dispatched.OrganizationID, "expected spawn dispatch to preserve organization from request")
			gsRaw, ok := dispatched.ClientProperties["guild_spec"]
			require.True(t, ok, "expected dispatched spawn payload to include guild_spec")
			gsMap, ok := gsRaw.(map[string]interface{})
			require.True(t, ok, "expected guild_spec to be an object")
			assert.Equal(t, "guild-dispatch", gsMap["name"])
			orgRaw, ok := dispatched.ClientProperties["organization_id"]
			require.True(t, ok, "expected dispatched spawn payload to preserve organization_id in client_properties")
			org, ok := orgRaw.(string)
			require.True(t, ok, "expected client_properties.organization_id to be a string")
			assert.Equal(t, "test-org", org)
			agents, ok := gsMap["agents"].([]interface{})
			require.True(t, ok, "expected guild_spec.agents to be an array")
			assert.NotEmpty(t, agents, "expected guild_spec.agents to contain at least one agent")
			break
		}
	}
	require.True(t, foundEcho, "did not observe dispatched echo-agent payload on node queue")

	var (
		placement      scheduler.AgentPlacement
		foundPlacement bool
	)
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		placement, foundPlacement = scheduler.GlobalPlacementMap.Find(createdGuildID, "echo-agent")
		if foundPlacement {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	require.True(t, foundPlacement)
	assert.Equal(t, "node-dispatch-1", placement.NodeID)
	assert.Equal(t, int64(1), placement.Generation, "intake mints the new launch's generation")
	var dispatched protocol.SpawnRequest
	require.NoError(t, json.Unmarshal(placement.Payload, &dispatched))
	assert.Equal(t, int64(1), dispatched.Generation, "the spawn carries it to the node")
}

func TestStartServer_AcceptedSpawnSurvivesUntilNodeAvailable(t *testing.T) {
	s, err := miniredis.Run()
	require.NoError(t, err)
	defer s.Close()

	rdb := redis.NewClient(&redis.Options{Addr: s.Addr()})
	defer func() { _ = rdb.Close() }()

	scheduler.GlobalNodeRegistry = scheduler.NewNodeRegistry()
	scheduler.GlobalPlacementMap = scheduler.NewPlacementMap()
	scheduler.GlobalScheduler = scheduler.NewScheduler(scheduler.GlobalNodeRegistry)

	port := getTestPort(9460, 0)
	cfg := &ServerConfig{
		DatabaseURL:   "file:testserveraccepted?mode=memory&cache=shared",
		RedisURL:      s.Addr(),
		ListenAddress: port,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		_ = StartServer(ctx, cfg)
	}()

	baseURL := "http://" + port
	require.Eventually(t, func() bool {
		resp, err := http.Get(baseURL + "/readyz")
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		return resp.StatusCode == http.StatusOK
	}, 5*time.Second, 100*time.Millisecond)
	registerDistributedTestEchoAgent(t, cfg.DatabaseURL)

	guildReq := map[string]interface{}{
		"org_id":  "test-org",
		"user_id": "test-user",
		"spec": map[string]interface{}{
			"id":          "guild-accepted",
			"name":        "guild-accepted",
			"description": "guild accepted test",
			"agents": []map[string]interface{}{
				{
					"id":          "echo-agent",
					"name":        "Echo Agent",
					"description": "Echo",
					"class_name":  "rustic_ai.core.agents.testutils.echo_agent.EchoAgent",
				},
			},
		},
	}
	body, _ := json.Marshal(guildReq)
	resp, err := http.Post(baseURL+"/api/guilds", "application/json", bytes.NewBuffer(body))
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var launchResp map[string]interface{}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&launchResp))
	_ = resp.Body.Close()
	createdGuildID := launchResp["id"].(string)

	spawnReq := protocol.SpawnRequest{
		RequestID:      "dispatch-spawn-accepted",
		OrganizationID: "test-org",
		GuildID:        createdGuildID,
		AgentSpec: protocol.AgentSpec{
			ID:        "echo-agent",
			Name:      "Echo Agent",
			ClassName: "rustic_ai.core.agents.testutils.echo_agent.EchoAgent",
		},
		ClientProperties: protocol.JSONB{
			"organization_id": "test-org",
		},
	}
	payload, _ := json.Marshal(map[string]interface{}{
		"command": "spawn",
		"payload": spawnReq,
	})
	require.NoError(t, rdb.LPush(context.Background(), control.ControlQueueRequestKey, payload).Err())

	acceptedRes, err := rdb.BRPop(context.Background(), 5*time.Second, "forge:control:response:dispatch-spawn-accepted").Result()
	require.NoError(t, err)
	var accepted protocol.SpawnResponse
	require.NoError(t, json.Unmarshal([]byte(acceptedRes[1]), &accepted))
	require.True(t, accepted.Success)
	assert.Equal(t, "spawn request accepted", accepted.Message)

	require.Eventually(t, func() bool {
		placement, ok := scheduler.GlobalPlacementMap.Find(createdGuildID, "echo-agent")
		return ok && placement.State == scheduler.SpawnAccepted
	}, 2*time.Second, 100*time.Millisecond)

	_, err = rdb.BRPop(context.Background(), 500*time.Millisecond, "forge:control:node:node-dispatch-late").Result()
	require.Error(t, err)

	nodeReq := map[string]interface{}{
		"forge_version": version.Version,
		"node_id":       "node-dispatch-late",
		"capacity": map[string]interface{}{
			"cpus":   4,
			"memory": 4096,
			"gpus":   0,
		},
	}
	nodeBody, _ := json.Marshal(nodeReq)
	nResp, err := http.Post(baseURL+"/nodes/register", "application/json", bytes.NewBuffer(nodeBody))
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, nResp.StatusCode)
	_ = nResp.Body.Close()

	// The node's record lets the leader stamp the dispatch; its loop then sends the accepted spawn.
	claimNodeRecord(t, rdb, "node-dispatch-late")

	res, err := rdb.BRPop(context.Background(), 3*scheduler.RecordPollInterval, "forge:control:node:node-dispatch-late").Result()
	require.NoError(t, err)
	var wrapper control.ControlMessageWrapper
	require.NoError(t, json.Unmarshal([]byte(res[1]), &wrapper))
	var dispatched protocol.SpawnRequest
	require.NoError(t, json.Unmarshal(wrapper.Payload, &dispatched))
	assert.Equal(t, protocol.SpawnResponseModeNone, dispatched.ResponseMode)
}

// claimNodeRecord writes the node's lease record, which the leader stamps its commands from.
func claimNodeRecord(t *testing.T, rdb *redis.Client, nodeID string) {
	t.Helper()
	require.NoError(t, nodestate.NewRedisLeaseStore(rdb).Claim(context.Background(), &nodestate.NodeRecord{
		NodeID: nodeID, Incarnation: "inc-1", Seq: 1, ForgeVersion: version.Version,
		Capacity: nodestate.Capacity{CPUs: 4, Memory: 4096}, WrittenAt: time.Now(),
	}, nodestate.LeaseTTL))
}

func registerDistributedTestEchoAgent(t *testing.T, databaseURL string) {
	t.Helper()
	db, err := store.NewGormStore("sqlite", databaseURL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, db.RegisterAgent(&store.CatalogAgentEntry{
		QualifiedClassName: "rustic_ai.core.agents.testutils.echo_agent.EchoAgent",
		AgentName:          "Echo Agent",
		AgentPropsSchema:   store.JSONB{"type": "object"},
		MessageHandlers:    store.JSONB{},
		AgentDependencies:  store.JSONB{},
	}))
}

func TestStartServer_WithClient_RegistersNodeWithEmbeddedRedis(t *testing.T) {
	listenAddr := reserveLocalAddr(t)
	redisAddr := reserveLocalAddr(t)

	regYaml := `
entries:
  - id: TestAgent
    class_name: "rustic_ai.core.test.Agent"
    runtime: binary
    executable: "/bin/echo"
`
	regPath := filepath.Join(t.TempDir(), "reg.yaml")
	require.NoError(t, os.WriteFile(regPath, []byte(regYaml), 0o644))
	t.Setenv("FORGE_AGENT_REGISTRY", regPath)

	scheduler.GlobalNodeRegistry = scheduler.NewNodeRegistry()
	scheduler.GlobalPlacementMap = scheduler.NewPlacementMap()
	scheduler.GlobalScheduler = scheduler.NewScheduler(scheduler.GlobalNodeRegistry)

	cfg := &ServerConfig{
		DatabaseURL:       "file:testserverwithclient?mode=memory&cache=shared",
		RedisURL:          "",
		EmbeddedRedisAddr: redisAddr,
		ListenAddress:     listenAddr,
		WithClient:        true,
		ClientNodeID:      "embedded-node-1",
		ClientMetricsAddr: "127.0.0.1:0",
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- StartServer(ctx, cfg)
	}()

	baseURL := "http://" + listenAddr
	require.Eventually(t, func() bool {
		resp, err := http.Get(baseURL + "/readyz")
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		return resp.StatusCode == http.StatusOK
	}, 8*time.Second, 150*time.Millisecond, "server did not become ready")

	require.Eventually(t, func() bool {
		resp, err := http.Get(baseURL + "/nodes")
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return false
		}
		var nodes []map[string]interface{}
		if err := json.NewDecoder(resp.Body).Decode(&nodes); err != nil {
			return false
		}
		for _, node := range nodes {
			if id, _ := node["node_id"].(string); id == "embedded-node-1" {
				return true
			}
		}
		return false
	}, 10*time.Second, 200*time.Millisecond, "embedded client node did not register")

	rdb := redis.NewClient(&redis.Options{Addr: redisAddr})
	defer func() { _ = rdb.Close() }()
	require.NoError(t, rdb.Ping(context.Background()).Err(), "embedded redis should be reachable at configured address")

	cancel()
	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("server did not shut down after cancel")
	}

	assert.False(t, scheduler.GlobalNodeRegistry.IsHealthy("embedded-node-1"), "embedded client node should deregister during shutdown")
}

func TestStartServer_FailsWhenEmbeddedRedisAddressOccupied(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()

	cfg := &ServerConfig{
		DatabaseURL:       "file:testserveroccupiedredis?mode=memory&cache=shared",
		RedisURL:          "",
		EmbeddedRedisAddr: ln.Addr().String(),
		ListenAddress:     reserveLocalAddr(t),
	}

	err = StartServer(context.Background(), cfg)
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to start miniredis")
}

func TestStartServer_FailsWhenHTTPAddressOccupied(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()

	cfg := &ServerConfig{
		DatabaseURL:       "file:testserveroccupiedhttp?mode=memory&cache=shared",
		EmbeddedRedisAddr: reserveLocalAddr(t),
		ListenAddress:     ln.Addr().String(),
	}

	err = StartServer(context.Background(), cfg)
	require.Error(t, err)
	require.Contains(t, err.Error(), "address already in use")
}

func TestStartServer_FailsWhenEmbeddedClientMetricsAddressOccupied(t *testing.T) {
	metricsListener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = metricsListener.Close() }()

	regYaml := `
entries:
  - id: TestAgent
    class_name: "rustic_ai.core.test.Agent"
    runtime: binary
    executable: "/bin/echo"
`
	regPath := filepath.Join(t.TempDir(), "reg.yaml")
	require.NoError(t, os.WriteFile(regPath, []byte(regYaml), 0o644))
	t.Setenv("FORGE_AGENT_REGISTRY", regPath)

	cfg := &ServerConfig{
		DatabaseURL:       "file:testserveroccupiedmetrics?mode=memory&cache=shared",
		EmbeddedRedisAddr: reserveLocalAddr(t),
		ListenAddress:     reserveLocalAddr(t),
		WithClient:        true,
		ClientNodeID:      "embedded-node-occupied-metrics",
		ClientMetricsAddr: metricsListener.Addr().String(),
	}

	err = StartServer(context.Background(), cfg)
	require.Error(t, err)
	require.Contains(t, err.Error(), "start client metrics listener")
	require.False(t, scheduler.GlobalNodeRegistry.IsHealthy("embedded-node-occupied-metrics"))
}

func reserveLocalAddr(t *testing.T) string {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}
