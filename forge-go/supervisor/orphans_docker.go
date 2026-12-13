package supervisor

import (
	"context"
	"log/slog"
	"time"

	"github.com/moby/moby/client"
)

// dockerSweepTimeout bounds the Docker sweep: it runs before the node's first record, so a daemon
// that hangs must not hold the node's start.
var dockerSweepTimeout = 30 * time.Second

// sweepDockerContainers removes every container labelled with the node's id.
func sweepDockerContainers(ctx context.Context, nodeID string) error {
	ctx, cancelSweep := context.WithTimeout(ctx, dockerSweepTimeout)
	defer cancelSweep()
	cli, err := client.New(client.FromEnv, client.WithAPIVersion("1.44"))
	if err != nil {
		return nil // no Docker on this node
	}
	defer func() { _ = cli.Close() }()
	pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, err := cli.Ping(pingCtx, client.PingOptions{}); err != nil {
		return nil
	}
	list, err := cli.ContainerList(ctx, client.ContainerListOptions{
		All: true, Filters: make(client.Filters).Add("label", DockerLabelNode+"="+nodeID),
	})
	if err != nil {
		return orphanError("list this node's containers", err)
	}
	for _, c := range list.Items {
		if _, err := cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true}); err != nil {
			slog.Warn("failed to remove an orphaned agent container", "container", c.ID, "error", err)
			continue
		}
		slog.Info("Removed a container an earlier run of this node left", "container", c.ID,
			"launch_id", c.Labels[DockerLabelLaunch])
	}
	return nil
}
