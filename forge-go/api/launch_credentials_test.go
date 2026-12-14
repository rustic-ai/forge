package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/dependencies/deptest"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/secrets"
)

const credentialTestLLMType = "rustic_ai.core.guild.agent_ext.depends.llm.llm.LLM"

// credentialFixture is a server whose registry has an agent that needs SERP_API_KEY and one that
// needs nothing, and whose dependency profiles include a model with a mandatory key, a model with
// an optional key, and a model with none.
type credentialFixture struct {
	srv     *Server
	mr      *miniredis.Miniredis
	db      store.Store
	mux     *http.ServeMux
	secrets *secrets.InMemorySecretStore
}

func newCredentialFixture(t *testing.T) *credentialFixture {
	t.Helper()
	srv, mr, db, mux := setupGuildActionServer(t)
	mux.HandleFunc("POST /api/guilds/{id}/agents/{agent_id}/remove", srv.HandleRemoveGuildAgent)
	mux.HandleFunc("POST /manager/guilds/{guild_id}/agents/ensure", srv.HandleManagerEnsureAgent)
	mux.HandleFunc("POST /manager/guilds/{guild_id}/lifecycle/heartbeat", srv.HandleManagerProcessHeartbeat)

	dir := t.TempDir()
	registryPath := filepath.Join(dir, "registry.yaml")
	require.NoError(t, os.WriteFile(registryPath, []byte(`entries:
  - id: SERPAgent
    class_name: rustic_ai.core.test.SERPAgent
    runtime: binary
    executable: serp-agent
    requirements:
      secrets:
        - key: SERP_API_KEY
          env: SERP_API_KEY
          label: SERP API Key
  - id: Plain
    class_name: rustic_ai.core.test.Plain
    runtime: binary
    executable: plain-agent
`), 0o600))
	reg, err := registry.Load(registryPath, nil)
	require.NoError(t, err)
	profile := func(key, name, requirements string) string {
		return key + `:
  class_name: example.LLMResolver
  provided_type: ` + credentialTestLLMType + `
  catalog:
    display_name: ` + name + `
    capabilities: [chat]
    selectable: true
` + requirements + `  properties:
    model: ` + key + `/model
`
	}
	config := profile("cloud", "Cloud Model", `  requirements:
    secrets:
      - key: CLOUD_API_KEY
        env: CLOUD_API_KEY
        label: Cloud API Key
`) + profile("hosted", "Hosted Model", `  requirements:
    secrets:
      - key: HOSTED_API_KEY
        env: HOSTED_API_KEY
        label: Hosted API Key
        optional: true
`) + profile("local", "Local Model", "")
	deptest.Legacy(t, db, config, "org-1")

	secretStore := secrets.NewInMemorySecretStore()
	srv.credentialRegistry = reg
	srv.secretManager = secrets.NewManager(secretStore)
	srv.launchPreflights = newLaunchPreflightCache()
	return &credentialFixture{srv: srv, mr: mr, db: db, mux: mux, secrets: secretStore}
}

// createCredentialGuild stores a running guild with a search agent (SERP_API_KEY), a plain
// agent, its creator's proxy and a catalog of models to add later.
func (f *credentialFixture) createCredentialGuild(t *testing.T, guildID string, catalog map[string]interface{}) {
	t.Helper()
	properties := store.JSONB{}
	if catalog != nil {
		properties["dependency_selections"] = map[string]interface{}{"later_models": catalog}
	}
	require.NoError(t, f.db.CreateGuild(&store.GuildModel{
		ID: guildID, Name: "Credential Guild", Description: "test", OrganizationID: "org-1", CreatedBy: "user-1",
		BackendConfig: store.JSONB{}, DependencyMap: store.JSONB{}, Properties: properties, Status: store.GuildStatusRunning,
	}))
	for id, class := range map[string]string{guildID + "#search": "rustic_ai.core.test.SERPAgent", guildID + "#plain": "rustic_ai.core.test.Plain", "upa-user-1": "rustic_ai.core.test.Plain"} {
		require.NoError(t, f.db.CreateAgent(&store.AgentModel{
			ID: id, GuildID: &guildID, Name: id, ClassName: class, Status: store.AgentStatusRunning,
		}))
	}
}

func catalogOf(profiles ...string) map[string]interface{} {
	selected := map[string]interface{}{}
	for _, key := range profiles {
		selected[key] = map[string]interface{}{"display_name": key + " (chosen)"}
	}
	return map[string]interface{}{"field_title": "Models to add later", "profiles": selected}
}

func requirementByLabel(t *testing.T, response LaunchPreflightResponse, label string) LaunchRequirement {
	t.Helper()
	for _, requirement := range response.Requirements {
		if requirement.Label == label {
			return requirement
		}
	}
	t.Fatalf("no requirement %q in %+v", label, response.Requirements)
	return LaunchRequirement{}
}

func TestPreflight_ModelsToAddLaterNeedTheirKeys(t *testing.T) {
	f := newCredentialFixture(t)
	spec := &protocol.GuildSpec{
		ID: "catalog-guild", Name: "Catalog",
		Agents: []protocol.AgentSpec{{ID: "catalog-guild#plain", Name: "Plain", ClassName: "rustic_ai.core.test.Plain"}},
		Properties: map[string]interface{}{"dependency_selections": map[string]interface{}{
			// "retired" is no longer configured: it can't be added, so it needs nothing.
			"later_models": catalogOf("cloud", "hosted", "local", "retired"),
		}},
	}

	blocked, err := f.srv.evaluateRequirements(spec, nil, "org-1", effectContext{})
	require.NoError(t, err)
	assert.False(t, blocked.Ready)
	require.Len(t, blocked.Requirements, 2)
	cloud := requirementByLabel(t, blocked, "Cloud API Key")
	assert.False(t, cloud.Optional)
	assert.Equal(t, "missing", cloud.Status)
	assert.Equal(t, []CredentialRequirementSource{{
		Origin: "catalog", CatalogKey: "later_models", FieldTitle: "Models to add later",
		ProfileKey: "cloud", ProfileName: "cloud (chosen)",
	}}, cloud.Sources)
	hosted := requirementByLabel(t, blocked, "Hosted API Key")
	assert.True(t, hosted.Optional, "an optional model key stays optional")
	encoded, _ := json.Marshal(cloud.Sources[0])
	assert.NotContains(t, string(encoded), "agent_id", "no agent uses a model added later yet")

	require.NoError(t, f.secrets.Save("org-1", "CLOUD_API_KEY", "k"))
	ready, err := f.srv.evaluateRequirements(spec, nil, "org-1", effectContext{})
	require.NoError(t, err)
	assert.True(t, ready.Ready)

	require.True(t, f.secrets.Delete("org-1", "CLOUD_API_KEY"))
	spec.Properties["dependency_selections"] = map[string]interface{}{"later_models": catalogOf("local")}
	unticked, err := f.srv.evaluateRequirements(spec, nil, "org-1", effectContext{})
	require.NoError(t, err)
	assert.True(t, unticked.Ready, "a model that isn't offered needs no key")
}

func TestRelaunch_IsBlockedWhileACredentialIsMissing(t *testing.T) {
	f := newCredentialFixture(t)
	const guildID = "relaunch-blocked"
	f.createCredentialGuild(t, guildID, catalogOf("cloud"))
	require.NoError(t, f.secrets.Save("org-1", "SERP_API_KEY", "serp"))

	rr := postAction(t, f.mux, "/api/guilds/"+guildID+"/relaunch", nil)
	require.Equal(t, http.StatusPreconditionFailed, rr.Code, rr.Body.String())
	var preflight LaunchPreflightResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &preflight))
	assert.NotEmpty(t, preflight.ID)
	assert.False(t, preflight.Ready)
	cloud := requirementByLabel(t, preflight, "Cloud API Key")
	assert.Equal(t, "missing", cloud.Status, "a model to add later blocks the relaunch")
	assert.Equal(t, "configured", requirementByLabel(t, preflight, "SERP API Key").Status)
	require.NotNil(t, cloud.Action)
	assert.Empty(t, controlCommands(t, f.mr), "nothing launches while a key is missing")

	// The preflight's action sets the key, as it does for a blueprint launch.
	body, _ := json.Marshal(launchSecretActionRequest{Value: base64.StdEncoding.EncodeToString([]byte("cloud"))})
	action := httptest.NewRequest(http.MethodPost, cloud.Action.Href, bytes.NewReader(body))
	action.SetPathValue("preflight_id", preflight.ID)
	action.SetPathValue("requirement_id", cloud.ID)
	action.Header.Set("X-Forge-Effective-User", "user-1")
	action.Header.Set("X-Forge-Effective-Org", "org-1")
	recorder := httptest.NewRecorder()
	f.srv.handleLaunchSecretAction()(recorder, action)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())

	rr = postAction(t, f.mux, "/api/guilds/"+guildID+"/relaunch", nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.JSONEq(t, `{"is_relaunching":true}`, rr.Body.String())
	assert.NotEmpty(t, controlCommands(t, f.mr))
}

func TestRetry_ChecksTheCredentialsOfWhatItLaunches(t *testing.T) {
	f := newCredentialFixture(t)
	const guildID = "retry-blocked"
	f.createCredentialGuild(t, guildID, nil)
	setManagerStatus(t, f.mr, guildID, `{"state":"running","launch_id":"01JLIVEMANAGERLAUNCH000000"}`)

	rr := postAction(t, f.mux, "/api/guilds/"+guildID+"/retry", RetryGuildRequest{RequestedBy: "user-1"})
	require.Equal(t, http.StatusPreconditionFailed, rr.Code, rr.Body.String())
	var preflight LaunchPreflightResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &preflight))
	require.Len(t, preflight.Requirements, 1)
	assert.Equal(t, "SERP API Key", preflight.Requirements[0].Label)
	assert.Empty(t, systemTopicMessages(t, f.srv, guildID), "the manager is not asked to retry")

	rr = postAction(t, f.mux, "/api/guilds/"+guildID+"/retry", RetryGuildRequest{RequestedBy: "user-1", AgentIDs: []string{guildID + "#search"}})
	require.Equal(t, http.StatusPreconditionFailed, rr.Code, rr.Body.String())

	rr = postAction(t, f.mux, "/api/guilds/"+guildID+"/retry", RetryGuildRequest{RequestedBy: "user-1", AgentIDs: []string{guildID + "#plain"}})
	require.Equal(t, http.StatusAccepted, rr.Code, "another agent's missing key doesn't hold up this one: %s", rr.Body.String())
	assert.Len(t, systemTopicMessages(t, f.srv, guildID), 1)
}

func TestEnsureAgent_NamesTheCredentialsTheAgentWouldLackOnEveryPath(t *testing.T) {
	f := newCredentialFixture(t)
	const guildID = "ensure-creds"
	f.createCredentialGuild(t, guildID, nil)
	added := protocol.AgentSpec{ID: guildID + "#added", Name: "Researcher", Description: "d", ClassName: "rustic_ai.core.test.SERPAgent"}
	ensure := func() (int, EnsureAgentResponse) {
		rr := postAction(t, f.mux, "/manager/guilds/"+guildID+"/agents/ensure", EnsureAgentRequest{Version: "1", AgentSpec: &added, DependencyProfiles: []string{"cloud"}})
		var response EnsureAgentResponse
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &response), rr.Body.String())
		return rr.Code, response
	}

	code, created := ensure()
	require.Equal(t, http.StatusCreated, code)
	labels := []string{}
	for _, need := range created.MissingCredentials {
		require.NotNil(t, need.Key)
		labels = append(labels, need.Label+"="+*need.Key)
	}
	assert.Equal(t, []string{"Cloud API Key=CLOUD_API_KEY", "SERP API Key=SERP_API_KEY"}, labels)

	code, again := ensure()
	require.Equal(t, http.StatusOK, code)
	assert.Len(t, again.MissingCredentials, 2, "an existing row reports them too")

	require.NoError(t, f.secrets.Save("org-1", "CLOUD_API_KEY", "k"))
	require.NoError(t, f.secrets.Save("org-1", "SERP_API_KEY", "k"))
	_, ready := ensure()
	assert.Equal(t, []launchevents.CredentialNeed{}, ready.MissingCredentials)
}

func TestRejectedCredentialFailureNamesTheAgentsKeys(t *testing.T) {
	f := newCredentialFixture(t)
	const guildID = "rejected-creds"
	f.createCredentialGuild(t, guildID, nil)
	require.NoError(t, f.secrets.Save("org-1", "SERP_API_KEY", "wrong"))

	rr := postAction(t, f.mux, "/manager/guilds/"+guildID+"/lifecycle/heartbeat", HeartbeatStatusUpdateRequest{
		AgentID:     guildID + "#search",
		AgentStatus: store.AgentStatusError,
		LastError:   json.RawMessage(`{"launch_id":"","reason":"credential_rejected","terminal":true,"lifecycle":"crashed","message":"Its llm credentials were rejected: invalid key","at":"2026-01-01T00:00:00+00:00","source":"guild_manager","missing_credentials":[]}`),
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	agent, err := f.db.GetAgent(guildID, guildID+"#search")
	require.NoError(t, err)
	var failure struct {
		Reason             string                        `json:"reason"`
		Message            string                        `json:"message"`
		MissingCredentials []launchevents.CredentialNeed `json:"missing_credentials"`
	}
	require.NoError(t, json.Unmarshal(agent.LastError, &failure))
	assert.Equal(t, "credential_rejected", failure.Reason)
	assert.Contains(t, failure.Message, "invalid key")
	require.Len(t, failure.MissingCredentials, 1)
	assert.Equal(t, "SERP API Key", failure.MissingCredentials[0].Label)
	assert.Equal(t, "SERP_API_KEY", *failure.MissingCredentials[0].Key)
}

func TestRemoveGuildAgent(t *testing.T) {
	f := newCredentialFixture(t)
	const guildID = "remove-agent"
	f.createCredentialGuild(t, guildID, nil)
	remove := func(agentID string) *httptest.ResponseRecorder {
		return postAction(t, f.mux, "/api/guilds/"+guildID+"/agents/"+agentID+"/remove", RemoveGuildAgentRequest{RequestedBy: "user-1"})
	}

	assert.Equal(t, http.StatusConflict, remove(guildID+"%23search").Code, "no manager runs to remove it")

	setManagerStatus(t, f.mr, guildID, `{"state":"running","launch_id":"01JLIVEMANAGERLAUNCH000000"}`)
	assert.Equal(t, http.StatusBadRequest, remove(guildID+"%23manager_agent").Code)
	assert.Equal(t, http.StatusBadRequest, remove("upa-user-1").Code)
	assert.Equal(t, http.StatusNotFound, remove(guildID+"%23missing").Code)

	rr := remove(guildID + "%23search")
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	assert.Equal(t, "requested", actionMode(t, rr))
	msgs := systemTopicMessages(t, f.srv, guildID)
	require.Len(t, msgs, 1)
	require.NotNil(t, msgs[0].Sender.ID)
	assert.Equal(t, launchevents.SenderPlatformAPI, *msgs[0].Sender.ID)
	assert.Equal(t, launchevents.RemoveAgentFormat, msgs[0].Format)
	assert.JSONEq(t, `{"agent_id":"remove-agent#search"}`, string(msgs[0].Payload))
}
