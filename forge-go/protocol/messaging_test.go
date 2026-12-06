package protocol

import "testing"

func TestDefaultMessagingIsRedisWithTheHostsAddress(t *testing.T) {
	t.Setenv(EnvMessagingModule, "")
	t.Setenv(EnvMessagingClass, "")
	t.Setenv(EnvMessagingBackendConfig, "")
	t.Setenv("REDIS_HOST", "redis.internal")
	t.Setenv("REDIS_PORT", "6380")

	got := DefaultMessaging()
	if got["backend_module"] != RedisMessagingModule || got["backend_class"] != RedisMessagingClass {
		t.Fatalf("backend = %v / %v, want Redis", got["backend_module"], got["backend_class"])
	}
	client := got["backend_config"].(map[string]interface{})["redis_client"].(map[string]interface{})
	if client["host"] != "redis.internal" || client["port"] != "6380" {
		t.Fatalf("redis_client = %v, want the host's address", client)
	}
}

func TestDefaultMessagingFollowsANATSHost(t *testing.T) {
	t.Setenv(EnvMessagingModule, NATSMessagingModule)
	t.Setenv(EnvMessagingClass, NATSMessagingClass)
	t.Setenv(EnvMessagingBackendConfig, "")

	got := DefaultMessaging()
	if got["backend_module"] != NATSMessagingModule || got["backend_class"] != NATSMessagingClass {
		t.Fatalf("backend = %v / %v, want NATS", got["backend_module"], got["backend_class"])
	}
	if config := got["backend_config"].(map[string]interface{}); len(config) != 0 {
		t.Fatalf("backend_config = %v, want empty for NATS", config)
	}
}

func TestDefaultMessagingTakesConfigFromTheEnvironment(t *testing.T) {
	t.Setenv(EnvMessagingModule, "")
	t.Setenv(EnvMessagingClass, "")
	t.Setenv(EnvMessagingBackendConfig, `{"redis_client":{"host":"h","port":"1"}}`)

	config := DefaultMessaging()["backend_config"].(map[string]interface{})
	if config["redis_client"].(map[string]interface{})["host"] != "h" {
		t.Fatalf("backend_config = %v, want the configured one", config)
	}
}
