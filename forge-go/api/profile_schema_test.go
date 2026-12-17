package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/dependencies/deptest"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/oauth"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

// profileSchemaServer is a Forge outside local identity mode that trusts the
// front end's role header, with a chat implementation that declares credential
// slots and one that declares none, and four OAuth providers.
func profileSchemaServer(t *testing.T) (*Server, store.Store) {
	t.Helper()
	t.Setenv("FORGE_IDENTITY_MODE", "external")
	t.Setenv(trustRoleHeaderEnv, "1")
	db := newFixtureStore(t)
	deptest.Implementation(t, db, dependencies.Implementation{
		ID: "com.example.chat", Version: "2.0.0", ClassName: "chat.Resolver", ProvidedType: "test.Chat",
		Capabilities: []string{"chat", "tools"},
		PropertiesSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"model": map[string]interface{}{"type": "string"},
				"conf":  map[string]interface{}{"$ref": "#/$defs/Conf"},
			},
			"$defs": map[string]interface{}{
				"Conf": map[string]interface{}{"type": "object", "properties": map[string]interface{}{"base_url": map[string]interface{}{"type": "string"}}},
			},
		},
		CredentialSlots: []dependencies.CredentialSlot{
			{Env: "OPENAI_API_KEY", Label: "OpenAI-compatible key"},
			{Env: "ANTHROPIC_API_KEY", Label: "Anthropic key"},
		},
		Presets: []dependencies.Preset{{
			ID: "openai", DisplayName: "OpenAI", Provider: "openai", Capabilities: []string{"vision"},
			Requirements: protocol.CredentialRequirements{Secrets: []protocol.SecretNeed{{Key: "OPENAI_API_KEY", Env: "OPENAI_API_KEY", Label: "OpenAI key"}}},
		}},
	})
	deptest.Implementation(t, db, dependencies.Implementation{
		ID: "com.example.plain", Version: "1.0.0", ClassName: "plain.Resolver", ProvidedType: "test.Chat",
		Presets: []dependencies.Preset{{
			ID: "plain", DisplayName: "Plain",
			Requirements: protocol.CredentialRequirements{Secrets: []protocol.SecretNeed{{Key: "PLAIN_KEY", Env: "PLAIN_KEY", Label: "Plain key"}}},
		}},
	})
	s := NewServer(db, nil, nil, nil, nil, ":0")
	s.oauthManager = oauth.NewManager(&oauth.ProvidersConfig{Providers: map[string]oauth.ProviderConfig{
		"dragonscale": {DisplayName: "Dragonscale", SignIn: oauth.SignInPerson},
		"shared":      {DisplayName: "Shared", Scopes: []string{"read", "write"}},
		"acme":        {DisplayName: "Acme", Visibility: oauth.VisibilityOrganization, Organizations: []string{"other-org"}},
		"shiti":       {DisplayName: "Shiti's", Visibility: oauth.VisibilityPrivate, Owner: "member-1"},
	}})
	return s, db
}

// asPerson calls a handler as a person the front end vouches for.
func callAsPerson(t *testing.T, handler http.HandlerFunc, method, target string, body interface{}, pathValues map[string]string, userID string, admin bool) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		data, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(data)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, target, reader)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(effectiveUserHeader, userID)
	req.Header.Set(effectiveOrgHeader, testOrgID)
	if admin {
		req.Header.Set(effectiveRoleHeader, roleOrgAdmin)
	}
	for key, value := range pathValues {
		req.SetPathValue(key, value)
	}
	rr := httptest.NewRecorder()
	handler(rr, req)
	return rr
}

func getSchema(t *testing.T, s *Server, implID, version, userID string, admin bool) map[string]interface{} {
	t.Helper()
	rr := callAsPerson(t, s.handleGetProfileSchema(), http.MethodGet, "/catalog/dependency-implementations/x/versions/y/profile-schema", nil,
		map[string]string{"implementation_id": implID, "version": version}, userID, admin)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var schema map[string]interface{}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &schema))
	return schema
}

func schemaAt(t *testing.T, node interface{}, keys ...string) interface{} {
	t.Helper()
	for _, key := range keys {
		m, ok := node.(map[string]interface{})
		require.True(t, ok, "no object at %s", key)
		node = m[key]
	}
	return node
}

func TestProfileSchemaIsDrawnFromTheImplementation(t *testing.T) {
	s, _ := profileSchemaServer(t)
	schema := getSchema(t, s, "com.example.chat", "2.0.0", "admin-1", true)

	// Settings are nested, with their $defs lifted to the top.
	assert.Equal(t, "#/$defs/Conf", schemaAt(t, schema, "properties", "properties", "properties", "conf", "$ref"))
	assert.NotNil(t, schemaAt(t, schema, "$defs", "Conf"))
	assert.Nil(t, schemaAt(t, schema, "properties", "properties", "$defs"))

	// Capabilities: the implementation's and its presets'.
	assert.ElementsMatch(t, []interface{}{"chat", "tools", "vision"}, schemaAt(t, schema, "properties", "capabilities", "items", "enum"))

	// Keys and sign-ins use only the declared slots, titled with their labels.
	env := schemaAt(t, schema, "properties", "requirements", "properties", "secrets", "items", "properties", "env", "oneOf").([]interface{})
	assert.Equal(t, []interface{}{
		map[string]interface{}{"const": "OPENAI_API_KEY", "title": "OpenAI-compatible key"},
		map[string]interface{}{"const": "ANTHROPIC_API_KEY", "title": "Anthropic key"},
	}, env)
	assert.Equal(t, false, schemaAt(t, schema, "properties", "requirements", "properties", "secrets", "items", "additionalProperties"))

	// Providers: those the person can see, titled with their names. Acme is
	// another organization's; Shiti's is private to another person.
	providers := schemaAt(t, schema, "properties", "requirements", "properties", "oauth", "items", "properties", "provider", "oneOf").([]interface{})
	assert.Equal(t, []interface{}{
		map[string]interface{}{"const": "dragonscale", "title": "Dragonscale"},
		map[string]interface{}{"const": "shared", "title": "Shared"},
	}, providers)

	// An admin may change everything.
	assert.Nil(t, schemaAt(t, schema, "properties", "provider", "readOnly"))
	assert.Nil(t, schemaAt(t, schema, "properties", "requirements", "properties", "secrets", "readOnly"))
}

func TestProfileSchemaForAMember(t *testing.T) {
	s, _ := profileSchemaServer(t)
	schema := getSchema(t, s, "com.example.chat", "2.0.0", "member-2", false)
	assert.Equal(t, true, schemaAt(t, schema, "properties", "provider", "readOnly"))
	assert.Equal(t, "Only an admin can change these.", schemaAt(t, schema, "properties", "provider", "description"))
	assert.Equal(t, true, schemaAt(t, schema, "properties", "requirements", "properties", "secrets", "readOnly"))
	assert.Equal(t, true, schemaAt(t, schema, "properties", "requirements", "properties", "oauth", "readOnly"))

	// The owner of a private provider may add a sign-in with it.
	owner := getSchema(t, s, "com.example.chat", "2.0.0", "member-1", false)
	assert.Nil(t, schemaAt(t, owner, "properties", "requirements", "properties", "oauth", "readOnly"))
	assert.Equal(t, true, schemaAt(t, owner, "properties", "requirements", "properties", "secrets", "readOnly"))
	providers := schemaAt(t, owner, "properties", "requirements", "properties", "oauth", "items", "properties", "provider", "oneOf").([]interface{})
	assert.Contains(t, providers, map[string]interface{}{"const": "shiti", "title": "Shiti's"})
}

func TestProfileSchemaWithoutSlotsHasNoKeysOrSignIns(t *testing.T) {
	s, _ := profileSchemaServer(t)
	schema := getSchema(t, s, "com.example.plain", "1.0.0", "admin-1", true)
	assert.Nil(t, schemaAt(t, schema, "properties", "requirements"))
	assert.NotNil(t, schemaAt(t, schema, "properties", "provider"))
}

func TestProfileSaveRules(t *testing.T) {
	s, db := profileSchemaServer(t)
	q := "?organization_id=" + testOrgID
	save := func(id, userID string, admin bool, req SaveDependencyProfileRequest) *httptest.ResponseRecorder {
		return callAsPerson(t, s.handleSaveDependencyProfile(), http.MethodPut, "/catalog/dependency-profiles/"+id+q, req, map[string]string{"profile_id": id}, userID, admin)
	}
	signIn := func(provider, env string) *protocol.CredentialRequirements {
		return &protocol.CredentialRequirements{OAuth: []protocol.OAuthNeed{{Provider: provider, Env: env, Scopes: []string{}}}}
	}

	// A member may save a preset as it is.
	rr := save("from-preset", "member-2", false, SaveDependencyProfileRequest{ImplementationID: "com.example.chat", Preset: "openai"})
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())

	// A member may not set the provider, keys or sign-ins.
	for name, req := range map[string]SaveDependencyProfileRequest{
		"provider":   {ImplementationID: "com.example.chat", Provider: "dragonscale"},
		"sign-in":    {ImplementationID: "com.example.chat", Requirements: signIn("dragonscale", "OPENAI_API_KEY")},
		"preset-key": {ImplementationID: "com.example.chat", Preset: "openai", Requirements: &protocol.CredentialRequirements{Secrets: []protocol.SecretNeed{{Key: "OTHER", Env: "OPENAI_API_KEY"}}}},
	} {
		rr := save("member-"+name, "member-2", false, req)
		assert.Equal(t, http.StatusForbidden, rr.Code, name)
		assert.Contains(t, rr.Body.String(), "Only an admin can set a profile's provider, keys or sign-ins.", name)
	}

	// The owner of a private provider may sign in with it.
	rr = save("shitis", "member-1", false, SaveDependencyProfileRequest{ImplementationID: "com.example.chat", Requirements: signIn("shiti", "OPENAI_API_KEY")})
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())

	// An admin may; the label comes from the provider, not the request.
	req := SaveDependencyProfileRequest{ImplementationID: "com.example.chat", Provider: "dragonscale", Requirements: signIn("dragonscale", "OPENAI_API_KEY")}
	req.Requirements.OAuth[0].Label = "Something else"
	rr = save("shitis_llm", "admin-1", true, req)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	var saved DependencyProfileResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &saved))
	require.Len(t, saved.OwnRequirements.OAuth, 1)
	assert.Equal(t, "Dragonscale", saved.OwnRequirements.OAuth[0].Label)
	assert.Equal(t, "dragonscale", saved.Provider)

	// The list holds a profile with a private provider only for its owner.
	list := func(userID string) []string {
		rr := callAsPerson(t, s.handleListDependencyProfiles(), http.MethodGet, "/catalog/dependency-profiles"+q, nil, nil, userID, true)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var items []DependencyProfileListItem
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &items))
		ids := []string{}
		for _, item := range items {
			ids = append(ids, item.ID)
		}
		return ids
	}
	assert.Contains(t, list("member-1"), "shitis")
	assert.NotContains(t, list("admin-1"), "shitis")

	// Refused even for an admin.
	for name, tc := range map[string]struct {
		req    SaveDependencyProfileRequest
		detail string
	}{
		"not a slot": {SaveDependencyProfileRequest{ImplementationID: "com.example.chat", Requirements: signIn("dragonscale", "AZURE_API_KEY")},
			"AZURE_API_KEY isn't a variable this implementation reads a key from."},
		"one variable twice": {SaveDependencyProfileRequest{ImplementationID: "com.example.chat", Requirements: &protocol.CredentialRequirements{
			Secrets: []protocol.SecretNeed{{Key: "K", Env: "OPENAI_API_KEY"}},
			OAuth:   []protocol.OAuthNeed{{Provider: "dragonscale", Env: "OPENAI_API_KEY", Scopes: []string{}}},
		}}, "Two credentials can't use OPENAI_API_KEY."},
		"a platform variable": {SaveDependencyProfileRequest{ImplementationID: "com.example.chat", Requirements: signIn("dragonscale", "FORGE_MANAGER_API_TOKEN")},
			"FORGE_MANAGER_API_TOKEN is set by Forge and can't hold a credential."},
		"a provider out of sight": {SaveDependencyProfileRequest{ImplementationID: "com.example.chat", Requirements: signIn("acme", "OPENAI_API_KEY")},
			"No sign-in provider named acme."},
		"another person's private provider": {SaveDependencyProfileRequest{ImplementationID: "com.example.chat", Requirements: signIn("shiti", "OPENAI_API_KEY")},
			"No sign-in provider named shiti."},
		"a capability no one has": {SaveDependencyProfileRequest{ImplementationID: "com.example.chat", Capabilities: []string{"audio"}}, "audio"},
		"an own key without slots": {SaveDependencyProfileRequest{ImplementationID: "com.example.plain", Requirements: &protocol.CredentialRequirements{
			Secrets: []protocol.SecretNeed{{Key: "X", Env: "OTHER_KEY"}},
		}}, "OTHER_KEY isn't a variable this implementation reads a key from."},
	} {
		rr := save("refused", "admin-1", true, tc.req)
		assert.GreaterOrEqual(t, rr.Code, 400, name)
		assert.Contains(t, rr.Body.String(), tc.detail, name)
	}

	// A profile without slots may still be made from its preset.
	rr = save("plain", "admin-1", true, SaveDependencyProfileRequest{ImplementationID: "com.example.plain", Preset: "plain"})
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())

	// A profile with a private provider can't be the organization's default.
	rr = callAsPerson(t, s.handleSaveDependencyBinding(), http.MethodPut, "/catalog/dependency-bindings"+q,
		DependencyBindingRequest{Level: "org", Match: "type", ProvidedType: "test.Chat", ProfileID: "shitis"}, nil, "admin-1", true)
	assert.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), "private to one person")
	_ = db
}
