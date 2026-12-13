package leader

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/telemetry"
)

const (
	// DBLeaseTTL is the leader lease's TTL, judged on the database's clock.
	DBLeaseTTL = 15 * time.Second
	// DBRenewEvery is how often the leader renews.
	DBRenewEvery = 5 * time.Second
	// DBAcquireEvery is how often a replica that doesn't lead tries to acquire.
	DBAcquireEvery = time.Second
)

// LeaseDB is the leader row (guild/store.LeaderStore).
type LeaseDB interface {
	AcquireLeader(holder, apiAddress string, ttl time.Duration) (int64, bool, error)
	RenewLeader(token int64, ttl time.Duration) (bool, error)
	ReleaseLeader(token int64) error
}

// DBElectorConfig configures a DBElector.
type DBElectorConfig struct {
	DB         LeaseDB
	Holder     string // this replica's name
	APIAddress string // where other replicas forward what only the leader decides
	// SQLite: one process owns the database, so acquisition is unconditional and a failed renewal
	// is retried without stepping down.
	SQLite bool
	Now    func() time.Time
}

// DBElector holds the one leader lease in the database (agent-state-authority.md, "Several
// servers, leader-only"). The token it acquired fences every write the leader makes; the timer
// below only keeps replicas apart in time.
type DBElector struct {
	cfg DBElectorConfig

	mu            sync.Mutex
	token         int64
	deciding      bool
	lastOK        time.Time // when the last successful acquisition or renewal was sent
	lastRenewSent time.Time
	onNewTerm     []func(token int64)
	wasLeader     bool // whether the replica decided at the last step, for the leader-change counters
}

func NewDBElector(cfg DBElectorConfig) *DBElector {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &DBElector{cfg: cfg}
}

// OnNewTerm registers fn to run at every new term, a server's first included: the leader reloads
// placements and waits for nodes' records before it judges them.
func (e *DBElector) OnNewTerm(fn func(token int64)) {
	e.mu.Lock()
	e.onNewTerm = append(e.onNewTerm, fn)
	e.mu.Unlock()
}

// Token is the lease token while this replica holds the lease, else 0.
func (e *DBElector) Token() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.token
}

// IsLeader reports whether this replica may decide now. A leader stops deciding when a renewal
// fails, or once the TTL minus one renewal period has passed since it sent its last successful
// renewal, by the larger of its monotonic and wall-clock deltas: before any other replica can
// acquire.
func (e *DBElector) IsLeader() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.decidingLocked()
}

func (e *DBElector) decidingLocked() bool {
	if e.token == 0 || !e.deciding {
		return false
	}
	return e.cfg.SQLite || elapsed(e.cfg.Now(), e.lastOK) < DBLeaseTTL-DBRenewEvery
}

// Acquire runs the lease until ctx ends: followers try to acquire every second, the leader renews.
func (e *DBElector) Acquire(ctx context.Context) error {
	ticker := time.NewTicker(DBAcquireEvery)
	defer ticker.Stop()
	e.step()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			e.step()
		}
	}
}

func (e *DBElector) step() {
	e.mu.Lock()
	token := e.token
	renewDue := token != 0 && elapsed(e.cfg.Now(), e.lastRenewSent) >= DBRenewEvery
	e.mu.Unlock()

	switch {
	case token == 0:
		sent := e.cfg.Now()
		acquired, ok, err := e.cfg.DB.AcquireLeader(e.cfg.Holder, e.cfg.APIAddress, DBLeaseTTL)
		if err != nil {
			slog.Warn("leader lease: acquisition failed", "holder", e.cfg.Holder, "error", err)
		}
		if ok {
			e.mu.Lock()
			e.token, e.deciding, e.lastOK, e.lastRenewSent = acquired, true, sent, sent
			e.wasLeader = e.decidingLocked()
			callbacks := append([]func(int64){}, e.onNewTerm...)
			e.mu.Unlock()
			telemetry.AddLeaderChange(telemetry.LeaderTakeover)
			slog.Info("leader lease: acquired", "holder", e.cfg.Holder, "token", acquired)
			for _, fn := range callbacks {
				fn(acquired)
			}
		}
	case renewDue:
		sent := e.cfg.Now()
		renewed, err := e.cfg.DB.RenewLeader(token, DBLeaseTTL)
		e.mu.Lock()
		e.lastRenewSent = sent
		switch {
		case err != nil:
			if !e.cfg.SQLite {
				e.deciding = false
			}
			slog.Warn("leader lease: renewal failed", "holder", e.cfg.Holder, "error", err)
		case !renewed:
			// Another replica acquired: drop the term and return to acquisition.
			slog.Warn("leader lease: lost", "holder", e.cfg.Holder, "token", token)
			e.token, e.deciding = 0, false
		default:
			e.lastOK, e.deciding = sent, true
		}
		e.mu.Unlock()
	}
	e.countChange()
}

// countChange counts a step-down (the replica stopped deciding) or a resumption (it decides again
// under the same token, after a renewal that had failed).
func (e *DBElector) countChange() {
	e.mu.Lock()
	now := e.decidingLocked()
	was := e.wasLeader
	e.wasLeader = now
	e.mu.Unlock()
	switch {
	case was && !now:
		telemetry.AddLeaderChange(telemetry.LeaderStepDown)
	case !was && now:
		telemetry.AddLeaderChange(telemetry.LeaderResumption)
	}
}

// Resign releases the lease on clean shutdown, guarded by the token, so a deposed leader shutting
// down can't release its successor's lease.
func (e *DBElector) Resign(_ context.Context) error {
	e.mu.Lock()
	token := e.token
	e.token, e.deciding = 0, false
	e.mu.Unlock()
	e.countChange()
	if token == 0 {
		return nil
	}
	return e.cfg.DB.ReleaseLeader(token)
}

// elapsed is the larger of the monotonic and wall-clock time since sent.
func elapsed(now, sent time.Time) time.Duration {
	if sent.IsZero() {
		return 1<<63 - 1
	}
	monotonic := now.Sub(sent)
	if wall := now.Round(0).Sub(sent.Round(0)); wall > monotonic {
		return wall
	}
	return monotonic
}
