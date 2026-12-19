package store_test

import (
	"errors"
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

// ListSharedServiceGuilds filters in SQL, by organization and app, on SQLite and on Postgres
// (with FORGE_TEST_POSTGRES_DSN): only services marked shared.
func TestListSharedServiceGuildsListsAnOrganizationsSharedServicesOfAnApp(t *testing.T) {
	for name, db := range leaderStores(t) {
		t.Run(name, func(t *testing.T) {
			prefix := fmt.Sprintf("shared-%s-%d-", name, time.Now().UnixNano())
			org := prefix + "org"
			add := func(id, orgID, appID string, properties store.JSONB) {
				properties["forge_app"] = map[string]interface{}{"id": appID, "version": "1.0.0"}
				require.NoError(t, db.CreateGuild(&store.GuildModel{ID: prefix + id, Name: id, OrganizationID: orgID, CreatedBy: "ana",
					Status: store.GuildStatusRunning, Properties: properties}))
			}
			add("b", org, "ai.example.scholar", store.JSONB{store.ServiceProperty: true, store.ServiceSharedProperty: true})
			add("a", org, "ai.example.scholar", store.JSONB{store.ServiceProperty: true, store.ServiceSharedProperty: true})
			add("not-shared", org, "ai.example.scholar", store.JSONB{store.ServiceProperty: true})
			add("unshared", org, "ai.example.scholar", store.JSONB{store.ServiceProperty: true, store.ServiceSharedProperty: false})
			add("chat", org, "ai.example.scholar", store.JSONB{store.ServiceSharedProperty: true})
			add("other-app", org, "ai.example.todo", store.JSONB{store.ServiceProperty: true, store.ServiceSharedProperty: true})
			add("other-org", prefix+"elsewhere", "ai.example.scholar", store.JSONB{store.ServiceProperty: true, store.ServiceSharedProperty: true})

			shared, err := db.ListSharedServiceGuilds(org, "ai.example.scholar")
			require.NoError(t, err)
			require.Len(t, shared, 2)
			require.Equal(t, prefix+"a", shared[0].ID)
			require.Equal(t, prefix+"b", shared[1].ID)
			none, err := db.ListSharedServiceGuilds(org, "ai.example.missing")
			require.NoError(t, err)
			require.Empty(t, none)
		})
	}
}

func TestForgeOnlyServicePropertiesAreFoundAndStripped(t *testing.T) {
	require.Equal(t, "", store.ForgeOnlyServiceProperty(map[string]interface{}{"other": true}))
	require.Equal(t, store.ServiceProperty, store.ForgeOnlyServiceProperty(map[string]interface{}{store.ServiceProperty: false}))
	require.Equal(t, store.ServiceSharedProperty, store.ForgeOnlyServiceProperty(map[string]interface{}{store.ServiceSharedProperty: true}))
	properties := map[string]interface{}{store.ServiceProperty: true, store.ServiceSharedProperty: true, "other": 1}
	store.StripForgeOnlyServiceProperties(properties)
	require.Equal(t, map[string]interface{}{"other": 1}, properties)
}

// The bindings table: written only through its own methods, read by bound
// guild, on SQLite and on Postgres (with FORGE_TEST_POSTGRES_DSN).
func TestGuildBindingsAreFoundByTheBoundGuild(t *testing.T) {
	for name, db := range leaderStores(t) {
		t.Run(name, func(t *testing.T) {
			prefix := fmt.Sprintf("bind-%s-%d-", name, time.Now().UnixNano())
			guild := func(id string, status store.GuildStatus) {
				require.NoError(t, db.CreateGuild(&store.GuildModel{ID: prefix + id, Name: id, OrganizationID: "org-1", CreatedBy: "ana", Status: status}))
			}
			guild("svc", store.GuildStatusRunning)
			guild("chat-1", store.GuildStatusRunning)
			guild("chat-2", store.GuildStatusStopped)
			bind := func(id string, required bool) {
				require.NoError(t, db.ReplaceGuildBindings(prefix+id, []store.GuildBinding{{
					Field: "research", BoundGuildID: prefix + "svc", AppID: "ai.example.scholar", Version: ">=2.0.0", Required: required, OrgID: "org-1",
				}}))
			}
			bind("chat-1", true)
			bind("chat-2", false)
			// A binding whose guild is gone is left out.
			bind("gone", true)

			dependents, err := db.ListGuildDependents(prefix + "svc")
			require.NoError(t, err)
			require.Len(t, dependents, 2)
			require.Equal(t, prefix+"chat-1", dependents[0].Guild.ID)
			require.True(t, dependents[0].Binding.Required)
			require.Equal(t, prefix+"chat-2", dependents[1].Guild.ID)

			rows, err := db.ListGuildBindings(prefix + "chat-1")
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, ">=2.0.0", rows[0].Version)

			ids, err := db.ListBoundGuildIDs()
			require.NoError(t, err)
			require.Contains(t, ids, prefix+"svc")

			// A check that refuses leaves the status as it was.
			refused := errors.New("a dependent runs")
			err = db.SetGuildStatusChecked(prefix+"svc", store.GuildStatusStopped, func(dependents []store.GuildDependent) error {
				require.Len(t, dependents, 2)
				return refused
			})
			require.ErrorIs(t, err, refused)
			svc, err := db.GetGuild(prefix + "svc")
			require.NoError(t, err)
			require.Equal(t, store.GuildStatusRunning, svc.Status)
			require.NoError(t, db.SetGuildStatusChecked(prefix+"svc", store.GuildStatusStopping, func([]store.GuildDependent) error { return nil }))
			svc, err = db.GetGuild(prefix + "svc")
			require.NoError(t, err)
			require.Equal(t, store.GuildStatusStopping, svc.Status)

			// A dependent's start sees its bound guilds locked, and writes its
			// status only when its check passes.
			err = db.CommitDependentStart(prefix+"chat-1", []string{prefix + "svc"}, nil, store.GuildStatusRequested, func(bound []store.GuildModel) error {
				require.Len(t, bound, 1)
				if bound[0].Status == store.GuildStatusStopping {
					return refused
				}
				return nil
			})
			require.ErrorIs(t, err, refused)
			chat, err := db.GetGuild(prefix + "chat-1")
			require.NoError(t, err)
			require.Equal(t, store.GuildStatusRunning, chat.Status)
			require.NoError(t, db.CommitDependentStart(prefix+"chat-1", []string{prefix + "svc"}, nil, store.GuildStatusRequested, nil))
			chat, err = db.GetGuild(prefix + "chat-1")
			require.NoError(t, err)
			require.Equal(t, store.GuildStatusRequested, chat.Status)

			// Purging a guild removes its own bindings.
			require.NoError(t, db.PurgeGuild(chat))
			rows, err = db.ListGuildBindings(prefix + "chat-1")
			require.NoError(t, err)
			require.Empty(t, rows)
		})
	}
}

func TestDataMigrationsAreRecordedOnce(t *testing.T) {
	db, err := store.NewGormStore(store.DriverSQLite, "file:"+t.TempDir()+"/m.db")
	require.NoError(t, err)
	done, err := db.MigrationDone("x")
	require.NoError(t, err)
	require.False(t, done)
	require.NoError(t, db.MarkMigrationDone("x"))
	require.NoError(t, db.MarkMigrationDone("x"))
	done, err = db.MigrationDone("x")
	require.NoError(t, err)
	require.True(t, done)
}
