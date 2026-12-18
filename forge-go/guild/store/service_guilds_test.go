package store_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/guild/store"
)

// ListServiceGuilds filters in SQL, on SQLite and on Postgres (with FORGE_TEST_POSTGRES_DSN).
func TestListServiceGuildsListsOnlyServicesInEveryOrganization(t *testing.T) {
	for name, db := range leaderStores(t) {
		t.Run(name, func(t *testing.T) {
			prefix := fmt.Sprintf("svc-%s-%d-", name, time.Now().UnixNano())
			require.NoError(t, db.CreateGuild(&store.GuildModel{ID: prefix + "b", Name: "b", OrganizationID: "org-2", Status: store.GuildStatusRunning,
				Properties: store.JSONB{store.ServiceProperty: true},
				Agents:     []store.AgentModel{{ID: prefix + "b-agent", Name: "agent", ClassName: "x.Agent"}}}))
			require.NoError(t, db.CreateGuild(&store.GuildModel{ID: prefix + "a", Name: "a", OrganizationID: "org-1", Status: store.GuildStatusStopped,
				Properties: store.JSONB{store.ServiceProperty: true}}))
			require.NoError(t, db.CreateGuild(&store.GuildModel{ID: prefix + "chat", Name: "chat", OrganizationID: "org-1", Status: store.GuildStatusRunning,
				Properties: store.JSONB{store.ServiceProperty: false}}))
			require.NoError(t, db.CreateGuild(&store.GuildModel{ID: prefix + "plain", Name: "plain", OrganizationID: "org-1", Status: store.GuildStatusRunning}))

			services, err := db.ListServiceGuilds()
			require.NoError(t, err)
			var mine []store.GuildModel
			for _, g := range services {
				if len(g.ID) > len(prefix) && g.ID[:len(prefix)] == prefix {
					mine = append(mine, g)
				}
			}
			require.Len(t, mine, 2)
			require.Equal(t, prefix+"a", mine[0].ID)
			require.Equal(t, prefix+"b", mine[1].ID)
			require.Len(t, mine[1].Agents, 1, "a service is loaded with its agents")
			require.Equal(t, "org-2", mine[1].OrganizationID)
		})
	}
}
