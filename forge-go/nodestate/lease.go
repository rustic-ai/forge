package nodestate

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/telemetry"
)

// LeaseConfig is what a node's lease loop needs.
type LeaseConfig struct {
	Store        LeaseStore
	NodeID       string
	ForgeVersion string
	// UVVersion is the uv this node installs packages with, for reports.
	UVVersion    string
	Capabilities []string
	// LogStore is the location of the log store the node writes, without credentials.
	LogStore string
	Capacity Capacity
	// ReadyProfiles returns the dependency profiles the node can run now.
	ReadyProfiles func() []string
	// Inventory lists every launch the node holds and every launch it refused.
	Inventory func() ([]RunningLaunch, []RefusedLaunch)
	// Fence kills every launch at once, without the stop grace, and abandons every preparation.
	Fence func(ctx context.Context)
	// KeepStatuses writes the status of every launch in the inventory a record lists, after each
	// write of the record ("The node keeps the status"); nil writes none. It runs in a goroutine
	// of its own, never on the renewal's path.
	KeepStatuses func(ctx context.Context, running []RunningLaunch)
	// Exempt reports whether this is the built-in node of the replica holding the leader lease:
	// its liveness is its server's, so it never fences and a lost key is simply written again.
	Exempt func() bool
	// Now is the node's clock; time.Now when nil.
	Now func() time.Time
}

// Lease writes a node's record to the store every RenewEvery, in a goroutine of its own, and
// fences the node when it can't (agent-state-authority.md, "Renewal and fencing"). The fence is
// measured from when the node sent its last successful renewal, so a renewal that hangs can't
// hold it.
type Lease struct {
	cfg         LeaseConfig
	incarnation string

	mu          sync.Mutex
	seq         int64
	epoch       int64     // rises once at each fence; every claim after carries it
	lastOK      time.Time // when the last successful write was sent
	lastAttempt time.Time // when the last write was sent
	inFlight    bool
	fenced      bool // fenced since the last successful write
	needClaim   bool // the next write is a claim
	renewDone   chan struct{}
	recordBytes int // the size of the last record built

	claimed     chan struct{} // closed once the first claim succeeded
	claimedOnce sync.Once

	keep       chan keptInventory // the latest inventory to keep, at most one waiting
	keepCancel context.CancelFunc // ends the keeper's writes in flight, at a fence
}

// keptInventory is a record's inventory, with the epoch it was listed under.
type keptInventory struct {
	running []RunningLaunch
	epoch   int64
}

func NewLease(cfg LeaseConfig) *Lease {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Exempt == nil {
		cfg.Exempt = func() bool { return false }
	}
	return &Lease{
		cfg: cfg, incarnation: newIncarnation(),
		claimed: make(chan struct{}), keep: make(chan keptInventory, 1),
	}
}

// Incarnation is fresh at every node start.
func (l *Lease) Incarnation() string { return l.incarnation }

// Claimed is closed once the node's first claim succeeded: the node takes commands only from then.
func (l *Lease) Claimed() <-chan struct{} { return l.claimed }

// Holding reports the node's epoch and whether it holds its lease now: its last successful write
// was sent within FenceTimeout and it has not fenced since. A node that was paused past the
// timeout doesn't hold it, though no fence check has run yet. The exempt built-in node never
// fences, so it holds its lease once it has written its record.
func (l *Lease) Holding() (epoch int64, held bool) {
	exempt := l.cfg.Exempt()
	now := l.cfg.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if exempt {
		return l.epoch, !l.lastOK.IsZero()
	}
	return l.epoch, !l.fenced && elapsed(now, l.lastOK) < FenceTimeout
}

// AtCap reports whether the node's last record reached the inventory cap: the node takes no new
// launches until its inventory shrinks.
func (l *Lease) AtCap() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.recordBytes > RecordCap-launchHeadroom
}

func newIncarnation() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Run claims the key, retrying until it succeeds, then renews until ctx ends. The node claims only
// after its orphan sweep, so a claim replaces any earlier incarnation's record.
func (l *Lease) Run(ctx context.Context) {
	go l.runKeeper(ctx)
	for {
		err := l.claim(ctx)
		if err == nil {
			break
		}
		slog.Warn("node lease: first claim failed; retrying", "node_id", l.cfg.NodeID, "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(FenceCheckEvery):
		}
	}
	ticker := time.NewTicker(FenceCheckEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			l.step(ctx)
		}
	}
}

// record builds the next record. Only its sequence and epoch are taken under the lease's lock: the
// inventory is listed outside it, so listing may ask the lease whether it holds.
func (l *Lease) record() *NodeRecord {
	l.mu.Lock()
	l.seq++
	rec := &NodeRecord{
		NodeID: l.cfg.NodeID, Incarnation: l.incarnation, Seq: l.seq, Epoch: l.epoch,
		ForgeVersion: l.cfg.ForgeVersion, UVVersion: l.cfg.UVVersion, Capabilities: l.cfg.Capabilities, Capacity: l.cfg.Capacity,
		LogStore: l.cfg.LogStore,
	}
	l.mu.Unlock()
	if l.cfg.ReadyProfiles != nil {
		rec.ReadyDependencyProfiles = l.cfg.ReadyProfiles()
	}
	if l.cfg.Inventory != nil {
		rec.Running, rec.Refused = l.cfg.Inventory()
	}
	rec.WrittenAt = l.cfg.Now().UTC()
	if b, err := json.Marshal(rec); err == nil {
		l.mu.Lock()
		l.recordBytes = len(b)
		l.mu.Unlock()
	}
	return rec
}

// send builds the next record and notes when its write was sent.
func (l *Lease) send() (*NodeRecord, time.Time) {
	rec := l.record()
	sent := l.cfg.Now()
	l.mu.Lock()
	l.lastAttempt = sent
	l.mu.Unlock()
	return rec, sent
}

// errClaimOvertaken is a claim a fence overtook while it was written.
var errClaimOvertaken = errors.New("nodestate: a fence overtook the claim")

// claim writes the record whatever the store holds.
func (l *Lease) claim(ctx context.Context) error {
	rec, sent := l.send()
	writeCtx, cancel := context.WithTimeout(ctx, RenewEvery)
	defer cancel()
	err := l.cfg.Store.Claim(writeCtx, rec, LeaseTTL)
	l.queueKeep(rec)
	if err != nil {
		return err
	}
	l.mu.Lock()
	current := rec.Epoch == l.epoch
	if current {
		l.lastOK, l.fenced, l.needClaim = sent, false, false
	}
	l.mu.Unlock()
	if !current {
		return errClaimOvertaken // a fence ran while it was written: the next claim carries the new epoch
	}
	l.claimedOnce.Do(func() { close(l.claimed) })
	return nil
}

// step runs one fence check and, when a period has passed, starts the next write. It never waits
// for a write.
func (l *Lease) step(ctx context.Context) {
	l.checkFence(ctx)
	l.mu.Lock()
	due := !l.inFlight && elapsed(l.cfg.Now(), l.lastAttempt) >= RenewEvery
	if !due {
		l.mu.Unlock()
		return
	}
	l.inFlight = true
	claim := l.needClaim
	done := make(chan struct{})
	l.renewDone = done
	l.mu.Unlock()
	go func() {
		defer close(done)
		l.write(ctx, claim)
	}()
}

func (l *Lease) write(ctx context.Context, claim bool) {
	defer func() {
		l.mu.Lock()
		l.inFlight = false
		l.mu.Unlock()
	}()
	if claim {
		if err := l.claim(ctx); err != nil {
			slog.Warn("node lease: claim failed", "node_id", l.cfg.NodeID, "error", err)
		}
		return
	}
	l.checkFence(ctx) // before every renewal
	rec, sent := l.send()
	writeCtx, cancel := context.WithTimeout(ctx, RenewEvery)
	defer cancel()
	err := l.cfg.Store.Renew(writeCtx, rec, LeaseTTL)
	switch {
	case err == nil:
		l.mu.Lock()
		l.lastOK = sent
		l.mu.Unlock()
		l.queueKeep(rec)
	case errors.Is(err, ErrLeaseLost):
		if l.cfg.Exempt() {
			slog.Info("node lease: key gone; writing it again", "node_id", l.cfg.NodeID)
			l.queueKeep(rec)
		} else {
			// Fence first: the record lists the launches as running, and its statuses are not
			// written for launches the fence is about to kill.
			slog.Warn("node lease: lost; fencing", "node_id", l.cfg.NodeID)
			telemetry.AddNodeLeaseLoss(l.cfg.NodeID)
			l.fence(ctx)
		}
		l.mu.Lock()
		l.needClaim = true
		l.lastAttempt = time.Time{} // claim on the next step
		l.mu.Unlock()
	default:
		slog.Warn("node lease: renewal failed", "node_id", l.cfg.NodeID, "error", err)
		l.queueKeep(rec)
	}
}

// queueKeep hands a record's inventory to the keeper, replacing one it has not taken yet.
func (l *Lease) queueKeep(rec *NodeRecord) {
	if l.cfg.KeepStatuses == nil {
		return
	}
	item := keptInventory{running: rec.Running, epoch: rec.Epoch}
	for {
		select {
		case l.keep <- item:
			return
		default:
		}
		select {
		case <-l.keep:
		default:
		}
	}
}

// runKeeper writes the statuses of each inventory it is handed, each pass bounded like a renewal.
// An inventory listed before a fence is not kept, and a fence ends the pass in flight.
func (l *Lease) runKeeper(ctx context.Context) {
	for {
		var item keptInventory
		select {
		case <-ctx.Done():
			return
		case item = <-l.keep:
		}
		keepCtx, cancel := context.WithTimeout(ctx, RenewEvery)
		l.mu.Lock()
		current := item.epoch == l.epoch && !l.fenced
		if current {
			l.keepCancel = cancel
		}
		l.mu.Unlock()
		if current {
			l.cfg.KeepStatuses(keepCtx, item.running)
		}
		l.mu.Lock()
		l.keepCancel = nil
		l.mu.Unlock()
		cancel()
	}
}

// checkFence fences once the node has gone FenceTimeout without a successful write.
func (l *Lease) checkFence(ctx context.Context) {
	if l.cfg.Exempt() {
		return
	}
	l.mu.Lock()
	overdue := !l.fenced && elapsed(l.cfg.Now(), l.lastOK) >= FenceTimeout
	l.mu.Unlock()
	if overdue {
		slog.Warn("node lease: not renewed within the fence timeout; fencing", "node_id", l.cfg.NodeID, "timeout", FenceTimeout)
		l.fence(ctx)
		l.mu.Lock()
		l.needClaim = true
		l.mu.Unlock()
	}
}

// fence raises the epoch, once per fence, and kills every launch. The epoch rises before the
// launches are killed, so a spawn checked after this no longer matches the node's epoch.
func (l *Lease) fence(ctx context.Context) {
	l.mu.Lock()
	if l.fenced {
		l.mu.Unlock()
		return
	}
	l.fenced = true
	l.epoch++
	telemetry.AddNodeFence(l.cfg.NodeID)
	if l.keepCancel != nil {
		l.keepCancel()
	}
	l.mu.Unlock()
	if l.cfg.Fence != nil {
		l.cfg.Fence(ctx)
	}
}

// waitRenewal waits for the write in flight, for tests.
func (l *Lease) waitRenewal() {
	l.mu.Lock()
	done := l.renewDone
	l.mu.Unlock()
	if done != nil {
		<-done
	}
}

// elapsed is the larger of the monotonic and wall-clock time since sent: the monotonic clock
// pauses while a machine sleeps.
func elapsed(now, sent time.Time) time.Duration {
	if sent.IsZero() {
		return 1<<63 - 1
	}
	monotonic := now.Sub(sent)
	wall := now.Round(0).Sub(sent.Round(0))
	if wall > monotonic {
		return wall
	}
	return monotonic
}
