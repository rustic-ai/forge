package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/guild/store"
)

// getFreePort string to easily allocate different ports for parallel instances
func getTestPort(base int, offset int) string {
	return fmt.Sprintf("127.0.0.1:%d", base+offset)
}

// Three replicas on one Postgres: the database makes exactly one leader, and when it stops another
// acquires with a higher token (agent-state-authority.md, "Several servers, leader-only").
func TestServerE2E_DatabaseLeaderElection(t *testing.T) {
	dsn := os.Getenv("FORGE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("FORGE_TEST_POSTGRES_DSN not set")
	}
	db, err := store.NewGormStore(store.DriverPostgres, dsn)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	require.NoError(t, store.ResetLeaderForTest(db))

	s, err := miniredis.Run()
	require.NoError(t, err)
	defer s.Close()

	cancels := map[string]context.CancelFunc{}
	for idx := 0; idx < 3; idx++ {
		ctx, cancel := context.WithCancel(context.Background())
		dataDir := filepath.Join(t.TempDir(), fmt.Sprintf("node-%d", idx))
		require.NoError(t, os.MkdirAll(dataDir, 0o755))
		cfg := &ServerConfig{
			DatabaseURL:   dsn,
			RedisURL:      s.Addr(),
			ListenAddress: getTestPort(9000, idx),
			DataDir:       dataDir,
		}
		go func() {
			if err := StartServer(ctx, cfg); err != nil && err != context.Canceled {
				t.Logf("replica %d closed with err: %v", idx, err)
			}
		}()
		cancels[serverNodeID(cfg)] = cancel
	}
	defer func() {
		for _, cancel := range cancels {
			cancel()
		}
	}()

	var first store.LeaderRow
	require.Eventually(t, func() bool {
		first, err = db.GetLeader()
		return err == nil && first.Token > 0 && !first.Expired
	}, 20*time.Second, 200*time.Millisecond, "no replica acquired the lease")
	require.Contains(t, cancels, first.Holder)
	assert.NotEmpty(t, first.APIAddress)

	time.Sleep(6 * time.Second)
	again, err := db.GetLeader()
	require.NoError(t, err)
	assert.Equal(t, first.Token, again.Token, "renewals keep one leader; no replica takes a live lease")

	cancels[first.Holder]()
	delete(cancels, first.Holder)
	var next store.LeaderRow
	require.Eventually(t, func() bool {
		next, err = db.GetLeader()
		return err == nil && next.Token > first.Token && !next.Expired
	}, 25*time.Second, 200*time.Millisecond, "no replica took over")
	assert.NotEqual(t, first.Holder, next.Holder)
	assert.Contains(t, cancels, next.Holder)
}

func TestServer_RefusesRaftLeaderElection(t *testing.T) {
	err := StartServer(context.Background(), &ServerConfig{
		DatabaseURL:        "file:raftrefused?mode=memory&cache=shared",
		ListenAddress:      getTestPort(9400, 0),
		DataDir:            t.TempDir(),
		LeaderElectionMode: "raft",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "raft")
}
