package agent

import (
	"github.com/rustic-ai/forge/forge-go/oauth"
	"github.com/rustic-ai/forge/forge-go/secrets"
)

type ServerConfig struct {
	DatabaseURL        string
	RedisURL           string
	NATSUrl            string
	Backend            string // "redis" (default) or "nats"
	EmbeddedRedisAddr  string
	EmbeddedNATSAddr   string // Bind address for embedded NATS (default: ephemeral)
	ListenAddress      string
	ManagerAPIBaseURL  string
	DataDir            string
	MaxFileUploadBytes int64
	// ImplementationsDir holds the built-in dependency implementations,
	// stored at start.
	ImplementationsDir          string
	SecretProviders             string
	WithClient                  bool
	ClientNodeID                string
	ClientMetricsAddr           string
	ClientCPUs                  int
	ClientMemory                int
	ClientGPUs                  int
	ClientDefaultSupervisor     string
	ClientDefaultTransport      string
	ClientZMQBridgeMode         string
	ClientAttachProcessTree     bool
	ClientDependencyPrewarmMode string
	// LeaderElectionMode is kept to refuse "raft", which is gone: the database's leader lease
	// makes the leader (agent-state-authority.md, "Several servers, leader-only").
	LeaderElectionMode    string
	StateStore            string
	TelemetryEnabled      bool
	TelemetryMode         string
	TelemetryEndpoint     string
	TelemetryServiceName  string
	TelemetrySQLiteBinary string
	TelemetrySQLiteDBPath string
	TelemetrySQLitePort   int
}

type ClientConfig struct {
	// LeaseExempt reports whether this node is the built-in node of the server replica that
	// leads: its liveness is its server's, so it never fences (agent-state-authority.md, "The
	// built-in node"). Nil for a standalone node.
	LeaseExempt func() bool

	ServerURL string
	RedisURL  string
	NATSUrl   string
	DataDir   string
	// LogStore is the log store the node writes its lines to; empty is FORGE_LOG_STORE, else
	// logs/ under the Forge home.
	LogStore                string
	CPUs                    int
	Memory                  int
	GPUs                    int
	NodeID                  string
	MetricsAddr             string
	DefaultSupervisor       string
	DefaultTransport        string
	ZMQBridgeMode           string
	AttachProcessTree       bool
	StopAgentsOnExit        bool
	OAuthManager            *oauth.Manager
	SecretProvider          *secrets.CachedProvider
	SecretProviders         string
	ReadyDependencyProfiles []string
	ReadinessProvided       bool
	ReadinessProvider       func() ([]string, error)
	DependencyPrewarmMode   string
}
