package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/guild/store"
)

func TestServerE2E_Redis_Disconnection(t *testing.T) {
	s, err := miniredis.Run()
	if err != nil {
		t.Fatalf("failed to start miniredis")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dataDir := filepath.Join(os.TempDir(), "forge_test_node_redis_disco")
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		t.Fatalf("failed to create data dir %s: %v", dataDir, err)
	}

	cfg := &ServerConfig{
		DatabaseURL:   "file:testnodedisco?mode=memory&cache=shared",
		RedisURL:      s.Addr(),
		ListenAddress: getTestPort(9400, 0),
		DataDir:       dataDir,
	}

	go func() {
		err := StartServer(ctx, cfg)
		if err != nil && err != context.Canceled {
			t.Logf("Node closed with err: %v", err)
		}
	}()

	time.Sleep(3 * time.Second)

	// The database makes the leader; Redis carries messages and node records only.
	db, err := store.NewGormStore(store.DriverSQLite, cfg.DatabaseURL)
	require.NoError(t, err)
	row, err := db.GetLeader()
	require.NoError(t, err)
	assert.Contains(t, row.Holder, "server-")
	t.Logf("Leader elected: %s", row.Holder)

	// Simulate catastrophic backend Redis failure (network partition or crash).
	s.Close()
	time.Sleep(3 * time.Second)

	// A Redis outage stops neither the server nor its leadership: the lease is in the database.
	again, err := db.GetLeader()
	require.NoError(t, err)
	assert.Equal(t, row.Token, again.Token)
}
