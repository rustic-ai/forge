package agent

import (
	"github.com/rustic-ai/forge/forge-go/control"
	"github.com/rustic-ai/forge/forge-go/infraevents"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/messaging"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

func buildOrgSupervisorFactory(
	statusStore supervisor.AgentStatusStore,
	defaultSupervisor string,
	defaultTransport string,
	msgBackend messaging.Backend,
	infraPublisher *infraevents.Publisher,
	launchPublisher *launchevents.Publisher,
	dataDir string,
	nodeID string,
	attachProcessTree bool,
	zmqBridgeMode string,
) control.SupervisorFactory {
	bridgeMode := supervisor.NormalizeBridgeTransportMode(zmqBridgeMode)

	return func(orgID string) supervisor.AgentSupervisor {
		opts := []supervisor.ProcessSupervisorOption{
			supervisor.WithOrganizationID(orgID),
			supervisor.WithWorkDirBase(dataDir),
			supervisor.WithNodeID(nodeID),
			supervisor.WithDefaultAgentTransport(defaultTransport),
			supervisor.WithMessagingBackend(msgBackend),
			supervisor.WithInfraEventPublisher(infraPublisher),
			supervisor.WithLaunchEventPublisher(launchPublisher),
		}
		if attachProcessTree {
			opts = append(opts, supervisor.WithAttachedProcessTree())
		}
		processSup := supervisor.NewProcessSupervisor(statusStore, opts...)

		var dockerSup *supervisor.DockerSupervisor
		if ds, err := supervisor.NewDockerSupervisor(statusStore,
			supervisor.WithDockerDefaultTransport(defaultTransport),
			supervisor.WithDockerMessagingBackend(msgBackend),
			supervisor.WithDockerZMQBridgeMode(bridgeMode),
			supervisor.WithDockerDataDir(dataDir),
			supervisor.WithDockerNodeID(nodeID),
			supervisor.WithDockerOrganizationID(orgID),
			supervisor.WithDockerLaunchEventPublisher(launchPublisher),
		); err == nil && ds.Available() {
			dockerSup = ds
		}

		var bwrapSup *supervisor.BubblewrapSupervisor
		bs := supervisor.NewBubblewrapSupervisor(statusStore,
			supervisor.WithBubblewrapDefaultTransport(defaultTransport),
			supervisor.WithBubblewrapMessagingBackend(msgBackend),
			supervisor.WithBubblewrapZMQBridgeMode(bridgeMode),
			supervisor.WithBubblewrapDataDir(dataDir),
			supervisor.WithBubblewrapNodeID(nodeID),
			supervisor.WithBubblewrapOrganizationID(orgID),
			supervisor.WithBubblewrapLaunchEventPublisher(launchPublisher),
		)
		if bs.Available() {
			bwrapSup = bs
		}

		return supervisor.NewDispatchingSupervisor(defaultSupervisor, defaultTransport, processSup, dockerSup, bwrapSup)
	}
}
