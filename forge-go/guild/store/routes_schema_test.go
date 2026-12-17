package store_test

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/guild/store"
)

// A route's mark_forwarded is a column of Python's SQLModel schema too: it survives every boot's
// migration, so a guild with a route persists on Postgres as on SQLite.
func TestRoutes_MarkForwardedSurvivesASecondBoot(t *testing.T) {
	for name, db := range leaderStores(t) {
		t.Run(name, func(t *testing.T) {
			// A second boot runs the migration again on the same database.
			if name == "postgres" {
				again, err := store.NewGormStore(store.DriverPostgres, postgresDSN())
				require.NoError(t, err)
				t.Cleanup(func() { _ = again.Close() })
				db = again
			}
			guildID := fmt.Sprintf("routes-%s-%d", name, time.Now().UnixNano())
			guild := &store.GuildModel{
				ID: guildID, Name: "routes", OrganizationID: "org",
				Routes: []store.GuildRoutes{{ID: guildID + "-r1", MarkForwarded: true}},
			}
			require.NoError(t, db.CreateGuildWithAgents(guild, nil))
			got, err := db.GetGuild(guildID)
			require.NoError(t, err)
			require.Len(t, got.Routes, 1)
			assert.True(t, got.Routes[0].MarkForwarded)
		})
	}
}

func postgresDSN() string { return os.Getenv("FORGE_TEST_POSTGRES_DSN") }
