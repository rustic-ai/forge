package envvars

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/oauth"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/secrets"
)

type mockSecretProvider struct {
	secrets map[string]string
}

func (m *mockSecretProvider) Resolve(ctx context.Context, key string) (string, error) {
	val, ok := m.secrets[key]
	if !ok {
		return "", secrets.ErrSecretNotFound
	}
	return val, nil
}

// buildFullEnv flattens a launch into the environment an old runner reads it from: the
// launch's own environment plus its legacy variables, as a binary runtime receives them.
func buildFullEnv(
	ctx context.Context,
	guildSpec *protocol.GuildSpec,
	agentSpec *protocol.AgentSpec,
	requirements protocol.CredentialRequirements,
	provider secrets.SecretProvider,
	orgID string,
) ([]string, error) {
	launch, err := BuildAgentLaunch(ctx, "", guildSpec, agentSpec, requirements, provider, orgID, SignIns{})
	if err != nil {
		return nil, err
	}
	legacy, err := launch.LegacyEnv()
	if err != nil {
		return nil, err
	}
	return append(append([]string{}, launch.Env...), legacy...), nil
}

func TestBuildAgentEnv(t *testing.T) {
	ctx := context.Background()

	guildSpec := &protocol.GuildSpec{
		ID:   "test-org/test-guild",
		Name: "Test Guild",
		Properties: map[string]interface{}{
			"messaging": map[string]interface{}{
				"backend_class": "RedisMessagingBackend",
				"backend_config": map[string]interface{}{
					"host": "localhost",
					"port": 6379,
				},
			},
		},
	}

	agentSpec := &protocol.AgentSpec{ID: "AgentA", Name: "Agent A", ClassName: "test.AgentA"}
	orgID := "test-org"
	requirements := protocol.CredentialRequirements{Secrets: []protocol.SecretNeed{
		{Key: "API_KEY", Env: "API_KEY", Label: "API Key"},
		{Key: "DB_PASS", Env: "DB_PASS", Label: "Database Password"},
	}}

	provider := &mockSecretProvider{
		secrets: map[string]string{
			secrets.SecretStoreKey(orgID, "API_KEY"): "secret123",
			secrets.SecretStoreKey(orgID, "DB_PASS"): "passWORD",
		},
	}

	envSlice, err := buildFullEnv(ctx, guildSpec, agentSpec, requirements, provider, orgID)
	if err != nil {
		t.Fatalf("BuildAgentEnv failed: %v", err)
	}

	envMap := make(map[string]string)
	for _, e := range envSlice {
		parts := strings.SplitN(e, "=", 2)
		if len(parts) == 2 {
			envMap[parts[0]] = parts[1]
		}
	}

	// Verify secrets
	if envMap["API_KEY"] != "secret123" {
		t.Errorf("Expected API_KEY=secret123, got %s", envMap["API_KEY"])
	}
	if envMap["DB_PASS"] != "passWORD" {
		t.Errorf("Expected DB_PASS=passWORD, got %s", envMap["DB_PASS"])
	}

	// Verify structural config
	if envMap["FORGE_CLIENT_TYPE"] != "RedisMessagingBackend" {
		t.Errorf("Expected FORGE_CLIENT_TYPE=RedisMessagingBackend, got %s", envMap["FORGE_CLIENT_TYPE"])
	}

	var parsedBackend map[string]interface{}
	if err := json.Unmarshal([]byte(envMap["FORGE_CLIENT_PROPERTIES_JSON"]), &parsedBackend); err != nil {
		t.Fatalf("Failed to parse FORGE_CLIENT_PROPERTIES_JSON: %v", err)
	}
	if parsedBackend["host"] != "localhost" || parsedBackend["port"].(float64) != 6379 {
		t.Errorf("Unexpected FORGE_CLIENT_PROPERTIES_JSON: %v", parsedBackend)
	}

	optional := true
	requirements.Secrets = append(requirements.Secrets, protocol.SecretNeed{Key: "MISSING_KEY", Env: "MISSING_KEY", Label: "Missing Key", Optional: &optional})
	envSlice, err = buildFullEnv(ctx, guildSpec, agentSpec, requirements, provider, orgID)
	if err != nil {
		t.Fatalf("Expected BuildAgentEnv to succeed despite missing secret, got: %v", err)
	}

	for _, e := range envSlice {
		if strings.HasPrefix(e, "MISSING_KEY=") {
			t.Errorf("MISSING_KEY should not be in environment, but found: %s", e)
		}
	}
}

func TestBuildAgentEnv_RedisOSOverride(t *testing.T) {
	ctx := context.Background()

	guildSpec := &protocol.GuildSpec{
		ID:   "test-override",
		Name: "Test Override",
		Properties: map[string]interface{}{
			"messaging": map[string]interface{}{
				"backend_class": "RedisMessagingBackend",
			},
		},
	}

	agentSpec := &protocol.AgentSpec{
		ID:        "AgentB",
		Name:      "Agent B",
		ClassName: "test.AgentB",
	}

	// Simulate OS environment variables set by StartLocal
	t.Setenv("FORGE_CLIENT_PROPERTIES_JSON", `{"redis_client": {"host": "127.0.0.1", "port": "45629", "db": 0}}`)

	envSlice, err := buildFullEnv(ctx, guildSpec, agentSpec, protocol.NewCredentialRequirements(), &mockSecretProvider{secrets: map[string]string{}}, "")
	if err != nil {
		t.Fatalf("BuildAgentEnv failed: %v", err)
	}

	envMap := make(map[string]string)
	for _, e := range envSlice {
		parts := strings.SplitN(e, "=", 2)
		if len(parts) == 2 {
			envMap[parts[0]] = parts[1]
		}
	}

	// Verify structural config was merged from the OS environment and prevented the localhost fallback
	if envMap["FORGE_CLIENT_TYPE"] != "RedisMessagingBackend" {
		t.Errorf("Expected FORGE_CLIENT_TYPE=RedisMessagingBackend, got %s", envMap["FORGE_CLIENT_TYPE"])
	}

	var parsedBackend map[string]interface{}
	if err := json.Unmarshal([]byte(envMap["FORGE_CLIENT_PROPERTIES_JSON"]), &parsedBackend); err != nil {
		t.Fatalf("Failed to parse FORGE_CLIENT_PROPERTIES_JSON: %v", err)
	}

	rc, ok := parsedBackend["redis_client"].(map[string]interface{})
	if !ok {
		t.Fatalf("redis_client dictionary missing from FORGE_CLIENT_PROPERTIES_JSON: %v", parsedBackend)
	}

	if rc["host"] != "127.0.0.1" || rc["port"] != "45629" {
		t.Errorf("Unexpected redis_client inner map: %v", rc)
	}
}

func TestBuildAgentEnv_NATSAutoInjection(t *testing.T) {
	ctx := context.Background()

	guildSpec := &protocol.GuildSpec{
		ID:   "test-nats",
		Name: "Test NATS",
		Properties: map[string]interface{}{
			"messaging": map[string]interface{}{
				"backend_module": "rustic_ai.nats.messaging.backend",
				"backend_class":  "NATSMessagingBackend",
			},
		},
	}

	agentSpec := &protocol.AgentSpec{
		ID:        "AgentNATS",
		Name:      "NATS Agent",
		ClassName: "test.AgentNATS",
	}

	// Case 1: NATS_URL env var set — should inject that URL.
	t.Setenv("NATS_URL", "nats://nats.example.com:4222")

	envSlice, err := buildFullEnv(ctx, guildSpec, agentSpec, protocol.NewCredentialRequirements(), &mockSecretProvider{secrets: map[string]string{}}, "")
	if err != nil {
		t.Fatalf("BuildAgentEnv failed: %v", err)
	}

	envMap := make(map[string]string)
	for _, e := range envSlice {
		parts := strings.SplitN(e, "=", 2)
		if len(parts) == 2 {
			envMap[parts[0]] = parts[1]
		}
	}

	if envMap["FORGE_CLIENT_TYPE"] != "NATSMessagingBackend" {
		t.Errorf("Expected FORGE_CLIENT_TYPE=NATSMessagingBackend, got %s", envMap["FORGE_CLIENT_TYPE"])
	}

	var parsedBackend map[string]interface{}
	if err := json.Unmarshal([]byte(envMap["FORGE_CLIENT_PROPERTIES_JSON"]), &parsedBackend); err != nil {
		t.Fatalf("Failed to parse FORGE_CLIENT_PROPERTIES_JSON: %v", err)
	}
	natsClient, ok := parsedBackend["nats_client"].(map[string]interface{})
	if !ok {
		t.Fatalf("nats_client missing from FORGE_CLIENT_PROPERTIES_JSON: %v", parsedBackend)
	}
	servers, ok := natsClient["servers"].([]interface{})
	if !ok || len(servers) == 0 {
		t.Fatalf("nats_client.servers missing or empty: %v", natsClient)
	}
	if servers[0] != "nats://nats.example.com:4222" {
		t.Errorf("Expected nats://nats.example.com:4222, got %v", servers[0])
	}

	// NATS_URL should also be forwarded in the env
	if envMap["NATS_URL"] != "nats://nats.example.com:4222" {
		t.Errorf("Expected NATS_URL forwarded, got %s", envMap["NATS_URL"])
	}

	// Case 2: No NATS_URL set — should fall back to nats://localhost:4222.
	t.Setenv("NATS_URL", "")

	envSlice2, err := buildFullEnv(ctx, guildSpec, agentSpec, protocol.NewCredentialRequirements(), &mockSecretProvider{secrets: map[string]string{}}, "")
	if err != nil {
		t.Fatalf("BuildAgentEnv failed: %v", err)
	}

	envMap2 := make(map[string]string)
	for _, e := range envSlice2 {
		parts := strings.SplitN(e, "=", 2)
		if len(parts) == 2 {
			envMap2[parts[0]] = parts[1]
		}
	}

	var parsedBackend2 map[string]interface{}
	if err := json.Unmarshal([]byte(envMap2["FORGE_CLIENT_PROPERTIES_JSON"]), &parsedBackend2); err != nil {
		t.Fatalf("Failed to parse FORGE_CLIENT_PROPERTIES_JSON: %v", err)
	}
	natsClient2, ok := parsedBackend2["nats_client"].(map[string]interface{})
	if !ok {
		t.Fatalf("nats_client missing from FORGE_CLIENT_PROPERTIES_JSON (fallback): %v", parsedBackend2)
	}
	servers2, ok := natsClient2["servers"].([]interface{})
	if !ok || len(servers2) == 0 {
		t.Fatalf("nats_client.servers missing or empty (fallback): %v", natsClient2)
	}
	if servers2[0] != "nats://localhost:4222" {
		t.Errorf("Expected fallback nats://localhost:4222, got %v", servers2[0])
	}
}

func TestBuildAgentEnv_RegistrySecretLabel(t *testing.T) {
	ctx := context.Background()

	guildSpec := &protocol.GuildSpec{ID: "test/guild", Name: "Test"}
	agentSpec := &protocol.AgentSpec{ID: "AgentLabel", ClassName: "test.AgentLabel"}

	requirements := protocol.CredentialRequirements{Secrets: []protocol.SecretNeed{
		{Key: "OPENAI_API_KEY", Env: "OPENAI_TOKEN", Label: "OpenAI API Key"},
	}}
	orgID := "test-org"

	provider := &mockSecretProvider{
		secrets: map[string]string{
			secrets.SecretStoreKey(orgID, "OPENAI_API_KEY"): "sk-test123",
		},
	}

	envSlice, err := buildFullEnv(ctx, guildSpec, agentSpec, requirements, provider, orgID)
	if err != nil {
		t.Fatalf("BuildAgentEnv failed: %v", err)
	}

	envMap := make(map[string]string)
	for _, e := range envSlice {
		if parts := strings.SplitN(e, "=", 2); len(parts) == 2 {
			envMap[parts[0]] = parts[1]
		}
	}

	if envMap["OPENAI_TOKEN"] != "sk-test123" {
		t.Errorf("expected OPENAI_TOKEN=sk-test123, got %q", envMap["OPENAI_TOKEN"])
	}
	if _, found := envMap["OPENAI_API_KEY"]; found {
		t.Errorf("OPENAI_API_KEY should not appear in env (label overrides key)")
	}
}

func TestBuildAgentEnv_RegistrySecretKeyEqualsLabelWhenOmitted(t *testing.T) {
	ctx := context.Background()

	guildSpec := &protocol.GuildSpec{ID: "test/guild", Name: "Test"}
	agentSpec := &protocol.AgentSpec{ID: "AgentLabel", ClassName: "test.AgentLabel"}

	// JSON with no "label" field — label should default to key via Normalize()
	var s protocol.SecretNeed
	if err := json.Unmarshal([]byte(`{"key":"MY_SECRET"}`), &s); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	requirements := protocol.CredentialRequirements{Secrets: []protocol.SecretNeed{s}}
	orgID := "test-org"
	provider := &mockSecretProvider{secrets: map[string]string{secrets.SecretStoreKey(orgID, "MY_SECRET"): "value123"}}

	envSlice, err := buildFullEnv(ctx, guildSpec, agentSpec, requirements, provider, orgID)
	if err != nil {
		t.Fatalf("BuildAgentEnv failed: %v", err)
	}

	envMap := make(map[string]string)
	for _, e := range envSlice {
		if parts := strings.SplitN(e, "=", 2); len(parts) == 2 {
			envMap[parts[0]] = parts[1]
		}
	}

	if envMap["MY_SECRET"] != "value123" {
		t.Errorf("expected MY_SECRET=value123 (label defaulted to key), got %q", envMap["MY_SECRET"])
	}
}

func TestBuildAgentEnv_OAuthTokenLabelDefaultsFromProvider(t *testing.T) {
	ctx := context.Background()

	orgID := "acme"
	guildSpec := &protocol.GuildSpec{ID: "test/guild", Name: "Test"}
	agentSpec := &protocol.AgentSpec{ID: "AgentOAuth", ClassName: "test.AgentOAuth"}

	// OAuth environment targets are explicit and never inferred from labels.
	var o protocol.OAuthNeed
	if err := json.Unmarshal([]byte(`{"provider":"github","env":"GITHUB_TOKEN"}`), &o); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	requirements := protocol.CredentialRequirements{OAuth: []protocol.OAuthNeed{o}}
	provider := &mockSecretProvider{
		secrets: map[string]string{
			oauth.StoreKey(orgID, "github"): "ghp_default",
		},
	}

	envSlice, err := buildFullEnv(ctx, guildSpec, agentSpec, requirements, provider, orgID)
	if err != nil {
		t.Fatalf("BuildAgentEnv failed: %v", err)
	}

	envMap := make(map[string]string)
	for _, e := range envSlice {
		if parts := strings.SplitN(e, "=", 2); len(parts) == 2 {
			envMap[parts[0]] = parts[1]
		}
	}

	if envMap["GITHUB_TOKEN"] != "ghp_default" {
		t.Errorf("expected GITHUB_TOKEN=ghp_default (label defaulted from provider), got %q", envMap["GITHUB_TOKEN"])
	}
}

func TestBuildAgentEnv_OAuthToken(t *testing.T) {
	ctx := context.Background()

	orgID := "acme"
	guildSpec := &protocol.GuildSpec{ID: "test/guild", Name: "Test"}
	agentSpec := &protocol.AgentSpec{ID: "AgentOAuth", ClassName: "test.AgentOAuth"}

	requirements := protocol.CredentialRequirements{OAuth: []protocol.OAuthNeed{
		{Provider: "github", Env: "GITHUB_TOKEN", Label: "GitHub Account"},
	}}

	provider := &mockSecretProvider{
		secrets: map[string]string{
			oauth.StoreKey(orgID, "github"): "ghp_test456",
		},
	}

	envSlice, err := buildFullEnv(ctx, guildSpec, agentSpec, requirements, provider, orgID)
	if err != nil {
		t.Fatalf("BuildAgentEnv failed: %v", err)
	}

	envMap := make(map[string]string)
	for _, e := range envSlice {
		if parts := strings.SplitN(e, "=", 2); len(parts) == 2 {
			envMap[parts[0]] = parts[1]
		}
	}

	if envMap["GITHUB_TOKEN"] != "ghp_test456" {
		t.Errorf("expected GITHUB_TOKEN=ghp_test456, got %q", envMap["GITHUB_TOKEN"])
	}
}

func TestBuildAgentEnv_RegistrySecret_RequiredMissing(t *testing.T) {
	ctx := context.Background()

	guildSpec := &protocol.GuildSpec{ID: "test/guild", Name: "Test"}
	agentSpec := &protocol.AgentSpec{ID: "AgentSec", ClassName: "test.AgentSec"}

	optFalse := false
	requirements := protocol.CredentialRequirements{Secrets: []protocol.SecretNeed{
		{Key: "MISSING_KEY", Env: "MISSING_KEY", Label: "Missing Key", Optional: &optFalse},
	}}

	_, err := buildFullEnv(ctx, guildSpec, agentSpec, requirements, &mockSecretProvider{secrets: map[string]string{}}, "")
	if err == nil {
		t.Fatal("expected error for missing required secret, got nil")
	}
	var missing *MissingCredentialError
	if !errors.As(err, &missing) || missing.Kind != "secret" {
		t.Fatalf("expected typed missing secret error, got %T: %v", err, err)
	}
}

func TestBuildAgentEnv_RegistrySecret_OptionalMissing(t *testing.T) {
	ctx := context.Background()

	guildSpec := &protocol.GuildSpec{ID: "test/guild", Name: "Test"}
	agentSpec := &protocol.AgentSpec{ID: "AgentSec", ClassName: "test.AgentSec"}

	optional := true
	requirements := protocol.CredentialRequirements{Secrets: []protocol.SecretNeed{
		{Key: "OPTIONAL_KEY", Env: "OPTIONAL_KEY", Label: "Optional Key", Optional: &optional},
	}}

	envSlice, err := buildFullEnv(ctx, guildSpec, agentSpec, requirements, &mockSecretProvider{secrets: map[string]string{}}, "")
	if err != nil {
		t.Fatalf("optional missing secret should be skipped, got: %v", err)
	}
	for _, e := range envSlice {
		if strings.HasPrefix(e, "OPTIONAL_KEY=") {
			t.Errorf("OPTIONAL_KEY should not appear when secret is missing: %s", e)
		}
	}
}

func TestBuildAgentEnv_OAuthToken_RequiredMissing(t *testing.T) {
	ctx := context.Background()

	guildSpec := &protocol.GuildSpec{ID: "test/guild", Name: "Test"}
	agentSpec := &protocol.AgentSpec{ID: "AgentOAuth", ClassName: "test.AgentOAuth"}

	optFalse := false
	requirements := protocol.CredentialRequirements{OAuth: []protocol.OAuthNeed{
		{Provider: "github", Env: "GITHUB_TOKEN", Label: "GitHub Account", Optional: &optFalse},
	}}

	_, err := buildFullEnv(ctx, guildSpec, agentSpec, requirements, &mockSecretProvider{secrets: map[string]string{}}, "")
	if err == nil {
		t.Fatal("expected error for missing required OAuth token, got nil")
	}
	var missing *MissingCredentialError
	if !errors.As(err, &missing) || missing.Kind != "oauth" {
		t.Fatalf("expected typed missing OAuth error, got %T: %v", err, err)
	}
}

func TestBuildAgentEnv_OAuthToken_OptionalMissing(t *testing.T) {
	ctx := context.Background()

	guildSpec := &protocol.GuildSpec{ID: "test/guild", Name: "Test"}
	agentSpec := &protocol.AgentSpec{ID: "AgentOAuth", ClassName: "test.AgentOAuth"}

	optional := true
	requirements := protocol.CredentialRequirements{OAuth: []protocol.OAuthNeed{
		{Provider: "github", Env: "GITHUB_TOKEN", Label: "GitHub Account", Optional: &optional},
	}}

	envSlice, err := buildFullEnv(ctx, guildSpec, agentSpec, requirements, &mockSecretProvider{secrets: map[string]string{}}, "")
	if err != nil {
		t.Fatalf("optional missing OAuth token should be skipped, got: %v", err)
	}
	for _, e := range envSlice {
		if strings.HasPrefix(e, "GITHUB_TOKEN=") {
			t.Errorf("GITHUB_TOKEN should not appear when token is missing: %s", e)
		}
	}
}

func TestBuildAgentEnv_SerializesAgentDependencyMap(t *testing.T) {
	ctx := context.Background()

	guildSpec := &protocol.GuildSpec{
		ID:   "test-agent-config",
		Name: "Test Agent Config",
	}

	agentSpec := &protocol.AgentSpec{
		ID:        "AgentC",
		Name:      "Agent C",
		ClassName: "test.AgentC",
		DependencyMap: map[string]protocol.DependencySpec{
			"filesystem": {
				ClassName: "rustic_ai.core.guild.agent_ext.depends.filesystem.FileSystemResolver",
				Properties: map[string]interface{}{
					"protocol":  "s3",
					"path_base": "s3://forge-bucket/root/private",
				},
			},
		},
	}

	envSlice, err := buildFullEnv(ctx, guildSpec, agentSpec, protocol.NewCredentialRequirements(), &mockSecretProvider{secrets: map[string]string{}}, "")
	if err != nil {
		t.Fatalf("BuildAgentEnv failed: %v", err)
	}

	envMap := make(map[string]string)
	for _, e := range envSlice {
		parts := strings.SplitN(e, "=", 2)
		if len(parts) == 2 {
			envMap[parts[0]] = parts[1]
		}
	}

	var parsedAgent map[string]interface{}
	if err := json.Unmarshal([]byte(envMap["FORGE_AGENT_CONFIG_JSON"]), &parsedAgent); err != nil {
		t.Fatalf("Failed to parse FORGE_AGENT_CONFIG_JSON: %v", err)
	}

	depMap, ok := parsedAgent["dependency_map"].(map[string]interface{})
	if !ok {
		t.Fatalf("dependency_map missing from FORGE_AGENT_CONFIG_JSON: %v", parsedAgent)
	}
	fsDep, ok := depMap["filesystem"].(map[string]interface{})
	if !ok {
		t.Fatalf("filesystem dependency missing from FORGE_AGENT_CONFIG_JSON: %v", depMap)
	}
	props, ok := fsDep["properties"].(map[string]interface{})
	if !ok {
		t.Fatalf("filesystem properties missing from FORGE_AGENT_CONFIG_JSON: %v", fsDep)
	}
	if props["protocol"] != "s3" || props["path_base"] != "s3://forge-bucket/root/private" {
		t.Errorf("unexpected filesystem properties in FORGE_AGENT_CONFIG_JSON: %v", props)
	}
}

func TestBuildAgentEnv_RegistrySecret_WithOrgId(t *testing.T) {
	ctx := context.Background()
	orgID := "acme"

	guildSpec := &protocol.GuildSpec{ID: "test/guild", Name: "Test"}
	agentSpec := &protocol.AgentSpec{ID: "AgentSec", ClassName: "test.AgentSec"}

	requirements := protocol.CredentialRequirements{Secrets: []protocol.SecretNeed{
		{Key: "TEST_GLOBAL_KEY", Env: "TEST_GLOBAL_KEY", Label: "Global Key"},
		{Key: "ORG_KEY", Env: "ORG_KEY", Label: "Organization Key"},
		{Key: "USER_NAME", Env: "USER_NAME", Label: "User Name"},
	}}

	provider := &mockSecretProvider{
		secrets: map[string]string{
			"TEST_GLOBAL_KEY": "must-not-be-used",
			"USER_NAME":       "must-not-be-used",
			secrets.SecretStoreKey(orgID, "TEST_GLOBAL_KEY"): "myGlobalKey",
			secrets.SecretStoreKey(orgID, "ORG_KEY"):         "myOrgKey",
			secrets.SecretStoreKey(orgID, "USER_NAME"):       "orgUserName",
		},
	}

	envSlice, err := buildFullEnv(ctx, guildSpec, agentSpec, requirements, provider, orgID)
	if err != nil {
		t.Fatalf("BuildAgentEnv failed: %v", err)
	}

	envMap := make(map[string]string)
	for _, e := range envSlice {
		if parts := strings.SplitN(e, "=", 2); len(parts) == 2 {
			envMap[parts[0]] = parts[1]
		}
	}

	if envMap["TEST_GLOBAL_KEY"] != "myGlobalKey" {
		t.Errorf("expected TEST_GLOBAL_KEY=myGlobalKey, got %q", envMap["TEST_GLOBAL_KEY"])
	}
	if envMap["USER_NAME"] != "orgUserName" {
		t.Errorf("expected USER_NAME=orgUserName, got %q", envMap["USER_NAME"])
	}
	if envMap["ORG_KEY"] != "myOrgKey" {
		t.Errorf("expected ORG_KEY=myOrgKey, got %q", envMap["ORG_KEY"])
	}
}

type expiredOAuthProvider struct{}

func (expiredOAuthProvider) Resolve(context.Context, string) (string, error) {
	return "", fmt.Errorf("refreshing token: %w: invalid_grant", oauth.ErrRefreshFailed)
}

func TestBuildAgentEnv_CollectsEveryMissingCredential(t *testing.T) {
	guildSpec := &protocol.GuildSpec{ID: "test/guild", Name: "Test"}
	agentSpec := &protocol.AgentSpec{ID: "AgentSec", ClassName: "test.AgentSec"}
	optFalse := false
	requirements := protocol.CredentialRequirements{
		Secrets: []protocol.SecretNeed{
			{Key: "SECOND_KEY", Env: "SECOND_KEY", Label: "Second", Optional: &optFalse},
			{Key: "FIRST_KEY", Env: "FIRST_KEY", Label: "First", Optional: &optFalse},
		},
		OAuth: []protocol.OAuthNeed{{Provider: "github", Env: "GITHUB_TOKEN", Label: "GitHub Account", Optional: &optFalse}},
	}

	_, err := buildFullEnv(context.Background(), guildSpec, agentSpec, requirements, &mockSecretProvider{secrets: map[string]string{}}, "")
	var missing *MissingCredentialError
	if !errors.As(err, &missing) {
		t.Fatalf("expected typed missing credentials, got %T: %v", err, err)
	}
	got := []string{}
	for _, need := range missing.Needs {
		got = append(got, need.Kind+":"+need.Name+":"+need.Label)
	}
	want := []string{"secret:FIRST_KEY:First", "secret:SECOND_KEY:Second", "oauth:github:GitHub Account"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("missing = %v, want %v", got, want)
	}
	if missing.Kind != "secret" || missing.Name != "FIRST_KEY" {
		t.Fatalf("Kind and Name are the first credential's: %+v", missing)
	}
}

func TestBuildAgentEnv_ExpiredOAuthConnection(t *testing.T) {
	guildSpec := &protocol.GuildSpec{ID: "test/guild", Name: "Test"}
	agentSpec := &protocol.AgentSpec{ID: "AgentOAuth", ClassName: "test.AgentOAuth"}
	optFalse := false
	requirements := protocol.CredentialRequirements{OAuth: []protocol.OAuthNeed{
		{Provider: "github", Env: "GITHUB_TOKEN", Label: "GitHub Account", Optional: &optFalse},
	}}

	_, err := buildFullEnv(context.Background(), guildSpec, agentSpec, requirements, expiredOAuthProvider{}, "")
	var expired *ExpiredCredentialError
	if !errors.As(err, &expired) || expired.Provider != "github" || expired.Label != "GitHub Account" {
		t.Fatalf("expected an expired connection, got %T: %v", err, err)
	}
	if !errors.Is(err, oauth.ErrRefreshFailed) {
		t.Fatalf("the refresh failure stays reachable: %v", err)
	}
}

func TestStateManagerEnvIsForwardedToAgents(t *testing.T) {
	t.Setenv("RUSTIC_AI_STATE_MANAGER", "rustic_ai.nats.state.manager.NATSStateManager")
	t.Setenv("RUSTIC_AI_STATE_MANAGER_CONFIG", `{"servers":["nats://127.0.0.1:4999"]}`)

	envMap := map[string]string{}
	putRuntimeEnv(envMap)

	if envMap["RUSTIC_AI_STATE_MANAGER"] != "rustic_ai.nats.state.manager.NATSStateManager" {
		t.Errorf("state manager not forwarded: %q", envMap["RUSTIC_AI_STATE_MANAGER"])
	}
	if envMap["RUSTIC_AI_STATE_MANAGER_CONFIG"] != `{"servers":["nats://127.0.0.1:4999"]}` {
		t.Errorf("state manager config not forwarded: %q", envMap["RUSTIC_AI_STATE_MANAGER_CONFIG"])
	}
}
