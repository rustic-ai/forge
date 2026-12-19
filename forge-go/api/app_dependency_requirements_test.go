package api

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

func dependentBindings(guildID string) []serviceBinding {
	return []serviceBinding{{Field: "research_guild_id", GuildID: guildID, AppID: "ai.example.scholar", Version: ">=2.0.0 <3.0.0", Required: true}}
}

func appDependencyOf(t *testing.T, response LaunchPreflightResponse) *LaunchRequirement {
	t.Helper()
	for i := range response.Requirements {
		if response.Requirements[i].Kind == appDependencyRequirementKind {
			return &response.Requirements[i]
		}
	}
	return nil
}

func TestAppDependencyRequirementSaysWhyThereIsNoService(t *testing.T) {
	db := newFixtureStore(t)
	srv := NewServer(db, nil, nil, nil, nil, ":0")
	check := func(guildID string) *LaunchRequirement {
		response := LaunchPreflightResponse{Ready: true, Status: "ready"}
		srv.addAppDependencyRequirements(&response, &protocol.GuildSpec{}, "org", effectContext{ownerID: "ana"}.withBindings(dependentBindings(guildID)))
		return appDependencyOf(t, response)
	}

	missing := check("")
	require.NotNil(t, missing)
	require.Equal(t, appDependencyAppMissing, missing.AppDependency.Reason)
	require.Equal(t, "ai.example.scholar service", missing.Label)
	require.Equal(t, "This app needs ai.example.scholar version 2.0 or later, before 3.0, which isn't installed. Ask an admin to install it.", missing.Detail)
	require.Nil(t, missing.Action)

	installDependencyManifest(t, db, "org", dependencyManifest("ai.example.scholar", "Scholar", "1.5.0"))
	old := check("")
	require.Equal(t, appDependencyAppOutOfRange, old.AppDependency.Reason)
	require.Equal(t, "This app needs Scholar version 2.0 or later, before 3.0. This organization has Scholar 1.5.", old.Detail)

	installDependencyManifest(t, db, "org", dependencyManifest("ai.example.scholar", "Scholar", "2.2.0"))
	none := check("")
	require.Equal(t, appDependencyNoService, none.AppDependency.Reason)
	require.Equal(t, "This app needs a Scholar service to work.", none.Detail)
	require.NotNil(t, none.Action)
	require.Equal(t, appDependencyStartServiceAction, none.Action.Kind)

	gone := check("svc-deleted")
	require.Equal(t, appDependencyServiceGone, gone.AppDependency.Reason)
	require.Equal(t, "The Scholar service this chat was started with is gone. Start a new one to use another.", gone.Detail)

	addServiceAt(t, db, "svc-old", "ana", "1.5.0", "2026-12-01T00:00:00Z")
	out := check("svc-old")
	require.Equal(t, appDependencyServiceOutOfRange, out.AppDependency.Reason)
	require.Equal(t, "This chat needs Scholar version 2.0 or later, before 3.0, and its service runs Scholar 1.5. Start a new one to use another.", out.Detail)

	addServiceAt(t, db, "svc-bens", "ben", "2.2.0", "2026-12-01T00:00:00Z")
	require.Equal(t, appDependencyServiceGone, check("svc-bens").AppDependency.Reason, "someone else's service is never used")
}

func TestAppDependencyIgnoresOptionalBindings(t *testing.T) {
	db := newFixtureStore(t)
	srv := NewServer(db, nil, nil, nil, nil, ":0")
	bindings := []serviceBinding{{Field: "research_guild_id", AppID: "ai.example.scholar", Version: ">=2.0.0"}}
	response := LaunchPreflightResponse{Ready: true, Status: "ready"}
	srv.addAppDependencyRequirements(&response, &protocol.GuildSpec{}, "org", effectContext{ownerID: "ana"}.withBindings(bindings))
	require.True(t, response.Ready)
	require.Empty(t, response.Requirements)
	_ = store.GuildStatusRunning
}

func TestRememberedPreflightRoutesStartThroughIt(t *testing.T) {
	srv := NewServer(newFixtureStore(t), nil, nil, nil, nil, ":0")
	response := LaunchPreflightResponse{Requirements: []LaunchRequirement{{
		ID: "req_1", Kind: appDependencyRequirementKind, Action: &LaunchRequirementAction{Kind: appDependencyStartServiceAction, Method: "POST"},
	}}}
	srv.rememberLaunchPreflight(&response, "ana", "org", "bp")
	require.Equal(t, "/rustic/catalog/launch-preflights/"+response.ID+"/requirements/req_1/service", response.Requirements[0].Action.Href)
}

func TestServiceUpgradeRefusedOutsideARequiredRange(t *testing.T) {
	db := newFixtureStore(t)
	srv := NewServer(db, nil, nil, nil, nil, ":0")
	installDependencyManifest(t, db, "org", dependencyManifest("ai.example.scholar", "Scholar", "2.2.0"))
	addServiceAt(t, db, "svc", "ana", "2.2.0", "2026-12-01T00:00:00Z")
	bind := func(id, name, owner string, required bool) {
		require.NoError(t, db.CreateGuild(&store.GuildModel{ID: id, Name: name, OrganizationID: "org", CreatedBy: owner, Status: store.GuildStatusRunning}))
		require.NoError(t, db.ReplaceGuildBindings(id, []store.GuildBinding{{Field: "f", BoundGuildID: "svc", AppID: "ai.example.scholar",
			Version: ">=2.0.0 <3.0.0", Required: required, OrgID: "org"}}))
	}
	bind("chat-1", "Budget talk", "ana", true)
	bind("chat-3", "Plans", "ana", true)
	bind("chat-2", "Side chat", "ana", false)
	bind("chat-ben", "Ben's", "ben", true)
	bind("chat-cy", "Cy's", "cy", true)
	service, err := db.GetGuild("svc")
	require.NoError(t, err)

	resp := UpgradePlanResponse{Errors: []string{}, Warnings: []string{}}
	require.NoError(t, srv.checkServiceUpgradeRanges(&resp, service, "3.0.0"))
	require.Equal(t, []string{"This service can't be updated to Scholar 3.0: Budget talk and Plans need Scholar version 2.0 or later, before 3.0."}, resp.Errors)
	require.Equal(t, []string{
		"After this update, Side chat won't use this service.",
		"2 other people's chats won't be able to start again after this update.",
	}, resp.Warnings)

	resp = UpgradePlanResponse{Errors: []string{}, Warnings: []string{}}
	require.NoError(t, srv.checkServiceUpgradeRanges(&resp, service, "2.9.0"))
	require.Empty(t, resp.Errors)
	require.Empty(t, resp.Warnings)
}

func TestChatUpgradeWarnsWhenItsServiceFallsOutOfRange(t *testing.T) {
	resp := UpgradePlanResponse{Warnings: []string{}}
	requirements := LaunchPreflightResponse{Ready: false, Requirements: []LaunchRequirement{{
		ID: "r", Kind: appDependencyRequirementKind, Status: "missing",
		AppDependency: &LaunchAppDependency{AppName: "Scholar", Version: ">=3.0.0", Reason: appDependencyServiceOutOfRange, ServiceVersion: "2.5.0"},
	}}}
	kept, ready := upgradeAppDependencies(&resp, requirements, "chat")
	require.Empty(t, kept)
	require.True(t, ready)
	require.Equal(t, []string{"After this update, this chat needs Scholar version 3.0 or later, and its service runs Scholar 2.5. It won't start again; start a new one to use the update."}, resp.Warnings)
}
