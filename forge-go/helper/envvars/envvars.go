package envvars

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/rustic-ai/forge/forge-go/forgepath"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/oauth"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/secrets"
)

// MissingCredential is one mandatory credential that was not available.
type MissingCredential struct {
	Kind  string // "secret" or "oauth"
	Name  string // the secret key, or the OAuth provider
	Label string
}

// MissingCredentialError names every mandatory credential that was not available when
// Forge prepared an agent process environment. Kind and Name are the first one's.
type MissingCredentialError struct {
	Kind  string
	Name  string
	Needs []MissingCredential
}

func (e *MissingCredentialError) Error() string {
	if len(e.Needs) <= 1 {
		return fmt.Sprintf("mandatory %s credential %q is not configured", e.Kind, e.Name)
	}
	names := make([]string, 0, len(e.Needs))
	for _, need := range e.Needs {
		names = append(names, fmt.Sprintf("%q", need.Name))
	}
	return fmt.Sprintf("mandatory credentials %s are not configured", strings.Join(names, ", "))
}

// ExpiredCredentialError reports a connected OAuth provider whose token expired and could
// not be renewed: the user has to connect it again.
type ExpiredCredentialError struct {
	Provider string
	Label    string
	Err      error
}

func (e *ExpiredCredentialError) Error() string {
	return fmt.Sprintf("the %q connection has expired and could not be renewed: %v", e.Provider, e.Err)
}

func (e *ExpiredCredentialError) Unwrap() error { return e.Err }

func missingCredentials(needs []MissingCredential) error {
	if len(needs) == 0 {
		return nil
	}
	return &MissingCredentialError{Kind: needs[0].Kind, Name: needs[0].Name, Needs: needs}
}

// BuildAgentLaunch prepares one launch of an agent. The guild and agent specs and the
// messaging settings go in the launch manifest, a file the supervisor writes for the launch;
// only credentials (resolved secrets and OAuth tokens, the manager API token, messaging
// credentials) and Forge's runtime settings stay in the environment. Linux caps each
// environment string at 128 KiB, which a large guild's spec exceeds.
//
// An empty launchID mints a new one.
func BuildAgentLaunch(
	ctx context.Context,
	launchID string,
	guildSpec *protocol.GuildSpec,
	agentSpec *protocol.AgentSpec,
	requirements protocol.CredentialRequirements,
	secretProvider secrets.SecretProvider,
	orgID string,
	signIns SignIns,
) (AgentLaunch, error) {
	if guildSpec == nil || agentSpec == nil {
		return AgentLaunch{}, fmt.Errorf("guild spec and agent spec are required")
	}
	if launchID == "" {
		launchID = launchevents.NewLaunchID()
	}

	envMap := make(map[string]string)
	envMap[EnvLaunchID] = launchID

	manifestAgent, managerToken := withoutAgentCredentials(agentSpec)
	if managerToken != "" {
		envMap[EnvManagerAPIToken] = managerToken
	}

	messaging := buildMessaging(guildSpec, orgID)
	manifest := LaunchManifest{
		SchemaVersion: ManifestSchemaVersion,
		LaunchID:      launchID,
		GuildSpec:     withoutGuildCredentials(guildSpec),
		AgentSpec:     manifestAgent,
	}
	if containsCredential(messaging.ClientProperties) {
		// Messaging credentials stay out of the file; the runner reads a client set in
		// the environment in place of the manifest's.
		if err := putMessagingEnv(envMap, messaging); err != nil {
			return AgentLaunch{}, err
		}
	} else {
		manifest.Messaging = &messaging
	}

	if err := resolveSecrets(ctx, agentSpec, requirements, secretProvider, orgID, signIns, envMap); err != nil {
		return AgentLaunch{}, err
	}
	putRuntimeEnv(envMap)

	keys := make([]string, 0, len(envMap))
	for k := range envMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	result := make([]string, 0, len(keys))
	for _, k := range keys {
		result = append(result, k+"="+envMap[k])
	}

	return AgentLaunch{LaunchID: launchID, Env: result, Manifest: manifest}, nil
}

// buildMessaging resolves the messaging client an agent connects with, from the guild's
// messaging properties, the node's environment and Forge's defaults.
func buildMessaging(guildSpec *protocol.GuildSpec, orgID string) ManifestMessaging {
	backendModule, backendClass := protocol.DefaultMessagingBackend()
	backendConfig := map[string]interface{}{}
	if guildSpec.Properties != nil {
		if msgMap, ok := guildSpec.Properties["messaging"].(map[string]interface{}); ok {
			if bm, ok := msgMap["backend_module"].(string); ok {
				backendModule = bm
			}
			if bc, ok := msgMap["backend_class"].(string); ok {
				backendClass = bc
			}
			if bcfg, ok := msgMap["backend_config"].(map[string]interface{}); ok && bcfg != nil {
				backendConfig = make(map[string]interface{}, len(bcfg))
				for k, v := range bcfg {
					backendConfig[k] = v
				}
			}
		}
	}

	// Preserve existing FORGE_CLIENT_PROPERTIES_JSON if no backend config was found in the guild spec
	if osProps := os.Getenv("FORGE_CLIENT_PROPERTIES_JSON"); osProps != "" && len(backendConfig) == 0 {
		var osConfig map[string]interface{}
		if err := json.Unmarshal([]byte(osProps), &osConfig); err == nil && osConfig != nil {
			backendConfig = osConfig
		}
	}

	// Inject redis_client defaults if using Redis and not already configured
	if backendClass == "RedisMessagingBackend" {
		if _, exists := backendConfig["redis_client"]; !exists {
			host := os.Getenv("REDIS_HOST")
			if host == "" {
				host = "localhost"
			}
			port := os.Getenv("REDIS_PORT")
			if port == "" {
				port = "6379"
			}
			backendConfig["redis_client"] = map[string]interface{}{
				"host": host,
				"port": port,
				"db":   0,
			}
		}
	}

	// Inject nats_client defaults if using NATS and not already configured.
	// Matches the Python auto-injection in agent_runner.py.
	if backendClass == "NATSMessagingBackend" {
		if _, exists := backendConfig["nats_client"]; !exists {
			natsURL := os.Getenv("NATS_URL")
			if natsURL == "" {
				natsURL = "nats://localhost:4222"
			}
			backendConfig["nats_client"] = map[string]interface{}{
				"servers": []string{natsURL},
			}
		}
	}

	// The runner takes organization_id out of the client properties.
	if strings.TrimSpace(orgID) != "" {
		backendConfig["organization_id"] = orgID
	}

	return ManifestMessaging{
		ClientType:       backendClass,
		ClientModule:     backendModule,
		ClientProperties: backendConfig,
	}
}

func putMessagingEnv(envMap map[string]string, messaging ManifestMessaging) error {
	envMap["FORGE_CLIENT_MODULE"] = messaging.ClientModule
	envMap["FORGE_CLIENT_TYPE"] = messaging.ClientType
	props := messaging.ClientProperties
	if props == nil {
		props = map[string]interface{}{}
	}
	backendBytes, err := json.Marshal(props)
	if err != nil {
		return fmt.Errorf("failed to marshal backend config: %w", err)
	}
	envMap["FORGE_CLIENT_PROPERTIES_JSON"] = string(backendBytes)
	return nil
}

// putRuntimeEnv adds Forge's runtime settings: uv's directories and the connection settings
// spawned agents share with this node.
func putRuntimeEnv(envMap map[string]string) {
	uvCacheDir := os.Getenv("FORGE_UV_CACHE_DIR")
	if uvCacheDir == "" {
		uvCacheDir = forgepath.Resolve("uv_cache")
	}
	if uvCacheDir != "" {
		envMap["UV_CACHE_DIR"] = uvCacheDir
	}
	uvPythonInstallDir := os.Getenv("UV_PYTHON_INSTALL_DIR")
	if uvPythonInstallDir == "" {
		uvPythonInstallDir = forgepath.Resolve("python")
	}
	envMap["UV_PYTHON_INSTALL_DIR"] = uvPythonInstallDir
	envMap["UV_PYTHON_DOWNLOADS"] = envOrDefault("UV_PYTHON_DOWNLOADS", "automatic")
	envMap["UV_MANAGED_PYTHON"] = envOrDefault("UV_MANAGED_PYTHON", "1")
	envMap["UV_PYTHON_INSTALL_REGISTRY"] = envOrDefault("UV_PYTHON_INSTALL_REGISTRY", "0")
	envMap["UV_NO_PROGRESS"] = envOrDefault("UV_NO_PROGRESS", "1")

	// Forward Redis connection env vars so spawned containers can find the correct Redis instance.
	// Without this, containers default to localhost:6379 instead of the intended Redis.
	for _, key := range []string{"REDIS_HOST", "REDIS_PORT", "REDIS_DB"} {
		if val := os.Getenv(key); val != "" {
			envMap[key] = val
		}
	}

	// Forward NATS URL so spawned agents can connect to the same NATS server.
	if val := os.Getenv("NATS_URL"); val != "" {
		envMap["NATS_URL"] = val
	}

	// Forward state manager and FORGE_HOME env vars so spawned agents inherit state store config.
	for _, key := range []string{"RUSTIC_AI_STATE_MANAGER", "RUSTIC_AI_STATE_MANAGER_CONFIG", "FORGE_HOME"} {
		if val := os.Getenv(key); val != "" {
			envMap[key] = val
		}
	}
}

func envOrDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

// SignIns says whose sign-ins a launch uses (SpawnRequest.SignInUser and
// PersonalSignIns): the providers listed are read from User's own token,
// every other provider from the organization's.
type SignIns struct {
	User     string
	Personal []string
	// Revisions is each provider's revision, from the spawn request
	// (protocol.SpawnOAuthProvider): a token from another revision isn't used.
	Revisions map[string]int64
}

// SignInsFor is the sign-ins a spawn request names.
func SignInsFor(req *protocol.SpawnRequest) SignIns {
	signIns := SignIns{User: req.SignInUser, Personal: req.PersonalSignIns}
	if len(req.OAuthProviders) > 0 {
		signIns.Revisions = make(map[string]int64, len(req.OAuthProviders))
		for _, provider := range req.OAuthProviders {
			signIns.Revisions[provider.ID] = provider.Revision
		}
	}
	return signIns
}

// subject is what a provider's token for this launch is stored under.
func (s SignIns) subject(orgID, provider string) (string, error) {
	if !slices.Contains(s.Personal, provider) {
		return orgID, nil
	}
	if strings.TrimSpace(s.User) == "" {
		return "", fmt.Errorf("provider %q %w", provider, oauth.ErrPersonRequired)
	}
	return oauth.PersonSubject(orgID, s.User), nil
}

func resolveSecrets(
	ctx context.Context,
	agentSpec *protocol.AgentSpec,
	requirements protocol.CredentialRequirements,
	secretProvider secrets.SecretProvider,
	orgID string,
	signIns SignIns,
	envMap map[string]string,
) error {
	requirements.Normalize()
	if err := requirements.Validate(); err != nil {
		return fmt.Errorf("invalid credential requirements for agent %q: %w", agentSpec.ID, err)
	}
	keys := make([]string, 0, len(requirements.Secrets))
	byKey := make(map[string]protocol.SecretNeed, len(requirements.Secrets))
	for _, requirement := range requirements.Secrets {
		keys = append(keys, requirement.Key)
		byKey[requirement.Key] = requirement
	}
	sort.Strings(keys)
	values, failures := resolveStaticSecretBatch(ctx, secretProvider, orgID, keys)
	var missing []MissingCredential
	for _, key := range keys {
		requirement := byKey[key]
		if err := failures[key]; err != nil {
			if errors.Is(err, secrets.ErrSecretNotFound) {
				if requirement.Optional != nil && *requirement.Optional {
					continue
				}
				missing = append(missing, MissingCredential{Kind: "secret", Name: key, Label: requirement.Label})
				continue
			}
			return fmt.Errorf("failed to resolve secret '%s' for agent '%s': %w", key, agentSpec.ID, err)
		}
		envMap[requirement.Env] = values[key]
	}

	for _, o := range requirements.OAuth {
		subject, err := signIns.subject(orgID, o.Provider)
		if err != nil {
			return err
		}
		secretKey := oauth.StoreKey(subject, o.Provider)
		resolveCtx := ctx
		if revision, ok := signIns.Revisions[o.Provider]; ok {
			resolveCtx = oauth.WithTokenRevision(ctx, revision)
		}
		val, err := secretProvider.Resolve(resolveCtx, secretKey)
		if err != nil {
			if errors.Is(err, secrets.ErrSecretNotFound) {
				if o.Optional != nil && *o.Optional {
					continue
				}
				missing = append(missing, MissingCredential{Kind: "oauth", Name: o.Provider, Label: o.Label})
				continue
			}
			if errors.Is(err, oauth.ErrRefreshFailed) {
				if o.Optional != nil && *o.Optional {
					continue
				}
				return &ExpiredCredentialError{Provider: o.Provider, Label: o.Label, Err: err}
			}
			return fmt.Errorf("failed to resolve OAuth token for provider '%s', agent '%s': %w", o.Provider, agentSpec.ID, err)
		}
		envMap[o.Env] = val
	}

	return missingCredentials(missing)
}

type batchSecretProvider interface {
	ResolveBatch(context.Context, []string) (map[string]string, map[string]error)
}

func resolveStaticSecretBatch(ctx context.Context, provider secrets.SecretProvider, orgID string, keys []string) (map[string]string, map[string]error) {
	values := make(map[string]string, len(keys))
	failures := make(map[string]error)
	scopedToRaw := make(map[string]string, len(keys))
	scopedKeys := make([]string, 0, len(keys))
	for _, key := range keys {
		scoped := secrets.SecretStoreKey(orgID, key)
		scopedKeys = append(scopedKeys, scoped)
		scopedToRaw[scoped] = key
	}

	batch, supportsBatch := provider.(batchSecretProvider)
	var scopedValues map[string]string
	var scopedFailures map[string]error
	if supportsBatch {
		scopedValues, scopedFailures = batch.ResolveBatch(ctx, scopedKeys)
	} else {
		scopedValues, scopedFailures = resolveIndividually(ctx, provider, scopedKeys)
	}
	for scoped, key := range scopedToRaw {
		if value, ok := scopedValues[scoped]; ok {
			values[key] = value
			continue
		}
		err := scopedFailures[scoped]
		if !errors.Is(err, secrets.ErrSecretNotFound) {
			failures[key] = err
			continue
		}
		failures[key] = secrets.ErrSecretNotFound
	}
	return values, failures
}

func resolveIndividually(ctx context.Context, provider secrets.SecretProvider, keys []string) (map[string]string, map[string]error) {
	values := make(map[string]string, len(keys))
	failures := make(map[string]error)
	for _, key := range keys {
		value, err := provider.Resolve(ctx, key)
		if err != nil {
			failures[key] = err
		} else {
			values[key] = value
		}
	}
	return values, failures
}
