package telemetry

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	metricapi "go.opentelemetry.io/otel/metric"
)

// authorityMetrics are the counters of agent-state-authority.md, "What Forge records".
type authorityMetrics struct {
	withdrawals      metricapi.Int64Counter
	adoptions        metricapi.Int64Counter
	stops            metricapi.Int64Counter
	duplicates       metricapi.Int64Counter
	leaseLosses      metricapi.Int64Counter
	fences           metricapi.Int64Counter
	leasesExpired    metricapi.Int64Counter
	leaderChanges    metricapi.Int64Counter
	leaderless       metricapi.Float64Counter
	tokenRefusals    metricapi.Int64Counter
	redeliveries     metricapi.Int64Counter
	forwards         metricapi.Int64Counter
	pacedReplaces    metricapi.Int64Counter
	inventoryEntries metricapi.Int64Gauge
}

func newAuthorityMetrics(meter metricapi.Meter) (authorityMetrics, error) {
	var m authorityMetrics
	var err error
	counter := func(name, description string) metricapi.Int64Counter {
		if err != nil {
			return nil
		}
		var c metricapi.Int64Counter
		c, err = meter.Int64Counter(name, metricapi.WithDescription(description))
		return c
	}
	m.withdrawals = counter("forge_launch_withdrawals", "Failures from silence withdrawn because an inventory lists the launch, by reason")
	m.adoptions = counter("forge_launch_adoptions", "Launches the leader adopted from a node's inventory")
	m.stops = counter("forge_launch_stops", "Stops the leader sent to nodes; resent marks a tombstone's stop sent again")
	m.duplicates = counter("forge_launch_duplicates", "Launches found running on a node other than their placement's, or at a replaced generation")
	m.leaseLosses = counter("forge_node_lease_losses", "Node leases a node found lost on renewal, per node")
	m.fences = counter("forge_node_fences", "Fences a node raised, per node")
	m.leasesExpired = counter("forge_node_leases_expired", "Node leases the leader found expired, per node")
	m.leaderChanges = counter("forge_leader_changes", "Leader lease changes on this replica: takeover, step_down or resumption")
	m.tokenRefusals = counter("forge_leader_token_refusals", "Writes refused because the leader token is no longer current")
	m.redeliveries = counter("forge_intake_redeliveries", "Intake requests sent back to the queue to be delivered again")
	m.forwards = counter("forge_leader_forwards", "Requests a follower forwarded to the leader")
	m.pacedReplaces = counter("forge_replacements_paced", "node_lost re-placements dispatched under the re-placement pace")
	if err != nil {
		return m, err
	}
	if m.leaderless, err = meter.Float64Counter("forge_leaderless_seconds", metricapi.WithDescription("Seconds the leader lease stood expired before a replica took it")); err != nil {
		return m, err
	}
	m.inventoryEntries, err = meter.Int64Gauge("forge_node_inventory_entries", metricapi.WithDescription("Launches listed in a node's latest record"))
	return m, err
}

func authority() authorityMetrics { return currentMetricState().authority }

// AddLaunchWithdrawal counts a failure from silence withdrawn by evidence.
func AddLaunchWithdrawal(reason string) {
	authority().withdrawals.Add(context.Background(), 1, metricapi.WithAttributes(attribute.String("reason", reason)))
}

// AddLaunchAdoption counts a launch adopted from an inventory.
func AddLaunchAdoption() { authority().adoptions.Add(context.Background(), 1) }

// AddLaunchStop counts a stop sent to a node; resent is a tombstone's stop sent again.
func AddLaunchStop(resent bool) {
	authority().stops.Add(context.Background(), 1, metricapi.WithAttributes(attribute.Bool("resent", resent)))
}

// AddDuplicateLaunch counts a copy of a launch found where it should not run.
func AddDuplicateLaunch() { authority().duplicates.Add(context.Background(), 1) }

// AddNodeLeaseLoss counts a node finding its lease lost.
func AddNodeLeaseLoss(nodeID string) {
	authority().leaseLosses.Add(context.Background(), 1, metricapi.WithAttributes(attribute.String("node_id", nodeID)))
}

// AddNodeFence counts a node fencing.
func AddNodeFence(nodeID string) {
	authority().fences.Add(context.Background(), 1, metricapi.WithAttributes(attribute.String("node_id", nodeID)))
}

// AddNodeLeaseExpired counts a node lease the leader found expired.
func AddNodeLeaseExpired(nodeID string) {
	authority().leasesExpired.Add(context.Background(), 1, metricapi.WithAttributes(attribute.String("node_id", nodeID)))
}

// Leader lease changes on one replica.
const (
	LeaderTakeover   = "takeover"
	LeaderStepDown   = "step_down"
	LeaderResumption = "resumption"
)

// AddLeaderChange counts a takeover, step-down or resumption of the leader lease on this replica.
func AddLeaderChange(change string) {
	authority().leaderChanges.Add(context.Background(), 1, metricapi.WithAttributes(attribute.String("change", change)))
}

// AddLeaderlessSeconds adds the time the leader lease stood expired before a replica took it.
func AddLeaderlessSeconds(seconds float64) {
	if seconds > 0 {
		authority().leaderless.Add(context.Background(), seconds)
	}
}

// AddLeaderTokenRefusal counts a write refused by the leader token.
func AddLeaderTokenRefusal() { authority().tokenRefusals.Add(context.Background(), 1) }

// AddIntakeRedelivery counts an intake request sent back to be delivered again.
func AddIntakeRedelivery() { authority().redeliveries.Add(context.Background(), 1) }

// AddLeaderForward counts a request a follower forwarded to the leader.
func AddLeaderForward() { authority().forwards.Add(context.Background(), 1) }

// AddPacedReplacement counts a node_lost re-placement dispatched under the pace.
func AddPacedReplacement() { authority().pacedReplaces.Add(context.Background(), 1) }

// SetNodeInventorySize records how many launches a node's latest record lists.
func SetNodeInventorySize(nodeID string, entries int) {
	authority().inventoryEntries.Record(context.Background(), int64(entries), metricapi.WithAttributes(attribute.String("node_id", nodeID)))
}
