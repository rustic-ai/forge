package envvars

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/secrets"
)

func envOf(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			out[k] = v
		}
	}
	return out
}

// The specs travel in the manifest and credentials in the environment, so a guild of any size
// launches and no credential reaches the file.
func TestBuildAgentLaunch_SpecsInManifestCredentialsInEnv(t *testing.T) {
	agentSpec := &protocol.AgentSpec{
		ID: "g#manager_agent", Name: "Manager", ClassName: "test.Manager",
		Properties: map[string]interface{}{"manager_api_token": "manager-token-value", "organization_id": "org-1"},
	}
	guildSpec := &protocol.GuildSpec{
		ID: "g", Name: "Big", Description: "Big guild",
		Agents:     []protocol.AgentSpec{*agentSpec},
		Properties: map[string]interface{}{"blob": strings.Repeat("x", 300*1024)},
	}
	requirements := protocol.CredentialRequirements{Secrets: []protocol.SecretNeed{{Key: "OPENAI_API_KEY", Env: "OPENAI_API_KEY"}}}
	provider := &mockSecretProvider{secrets: map[string]string{secrets.SecretStoreKey("org-1", "OPENAI_API_KEY"): "sk-secret-value"}}

	launch, err := BuildAgentLaunch(context.Background(), "LAUNCH1", guildSpec, agentSpec, requirements, provider, "org-1", SignIns{})
	if err != nil {
		t.Fatalf("BuildAgentLaunch: %v", err)
	}
	if launch.LaunchID != "LAUNCH1" || launch.Manifest.LaunchID != "LAUNCH1" {
		t.Fatalf("launch id not kept: %q / %q", launch.LaunchID, launch.Manifest.LaunchID)
	}

	env := envOf(launch.Env)
	for _, key := range []string{EnvGuildJSON, EnvAgentConfigJSON, "FORGE_CLIENT_TYPE", "FORGE_CLIENT_PROPERTIES_JSON"} {
		if _, found := env[key]; found {
			t.Errorf("%s must not be in the environment", key)
		}
	}
	if env[EnvLaunchID] != "LAUNCH1" {
		t.Errorf("FORGE_LAUNCH_ID = %q", env[EnvLaunchID])
	}
	if env["OPENAI_API_KEY"] != "sk-secret-value" {
		t.Errorf("secret missing from the environment")
	}
	if env[EnvManagerAPIToken] != "manager-token-value" {
		t.Errorf("manager token missing from the environment")
	}
	for _, entry := range launch.Env {
		if len(entry) > 131071 {
			t.Errorf("environment string of %d bytes", len(entry))
		}
	}

	content, err := launch.MarshalManifest()
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"sk-secret-value", "manager-token-value", "manager_api_token"} {
		if strings.Contains(string(content), secret) {
			t.Errorf("manifest holds %q", secret)
		}
	}
	var manifest map[string]interface{}
	if err := json.Unmarshal(content, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest["schema_version"].(float64) != ManifestSchemaVersion {
		t.Errorf("schema_version = %v", manifest["schema_version"])
	}
	messaging := manifest["messaging"].(map[string]interface{})
	if messaging["client_type"] != "RedisMessagingBackend" {
		t.Errorf("client_type = %v", messaging["client_type"])
	}
	if props := messaging["client_properties"].(map[string]interface{}); props["organization_id"] != "org-1" {
		t.Errorf("organization_id missing from client properties: %v", props)
	}
	if guild := manifest["guild_spec"].(map[string]interface{}); len(guild["properties"].(map[string]interface{})["blob"].(string)) != 300*1024 {
		t.Errorf("guild spec not carried whole")
	}
	// The caller's spec keeps its token: only the manifest's copy loses it.
	if agentSpec.Properties["manager_api_token"] != "manager-token-value" {
		t.Errorf("the caller's agent spec was modified")
	}
}

func TestBuildAgentLaunch_MintsLaunchID(t *testing.T) {
	launch, err := BuildAgentLaunch(context.Background(), "", &protocol.GuildSpec{ID: "g"}, &protocol.AgentSpec{ID: "a"},
		protocol.NewCredentialRequirements(), &mockSecretProvider{secrets: map[string]string{}}, "", SignIns{})
	if err != nil {
		t.Fatal(err)
	}
	if len(launch.LaunchID) != 26 || launch.Manifest.LaunchID != launch.LaunchID {
		t.Fatalf("launch id %q / %q", launch.LaunchID, launch.Manifest.LaunchID)
	}
}

// Messaging settings with a credential stay out of the manifest; the runner reads the client
// set in the environment in place of the manifest's.
func TestBuildAgentLaunch_MessagingCredentialsStayInEnv(t *testing.T) {
	guildSpec := &protocol.GuildSpec{
		ID: "g", Name: "G", Description: "G",
		Properties: map[string]interface{}{"messaging": map[string]interface{}{
			"backend_module": "rustic_ai.redis.messaging.backend",
			"backend_class":  "RedisMessagingBackend",
			"backend_config": map[string]interface{}{"redis_client": map[string]interface{}{"host": "r", "password": "redis-pass"}},
		}},
	}
	launch, err := BuildAgentLaunch(context.Background(), "L", guildSpec, &protocol.AgentSpec{ID: "a"},
		protocol.NewCredentialRequirements(), &mockSecretProvider{secrets: map[string]string{}}, "org-1", SignIns{})
	if err != nil {
		t.Fatal(err)
	}
	if launch.Manifest.Messaging != nil {
		t.Fatalf("messaging with a password must not be in the manifest")
	}
	env := envOf(launch.Env)
	if env["FORGE_CLIENT_TYPE"] != "RedisMessagingBackend" || !strings.Contains(env["FORGE_CLIENT_PROPERTIES_JSON"], "redis-pass") {
		t.Fatalf("messaging client missing from the environment: %v", env)
	}
	if props := launch.MessagingProperties(); props["organization_id"] != "org-1" {
		t.Fatalf("MessagingProperties = %v", props)
	}
}

func TestContainsCredential(t *testing.T) {
	cases := []struct {
		value interface{}
		want  bool
	}{
		{map[string]interface{}{"redis_client": map[string]interface{}{"host": "h", "port": 6379}}, false},
		{map[string]interface{}{"nats_client": map[string]interface{}{"servers": []interface{}{"nats://h:4222"}}}, false},
		{map[string]interface{}{"nats_client": map[string]interface{}{"servers": []interface{}{"nats://u:p@h:4222"}}}, true},
		{map[string]interface{}{"redis_client": map[string]interface{}{"password": "p"}}, true},
		{map[string]interface{}{"redis_client": map[string]interface{}{"password": ""}}, false},
		{map[string]interface{}{"token": "t"}, true},
	}
	for i, tc := range cases {
		if got := containsCredential(tc.value); got != tc.want {
			t.Errorf("case %d: containsCredential(%v) = %v, want %v", i, tc.value, got, tc.want)
		}
	}
}
