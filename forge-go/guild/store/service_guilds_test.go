package store

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestListServiceGuildsListsOnlyServicesInEveryOrganization(t *testing.T) {
	db := newUpgradeTestStore(t)
	require.NoError(t, db.CreateGuild(&GuildModel{ID: "svc-b", Name: "b", OrganizationID: "org-2", Status: GuildStatusRunning,
		Properties: JSONB{"forge_service": true},
		Agents:     []AgentModel{{ID: "svc-b-agent", Name: "agent", ClassName: "x.Agent"}}}))
	require.NoError(t, db.CreateGuild(&GuildModel{ID: "svc-a", Name: "a", OrganizationID: "org-1", Status: GuildStatusStopped,
		Properties: JSONB{"forge_service": true}}))
	require.NoError(t, db.CreateGuild(&GuildModel{ID: "chat", Name: "chat", OrganizationID: "org-1", Status: GuildStatusRunning,
		Properties: JSONB{"forge_service": false}}))
	require.NoError(t, db.CreateGuild(&GuildModel{ID: "plain", Name: "plain", OrganizationID: "org-1", Status: GuildStatusRunning}))

	services, err := db.ListServiceGuilds()
	require.NoError(t, err)
	require.Len(t, services, 2)
	require.Equal(t, "svc-a", services[0].ID)
	require.Equal(t, "svc-b", services[1].ID)
	require.Len(t, services[1].Agents, 1, "a service is loaded with its agents")
	require.Equal(t, "org-2", services[1].OrganizationID)
}
