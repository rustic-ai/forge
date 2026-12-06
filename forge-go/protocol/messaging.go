package protocol

import (
	"encoding/json"
	"os"
)

// The messaging backends rustic-ai provides. Each lives in its own Python
// package, which an agent needs only if it connects to that backend itself.
const (
	RedisMessagingModule  = "rustic_ai.redis.messaging.backend"
	RedisMessagingClass   = "RedisMessagingBackend"
	RedisMessagingPackage = "rusticai-redis"

	NATSMessagingModule  = "rustic_ai.nats.messaging.backend"
	NATSMessagingClass   = "NATSMessagingBackend"
	NATSMessagingPackage = "rusticai-nats"
)

// Environment variables a Forge host sets to choose the messaging backend of
// guilds whose spec names none. A NATS server sets the first two at startup.
const (
	EnvMessagingModule        = "RUSTIC_AI_MESSAGING_MODULE"
	EnvMessagingClass         = "RUSTIC_AI_MESSAGING_CLASS"
	EnvMessagingBackendConfig = "RUSTIC_AI_MESSAGING_BACKEND_CONFIG"
)

// DefaultMessagingBackend returns the backend module and class for a guild
// whose spec names none: this host's, from the environment, or Redis.
func DefaultMessagingBackend() (module, class string) {
	module = os.Getenv(EnvMessagingModule)
	if module == "" {
		module = RedisMessagingModule
	}
	class = os.Getenv(EnvMessagingClass)
	if class == "" {
		class = RedisMessagingClass
	}
	return module, class
}

// DefaultMessaging returns the messaging properties for a guild whose spec
// names none: DefaultMessagingBackend's backend, with its configuration from
// RUSTIC_AI_MESSAGING_BACKEND_CONFIG or, for any backend but NATS, this host's
// Redis address.
func DefaultMessaging() map[string]interface{} {
	module, class := DefaultMessagingBackend()
	var config map[string]interface{}
	if raw := os.Getenv(EnvMessagingBackendConfig); raw != "" {
		_ = json.Unmarshal([]byte(raw), &config)
	}
	if config == nil {
		if class == NATSMessagingClass {
			config = map[string]interface{}{}
		} else {
			host := os.Getenv("REDIS_HOST")
			if host == "" {
				host = "localhost"
			}
			port := os.Getenv("REDIS_PORT")
			if port == "" {
				port = "6379"
			}
			config = map[string]interface{}{
				"redis_client": map[string]interface{}{
					"host": host,
					"port": port,
					"db":   0,
				},
			}
		}
	}
	return map[string]interface{}{
		"backend_module": module,
		"backend_class":  class,
		"backend_config": config,
	}
}
