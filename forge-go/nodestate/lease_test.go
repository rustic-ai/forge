package nodestate

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/supervisor"
)

// fakeStore records writes; renewals can be made to fail, lose the lease, or hang.
type fakeStore struct {
	mu       sync.Mutex
	claims   []NodeRecord
	renewals []NodeRecord
	renewErr error
	hang     chan struct{} // while set, Renew blocks until it is closed
}

func (f *fakeStore) Claim(_ context.Context, rec *NodeRecord, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claims = append(f.claims, *rec)
	return nil
}

func (f *fakeStore) Renew(ctx context.Context, rec *NodeRecord, _ time.Duration) error {
	f.mu.Lock()
	hang, err := f.hang, f.renewErr
	f.mu.Unlock()
	if hang != nil {
		select {
		case <-hang:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renewals = append(f.renewals, *rec)
	return nil
}

func (f *fakeStore) Get(context.Context, string) (*NodeRecord, error) { return nil, nil }
func (f *fakeStore) List(context.Context) ([]NodeRecord, error)       { return nil, nil }

func (f *fakeStore) counts() (claims, renewals int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.claims), len(f.renewals)
}

type leaseFixture struct {
	t      *testing.T
	store  *fakeStore
	lease  *Lease
	mu     sync.Mutex // guards now, fences and exempt, read from the lease's goroutines
	now    time.Time
	fences int
	exempt bool
	kept   [][]RunningLaunch // the inventories passed to KeepStatuses
}

func (f *leaseFixture) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *leaseFixture) tick(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(d)
	f.mu.Unlock()
}

func (f *leaseFixture) fenceCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fences
}

func (f *leaseFixture) setExempt(v bool) {
	f.mu.Lock()
	f.exempt = v
	f.mu.Unlock()
}

func (s *fakeStore) setRenewErr(err error) {
	s.mu.Lock()
	s.renewErr = err
	s.mu.Unlock()
}

func newLeaseFixture(t *testing.T) *leaseFixture {
	f := &leaseFixture{t: t, store: &fakeStore{}, now: time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)}
	f.lease = NewLease(LeaseConfig{
		Store: f.store, NodeID: "n1", ForgeVersion: "v",
		Inventory: func() ([]RunningLaunch, []RefusedLaunch) {
			return []RunningLaunch{{GuildID: "g", AgentID: "a", LaunchID: "L", Generation: 1, State: StateRunning}}, nil
		},
		Fence: func(context.Context) {
			f.mu.Lock()
			f.fences++
			f.mu.Unlock()
		},
		Exempt: func() bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.exempt
		},
		KeepStatuses: func(_ context.Context, running []RunningLaunch) {
			f.mu.Lock()
			f.kept = append(f.kept, running)
			f.mu.Unlock()
		},
		Now: f.clock,
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go f.lease.runKeeper(ctx)
	require.NoError(t, f.lease.claim(context.Background()))
	f.waitKeeperTook()
	return f
}

// advance moves the clock in fence-check steps, letting each step's renewal finish and the keeper
// take the inventory it queued. The keeper holds one waiting inventory and a newer one replaces it,
// so without the wait a busy machine can drop an inventory a test expects kept.
func (f *leaseFixture) advance(d time.Duration) {
	for end := f.clock().Add(d); f.clock().Before(end); {
		f.tick(FenceCheckEvery)
		f.lease.step(context.Background())
		f.lease.waitRenewal()
		f.waitKeeperTook()
	}
}

// waitKeeperTook waits until the keeper has taken the inventory waiting for it, if any.
func (f *leaseFixture) waitKeeperTook() {
	require.Eventually(f.t, func() bool { return len(f.lease.keep) == 0 }, 10*time.Second, time.Millisecond,
		"the keeper takes each queued inventory")
}

func TestLease_ClaimsThenRenewsEveryPeriodWithRisingSeq(t *testing.T) {
	f := newLeaseFixture(t)
	f.advance(16 * time.Second)

	claims, renewals := f.store.counts()
	assert.Equal(t, 1, claims)
	assert.Equal(t, 3, renewals, "one renewal every 5s")
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	assert.Equal(t, int64(1), f.store.claims[0].Seq)
	for i, r := range f.store.renewals {
		assert.Equal(t, f.store.claims[0].Incarnation, r.Incarnation)
		assert.Equal(t, int64(i+2), r.Seq)
		require.Len(t, r.Running, 1, "each record carries the inventory built for it")
	}
	assert.Zero(t, f.fenceCount())
}

func TestLease_FencesAfterTheFenceTimeoutWithoutARenewal(t *testing.T) {
	f := newLeaseFixture(t)
	f.store.setRenewErr(errors.New("store unreachable"))
	f.advance(FenceTimeout - FenceCheckEvery)
	assert.Zero(t, f.fenceCount(), "not before the fence timeout")
	f.advance(2 * FenceCheckEvery)
	assert.Equal(t, 1, f.fenceCount())

	f.advance(20 * time.Second)
	assert.Equal(t, 1, f.fenceCount(), "fenced once")
	claims, _ := f.store.counts()
	assert.Greater(t, claims, 1, "after fencing it writes a new lease")
}

func TestLease_ALostLeaseFencesAtOnce(t *testing.T) {
	f := newLeaseFixture(t)
	f.store.setRenewErr(ErrLeaseLost)
	f.advance(RenewEvery)
	assert.Equal(t, 1, f.fenceCount())
	f.store.setRenewErr(nil)
	f.advance(2 * RenewEvery) // the claim on the next step, a renewal a period later
	claims, renewals := f.store.counts()
	assert.Equal(t, 2, claims, "the node claims the key again")
	assert.Positive(t, renewals)
}

func TestLease_AHungRenewalDoesNotHoldTheFenceCheck(t *testing.T) {
	f := newLeaseFixture(t)
	f.store.hang = make(chan struct{})
	defer close(f.store.hang)
	for i := 0; i < int((FenceTimeout+2*time.Second)/FenceCheckEvery); i++ {
		f.tick(FenceCheckEvery)
		f.lease.step(context.Background()) // never waits for the hung renewal
	}
	assert.Equal(t, 1, f.fenceCount())
}

func TestLease_TheExemptNodeNeverFences(t *testing.T) {
	f := newLeaseFixture(t)
	f.setExempt(true)
	f.store.setRenewErr(errors.New("store unreachable"))
	f.advance(2 * FenceTimeout)
	assert.Zero(t, f.fenceCount())

	f.store.setRenewErr(ErrLeaseLost)
	f.advance(2 * RenewEvery)
	assert.Zero(t, f.fenceCount(), "a lost key is simply written again")
	claims, _ := f.store.counts()
	assert.Greater(t, claims, 1)
}

// A sleep pauses the monotonic clock; the fence measures the larger of the two deltas.
func TestLease_ElapsedIsTheLargerOfMonotonicAndWallDeltas(t *testing.T) {
	sent := time.Now()
	later := sent.Add(time.Second)                  // monotonic: 1s
	wallAfterSleep := later.Round(0).Add(time.Hour) // wall clock jumped an hour, without a monotonic reading
	assert.Equal(t, time.Second, elapsed(later, sent))
	assert.GreaterOrEqual(t, elapsed(wallAfterSleep, sent), time.Hour)
}

// The node keeps its statuses on every write of its record, from the inventory that record lists,
// whether or not the renewal succeeds: the statuses' store is not the lease's verdict.
func TestLease_KeepsTheStatusesOfEachRecordsInventory(t *testing.T) {
	f := newLeaseFixture(t)
	f.store.setRenewErr(errors.New("store unreachable"))
	f.advance(11 * time.Second)

	require.Eventually(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.kept) >= 2
	}, 2*time.Second, 10*time.Millisecond, "the claim's inventory and the renewal attempts' are kept")
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, running := range f.kept {
		require.Len(t, running, 1)
		assert.Equal(t, "L", running[0].LaunchID)
	}
}

// A fenced node's statuses lapse before its lease, so they are gone before the leader re-places its
// launches; and a status outlives a few missed renewals.
func TestStatusTTLIsBelowTheNodeLease(t *testing.T) {
	assert.Less(t, supervisor.StatusTTL, LeaseTTL)
	assert.GreaterOrEqual(t, supervisor.StatusTTL, 3*RenewEvery)
}

// The epoch rises once when the node fences, and every claim after carries it; a renewal carries
// the epoch of the claim before it (agent-state-authority.md, "A spawn sent before a fence or
// restart never starts").
func TestLease_TheEpochRisesOnceAtEachFence(t *testing.T) {
	f := newLeaseFixture(t)
	assert.Zero(t, f.store.claims[0].Epoch, "a new incarnation starts at zero")
	f.store.setRenewErr(errors.New("store unreachable"))
	f.advance(FenceTimeout + 10*time.Second)
	require.Equal(t, 1, f.fenceCount())

	f.store.mu.Lock()
	for _, c := range f.store.claims[1:] {
		assert.Equal(t, int64(1), c.Epoch, "every claim after the fence carries the same epoch")
	}
	f.store.mu.Unlock()

	f.store.setRenewErr(nil)
	f.advance(3 * RenewEvery)
	f.store.mu.Lock()
	require.NotEmpty(t, f.store.renewals)
	assert.Equal(t, int64(1), f.store.renewals[len(f.store.renewals)-1].Epoch)
	f.store.mu.Unlock()
	epoch, held := f.lease.Holding()
	assert.Equal(t, int64(1), epoch)
	assert.True(t, held)

	f.store.setRenewErr(ErrLeaseLost)
	f.advance(RenewEvery)
	epoch, _ = f.lease.Holding()
	assert.Equal(t, int64(2), epoch, "a lost lease fences, and the epoch rises")
}

func TestLease_TheExemptNodesEpochNeverMoves(t *testing.T) {
	f := newLeaseFixture(t)
	f.setExempt(true)
	f.store.setRenewErr(ErrLeaseLost)
	f.advance(3 * RenewEvery)
	epoch, held := f.lease.Holding()
	assert.Zero(t, epoch)
	assert.True(t, held, "the exempt node never fences")
}

// The node holds its lease while its last successful write was sent within the fence timeout and
// it has not fenced since, whether or not a fence check has run yet: a node resuming from a pause
// doesn't hold it.
func TestLease_HoldingFollowsTheLastSuccessfulWrite(t *testing.T) {
	store := &fakeStore{}
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	lease := NewLease(LeaseConfig{Store: store, NodeID: "n1", Now: func() time.Time { mu.Lock(); defer mu.Unlock(); return now }})
	_, held := lease.Holding()
	assert.False(t, held, "not before the first claim")
	require.NoError(t, lease.claim(context.Background()))
	_, held = lease.Holding()
	assert.True(t, held)

	mu.Lock()
	now = now.Add(FenceTimeout)
	mu.Unlock()
	_, held = lease.Holding()
	assert.False(t, held, "paused past the fence timeout, before any fence check ran")
}

// The node's listener starts only after the lease's first claim.
func TestLease_ClaimedClosesAfterTheFirstClaim(t *testing.T) {
	store := &fakeStore{}
	lease := NewLease(LeaseConfig{Store: store, NodeID: "n1"})
	select {
	case <-lease.Claimed():
		t.Fatal("closed before any claim")
	default:
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go lease.Run(ctx)
	select {
	case <-lease.Claimed():
	case <-time.After(2 * time.Second):
		t.Fatal("not closed after the first claim")
	}
}

// A lost lease fences at once, before the node writes any status: the record built before the
// fence lists the launches as running, and its statuses are not kept.
func TestLease_ALostLeaseFencesBeforeKeepingStatuses(t *testing.T) {
	f := newLeaseFixture(t)
	require.Eventually(t, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.kept) == 1 }, time.Second, 5*time.Millisecond)
	f.store.setRenewErr(ErrLeaseLost)
	f.tick(RenewEvery)
	f.lease.step(context.Background())
	f.lease.waitRenewal()
	assert.Equal(t, 1, f.fenceCount())
	time.Sleep(50 * time.Millisecond)
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.Len(t, f.kept, 1, "the lost renewal's inventory is not kept")
}

// The record is built outside the lease's lock, so the inventory may ask the lease whether it
// holds (as the handler's admission does) without a deadlock.
func TestLease_TheRecordIsBuiltOutsideTheLeaseLock(t *testing.T) {
	store := &fakeStore{}
	var lease *Lease
	lease = NewLease(LeaseConfig{Store: store, NodeID: "n1", Inventory: func() ([]RunningLaunch, []RefusedLaunch) {
		lease.Holding()
		return nil, nil
	}})
	done := make(chan error, 1)
	go func() { done <- lease.claim(context.Background()) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("building the record holds the lease's lock")
	}
}

// Keeping statuses never holds the renewal: a status store that hangs doesn't delay the lease.
func TestLease_AHungKeeperDoesNotHoldRenewals(t *testing.T) {
	f := newLeaseFixture(t)
	hang := make(chan struct{})
	defer close(hang)
	f.lease.cfg.KeepStatuses = func(ctx context.Context, _ []RunningLaunch) {
		select {
		case <-hang:
		case <-ctx.Done():
		}
	}
	f.advance(16 * time.Second)
	_, renewals := f.store.counts()
	assert.Equal(t, 3, renewals)
	assert.Zero(t, f.fenceCount())
}

// An inventory is capped at the NATS default payload: a node whose record reached the cap takes no
// new launches.
func TestLease_ANodeAtTheInventoryCapTakesNoNewLaunches(t *testing.T) {
	store := &fakeStore{}
	big := false
	lease := NewLease(LeaseConfig{Store: store, NodeID: "n1", Inventory: func() ([]RunningLaunch, []RefusedLaunch) {
		if !big {
			return nil, nil
		}
		out := make([]RunningLaunch, 0, 8000)
		for i := 0; len(out) < 8000; i++ {
			out = append(out, RunningLaunch{GuildID: "guild-with-a-long-identifier", AgentID: "agent-with-a-long-identifier", LaunchID: "01JZ0000000000000000000000", Generation: int64(i), State: StateRunning})
		}
		return out, nil
	}})
	require.NoError(t, lease.claim(context.Background()))
	assert.False(t, lease.AtCap())
	big = true
	require.NoError(t, lease.claim(context.Background()))
	assert.True(t, lease.AtCap())
}
