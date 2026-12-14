// Package nodestate holds a node's lease and inventory: one record per node, written by the node
// to the store its statuses use, with a TTL the store enforces (agent-state-authority.md, "The
// node's lease and inventory, in the store"). No server is on the node's path, so a server outage,
// restart or failover changes nothing for it; every server replica reads the records.
package nodestate

import (
	"context"
	"errors"
	"time"
)

const (
	// LeaseTTL is how long the store keeps a record after the node sent it. It exceeds
	// FenceTimeout + FenceKillBound + RenewEvery + FenceCheckEvery, so a node has killed its
	// launches before its lease expires and the leader re-places them.
	LeaseTTL = 50 * time.Second
	// RenewEvery is how often a node writes its record.
	RenewEvery = 5 * time.Second
	// FenceTimeout is how long a node runs without a successful renewal before it fences.
	FenceTimeout = 30 * time.Second
	// FenceKillBound is the most time fencing takes to kill every launch.
	FenceKillBound = 3 * time.Second
	// FenceCheckEvery is how often a node checks whether it must fence.
	FenceCheckEvery = time.Second
	// RecordCap is the most a node's record may weigh: the NATS default payload of 1 MB.
	RecordCap = 1 << 20
	// launchHeadroom is the room a record keeps for one more launch's listing. A node whose last
	// record left less takes no new launches, so its record stays under RecordCap.
	launchHeadroom = 4 << 10
)

// Launch states in an inventory. A fenced launch stays listed until the node receives a stop of it,
// so an inventory never reads as a crash of every agent.
const (
	StatePreparing  = "preparing"
	StateStarting   = "starting"
	StateRunning    = "running"
	StateRestarting = "restarting"
	StateFailed     = "failed"
	StateFenced     = "fenced"
)

// RunningLaunch is one launch the node holds.
type RunningLaunch struct {
	GuildID    string    `json:"guild_id"`
	AgentID    string    `json:"agent_id"`
	LaunchID   string    `json:"launch_id"`
	Generation int64     `json:"generation"`
	State      string    `json:"state"`
	Reason     string    `json:"reason,omitempty"`
	PID        int       `json:"pid,omitempty"`
	Since      time.Time `json:"since"`
	// For a failed launch from a node that classifies failures (CapabilityLaunchCauses): the cause,
	// the node's verdict, the message (extracted, at most launchevents.MessageLimit bytes) and the
	// fingerprint the repeated-failure rule compares.
	Cause       string `json:"cause,omitempty"`
	Terminal    bool   `json:"terminal,omitempty"`
	Message     string `json:"message,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
}

// RefusedLaunch is a launch the node refused because it runs the agent under another launch. It is
// listed until the node receives a stop of the refused launch; the leader adopts the running one.
type RefusedLaunch struct {
	GuildID           string `json:"guild_id"`
	AgentID           string `json:"agent_id"`
	LaunchID          string `json:"launch_id"`
	Generation        int64  `json:"generation"`
	RunningLaunchID   string `json:"running_launch_id"`
	RunningGeneration int64  `json:"running_generation"`
}

// Capacity is what the node offers the scheduler.
type Capacity struct {
	CPUs   int `json:"cpus"`
	Memory int `json:"memory"`
	GPUs   int `json:"gpus"`
}

// NodeRecord is a node's lease and inventory.
type NodeRecord struct {
	NodeID      string `json:"node_id"`
	Incarnation string `json:"incarnation"` // fresh at every node start
	Seq         int64  `json:"seq"`         // rises with every write of this incarnation
	// Epoch rises once when the node fences or loses its lease, and every claim after carries it;
	// a new incarnation starts at zero (agent-state-authority.md, "A spawn sent before a fence or
	// restart never starts").
	Epoch        int64    `json:"epoch,omitempty"`
	ForgeVersion string   `json:"forge_version"`
	UVVersion    string   `json:"uv_version,omitempty"`
	Capabilities []string `json:"capabilities"`
	// LogStore is the location of the log store the node writes, without credentials, set with
	// the log_store capability.
	LogStore                string          `json:"log_store,omitempty"`
	Capacity                Capacity        `json:"capacity"`
	ReadyDependencyProfiles []string        `json:"ready_dependency_profiles"`
	Running                 []RunningLaunch `json:"running"`
	Refused                 []RefusedLaunch `json:"refused,omitempty"`
	// WrittenAt is the node's clock when it built the record, for logs only: expiry is the store's.
	WrittenAt time.Time `json:"written_at"`
}

// SameContent reports whether two records of one incarnation say the same, apart from the renewal
// itself (Seq and WrittenAt): the leader reconciles a node as soon as its content changes.
func (r *NodeRecord) SameContent(other *NodeRecord) bool {
	if r == nil || other == nil {
		return r == other
	}
	a, b := *r, *other
	a.Seq, b.Seq = 0, 0
	a.WrittenAt, b.WrittenAt = time.Time{}, time.Time{}
	return equalJSON(&a, &b)
}

// ErrLeaseLost is returned by a renewal that finds the key gone or written by another incarnation:
// the node must fence at once.
var ErrLeaseLost = errors.New("nodestate: lease lost")

// LeaseStore keeps node records.
type LeaseStore interface {
	// Claim writes the record whatever is stored, replacing any earlier incarnation's. A node
	// claims at start, after its orphan sweep, and after it fenced.
	Claim(ctx context.Context, rec *NodeRecord, ttl time.Duration) error
	// Renew writes the record only over the same incarnation's earlier write, and returns
	// ErrLeaseLost when the key is gone or another incarnation holds it. A write of the node's own
	// that already superseded this one leaves the stored record as it is.
	Renew(ctx context.Context, rec *NodeRecord, ttl time.Duration) error
	// Get returns a node's record, or nil when it has none.
	Get(ctx context.Context, nodeID string) (*NodeRecord, error)
	// List returns every record the store holds.
	List(ctx context.Context) ([]NodeRecord, error)
}
