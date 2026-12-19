package agent

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/control"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/scheduler"
	"github.com/rustic-ai/forge/forge-go/scheduler/leader"
)

// leaderTerm tracks whether the current term's start has finished: a new leader consumes intake
// only after it has loaded the placements table (agent-state-authority.md, "Failover").
type leaderTerm struct {
	mu       sync.Mutex
	readyFor int64 // the token whose term has started
	started  bool  // a term has started in this process
	cancel   context.CancelFunc
}

func newLeaderTerm() *leaderTerm { return &leaderTerm{} }

func (t *leaderTerm) ready(token int64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return token != 0 && t.readyFor == token
}

// hadTerm reports whether this process has already started a term.
func (t *leaderTerm) hadTerm() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.started
}

// begin starts the term of token in the background, ending the start of any earlier term first.
func (t *leaderTerm) begin(ctx context.Context, token int64, current func() int64, fn func(context.Context) error) {
	termCtx, cancel := context.WithCancel(ctx)
	t.mu.Lock()
	if t.cancel != nil {
		t.cancel()
	}
	t.cancel = cancel
	t.mu.Unlock()
	go t.start(termCtx, token, current, fn)
}

// start runs fn until it succeeds, then marks the term ready. It gives up once ctx ends or the
// lease no longer holds token: a start that outlived its term must neither recover another
// replica's requests nor mark a stale token ready.
func (t *leaderTerm) start(ctx context.Context, token int64, current func() int64, fn func(context.Context) error) {
	for {
		if ctx.Err() != nil || current() != token {
			slog.Info("leader term: the term ended before it started", "token", token)
			return
		}
		err := fn(ctx)
		if err == nil {
			t.mu.Lock()
			if current() == token {
				t.readyFor, t.started = token, true
			}
			t.mu.Unlock()
			return
		}
		slog.Warn("leader term: start failed, retrying", "token", token, "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// errTermEnded stops a term's start once the lease no longer holds its token.
var errTermEnded = errors.New("the leader term ended")

// startLeaderTerm loads the placements table into the reconciler and returns every request an
// earlier leader kept to the queue. On desktop's first term the placements of an earlier run end
// with it: the built-in node took its agents down with the server, and a chat relaunches when it
// is opened.
func startLeaderTerm(ctx context.Context, db store.Store, intake control.IntakeTransport, reconciler *scheduler.Reconciler, token int64, current func() int64, endEarlierRun bool) error {
	if endEarlierRun {
		if err := db.DeleteAllPlacements(token); err != nil {
			return err
		}
	}
	rows, err := db.ListPlacements()
	if err != nil {
		return err
	}
	reconciler.StartTerm(rows, time.Now())
	if current() != token {
		return errTermEnded
	}
	if err := intake.Recover(ctx, control.ControlQueueRequestKey); err != nil {
		return err
	}
	slog.Info("leader term started", "token", token, "placements", len(rows))
	return nil
}

// fencedGenerations raises generation counters under the leader token.
type fencedGenerations struct {
	db    store.Store
	token func() int64
}

// RaiseAgentGeneration raises the agent's counter to an adopted launch's generation, under the
// leader's token.
func (g fencedGenerations) RaiseAgentGeneration(guildID, agentID string, generation int64) error {
	return g.db.RaiseAgentGenerationFenced(g.token(), guildID, agentID, generation)
}

// termElector reports leadership only once the term has started, so the reconciler never judges
// an empty cache.
type termElector struct {
	*leader.DBElector
	term *leaderTerm
}

func (e termElector) IsLeader() bool { return e.DBElector.IsLeader() && e.term.ready(e.Token()) }

// serverLeadership is the API's view of the leader lease.
type serverLeadership struct {
	elector termElector
	db      store.Store
}

func (l serverLeadership) IsLeader() bool { return l.elector.IsLeader() }

// Token is the leader lease's current token, which fences the leader's writes.
func (l serverLeadership) Token() int64 { return l.elector.Token() }

func (l serverLeadership) LeaderAddress() (string, bool, error) {
	row, err := l.db.GetLeader()
	if err != nil {
		return "", false, err
	}
	return row.APIAddress, row.Token > 0 && !row.Expired, nil
}

// fencedGuildStore is the guild store the reconciler writes through: guild launch-error writes run
// under the leader's token, so a deposed leader's write is refused.
type fencedGuildStore struct {
	store.Store
	token func() int64
}

func (g fencedGuildStore) SetGuildLaunchError(guildID, managerID, launchID string, lastError store.NullableJSON) (bool, error) {
	return g.Store.SetGuildLaunchError(g.token(), guildID, managerID, launchID, lastError)
}

func (g fencedGuildStore) ClearGuildLaunchError(guildID, managerID, launchID string) (bool, error) {
	return g.Store.ClearGuildLaunchError(g.token(), guildID, managerID, launchID)
}

func (g fencedGuildStore) MarkGuildStopped(guildID string) (bool, error) {
	return g.Store.MarkGuildStopped(g.token(), guildID)
}

var _ scheduler.StoppingGuilds = fencedGuildStore{}
