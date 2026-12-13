package leader

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeLeaseDB is one leader row with a clock, shared by every replica's elector.
type fakeLeaseDB struct {
	mu        sync.Mutex
	now       func() time.Time
	token     int64
	holder    string
	expiresAt time.Time
	renewErr  error
	always    bool // SQLite: acquisition is unconditional
}

func (f *fakeLeaseDB) AcquireLeader(holder, _ string, ttl time.Duration) (int64, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.always && f.now().Before(f.expiresAt) {
		return 0, false, nil
	}
	f.token++
	f.holder, f.expiresAt = holder, f.now().Add(ttl)
	return f.token, true, nil
}

func (f *fakeLeaseDB) RenewLeader(token int64, ttl time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.renewErr != nil {
		return false, f.renewErr
	}
	if token != f.token {
		return false, nil
	}
	f.expiresAt = f.now().Add(ttl)
	return true, nil
}

func (f *fakeLeaseDB) ReleaseLeader(token int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if token == f.token {
		f.expiresAt = f.now()
	}
	return nil
}

type electorClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *electorClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *electorClock) Add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func newElectorFixture(always bool) (*electorClock, *fakeLeaseDB) {
	clock := &electorClock{now: time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)}
	return clock, &fakeLeaseDB{now: clock.Now, always: always}
}

func newTestElector(db *fakeLeaseDB, clock *electorClock, holder string, sqlite bool) *DBElector {
	return NewDBElector(DBElectorConfig{DB: db, Holder: holder, SQLite: sqlite, Now: clock.Now})
}

// run steps every elector once per second of fake time.
func run(clock *electorClock, d time.Duration, electors ...*DBElector) {
	for end := clock.Now().Add(d); clock.Now().Before(end); {
		clock.Add(time.Second)
		for _, e := range electors {
			e.step()
		}
	}
}

func TestDBElector_OneReplicaLeadsAndTheTokenRisesAtEachTerm(t *testing.T) {
	clock, db := newElectorFixture(false)
	a := newTestElector(db, clock, "a", false)
	b := newTestElector(db, clock, "b", false)
	var terms []int64
	a.OnNewTerm(func(token int64) { terms = append(terms, token) })

	run(clock, 3*time.Second, a, b)
	assert.True(t, a.IsLeader())
	assert.False(t, b.IsLeader(), "only one replica leads")
	assert.Equal(t, []int64{1}, terms)
	assert.Equal(t, int64(1), a.Token())

	run(clock, time.Minute, a, b)
	assert.True(t, a.IsLeader(), "renewals keep the lease")
	assert.False(t, b.IsLeader())
}

// A leader that can't renew stops deciding before any other replica can acquire.
func TestDBElector_StopsDecidingBeforeTheLeaseCanBeTaken(t *testing.T) {
	clock, db := newElectorFixture(false)
	a := newTestElector(db, clock, "a", false)
	b := newTestElector(db, clock, "b", false)
	run(clock, 2*time.Second, a)
	require.True(t, a.IsLeader())

	db.mu.Lock()
	db.renewErr = errors.New("database unreachable")
	db.mu.Unlock()
	for i := 0; i < 30; i++ {
		clock.Add(time.Second)
		a.step()
		b.step()
		if a.IsLeader() && b.IsLeader() {
			t.Fatalf("two leaders at %v", clock.Now())
		}
		db.mu.Lock()
		if db.holder == "b" {
			db.renewErr = nil
		}
		db.mu.Unlock()
	}
	assert.False(t, a.IsLeader())
	assert.True(t, b.IsLeader(), "a follower acquires once the lease expired")
	assert.Greater(t, b.Token(), int64(1))
}

// A leader that stopped deciding resumes once a renewal succeeds: the token is unchanged.
func TestDBElector_ResumesWhenARenewalSucceedsAgain(t *testing.T) {
	clock, db := newElectorFixture(false)
	a := newTestElector(db, clock, "a", false)
	var terms int
	a.OnNewTerm(func(int64) { terms++ })
	run(clock, 2*time.Second, a)
	db.mu.Lock()
	db.renewErr = errors.New("blip")
	db.mu.Unlock()
	run(clock, 6*time.Second, a)
	assert.False(t, a.IsLeader(), "a failed renewal stops decisions")
	db.mu.Lock()
	db.renewErr = nil
	db.mu.Unlock()
	run(clock, 6*time.Second, a)
	assert.True(t, a.IsLeader())
	assert.Equal(t, 1, terms, "resuming is not a new term")
}

// On SQLite one process owns the database: acquisition is unconditional, a failed renewal is
// retried and never steps down, and a laptop's sleep changes nothing.
func TestDBElector_SQLiteNeverStepsDown(t *testing.T) {
	clock, db := newElectorFixture(true)
	a := newTestElector(db, clock, "a", true)
	run(clock, 2*time.Second, a)
	require.True(t, a.IsLeader())
	db.mu.Lock()
	db.renewErr = errors.New("database is locked")
	db.mu.Unlock()
	run(clock, time.Minute, a)
	assert.True(t, a.IsLeader())
	clock.Add(8 * time.Hour) // a sleep
	a.step()
	assert.True(t, a.IsLeader())
}

func TestDBElector_ReleaseOnShutdownLetsAFollowerTakeOver(t *testing.T) {
	clock, db := newElectorFixture(false)
	a := newTestElector(db, clock, "a", false)
	b := newTestElector(db, clock, "b", false)
	run(clock, 2*time.Second, a, b)
	require.NoError(t, a.Resign(context.Background()))
	assert.False(t, a.IsLeader())
	run(clock, 2*time.Second, b)
	assert.True(t, b.IsLeader())
}
