package envvars

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/rustic-ai/forge/forge-go/protocol"
)

const (
	// ManifestSchemaVersion is the launch manifest format forge-python's runner reads.
	ManifestSchemaVersion = 1

	// EnvLaunchManifest names the path of the launch manifest, as the agent sees it.
	EnvLaunchManifest = "FORGE_LAUNCH_MANIFEST"
	// EnvLaunchID carries the launch id, so a runner that cannot read its manifest still
	// reports its failure under the right launch.
	EnvLaunchID = "FORGE_LAUNCH_ID"
	// EnvManagerAPIToken carries the guild manager's API token, kept out of the manifest.
	EnvManagerAPIToken = "FORGE_MANAGER_API_TOKEN"

	// EnvGuildJSON and EnvAgentConfigJSON are the variables Forge passed the specs in before
	// the manifest. They are still set for runtimes that may not read the manifest (binary
	// entries, custom container entrypoints), when they fit.
	EnvGuildJSON       = "FORGE_GUILD_JSON"
	EnvAgentConfigJSON = "FORGE_AGENT_CONFIG_JSON"

	managerAPITokenProperty = "manager_api_token"
)

// AgentLaunch is one launch of one agent: its id, the environment it runs with and the
// manifest the supervisor writes to a file for it.
type AgentLaunch struct {
	LaunchID string
	// Attempt is the scheduler's placement attempt this launch runs (SpawnRequest.Attempt).
	Attempt int
	// Generation is the generation this launch runs (SpawnRequest.Generation); every status of
	// the launch carries it.
	Generation int64
	// Env holds credentials and Forge's runtime settings, as KEY=VALUE.
	Env []string
	// Manifest holds the specs and messaging settings; never credentials.
	Manifest LaunchManifest
}

// LaunchManifest is the JSON file forge-python's runner reads from FORGE_LAUNCH_MANIFEST.
type LaunchManifest struct {
	SchemaVersion int                 `json:"schema_version"`
	LaunchID      string              `json:"launch_id"`
	GuildSpec     *protocol.GuildSpec `json:"guild_spec"`
	AgentSpec     *protocol.AgentSpec `json:"agent_spec"`
	// Messaging is left out when it holds credentials; the client then travels in the
	// environment (FORGE_CLIENT_*), which the runner prefers anyway.
	Messaging *ManifestMessaging `json:"messaging,omitempty"`
}

// ManifestMessaging is the messaging client an agent connects with.
type ManifestMessaging struct {
	ClientType       string                 `json:"client_type"`
	ClientModule     string                 `json:"client_module"`
	ClientProperties map[string]interface{} `json:"client_properties"`
}

// MarshalManifest returns the manifest file's content.
func (l AgentLaunch) MarshalManifest() ([]byte, error) {
	return json.Marshal(l.Manifest)
}

// LegacyEnv returns the variables older runners read the launch from: the specs and, when the
// manifest carries it, the messaging client. A supervisor adds them only for runtimes that may
// not read the manifest, and only those that fit the platform's limits.
func (l AgentLaunch) LegacyEnv() ([]string, error) {
	var env []string
	if l.Manifest.GuildSpec != nil {
		b, err := json.Marshal(l.Manifest.GuildSpec)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal guild spec: %w", err)
		}
		env = append(env, EnvGuildJSON+"="+string(b))
	}
	if l.Manifest.AgentSpec != nil {
		b, err := json.Marshal(l.Manifest.AgentSpec)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal agent spec: %w", err)
		}
		env = append(env, EnvAgentConfigJSON+"="+string(b))
	}
	if m := l.Manifest.Messaging; m != nil {
		envMap := map[string]string{}
		if err := putMessagingEnv(envMap, *m); err != nil {
			return nil, err
		}
		for _, key := range []string{"FORGE_CLIENT_MODULE", "FORGE_CLIENT_TYPE", "FORGE_CLIENT_PROPERTIES_JSON"} {
			env = append(env, key+"="+envMap[key])
		}
	}
	return env, nil
}

// MessagingProperties returns the messaging client properties of this launch, wherever they
// travel, so a supervisor that replaces the client (supervisor-zmq) keeps them.
func (l AgentLaunch) MessagingProperties() map[string]interface{} {
	if l.Manifest.Messaging != nil {
		return l.Manifest.Messaging.ClientProperties
	}
	for i := len(l.Env) - 1; i >= 0; i-- {
		if raw, ok := strings.CutPrefix(l.Env[i], "FORGE_CLIENT_PROPERTIES_JSON="); ok {
			var props map[string]interface{}
			if json.Unmarshal([]byte(raw), &props) == nil {
				return props
			}
			return nil
		}
	}
	return nil
}

// withoutAgentCredentials returns the agent spec the manifest carries: the spec without the
// guild manager's API token, which is returned to travel in the environment.
func withoutAgentCredentials(agentSpec *protocol.AgentSpec) (*protocol.AgentSpec, string) {
	raw, ok := agentSpec.Properties[managerAPITokenProperty]
	if !ok {
		return agentSpec, ""
	}
	token, _ := raw.(string)
	stripped := *agentSpec
	stripped.Properties = make(map[string]interface{}, len(agentSpec.Properties))
	for k, v := range agentSpec.Properties {
		if k != managerAPITokenProperty {
			stripped.Properties[k] = v
		}
	}
	return &stripped, strings.TrimSpace(token)
}

// withoutGuildCredentials returns the guild spec the manifest carries: the spec without any
// agent's manager API token.
func withoutGuildCredentials(guildSpec *protocol.GuildSpec) *protocol.GuildSpec {
	found := false
	for i := range guildSpec.Agents {
		if _, ok := guildSpec.Agents[i].Properties[managerAPITokenProperty]; ok {
			found = true
			break
		}
	}
	if !found {
		return guildSpec
	}
	stripped := *guildSpec
	stripped.Agents = make([]protocol.AgentSpec, len(guildSpec.Agents))
	for i := range guildSpec.Agents {
		agent, _ := withoutAgentCredentials(&guildSpec.Agents[i])
		stripped.Agents[i] = *agent
	}
	return &stripped
}

// containsCredential reports whether messaging properties hold a credential: a key that names
// one, or a URL with a password.
func containsCredential(value interface{}) bool {
	switch v := value.(type) {
	case map[string]interface{}:
		for key, inner := range v {
			if isCredentialKey(key) {
				if s, ok := inner.(string); ok && s == "" {
					continue
				}
				if inner == nil {
					continue
				}
				return true
			}
			if containsCredential(inner) {
				return true
			}
		}
	case []interface{}:
		for _, inner := range v {
			if containsCredential(inner) {
				return true
			}
		}
	case []string:
		for _, inner := range v {
			if containsCredential(inner) {
				return true
			}
		}
	case string:
		if strings.Contains(v, "://") && strings.Contains(v, "@") {
			if u, err := url.Parse(v); err == nil && u.User != nil {
				if _, hasPassword := u.User.Password(); hasPassword {
					return true
				}
			}
		}
	}
	return false
}

func isCredentialKey(key string) bool {
	k := strings.ToLower(key)
	for _, marker := range []string{"password", "passwd", "secret", "token", "credential", "api_key", "apikey", "private_key", "access_key", "auth", "sasl", "nkey", "seed", "creds"} {
		if strings.Contains(k, marker) {
			return true
		}
	}
	return false
}
