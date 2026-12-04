package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func newUpgradeTestStore(t *testing.T) Store {
	t.Helper()
	db, err := NewGormStore(DriverSQLite, filepath.Join(t.TempDir(), "upgrade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestOneActiveUpgradePerGuild(t *testing.T) {
	db := newUpgradeTestStore(t)
	first := &AppGuildUpgrade{ID: "u1", GuildID: "g1", Status: UpgradePreparing}
	require.NoError(t, db.CreateAppGuildUpgrade(first))
	require.ErrorIs(t, db.CreateAppGuildUpgrade(&AppGuildUpgrade{ID: "u2", GuildID: "g1", Status: UpgradePreparing}), ErrConflict)
	require.NoError(t, db.CreateAppGuildUpgrade(&AppGuildUpgrade{ID: "u3", GuildID: "g2", Status: UpgradePreparing}))

	active, err := db.GetActiveAppGuildUpgrade("g1")
	require.NoError(t, err)
	require.Equal(t, "u1", active.ID)

	// Moving from a status it isn't in fails; finishing frees the guild.
	require.ErrorIs(t, db.SetAppGuildUpgradeStatus("u1", []string{UpgradePendingRestart}, UpgradeDone, "", ""), ErrConflict)
	require.NoError(t, db.SetAppGuildUpgradeStatus("u1", []string{UpgradePreparing}, UpgradeDone, "", ""))
	_, err = db.GetActiveAppGuildUpgrade("g1")
	require.ErrorIs(t, err, ErrNotFound)
	require.NoError(t, db.CreateAppGuildUpgrade(&AppGuildUpgrade{ID: "u4", GuildID: "g1", Status: UpgradePreparing}))
	done, err := db.GetAppGuildUpgrade("u1")
	require.NoError(t, err)
	require.NotNil(t, done.FinishedAt)

	active2, err := db.ListActiveAppGuildUpgrades()
	require.NoError(t, err)
	require.Len(t, active2, 2)
	history, err := db.ListAppGuildUpgrades("g1")
	require.NoError(t, err)
	require.Len(t, history, 2)
}

func TestClaimAppGuildUpgrade(t *testing.T) {
	db := newUpgradeTestStore(t)
	require.NoError(t, db.CreateAppGuildUpgrade(&AppGuildUpgrade{ID: "u1", GuildID: "g1", Status: UpgradeSwitching}))
	require.NoError(t, db.ClaimAppGuildUpgrade("u1", "a", time.Now().Add(time.Minute)))
	require.NoError(t, db.ClaimAppGuildUpgrade("u1", "a", time.Now().Add(time.Minute)), "the owner renews")
	require.ErrorIs(t, db.ClaimAppGuildUpgrade("u1", "b", time.Now().Add(time.Minute)), ErrConflict)
	require.NoError(t, db.ClaimAppGuildUpgrade("u1", "a", time.Now().Add(-time.Second)))
	require.NoError(t, db.ClaimAppGuildUpgrade("u1", "b", time.Now().Add(time.Minute)), "an expired claim can be taken")
	require.NoError(t, db.SetAppGuildUpgradeStatus("u1", nil, UpgradeFailed, "", "x"))
	require.ErrorIs(t, db.ClaimAppGuildUpgrade("u1", "b", time.Now().Add(time.Minute)), ErrConflict, "finished updates can't be claimed")
}

func TestReplaceGuildAppRows(t *testing.T) {
	db := newUpgradeTestStore(t)
	guildID := "g1"
	require.NoError(t, db.CreateGuild(&GuildModel{
		ID: guildID, Name: "G", Description: "d", OrganizationID: "o", BackendConfig: JSONB{}, Properties: JSONB{"forge_app": map[string]interface{}{"version": "1"}},
		Agents: []AgentModel{
			{ID: "kept", Name: "Kept", Description: "k", ClassName: "c", Status: AgentStatusRunning},
			{ID: "gone", Name: "Gone", Description: "g", ClassName: "c", Status: AgentStatusRunning},
			{ID: "user", Name: "User", Description: "u", ClassName: "proxy", Status: AgentStatusRunning},
			{ID: guildID + "#manager_agent", Name: "Manager", Description: "m", ClassName: "manager", Status: AgentStatusRunning},
		},
		Routes: []GuildRoutes{{ID: "r-app"}, {ID: "r-user", Position: 1}},
	}))
	require.NoError(t, db.(*gormStore).db.Create(&BlueprintGuild{GuildID: guildID, BlueprintID: "bp-1"}).Error)
	snapshot, err := db.ReadGuildAppRows(guildID, []string{"kept", "gone"}, []string{"r-app"})
	require.NoError(t, err)
	require.Len(t, snapshot.Agents, 2)
	require.Len(t, snapshot.Routes, 1)
	require.Equal(t, "bp-1", snapshot.BlueprintID)

	rows := &GuildAppRows{
		Properties: JSONB{"forge_app": map[string]interface{}{"version": "2"}},
		Agents: []AgentModel{
			{ID: "kept", Name: "Kept", Description: "new", ClassName: "c2", Status: AgentStatusPendingLaunch},
			{ID: "added", Name: "Added", Description: "a", ClassName: "c", Status: AgentStatusPendingLaunch},
		},
		Routes:      []GuildRoutes{{ID: "r-new"}},
		BlueprintID: "bp-2",
	}
	require.NoError(t, db.ReplaceGuildAppRows(guildID, rows, []string{"kept", "gone"}, []string{"r-app"}, false))
	model, err := db.GetGuild(guildID)
	require.NoError(t, err)
	byID := map[string]AgentModel{}
	for _, agent := range model.Agents {
		byID[agent.ID] = agent
	}
	require.Equal(t, "c2", byID["kept"].ClassName)
	require.Equal(t, AgentStatusDeleted, byID["gone"].Status)
	require.Equal(t, AgentStatusRunning, byID["user"].Status, "rows the app doesn't own are untouched")
	require.Contains(t, byID, "added")
	require.NotContains(t, byID, guildID+"#manager_agent", "the manager's row holds the old spec")
	routes := map[string]RouteStatus{}
	for _, route := range model.Routes {
		routes[route.ID] = route.Status
	}
	require.Equal(t, RouteStatusDeleted, routes["r-app"])
	require.Equal(t, RouteStatusActive, routes["r-user"])
	require.Contains(t, routes, "r-new")
	var link BlueprintGuild
	require.NoError(t, db.(*gormStore).db.Where("guild_id = ?", guildID).First(&link).Error)
	require.Equal(t, "bp-2", link.BlueprintID)

	// Rolling back restores the snapshot and removes what the update added.
	require.NoError(t, db.ReplaceGuildAppRows(guildID, snapshot, []string{"kept", "added"}, []string{"r-new"}, true))
	model, err = db.GetGuild(guildID)
	require.NoError(t, err)
	byID = map[string]AgentModel{}
	for _, agent := range model.Agents {
		byID[agent.ID] = agent
	}
	require.Equal(t, "c", byID["kept"].ClassName)
	require.Equal(t, AgentStatusRunning, byID["gone"].Status)
	require.NotContains(t, byID, "added")
	require.NotContains(t, byID, guildID+"#manager_agent")
	require.Equal(t, "1", model.Properties["forge_app"].(map[string]interface{})["version"])
	routes = map[string]RouteStatus{}
	for _, route := range model.Routes {
		routes[route.ID] = route.Status
	}
	require.Equal(t, RouteStatusActive, routes["r-app"])
	require.NotContains(t, routes, "r-new")
	require.NoError(t, db.(*gormStore).db.Where("guild_id = ?", guildID).First(&link).Error)
	require.Equal(t, "bp-1", link.BlueprintID)
}
