package store_test

import (
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/guild/store"
)

// One leader lease, in the database (agent-state-authority.md, "Several servers, leader-only").
// FORGE_TEST_POSTGRES_DSN runs these against Postgres as well, where expiry is judged on the
// database's clock; SQLite always acquires, since one process owns it.

func leaderStores(t *testing.T) map[string]store.Store {
	t.Helper()
	out := map[string]store.Store{}
	sqlite, err := store.NewGormStore(store.DriverSQLite, "file:"+t.TempDir()+"/leader.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlite.Close() })
	out["sqlite"] = sqlite
	if dsn := os.Getenv("FORGE_TEST_POSTGRES_DSN"); dsn != "" {
		pg, err := store.NewGormStore(store.DriverPostgres, dsn)
		require.NoError(t, err)
		require.NoError(t, store.ResetLeaderForTest(pg))
		t.Cleanup(func() { _ = pg.Close() })
		out["postgres"] = pg
	}
	return out
}

func TestLeader_AcquireRaisesTheToken(t *testing.T) {
	for name, db := range leaderStores(t) {
		t.Run(name, func(t *testing.T) {
			token, ok, err := db.AcquireLeader("r1", "http://r1", 15*time.Second)
			require.NoError(t, err)
			require.True(t, ok)
			row, err := db.GetLeader()
			require.NoError(t, err)
			assert.Equal(t, token, row.Token)
			assert.Equal(t, "r1", row.Holder)
			assert.Equal(t, "http://r1", row.APIAddress)
			assert.False(t, row.Expired)

			renewed, err := db.RenewLeader(token, 15*time.Second)
			require.NoError(t, err)
			assert.True(t, renewed)
		})
	}
}

// A live lease can't be taken on Postgres; the holder's renewal fails once another has acquired.
func TestLeader_OnlyAnExpiredLeaseCanBeTakenOnPostgres(t *testing.T) {
	db, ok := leaderStores(t)["postgres"]
	if !ok {
		t.Skip("FORGE_TEST_POSTGRES_DSN not set")
	}
	first, ok, err := db.AcquireLeader("r1", "http://r1", 2*time.Second)
	require.NoError(t, err)
	require.True(t, ok)
	_, ok, err = db.AcquireLeader("r2", "http://r2", 2*time.Second)
	require.NoError(t, err)
	assert.False(t, ok, "a live lease is not taken")

	time.Sleep(2500 * time.Millisecond)
	second, ok, err := db.AcquireLeader("r2", "http://r2", 15*time.Second)
	require.NoError(t, err)
	require.True(t, ok, "an expired lease is taken")
	assert.Greater(t, second, first)
	renewed, err := db.RenewLeader(first, 15*time.Second)
	require.NoError(t, err)
	assert.False(t, renewed, "the deposed leader's renewal finds no row")

	require.NoError(t, db.ReleaseLeader(first), "a deposed leader's release is harmless")
	row, err := db.GetLeader()
	require.NoError(t, err)
	assert.False(t, row.Expired, "it did not release its successor's lease")
	require.NoError(t, db.ReleaseLeader(second))
	row, err = db.GetLeader()
	require.NoError(t, err)
	assert.True(t, row.Expired)
}

// Every placement write begins with the token check; a deposed leader's write is refused.
func TestLeader_WritesAreFencedByTheToken(t *testing.T) {
	for name, db := range leaderStores(t) {
		t.Run(name, func(t *testing.T) {
			first, ok, err := db.AcquireLeader("r1", "", 15*time.Second)
			require.NoError(t, err)
			require.True(t, ok)
			require.NoError(t, db.ReleaseLeader(first))
			second, ok, err := db.AcquireLeader("r2", "", 15*time.Second)
			require.NoError(t, err)
			require.True(t, ok)

			agent := "fenced-" + time.Now().Format("150405.000000000")
			_, err = db.NextAgentGenerationFenced(first, "g1", agent)
			assert.True(t, errors.Is(err, store.ErrNotLeader), "the old token is refused: %v", err)
			gen, err := db.NextAgentGenerationFenced(second, "g1", agent)
			require.NoError(t, err)
			assert.Equal(t, int64(1), gen, "the refused mint left no trace")
		})
	}
}

// On Postgres the lease's expiry is a TIMESTAMPTZ, so replicas whose sessions use different time
// zones judge it alike; an existing TIMESTAMP column is migrated at start.
func TestLeader_ExpiryIsTimestamptzOnPostgres(t *testing.T) {
	dsn := os.Getenv("FORGE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("FORGE_TEST_POSTGRES_DSN not set")
	}
	db, err := store.NewGormStore(store.DriverPostgres, dsn)
	require.NoError(t, err)
	require.NoError(t, store.SetLeaderExpiryTypeForTest(db, "TIMESTAMP"))
	_ = db.Close()

	db, err = store.NewGormStore(store.DriverPostgres, dsn)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	kind, err := store.LeaderExpiryTypeForTest(db)
	require.NoError(t, err)
	assert.Equal(t, "timestamp with time zone", kind)

	require.NoError(t, store.ResetLeaderForTest(db))
	token, ok, err := db.AcquireLeader("r1", "", 15*time.Second)
	require.NoError(t, err)
	require.True(t, ok)
	ahead, err := store.NewGormStore(store.DriverPostgres, dsn+"&TimeZone=Pacific/Kiritimati")
	require.NoError(t, err)
	defer func() { _ = ahead.Close() }()
	_, ok, err = ahead.AcquireLeader("r2", "", 15*time.Second)
	require.NoError(t, err)
	assert.False(t, ok, "a session fourteen hours ahead still sees the lease live")
	renewed, err := db.RenewLeader(token, 15*time.Second)
	require.NoError(t, err)
	assert.True(t, renewed)
}
