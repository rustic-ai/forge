package command

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/rustic-ai/forge/forge-go/agent"
	"github.com/rustic-ai/forge/forge-go/filesystem"
	"github.com/rustic-ai/forge/forge-go/forgepath"
	"github.com/rustic-ai/forge/forge-go/helper/logging"
	"github.com/spf13/cobra"
)

var (
	serverAppTrustMode            string
	serverDB                      string
	serverRedis                   string
	serverNATS                    string
	serverEmbeddedRedis           string
	serverListen                  string
	serverManagerAPIBase          string
	serverDataDir                 string
	serverMaxFileUploadBytes      int64
	serverImplementationsDir      string
	serverSecretProviders         string
	serverWithClient              bool
	serverClientNodeID            string
	serverClientMetrics           string
	serverClientCPUs              int
	serverClientMemory            int
	serverClientGPUs              int
	serverClientSupervisor        string
	serverClientTransport         string
	serverClientAttachTree        bool
	serverClientZMQBridgeMode     string
	serverBackend                 string
	serverEmbeddedNATSAddr        string
	serverUVPython                string
	serverClientDependencyPrewarm string
	serverStateStore              string
	serverTelemetryEnabled        bool
	serverTelemetryMode           string
	serverTelemetryEndpoint       string
	serverTelemetryService        string
	serverTelemetrySQLiteBin      string
	serverTelemetrySQLiteDB       string
	serverTelemetrySQLitePort     int
)

func init() {
	ServerCmd.Flags().StringVar(&serverDB, "db", "", "Database DSN (default: sqlite://<forge-home>/data/forge.db)")
	ServerCmd.Flags().StringVar(&serverRedis, "redis", "", "Redis URL (default: embedded miniredis)")
	ServerCmd.Flags().StringVar(&serverNATS, "nats", "", "NATS URL for data-plane messaging (e.g. nats://localhost:4222); omit to use Redis")
	ServerCmd.Flags().StringVar(&serverEmbeddedRedis, "embedded-redis-addr", "127.0.0.1:6379", "Bind address for embedded Redis when --redis is not set")
	ServerCmd.Flags().StringVar(&serverListen, "listen", ":9090", "HTTP server bind address")
	ServerCmd.Flags().StringVar(&serverManagerAPIBase, "manager-api-base-url", "", "Externally reachable Forge manager API base URL (e.g. http://forge.example.com:9090)")
	ServerCmd.Flags().StringVar(&serverDataDir, "data-dir", "", "Base path for central file storage (default: <forge-home>/data)")
	ServerCmd.Flags().Int64Var(&serverMaxFileUploadBytes, "max-file-upload-bytes", filesystem.DefaultMaxFileUploadBytes, "Maximum bytes per Guild or agent file upload")
	ServerCmd.Flags().StringVar(&serverImplementationsDir, "implementations-dir", os.Getenv("FORGE_IMPLEMENTATIONS_DIR"), "folder of built-in dependency implementations (*.yaml) to store at start")
	ServerCmd.Flags().StringVar(&serverSecretProviders, "secret-providers", "keychain", "Ordered runtime secret provider chain (keychain,env,dotenv,file); non-keychain providers are unsafe")
	ServerCmd.Flags().BoolVar(&serverWithClient, "with-client", false, "Start an in-process Forge client/node")
	ServerCmd.Flags().StringVar(&serverClientNodeID, "client-node-id", "", "Node ID for in-process client (default: hostname)")
	ServerCmd.Flags().StringVar(&serverClientMetrics, "client-metrics-addr", ":9091", "Metrics bind address for in-process client")
	ServerCmd.Flags().IntVar(&serverClientCPUs, "client-cpus", 0, "Override CPUs for in-process client")
	ServerCmd.Flags().IntVar(&serverClientMemory, "client-memory", 0, "Override memory (MB) for in-process client")
	ServerCmd.Flags().IntVar(&serverClientGPUs, "client-gpus", 0, "Override GPUs for in-process client")
	ServerCmd.Flags().StringVar(&serverClientSupervisor, "client-default-supervisor", "", "Default supervisor for in-process client (docker, bwrap)")
	ServerCmd.Flags().StringVar(&serverClientTransport, "client-default-agent-transport", "direct", `Default local agent dataplane transport for the in-process client (direct, supervisor-zmq)`)
	ServerCmd.Flags().BoolVar(&serverClientAttachTree, "client-attach-process-tree", false, "When used with --with-client and process supervisor, launch agent processes in the server process tree so they exit with the server")
	ServerCmd.Flags().StringVar(&serverClientZMQBridgeMode, "client-zmq-bridge-mode", "ipc", `ZMQ bridge transport for non-process supervisors: "ipc" or "tcp"`)
	ServerCmd.Flags().StringVar(&serverBackend, "backend", "redis", `Messaging backend: "redis" or "nats"`)
	ServerCmd.Flags().StringVar(&serverEmbeddedNATSAddr, "embedded-nats-addr", "", "Bind address for embedded NATS (default: ephemeral port)")
	ServerCmd.Flags().StringVar(&serverUVPython, "uv-python", "", `Python interpreter to pin uv/uvx to when spawning Python agents (e.g. "3.13" or ">=3.13,<3.14"); defaults to 3.13, the version rusticai-forge supports`)
	ServerCmd.Flags().StringVar(&serverClientDependencyPrewarm, "client-dependency-prewarm", "off", `Dependency preparation mode for the in-process client ("off" or "guild")`)
	ServerCmd.Flags().StringVar(&serverStateStore, "state-store", "", `State store backend for guilds that name none: "diskcache" (files under the Forge home) or "nats" (the NATS server, with --backend nats; entries expire 60 days after their last write); default: in-memory`)
	ServerCmd.Flags().BoolVar(&serverTelemetryEnabled, "otel-enabled", false, "Enable OpenTelemetry export from Forge server")
	ServerCmd.Flags().StringVar(&serverTelemetryMode, "otel-mode", "desktop_sqlite", `Telemetry backend mode: "desktop_sqlite" or "external_otlp"`)
	ServerCmd.Flags().StringVar(&serverTelemetryEndpoint, "otel-endpoint", "", "OTLP/HTTP endpoint URL for external telemetry backend")
	ServerCmd.Flags().StringVar(&serverTelemetryService, "otel-service-name", "forge-server", "OpenTelemetry service.name for Forge server")
	ServerCmd.Flags().StringVar(&serverTelemetrySQLiteBin, "otel-sqlite-binary", "", "Path to sqlite-otel binary for desktop_sqlite mode")
	ServerCmd.Flags().StringVar(&serverTelemetrySQLiteDB, "otel-sqlite-db-path", "", "Path to sqlite-otel SQLite database file")
	ServerCmd.Flags().IntVar(&serverTelemetrySQLitePort, "otel-sqlite-port", 4318, "Port for sqlite-otel OTLP/HTTP listener")

	ServerCmd.Flags().StringVar(&serverAppTrustMode, "app-trust-mode", "", `Which app packages to install and how strictly to hold locked environments: "warn" (default), "signed" or "trusted" (default $FORGE_APP_TRUST_MODE)`)

	RootCmd.AddCommand(ServerCmd)
}

var ServerCmd = &cobra.Command{
	Use:   "server",
	Short: "Start the Forge distributed server",
	Long:  `Starts the server core with an HTTP API, metastore, and central queue management.`,
	PreRunE: func(cmd *cobra.Command, _ []string) error {
		if serverMaxFileUploadBytes <= 0 {
			return fmt.Errorf("--max-file-upload-bytes must be positive")
		}
		if err := applyAppTrustMode(serverAppTrustMode); err != nil {
			return err
		}
		return validateSecretProviderFlag(cmd, serverSecretProviders)
	},
	Run: func(cmd *cobra.Command, args []string) {
		out := os.Stdout
		l := logging.NewLogger(out, logLevel)
		logging.SetGlobalLogger(l)

		// Pin the interpreter uv/uvx uses for Python agents. registry.ResolveCommand
		// (run in this process, incl. the in-process client) reads FORGE_UV_PYTHON.
		if serverUVPython != "" {
			_ = os.Setenv("FORGE_UV_PYTHON", serverUVPython)
		}

		db := serverDB
		if db == "" {
			db = "sqlite://" + forgepath.Resolve("data/forge.db")
		}
		dataDir := serverDataDir
		if dataDir == "" {
			dataDir = forgepath.Resolve("data")
		}

		cfg := &agent.ServerConfig{
			DatabaseURL:                 db,
			RedisURL:                    serverRedis,
			NATSUrl:                     serverNATS,
			Backend:                     serverBackend,
			EmbeddedRedisAddr:           serverEmbeddedRedis,
			EmbeddedNATSAddr:            serverEmbeddedNATSAddr,
			ListenAddress:               serverListen,
			ManagerAPIBaseURL:           serverManagerAPIBase,
			DataDir:                     dataDir,
			MaxFileUploadBytes:          serverMaxFileUploadBytes,
			ImplementationsDir:          serverImplementationsDir,
			SecretProviders:             serverSecretProviders,
			WithClient:                  serverWithClient,
			ClientNodeID:                serverClientNodeID,
			ClientMetricsAddr:           serverClientMetrics,
			ClientCPUs:                  serverClientCPUs,
			ClientMemory:                serverClientMemory,
			ClientGPUs:                  serverClientGPUs,
			ClientDefaultSupervisor:     serverClientSupervisor,
			ClientDefaultTransport:      serverClientTransport,
			ClientZMQBridgeMode:         serverClientZMQBridgeMode,
			ClientDependencyPrewarmMode: serverClientDependencyPrewarm,
			ClientAttachProcessTree:     serverClientAttachTree,
			StateStore:                  serverStateStore,
			TelemetryEnabled:            serverTelemetryEnabled,
			TelemetryMode:               serverTelemetryMode,
			TelemetryEndpoint:           serverTelemetryEndpoint,
			TelemetryServiceName:        serverTelemetryService,
			TelemetrySQLiteBinary:       serverTelemetrySQLiteBin,
			TelemetrySQLiteDBPath:       serverTelemetrySQLiteDB,
			TelemetrySQLitePort:         serverTelemetrySQLitePort,
		}

		ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer cancel()

		if err := agent.StartServer(ctx, cfg); err != nil {
			l.Error("Server exited with error", "error", err)
			os.Exit(1)
		}
	},
}
