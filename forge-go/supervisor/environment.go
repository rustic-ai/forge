package supervisor

import (
	"os"
	"strings"
)

// agentProcessEnvironment preserves ordinary runtime configuration while
// preventing credentials from bypassing Forge's declared secret resolution.
// Sensitive parent keys are always removed; declared values are appended from
// the resolved agent environment below.
//
// The node's own launch variables are removed too: a FORGE_*_JSON (FORGE_GUILD_JSON,
// FORGE_AGENT_CONFIG_JSON, ...) or FORGE_CLIENT_* the node process inherited would override
// the agent's launch manifest, since the runner prefers the environment. Only the values the
// supervisor sets for this launch, in agentEnv, reach the agent.
func agentProcessEnvironment(agentEnv []string) []string {
	result := make([]string, 0, len(os.Environ())+len(agentEnv))
	for _, entry := range os.Environ() {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if isCredentialEnvironmentKey(key) || isLaunchEnvironmentKey(key) {
			continue
		}
		result = append(result, entry)
	}
	return append(result, agentEnv...)
}

// isLaunchEnvironmentKey reports whether key is one a launch sets for its agent: the messaging
// client (FORGE_CLIENT_*) or a launch payload (FORGE_*_JSON).
func isLaunchEnvironmentKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if !strings.HasPrefix(upper, "FORGE_") {
		return false
	}
	return strings.HasPrefix(upper, "FORGE_CLIENT_") || strings.HasSuffix(upper, "_JSON")
}

func isCredentialEnvironmentKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	for _, suffix := range []string{"_API_KEY", "_ACCESS_KEY", "_TOKEN", "_SECRET", "_PASSWORD", "_CREDENTIAL", "_CREDENTIALS"} {
		if strings.HasSuffix(upper, suffix) {
			return true
		}
	}
	switch upper {
	case "API_KEY", "TOKEN", "SECRET", "PASSWORD", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "GOOGLE_APPLICATION_CREDENTIALS":
		return true
	default:
		return false
	}
}
