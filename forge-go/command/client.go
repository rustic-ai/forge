package command

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/rustic-ai/forge/forge-go/agent"
	"github.com/rustic-ai/forge/forge-go/forgepath"
	"github.com/rustic-ai/forge/forge-go/helper/logging"
	"github.com/spf13/cobra"
)

var (
	clientAppTrustMode      string
	clientServerURL         string
	clientRedisURL          string
	clientNATSUrl           string
	clientDataDir           string
	clientCPUs              int
	clientMemory            int
	clientGPUs              int
	clientNodeID            string
	clientMetricsAddr       string
	clientDefaultSupervisor string
	clientDefaultTransport  string
	clientZMQBridgeMode     string
	clientUVPython          string
	clientDependencyPrewarm string
	clientDependencyConfig  string
	clientSecretProviders   string
)

func init() {
	ClientCmd.Flags().StringVar(&clientServerURL, "server", "http://localhost:9090", "Forge server URL for registration")
	ClientCmd.Flags().StringVar(&clientRedisURL, "redis", "", "Redis URL (must point to identical Redis used by server)")
	ClientCmd.Flags().StringVar(&clientNATSUrl, "nats", "", "NATS URL for data-plane messaging (must match server --nats flag)")
	ClientCmd.Flags().StringVar(&clientDataDir, "data-dir", "", "Base path for local client runtime data (default: <forge-home>/data)")
	ClientCmd.Flags().IntVar(&clientCPUs, "cpus", 0, "Override detected CPU count")
	ClientCmd.Flags().IntVar(&clientMemory, "memory", 0, "Override detected memory capacity in MB")
	ClientCmd.Flags().IntVar(&clientGPUs, "gpus", 0, "Override detected GPU count")
	ClientCmd.Flags().StringVar(&clientNodeID, "node-id", "", "Unique node identifier (default: hostname)")
	ClientCmd.Flags().StringVar(&clientMetricsAddr, "metrics-addr", ":9091", "Address to bind the metrics HTTP server")
	ClientCmd.Flags().StringVar(&clientDefaultSupervisor, "default-supervisor", "", "Force a specific supervisor (docker, bwrap) for all agents on this node")
	ClientCmd.Flags().StringVar(&clientDefaultTransport, "default-agent-transport", "direct", `Default local agent dataplane transport (direct, supervisor-zmq)`)
	ClientCmd.Flags().StringVar(&clientZMQBridgeMode, "zmq-bridge-mode", "ipc", `ZMQ bridge transport for non-process supervisors: "ipc" or "tcp"`)
	ClientCmd.Flags().StringVar(&clientUVPython, "uv-python", "", `Python interpreter to pin uv/uvx to when spawning Python agents (e.g. "3.13" or ">=3.13,<3.14"); defaults to 3.13, the version rusticai-forge supports`)
	ClientCmd.Flags().StringVar(&clientDependencyPrewarm, "client-dependency-prewarm", "off", `Dependency preparation mode for this client ("off" or "guild")`)
	ClientCmd.Flags().StringVar(&clientDependencyConfig, "dependency-config", forgepath.DefaultDependencyConfigPath, "Path to dependency map config used to report profile readiness")
	ClientCmd.Flags().StringVar(&clientSecretProviders, "secret-providers", "keychain", "Ordered runtime secret provider chain (keychain,env,dotenv,file); non-keychain providers are unsafe")

	ClientCmd.Flags().StringVar(&clientAppTrustMode, "app-trust-mode", "", `Which app packages to install and how strictly to hold locked environments: "warn" (default), "signed" or "trusted" (default $FORGE_APP_TRUST_MODE)`)

	RootCmd.AddCommand(ClientCmd)
}

var ClientCmd = &cobra.Command{
	Use:   "client",
	Short: "Start a Forge distributed compute node",
	Long:  `Starts a client daemon that connects to the server and accepts agent spawn requests.`,
	PreRunE: func(cmd *cobra.Command, _ []string) error {
		if err := applyAppTrustMode(clientAppTrustMode); err != nil {
			return err
		}
		return validateSecretProviderFlag(cmd, clientSecretProviders)
	},
	Run: func(cmd *cobra.Command, args []string) {
		out := os.Stdout
		l := logging.NewLogger(out, logLevel)
		logging.SetGlobalLogger(l)

		// Pin the interpreter uv/uvx uses for Python agents. registry.ResolveCommand
		// (run in this node process) reads FORGE_UV_PYTHON.
		if clientUVPython != "" {
			_ = os.Setenv("FORGE_UV_PYTHON", clientUVPython)
		}

		if clientNodeID == "" {
			hostname, err := os.Hostname()
			if err != nil {
				l.Error("Failed to get hostname for node ID", "error", err)
				os.Exit(1)
			}
			clientNodeID = hostname
		}

		dataDir := clientDataDir
		if dataDir == "" {
			dataDir = forgepath.Resolve("data")
		}

		cfg := &agent.ClientConfig{
			ServerURL:             clientServerURL,
			RedisURL:              clientRedisURL,
			NATSUrl:               clientNATSUrl,
			DataDir:               dataDir,
			CPUs:                  clientCPUs,
			Memory:                clientMemory,
			GPUs:                  clientGPUs,
			NodeID:                clientNodeID,
			MetricsAddr:           clientMetricsAddr,
			DefaultSupervisor:     clientDefaultSupervisor,
			DefaultTransport:      clientDefaultTransport,
			ZMQBridgeMode:         clientZMQBridgeMode,
			DependencyPrewarmMode: clientDependencyPrewarm,
			DependencyConfig:      clientDependencyConfig,
			SecretProviders:       clientSecretProviders,
		}

		ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer cancel()

		if err := agent.StartClient(ctx, cfg); err != nil {
			l.Error("Client exited with error", "error", err)
			os.Exit(1)
		}
	},
}
