package scheduler

// A deterministic simulation of Forge's launch path, checking the rules of
// docs/rfc/agent-state-authority.md ("A simulation test comes first") after every event:
//
//   - never two running copies of one agent;
//   - a stopped guild's agents end and stay ended;
//   - a launch that is running is not left failed by Forge;
//   - once events stop, an open guild's manager and members run exactly once (or the member
//     has finally failed), and Forge's placements and the manager's records agree with the nodes.
//
// The scheduler's own code is real: PlacementMap (a cache of the placements table, written under
// the leader token), NodeRegistry, Scheduler, AdmitSpawn and the Reconciler, fed the node records
// through WithNodeRecords, one set per server replica. Time is virtual (testing/synctest), so a
// run of many minutes takes milliseconds. Everything else is a model, kept as close to the code
// as a test can, and each model names the code it follows:
//
//   - the database (guild/store/leader.go, placement.go): one leader row whose token rises on
//     every acquisition, a placements table whose writes are fenced by the token (one live row per
//     agent, tombstones beside it), and the agents' generation counters;
//   - server replicas (scheduler/leader/db_elector.go, agent/leader_term.go): the leader lease
//     has a 15 s TTL, is renewed every 5 s, and its holder stops deciding 10 s after its last
//     successful renewal or at a failed one; a replica that doesn't hold it tries every second. A
//     new term loads the placements table, returns requests a dead leader kept (Redis), and calls
//     Reconciler.TermStarted; only then does the replica decide and take intake. Every replica
//     polls the node records every 5 s; the leader reconciles every 15 s and runs due retries
//     every second;
//   - intake (control/intake.go, agent/server.go OnSpawn and OnStop): leader-only, one agent's
//     requests in queue order, acknowledged only after the handler returns nil and redelivered in
//     its place on an error. A spawn is answered after its placement write; a stop goes through
//     Reconciler.ApplyStop. A request a replica took and never answered goes back to the queue's
//     head: on Redis at the next term's recovery, on NATS when the 30 s ack wait passes;
//   - the status store: entries expire on the store's own clock;
//   - each node (nodestate/lease.go, control/handler.go, control/inventory.go): it claims its
//     record at start with a new incarnation, epoch 0 and nothing running (the orphan sweep),
//     renews it every 5 s with a 50 s TTL, and fences after 30 s without a successful renewal: its
//     epoch rises once, everything it runs is killed and stays listed as fenced until its stop.
//     It refuses a command whose leader token is lower than one it has seen, and takes a spawn
//     only when its handler runs while the node holds its lease and the spawn's stamp names its
//     incarnation and epoch; otherwise the spawn is dropped (stale_epoch). A paused node resumes
//     by taking the spawns waiting in its command list before its own fence check runs. Its inventory is the
//     preparing set, the supervisor's launches and its refusals. A spawn is deduped by (launch
//     id, generation) against the supervisor, then needs the guarded first status write; a spawn
//     of another launch at the held generation is refused and listed; stops are launch-scoped
//     (stopCovers). The supervisor keeps a running launch's status, rewritten every 10 s;
//   - the guild manager (rustic-ai core's launch_mixin.py and launch_tracker.py, forge-python's
//     execution engine): it launches members that are not running, waits 60 s for a spawn reply
//     and on none records dispatch_timeout with the launch kept, gives each launch a 15 min
//     deadline, accepts heartbeats of its recorded launch only, applies Forge's launch events
//     (a terminal failure; recovered withdraws a failure from silence; adopted takes the launch),
//     and handles Retry, which withdraws a silence failure when the failed launch runs. A spawn's
//     reply naming another live launch is adopted at once, the deadline kept. Its stops name the
//     launch;
//   - Forge's API (api/guild.go, api/guild_actions.go), forwarded to the leader (none: 503):
//     relaunch enqueues a manager unless the leader's placements and inventories say it runs or
//     starts; Retry hands the request to a live manager, or relaunches the manager. The guild's
//     row takes the manager's final failure from the reconciler for the launch its placement
//     holds, loses it when the launch recovers or is adopted, and when intake accepts a new
//     manager launch, in that write;
//   - Studio (rustic-ui app.tsx): opening a chat that isn't stopped or in error asks for a
//     relaunch, and nothing more; a user who sees the chat in error clicks Retry 10 s later; the
//     user may also retry, reopen or stop.
//
// Every seed runs on four deployments: one server and three servers, on Redis and on NATS.
// FORGE_SIM_SEEDS sets the number of seeds (default 300, 30 with -short), FORGE_SIM_SEED runs one
// seed, FORGE_SIM_BACKEND picks one deployment, and FORGE_SIM_TRACE=1 logs every run's trace.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/nodestate"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

const (
	simGuild          = "g1"
	simManager        = "g1#manager_agent"
	simMembers        = 3
	simNodes          = 2
	simFaultWindow    = 300 * time.Second // faults happen in this window
	simQuietTail      = 900 * time.Second // then everything heals and runs this long
	simStopGrace      = 60 * time.Second  // a stopped agent may take this long to end
	simFailedGrace    = 30 * time.Second  // a running launch failed from silence recovers within this
	simStatusTTL      = supervisor.StatusTTL
	simSpawnReply     = 60 * time.Second // forge-python execution_engine.py SPAWN_REPLY_TIMEOUT_SECONDS
	simResendFirst    = 2 * time.Second  // execution_engine.py _RESEND_FIRST_DELAY_SECONDS
	simResendMax      = 15 * time.Second // execution_engine.py _RESEND_MAX_DELAY_SECONDS
	simLaunchDeadline = 15 * time.Minute // core launch_tracker.py DEFAULT_LAUNCH_DEADLINE
	simNATSAckWait    = 30 * time.Second // the JetStream consumer's default ack wait
	simDBLeaseTTL     = 15 * time.Second // scheduler/leader/db_elector.go DBLeaseTTL
	simDBRenewEvery   = 5 * time.Second  // DBRenewEvery
	simRequestsQueue  = "forge:control:requests"
	simOrg            = "org1"
)

type simBackend struct {
	name     string
	nats     bool // intake redelivers a dead taker's requests after the ack wait, not at the next term
	replicas int
}

var simBackends = []simBackend{
	{name: "redis, one server", nats: false, replicas: 1},
	{name: "nats, one server", nats: true, replicas: 1},
	{name: "redis, three servers", nats: false, replicas: 3},
	{name: "nats, three servers", nats: true, replicas: 3},
}

// ---- events ----

type simEventKind string

const (
	evStopGuild      simEventKind = "stop-guild"      // the user stops the chat
	evRetry          simEventKind = "retry"           // the user retries a member: POST /guilds/{id}/retry
	evRetryGuild     simEventKind = "retry-guild"     // the user retries the whole chat
	evOpenChat       simEventKind = "open-chat"       // the user opens or reloads the chat
	evPartitionStore simEventKind = "partition-store" // node can reach neither the store nor the queues
	evCrashNode      simEventKind = "crash-node"      // node dies with its agents, restarts later
	evCrashReplica   simEventKind = "crash-replica"   // a server replica dies, restarts empty
	evPauseReplica   simEventKind = "pause-replica"   // a server replica freezes, then resumes with its memory
	evDBBlip         simEventKind = "db-blip"         // a replica cannot reach the database for a while
	evStoreOutage    simEventKind = "store-outage"    // Redis or NATS is down for every host
	evPauseNode      simEventKind = "pause-node"      // a node process freezes past the lease TTL, then resumes
)

type simEvent struct {
	At      time.Duration
	Kind    simEventKind
	Member  int
	Host    int
	For     time.Duration
	Orphans bool // a node crash leaves its agents running, for the restart's orphan sweep
}

func (e simEvent) String() string {
	at := fmt.Sprintf("t=%3ds ", int(e.At.Seconds()))
	switch e.Kind {
	case evStopGuild, evRetryGuild, evOpenChat:
		return at + string(e.Kind)
	case evStoreOutage:
		return at + fmt.Sprintf("%s for %ds", e.Kind, int(e.For.Seconds()))
	case evRetry:
		return at + fmt.Sprintf("retry a%d", e.Member)
	case evCrashReplica, evPauseReplica, evDBBlip:
		return at + fmt.Sprintf("%s r%d for %ds", e.Kind, e.Host, int(e.For.Seconds()))
	case evCrashNode:
		if e.Orphans {
			return at + fmt.Sprintf("%s n%d for %ds, its agents left running", e.Kind, e.Host, int(e.For.Seconds()))
		}
		return at + fmt.Sprintf("%s n%d for %ds", e.Kind, e.Host, int(e.For.Seconds()))
	default:
		return at + fmt.Sprintf("%s n%d for %ds", e.Kind, e.Host, int(e.For.Seconds()))
	}
}

func generateEvents(seed int64) []simEvent {
	rng := rand.New(rand.NewSource(seed))
	var evs []simEvent
	n := 2 + rng.Intn(7)
	for i := 0; i < n; i++ {
		at := time.Duration(20+rng.Intn(int(simFaultWindow.Seconds())-20)) * time.Second
		d := time.Duration(5+rng.Intn(90)) * time.Second
		switch rng.Intn(16) {
		case 0:
			evs = append(evs, simEvent{At: at, Kind: evStopGuild})
		case 1, 2:
			evs = append(evs, simEvent{At: at, Kind: evRetry, Member: rng.Intn(simMembers)})
		case 3, 4:
			evs = append(evs, simEvent{At: at, Kind: evPartitionStore, Host: rng.Intn(simNodes), For: d})
		case 5: // long enough for a launch's attempts to run out
			evs = append(evs, simEvent{At: at, Kind: evPartitionStore, Host: rng.Intn(simNodes), For: time.Duration(90+rng.Intn(150)) * time.Second})
		case 6, 7:
			evs = append(evs, simEvent{At: at, Kind: evCrashNode, Host: rng.Intn(simNodes), For: d / 3, Orphans: rng.Intn(2) == 0})
		case 8, 9:
			evs = append(evs, simEvent{At: at, Kind: evCrashReplica, Host: rng.Intn(3), For: d / 3})
		case 10:
			evs = append(evs, simEvent{At: at, Kind: evPauseReplica, Host: rng.Intn(3), For: time.Duration(3+rng.Intn(38)) * time.Second})
		case 11:
			evs = append(evs, simEvent{At: at, Kind: evStoreOutage, For: time.Duration(10+rng.Intn(230)) * time.Second})
		case 13:
			evs = append(evs, simEvent{At: at, Kind: evRetryGuild})
		case 14:
			evs = append(evs, simEvent{At: at, Kind: evOpenChat})
		case 15:
			evs = append(evs, simEvent{At: at, Kind: evPauseNode, Host: rng.Intn(simNodes), For: nodestate.LeaseTTL + time.Duration(rng.Intn(40))*time.Second})
		default:
			evs = append(evs, simEvent{At: at, Kind: evDBBlip, Host: rng.Intn(3), For: time.Duration(3+rng.Intn(10)) * time.Second})
		}
	}
	sort.SliceStable(evs, func(i, j int) bool { return evs[i].At < evs[j].At })
	return evs
}

// ---- the status store ----

type simStatusEntry struct {
	status supervisor.AgentStatusJSON
	expiry time.Time // on the store's own clock
}

type simStore struct {
	entries   map[string]simStatusEntry
	downUntil time.Time // a store outage: no host reaches it
}

var errSimStoreDown = errors.New("sim: the store is unreachable")

func (s *simStore) down() bool { return time.Now().Before(s.downUntil) }

func simKey(g, a string) string { return g + ":" + a }

// simStoreView is one host's handle on the status store, which judges expiry on its own clock.
// A server's handle fails while the store is down; a node checks its own reach before each call.
type simStoreView struct {
	s      *simStore
	server bool
}

func (v *simStoreView) unreachable() bool { return v.server && v.s.down() }

func (v *simStoreView) WriteStatus(_ context.Context, g, a string, st *supervisor.AgentStatusJSON, ttl time.Duration) error {
	v.s.entries[simKey(g, a)] = simStatusEntry{status: *st, expiry: time.Now().Add(ttl)}
	return nil
}

func (v *simStoreView) stored(g, a string) *supervisor.AgentStatusJSON {
	e, ok := v.s.entries[simKey(g, a)]
	if !ok {
		return nil
	}
	if !time.Now().Before(e.expiry) {
		delete(v.s.entries, simKey(g, a))
		return nil
	}
	c := e.status
	return &c
}

func (v *simStoreView) GetStatus(_ context.Context, g, a string) (*supervisor.AgentStatusJSON, error) {
	if v.unreachable() {
		return nil, errSimStoreDown
	}
	return v.stored(g, a), nil
}

func (v *simStoreView) DeleteStatus(_ context.Context, g, a string) error {
	delete(v.s.entries, simKey(g, a))
	return nil
}

func (v *simStoreView) PutStatusGuarded(_ context.Context, g, a string, st *supervisor.AgentStatusJSON, ttl time.Duration) (bool, error) {
	if v.unreachable() {
		return false, errSimStoreDown
	}
	if !supervisor.StatusWriteAllowed(v.stored(g, a), st) {
		return false, nil
	}
	v.s.entries[simKey(g, a)] = simStatusEntry{status: *st, expiry: time.Now().Add(ttl)}
	return true, nil
}

func (v *simStoreView) DeleteStatusGuarded(_ context.Context, g, a, launchID string, generation int64) (bool, error) {
	if v.unreachable() {
		return false, errSimStoreDown
	}
	if !supervisor.StatusOfLaunch(v.stored(g, a), launchID, generation) {
		return false, nil
	}
	delete(v.s.entries, simKey(g, a))
	return true, nil
}

// ---- node records ----

type simRecordEntry struct {
	rec    nodestate.NodeRecord
	expiry time.Time // the store's TTL, on its own clock
}

// simRecords lists the live node records, as nodestate's lease stores do.
type simRecords struct{ w *simWorld }

func (s simRecords) List(context.Context) ([]nodestate.NodeRecord, error) {
	if s.w.store.down() {
		return nil, errSimStoreDown
	}
	ids := make([]string, 0, len(s.w.records))
	for id, e := range s.w.records {
		if time.Now().Before(e.expiry) {
			ids = append(ids, id)
		} else {
			delete(s.w.records, id)
		}
	}
	sort.Strings(ids)
	out := make([]nodestate.NodeRecord, 0, len(ids))
	for _, id := range ids {
		out = append(out, s.w.records[id].rec)
	}
	return out, nil
}

// ---- the database ----

var errSimDBUnreachable = errors.New("sim: the database is unreachable")

// simDB is the database every replica shares: the leader row, the placements table and the
// generation counters (guild/store/leader.go, placement.go).
type simDB struct {
	token       int64
	holder      string
	expires     time.Time
	rows        map[string]store.PlacementRow
	generations map[string]int64
	guild       *simGuildStore
}

func simRowKey(g, a, launch string) string { return g + "|" + a + "|" + launch }

// simDBView is one replica's connection to the database.
type simDBView struct {
	db *simDB
	r  *simReplica
}

func (v simDBView) reachable() bool { return !time.Now().Before(v.r.dbDownUntil) }

// fenced follows gormStore.fenced: the write runs only while its token is the leader row's.
func (v simDBView) fenced(token int64, fn func()) error {
	if !v.reachable() {
		return errSimDBUnreachable
	}
	if token == 0 || token != v.db.token {
		return store.ErrNotLeader
	}
	fn()
	return nil
}

func (v simDBView) acquire(holder string) (int64, bool, error) {
	if !v.reachable() {
		return 0, false, errSimDBUnreachable
	}
	if time.Now().Before(v.db.expires) {
		return 0, false, nil
	}
	v.db.token++
	v.db.holder, v.db.expires = holder, time.Now().Add(simDBLeaseTTL)
	return v.db.token, true, nil
}

func (v simDBView) renew(token int64) (bool, error) {
	if !v.reachable() {
		return false, errSimDBUnreachable
	}
	if token != v.db.token {
		return false, nil
	}
	v.db.expires = time.Now().Add(simDBLeaseTTL)
	return true, nil
}

func (v simDBView) SavePlacement(token int64, row store.PlacementRow) error {
	return v.fenced(token, func() { v.save(row) })
}

// SaveMintedPlacement follows gormStore.SaveMintedPlacement: the generation is minted and its row
// written in one fenced transaction, which also clears the guild's error when it accepts a new
// manager launch.
func (v simDBView) SaveMintedPlacement(token int64, g, a string, acceptsManagerLaunch bool, build func(int64) store.PlacementRow) (store.PlacementRow, error) {
	var row store.PlacementRow
	err := v.fenced(token, func() {
		v.db.generations[g+"/"+a]++
		row = build(v.db.generations[g+"/"+a])
		v.save(row)
		if acceptsManagerLaunch {
			v.db.guild.acceptManagerLaunch(row.LaunchID)
		}
	})
	return row, err
}

func (v simDBView) save(row store.PlacementRow) {
	{
		if row.State != store.PlacementStopping {
			for k, other := range v.db.rows {
				if other.GuildID == row.GuildID && other.AgentID == row.AgentID && other.LaunchID != row.LaunchID &&
					other.State != store.PlacementStopping {
					delete(v.db.rows, k)
				}
			}
		}
		v.db.rows[simRowKey(row.GuildID, row.AgentID, row.LaunchID)] = row
	}
}

func (v simDBView) DeletePlacement(token int64, g, a string) error {
	return v.fenced(token, func() {
		for k, row := range v.db.rows {
			if row.GuildID == g && row.AgentID == a && row.State != store.PlacementStopping {
				delete(v.db.rows, k)
			}
		}
	})
}

func (v simDBView) DeleteTombstone(token int64, g, a, launch string) error {
	return v.fenced(token, func() {
		if row, ok := v.db.rows[simRowKey(g, a, launch)]; ok && row.State == store.PlacementStopping {
			delete(v.db.rows, simRowKey(g, a, launch))
		}
	})
}

func (v simDBView) listPlacements() ([]store.PlacementRow, error) {
	if !v.reachable() {
		return nil, errSimDBUnreachable
	}
	keys := make([]string, 0, len(v.db.rows))
	for k := range v.db.rows {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	rows := make([]store.PlacementRow, 0, len(keys))
	for _, k := range keys {
		rows = append(rows, v.db.rows[k])
	}
	return rows, nil
}

// simGenerations is agent/leader_term.go fencedGenerations: raised under the token.
type simGenerations struct{ r *simReplica }

func (g simGenerations) RaiseAgentGeneration(guildID, agentID string, generation int64) error {
	return g.r.db.fenced(g.r.token, func() {
		if g.r.db.db.generations[guildID+"/"+agentID] < generation {
			g.r.db.db.generations[guildID+"/"+agentID] = generation
		}
	})
}

// ---- the guild's row in the database ----

// simGuildStore is the guild's row: its status and the manager launch its last_error names.
type simGuildStore struct {
	status    string // running, error, pending_launch, stopped
	lastError string
	w         *simWorld
}

// SetGuildLaunchError follows guild/store/launch_error.go: skip a stopped guild, and skip unless
// the manager's live placement row, or its latest one when none is live, holds the launch.
func (g *simGuildStore) SetGuildLaunchError(guildID, managerID, launchID string, _ store.NullableJSON) (bool, error) {
	if g.status == "stopped" {
		return false, nil
	}
	if held, found := g.placedLaunch(guildID, managerID); found && held != launchID {
		return false, nil
	}
	g.status, g.lastError = "error", launchID
	g.w.logf("guild in error: manager launch …%s failed", tail(launchID))
	return true, nil
}

// ClearGuildLaunchError follows guild/store/launch_error.go: only the failure of that launch.
func (g *simGuildStore) ClearGuildLaunchError(_, _, launchID string) (bool, error) {
	if launchID == "" || g.lastError != launchID {
		return false, nil
	}
	g.lastError = ""
	if g.status == "error" {
		g.status = "running"
	}
	g.w.logf("guild error of manager launch …%s cleared: the launch recovered", tail(launchID))
	return true, nil
}

func (g *simGuildStore) GetGuild(id string) (*store.GuildModel, error) {
	status := store.GuildStatusRunning
	switch g.status {
	case "stopped":
		status = store.GuildStatusStopped
	case "error":
		status = store.GuildStatusError
	}
	return &store.GuildModel{ID: id, Status: status, OrganizationID: simOrg}, nil
}

func (g *simGuildStore) GetAgent(guildID, id string) (*store.AgentModel, error) {
	return &store.AgentModel{ID: id, GuildID: &guildID, Status: store.AgentStatusRunning}, nil
}

// placedLaunch follows guild/store/launch_error.go placedLaunch.
func (g *simGuildStore) placedLaunch(guildID, agentID string) (string, bool) {
	var best *store.PlacementRow
	rank := func(r store.PlacementRow) int {
		switch SpawnState(r.State) {
		case SpawnAccepted, SpawnDispatched, SpawnAcknowledged, SpawnRunning, SpawnRetryWait:
			return 0
		}
		return 1
	}
	for _, row := range g.w.db.rows {
		if row.GuildID != guildID || row.AgentID != agentID || row.State == store.PlacementStopping || row.State == store.PlacementReserved {
			continue
		}
		if best == nil || rank(row) < rank(*best) || rank(row) == rank(*best) && row.Generation > best.Generation {
			r := row
			best = &r
		}
	}
	if best == nil {
		return "", false
	}
	return best.LaunchID, true
}

// acceptManagerLaunch follows clearGuildErrorForNewManagerLaunch.
func (g *simGuildStore) acceptManagerLaunch(launchID string) {
	if g.lastError == "" && g.status != "error" {
		return
	}
	g.lastError = ""
	if g.status == "error" {
		g.status = "pending_launch"
	}
	g.w.logf("guild error cleared: manager launch …%s accepted", tail(launchID))
}

// ---- queues and events ----

type simItem struct {
	id   int
	data []byte
	at   time.Time // when its taker took it
}

// simQueues holds the control queues. The requests queue keeps a taken request until its taker
// acknowledges it (control/redis_transport.go: a processing list per owner;
// control/nats_transport.go: an unacknowledged JetStream message).
type simQueues struct {
	store  *simStore // the queues live in the same Redis or NATS
	nats   bool
	next   int
	queues map[string][]simItem
	held   map[string][]simItem // owner → requests taken and not acknowledged
}

func (q *simQueues) Push(_ context.Context, key string, payload []byte) error {
	if q.store.down() {
		return errSimStoreDown
	}
	q.next++
	q.queues[key] = append(q.queues[key], simItem{id: q.next, data: append([]byte(nil), payload...)})
	return nil
}

func (q *simQueues) popAll(key string) [][]byte {
	items := q.queues[key]
	delete(q.queues, key)
	out := make([][]byte, len(items))
	for i, it := range items {
		out[i] = it.data
	}
	return out
}

func (q *simQueues) take(owner string) []simItem {
	if q.store.down() {
		return nil
	}
	items := q.queues[simRequestsQueue]
	delete(q.queues, simRequestsQueue)
	for i := range items {
		items[i].at = time.Now()
	}
	q.held[owner] = append(q.held[owner], items...)
	return items
}

func (q *simQueues) release(owner string, id int) (simItem, bool) {
	for i, it := range q.held[owner] {
		if it.id == id {
			q.held[owner] = append(q.held[owner][:i:i], q.held[owner][i+1:]...)
			return it, true
		}
	}
	return simItem{}, false
}

func (q *simQueues) ack(owner string, id int) { q.release(owner, id) }

// redeliver puts one request back at the queue's head (Redis LMOVE back; NATS Nak, whose
// redeliveries go out before new messages).
func (q *simQueues) redeliver(owner string, id int) {
	if it, ok := q.release(owner, id); ok {
		q.queues[simRequestsQueue] = append([]simItem{it}, q.queues[simRequestsQueue]...)
	}
}

func (q *simQueues) toHead(items []simItem) {
	sort.Slice(items, func(i, j int) bool { return items[i].id < items[j].id })
	q.queues[simRequestsQueue] = append(items, q.queues[simRequestsQueue]...)
}

// recoverAll follows the Redis transport's Recover: every owner's kept requests go back to the
// queue's head, in queue order. A new leader runs it before it consumes; on NATS it does nothing.
func (q *simQueues) recoverAll() {
	if q.nats || q.store.down() {
		return
	}
	var items []simItem
	for owner, held := range q.held {
		items = append(items, held...)
		delete(q.held, owner)
	}
	q.toHead(items)
}

// expire returns, on NATS, every request unacknowledged past the ack wait to the queue's head.
func (q *simQueues) expire() {
	if !q.nats {
		return
	}
	var items []simItem
	for owner, held := range q.held {
		var keep []simItem
		for _, it := range held {
			if !time.Now().Before(it.at.Add(simNATSAckWait)) {
				items = append(items, it)
			} else {
				keep = append(keep, it)
			}
		}
		q.held[owner] = keep
	}
	if len(items) > 0 {
		q.toHead(items)
	}
}

type simWrapper struct {
	Command string                 `json:"command"`
	Payload json.RawMessage        `json:"payload"`
	Stamp   *protocol.CommandStamp `json:"stamp,omitempty"`
}

// simPublisher collects the launch events Forge publishes to the guild.
type simPublisher struct{ w *simWorld }

func (p simPublisher) Publish(_ context.Context, e launchevents.Event) error {
	p.w.published = append(p.w.published, e)
	reason := ""
	if e.Reason != nil {
		reason = " (" + string(*e.Reason) + ")"
	}
	terminal := ""
	if e.Terminal {
		terminal = " terminal"
	}
	p.w.logf("forge publishes %s%s%s for %s launch …%s", e.Phase, terminal, reason, short(e.AgentID), tail(e.LaunchID))
	return nil
}

func (p simPublisher) PublishHealthReport(context.Context, string, string, launchevents.HealthReport) error {
	return nil
}

// ---- hosts ----

type simReplica struct {
	id          string
	up          bool
	restartAt   time.Time
	pausedUntil time.Time
	dbDownUntil time.Time
	pm          *PlacementMap
	reg         *NodeRegistry
	rec         *Reconciler
	status      *simStoreView
	db          simDBView
	ticks       int
	local       []simItem     // requests taken and not yet applied
	pauseOnTake time.Duration // freeze for this long right after taking the next requests

	// The leader lease (scheduler/leader/db_elector.go) and the term (agent/leader_term.go).
	token         int64
	deciding      bool
	lastOK        time.Time
	lastRenewSent time.Time
	termReady     int64
}

// IsLeader follows agent/leader_term.go termElector: the lease is held and deciding, and the term
// has started.
func (r *simReplica) IsLeader() bool {
	return r.token != 0 && r.deciding && time.Since(r.lastOK) < simDBLeaseTTL-simDBRenewEvery && r.termReady == r.token
}

func (r *simReplica) Acquire(context.Context) error { return nil }
func (r *simReplica) Resign(context.Context) error  { return nil }

func (r *simReplica) running(now time.Time) bool { return r.up && !now.Before(r.pausedUntil) }

type simLaunchKey struct {
	agent, launchID string
	generation      int64
}

// simPrep is a launch in the node handler's preparing set (control/inventory.go).
type simPrep struct {
	state   string // starting, preparing, fenced
	since   time.Time
	until   time.Time // when the supervisor takes it
	attempt int
}

// simProc is a launch the node's supervisor holds.
type simProc struct {
	launchID   string
	generation int64
	fenced     bool
	runningAt  time.Time
	running    bool
	lastBeat   time.Time
}

type simNode struct {
	id        string
	cpus      int
	up        bool
	restartAt time.Time
	storeDown time.Time
	procs     map[string]*simProc
	orphans   map[string]*simProc // agents a crashed node process left running
	preparing map[simLaunchKey]*simPrep
	refused   map[simLaunchKey]nodestate.RefusedLaunch
	store     *simStoreView
	rng       *rand.Rand

	// The lease (nodestate/lease.go).
	incarnation string
	epoch       int64
	maxToken    int64     // the highest leader token the node has seen (control/inventory.go)
	pausedUntil time.Time // the node process is frozen until then
	seq         int64
	claimed     bool
	lastOK      time.Time
	lastAttempt time.Time
	fenced      bool
	needClaim   bool
}

func (n *simNode) storeUp(now time.Time) bool { return n.up && !now.Before(n.storeDown) }

// ---- the guild manager ----

type simRecord struct {
	launchID  string // "" for a member adopted at start-up: any launch's heartbeats count
	deadline  time.Time
	ready     bool
	failure   string // the failure's reason, "" when none
	terminal  bool
	requestID string
	sentAt    time.Time
	replied   bool
	// A spawn that couldn't be sent is resent by the engine until it is, the agent is stopped,
	// or the deadline passes; the record has no failure meanwhile.
	unsent      bool
	resendAt    time.Time
	resendDelay time.Duration
	resent      bool // sent by a resend: its reply comes after run_agent returned
}

func (rec *simRecord) failed() bool { return rec.failure != "" && rec.terminal }

func (rec *simRecord) silent() bool {
	return rec.failure != "" && launchevents.IsSilence(launchevents.Reason(rec.failure))
}

type simPendingStop struct {
	launchID string
	at       time.Time
	delay    time.Duration
}

type simGuildManager struct {
	launchID     string // the manager process's own launch
	node         *simNode
	pendingStops map[string]*simPendingStop
	records      map[string]*simRecord
	launched     map[string]bool   // forge-python's _agents
	expected     map[string]string // forge-python's _launch_ids
	seen         int               // published events consumed
}

// ---- the world ----

type simWorld struct {
	ctx       context.Context
	start     time.Time
	backend   simBackend
	rng       *rand.Rand
	store     *simStore
	records   map[string]simRecordEntry
	db        *simDB
	queues    *simQueues
	replicas  []*simReplica
	nodes     []*simNode
	launches  int
	published []launchevents.Event
	replied   map[string]string // spawn request id → "ok" or an error

	guildOpen      bool
	guildStoppedAt time.Time
	userRetryAt    time.Time // the user clicks Retry on a chat in error, zero when not pending
	userRetried    string    // the guild error the user last retried; once per error
	userStopAt     time.Time // the user clicks Stop again after an error, zero when not pending
	guild          *simGuildStore
	mgr            *simGuildManager
	failedSince    map[string]time.Time // a running launch's placement failed, since
	trace          []string
}

func newSimWorld(ctx context.Context, seed int64, backend simBackend) *simWorld {
	w := &simWorld{
		ctx:         ctx,
		start:       time.Now(),
		backend:     backend,
		rng:         rand.New(rand.NewSource(seed)),
		store:       &simStore{entries: map[string]simStatusEntry{}},
		records:     map[string]simRecordEntry{},
		db:          &simDB{rows: map[string]store.PlacementRow{}, generations: map[string]int64{}},
		queues:      &simQueues{nats: backend.nats, queues: map[string][]simItem{}, held: map[string][]simItem{}},
		replied:     map[string]string{},
		failedSince: map[string]time.Time{},
	}
	w.guild = &simGuildStore{status: "running", w: w}
	w.db.guild = w.guild
	w.queues.store = w.store
	for i := 0; i < backend.replicas; i++ {
		r := &simReplica{id: fmt.Sprintf("r%d", i), status: &simStoreView{s: w.store, server: true}}
		r.db = simDBView{db: w.db, r: r}
		w.bootReplica(r)
		r.ticks = i * 7 // the replicas' timers are out of phase
		w.replicas = append(w.replicas, r)
	}
	for i := 0; i < simNodes; i++ {
		n := &simNode{
			id:    fmt.Sprintf("n%d", i),
			cpus:  8 - i, // distinct capacities keep the scheduler's choice deterministic
			store: &simStoreView{s: w.store},
			rng:   rand.New(rand.NewSource(seed*31 + int64(i))),
		}
		w.startNode(n)
		w.nodes = append(w.nodes, n)
	}
	return w
}

func (w *simWorld) bootReplica(r *simReplica) {
	r.up = true
	r.pm = NewPlacementMap()
	r.pm.SetDurable(r.db, func() int64 { return r.token })
	r.reg = NewNodeRegistry()
	r.token, r.deciding, r.termReady = 0, false, 0
	r.lastOK, r.lastRenewSent = time.Time{}, time.Time{}
	r.ticks = 0
	r.local, r.pauseOnTake = nil, 0
	r.rec = NewReconciler(r.reg, r.pm, w.queues, r, r.status, DefaultReconcilerConfig(),
		WithNodeRecords(simRecords{w}), WithLaunchPublisher(simPublisher{w}), WithGuildStore(w.guild),
		WithGenerations(simGenerations{r}), WithLeaderToken(func() int64 { return r.token }),
		WithPreparedPlacements(NewPreparedPlacementMap()))
}

// startNode starts a node process: a new incarnation with nothing running (agent/client.go runs
// the orphan sweep before the lease's first claim).
func (w *simWorld) startNode(n *simNode) {
	n.up = true
	n.restartAt = time.Time{}
	for agent, p := range n.orphans {
		w.logf("%s's orphan sweep kills %s launch …%s g%d", n.id, short(agent), tail(p.launchID), p.generation)
	}
	n.orphans = map[string]*simProc{}
	n.procs = map[string]*simProc{}
	n.preparing = map[simLaunchKey]*simPrep{}
	n.refused = map[simLaunchKey]nodestate.RefusedLaunch{}
	w.launches++
	n.incarnation = fmt.Sprintf("%s-i%d", n.id, w.launches)
	n.epoch, n.maxToken, n.pausedUntil = 0, 0, time.Time{}
	n.seq = 0
	n.claimed, n.fenced, n.needClaim = false, false, false
	n.lastOK, n.lastAttempt = time.Time{}, time.Time{}
}

func (w *simWorld) elapsed() time.Duration { return time.Since(w.start).Truncate(time.Second) }

func (w *simWorld) logf(format string, args ...any) {
	w.trace = append(w.trace, fmt.Sprintf("t=%3ds ", int(w.elapsed().Seconds()))+fmt.Sprintf(format, args...))
}

func memberID(m int) string { return fmt.Sprintf("a%d", m) }

func simAgentIDs() []string {
	ids := []string{simManager}
	for m := 0; m < simMembers; m++ {
		ids = append(ids, memberID(m))
	}
	return ids
}

func short(agent string) string {
	if agent == simManager {
		return "mgr"
	}
	return agent
}

// newLaunchID makes a 26-character id. Ids are names, not order: nothing compares them.
func (w *simWorld) newLaunchID() string {
	w.launches++
	return fmt.Sprintf("%016d%010d", time.Now().UnixMilli(), w.launches)
}

func tail(id string) string {
	if len(id) < 4 {
		return id
	}
	return id[len(id)-4:]
}

// pushSpawn enqueues a spawn and reports whether it reached the queue.
func (w *simWorld) pushSpawn(agent, launchID, requestID string) bool {
	payload, _ := json.Marshal(protocol.SpawnRequest{
		RequestID: requestID, GuildID: simGuild, AgentSpec: protocol.AgentSpec{ID: agent, Name: agent}, LaunchID: launchID,
	})
	wrapped, _ := json.Marshal(simWrapper{Command: "spawn", Payload: payload})
	return w.queues.Push(w.ctx, simRequestsQueue, wrapped) == nil
}

// pushStop enqueues a stop and reports whether it reached the queue.
func (w *simWorld) pushStop(agent, launchID string) bool {
	payload, _ := json.Marshal(protocol.StopRequest{RequestID: "s", GuildID: simGuild, AgentID: agent, LaunchID: launchID})
	wrapped, _ := json.Marshal(simWrapper{Command: "stop", Payload: payload})
	return w.queues.Push(w.ctx, simRequestsQueue, wrapped) == nil
}

// managerPushes reports whether the manager's host reaches the store: its pushes fail otherwise.
func (w *simWorld) managerPushes() bool {
	return w.mgr != nil && w.mgr.node.storeUp(time.Now())
}

// ---- Studio and the API ----

type simManagerState int

const (
	simManagerDown simManagerState = iota
	simManagerStarting
	simManagerLive
	simManagerUnknown // the status store didn't answer: the API replies 500
)

// managerState follows api/leader_decisions.go managerState, on the leader the request was
// forwarded to: the leader's placements and inventories decide. With no leader the API answers
// 503 (simManagerUnknown).
func (w *simWorld) managerState() simManagerState {
	for _, r := range w.replicas {
		if r.running(time.Now()) && r.IsLeader() {
			switch r.rec.AgentRunState(simGuild, simManager) {
			case AgentLive:
				return simManagerLive
			case AgentStarting:
				return simManagerStarting
			}
			return simManagerDown
		}
	}
	return simManagerUnknown
}

func (w *simWorld) enqueueManager(why string) {
	id := w.newLaunchID()
	w.pushSpawn(simManager, id, "studio-"+tail(id))
	w.logf("%s: manager launch …%s enqueued", why, tail(id))
}

// relaunch follows api/guild.go HandleRelaunchGuild, forwarded to the leader: it enqueues a
// manager spawn unless the manager runs or starts.
func (w *simWorld) relaunch(why string) {
	if w.anyReplica() == nil || w.guild.status == "stopped" {
		return
	}
	switch w.managerState() {
	case simManagerUnknown:
		w.logf("%s: no leader answered (503), nothing enqueued", why)
		return
	case simManagerLive, simManagerStarting:
		w.logf("%s: manager runs or starts, nothing enqueued", why)
		return
	}
	w.enqueueManager(why)
}

// openChat follows rustic-ui app.tsx: a chat that isn't stopped or in error asks Forge to
// relaunch it.
func (w *simWorld) openChat() {
	if !w.guildOpen || w.guild.status == "error" {
		return
	}
	w.relaunch("studio opens the chat")
}

// retry follows api/guild_actions.go HandleRetryGuild, forwarded to the leader. agent is "" for
// the whole chat. A live manager gets the request; otherwise, unless a manager is starting, a
// manager spawn is enqueued, and its acceptance clears the guild's error.
func (w *simWorld) retry(agent string) {
	if w.anyReplica() == nil || w.guild.status == "stopped" {
		return
	}
	switch w.managerState() {
	case simManagerUnknown:
		w.logf("retry: no leader answered (503)")
	case simManagerLive:
		if w.mgr == nil || !w.mgr.node.storeUp(time.Now()) {
			w.logf("retry: sent to a manager that isn't there")
			return
		}
		if agent != "" {
			w.managerRetry(agent)
			return
		}
		for m := 0; m < simMembers; m++ {
			if rec := w.mgr.records[memberID(m)]; rec != nil && rec.failure != "" {
				w.managerRetry(memberID(m))
			}
		}
	case simManagerStarting:
		w.logf("retry: the manager is starting")
	default:
		w.enqueueManager("retry")
	}
}

func (w *simWorld) anyReplica() *simReplica {
	var up []*simReplica
	now := time.Now()
	for _, r := range w.replicas {
		if r.running(now) {
			up = append(up, r)
		}
	}
	if len(up) == 0 {
		return nil
	}
	return up[w.rng.Intn(len(up))]
}

// stopGuild follows api/guild_actions.go HandleStopGuild: it pushes a stop for each of the guild's
// agents, then records the guild stopped. When the status store or a push fails, the API answers
// an error and the guild stays open; the user clicks Stop again 10 s later.
func (w *simWorld) stopGuild() {
	if !w.guildOpen {
		return
	}
	failed := w.anyReplica() == nil
	for _, a := range simAgentIDs() {
		if failed {
			break
		}
		payload, _ := json.Marshal(protocol.StopRequest{RequestID: "s", GuildID: simGuild, AgentID: a})
		wrapped, _ := json.Marshal(simWrapper{Command: "stop", Payload: payload})
		failed = w.queues.Push(w.ctx, simRequestsQueue, wrapped) != nil
	}
	if failed {
		w.userStopAt = time.Now().Add(10 * time.Second)
		w.logf("stop: the API answered an error, the guild stays open")
		return
	}
	w.userStopAt = time.Time{}
	w.guildOpen = false
	w.guildStoppedAt = time.Now()
	w.guild.status = "stopped"
	w.logf("stop: the guild is stopped")
}

func (w *simWorld) studioTick() {
	now := time.Now()
	if !w.guildOpen {
		return
	}
	if !w.userStopAt.IsZero() && !now.Before(w.userStopAt) {
		w.stopGuild()
		return
	}
	// The user, seeing the chat in error, clicks Retry 10 s later, once for each error.
	switch {
	case w.guild.status != "error" || w.guild.lastError == w.userRetried:
		w.userRetryAt = time.Time{}
	case w.userRetryAt.IsZero():
		w.userRetryAt = now.Add(10 * time.Second)
	case !now.Before(w.userRetryAt):
		w.userRetryAt = time.Time{}
		w.userRetried = w.guild.lastError
		w.logf("the user retries the chat in error")
		w.retry("")
	}
}

// apply runs one user or fault event.
func (w *simWorld) apply(e simEvent) {
	now := time.Now()
	w.trace = append(w.trace, e.String())
	switch e.Kind {
	case evStopGuild:
		w.stopGuild()
	case evRetry:
		w.retry(memberID(e.Member))
	case evRetryGuild:
		w.retry("")
	case evOpenChat:
		w.openChat()
	case evPartitionStore:
		w.nodes[e.Host].storeDown = now.Add(e.For)
	case evCrashNode:
		n := w.nodes[e.Host]
		if n.up {
			n.up = false
			if e.Orphans {
				for agent, p := range n.procs {
					if !p.fenced {
						n.orphans[agent] = p
					}
				}
			}
			n.procs = map[string]*simProc{}
			n.preparing = map[simLaunchKey]*simPrep{}
			n.restartAt = now.Add(e.For)
			if w.mgr != nil && w.mgr.node == n {
				w.mgr = nil // an orphaned manager has lost its node's messaging
			}
		}
	case evCrashReplica:
		r := w.replicas[e.Host%len(w.replicas)]
		if r.up {
			r.up = false
			r.restartAt = now.Add(e.For)
		}
	case evPauseReplica:
		r := w.replicas[e.Host%len(w.replicas)]
		if r.running(now) {
			if r.IsLeader() {
				// It freezes mid-request: right after it next takes requests, which it applies
				// when it resumes, whether or not it still leads.
				r.pauseOnTake = e.For
			} else {
				r.pausedUntil = now.Add(e.For)
			}
		}
	case evDBBlip:
		w.replicas[e.Host%len(w.replicas)].dbDownUntil = now.Add(e.For)
	case evPauseNode:
		// The node's host freezes (a VM paused), its agents with it.
		if n := w.nodes[e.Host]; n.up && !now.Before(n.pausedUntil) {
			n.pausedUntil = now.Add(e.For)
		}
	case evStoreOutage:
		w.store.downUntil = now.Add(e.For)
		for _, n := range w.nodes {
			if n.storeDown.Before(w.store.downUntil) {
				n.storeDown = w.store.downUntil
			}
		}
	}
}

// ---- replicas ----

// electorStep follows DBElector.step, then the term's start (agent/leader_term.go).
func (w *simWorld) electorStep(r *simReplica) {
	now := time.Now()
	switch {
	case r.token == 0:
		token, ok, _ := r.db.acquire(r.id)
		if ok {
			r.token, r.deciding, r.lastOK, r.lastRenewSent = token, true, now, now
			w.logf("%s holds the leader lease, token %d", r.id, token)
		}
	case now.Sub(r.lastRenewSent) >= simDBRenewEvery:
		renewed, err := r.db.renew(r.token)
		r.lastRenewSent = now
		switch {
		case err != nil:
			r.deciding = false
		case !renewed:
			w.logf("%s lost the leader lease (token %d)", r.id, r.token)
			r.token, r.deciding = 0, false
		default:
			r.lastOK, r.deciding = now, true
		}
	}
	if r.token != 0 && r.termReady != r.token {
		rows, err := r.db.listPlacements()
		if err != nil {
			return // retried next second
		}
		r.rec.StartTerm(rows, now)
		w.queues.recoverAll()
		r.termReady = r.token
		w.logf("%s started its term (token %d) with %d placement rows", r.id, r.token, len(rows))
	}
}

func (w *simWorld) replicaTick(r *simReplica) {
	now := time.Now()
	if !r.up {
		if !r.restartAt.IsZero() && !now.Before(r.restartAt) {
			w.bootReplica(r)
			w.logf("%s restarted with empty memory", r.id)
		}
		return
	}
	if !r.running(now) {
		return
	}
	w.electorStep(r)
	w.intakeTick(r)
	if r.ticks%int(RecordPollInterval/time.Second) == 0 {
		r.rec.pollRecords(w.ctx, false)
	}
	if r.IsLeader() {
		if r.ticks%15 == 14 {
			r.rec.reconcile(w.ctx)
		}
		r.rec.processDueRetries(w.ctx)
	}
	r.ticks++
}

type simIntakeItem struct {
	item    simItem
	command string
	spawn   protocol.SpawnRequest
	stop    protocol.StopRequest
}

// intakeTick follows control/intake.go IntakeListener: take while leader, one agent's requests in
// order, acknowledge after the handler returns nil, and on an error put the request and the
// agent's later ones back at the head. Requests already taken are applied whether or not the
// replica still leads: the token refuses a deposed leader's writes.
func (w *simWorld) intakeTick(r *simReplica) {
	taken := r.local
	r.local = nil
	if r.IsLeader() {
		fresh := w.queues.take(r.id)
		if len(fresh) > 0 && r.pauseOnTake > 0 && time.Since(w.start) < simFaultWindow {
			r.local = append(taken, fresh...)
			r.pausedUntil = time.Now().Add(r.pauseOnTake)
			r.pauseOnTake = 0
			w.logf("%s freezes for %ds holding %d requests", r.id, int(time.Until(r.pausedUntil).Seconds()), len(r.local))
			return
		}
		taken = append(taken, fresh...)
	}
	perAgent := map[string][]simIntakeItem{}
	var keys []string
	for _, it := range taken {
		var wrap simWrapper
		_ = json.Unmarshal(it.data, &wrap)
		in := simIntakeItem{item: it, command: wrap.Command}
		var agent string
		switch wrap.Command {
		case "spawn":
			_ = json.Unmarshal(wrap.Payload, &in.spawn)
			agent = in.spawn.AgentSpec.ID
		case "stop":
			_ = json.Unmarshal(wrap.Payload, &in.stop)
			agent = in.stop.AgentID
		}
		if _, seen := perAgent[agent]; !seen {
			keys = append(keys, agent)
		}
		perAgent[agent] = append(perAgent[agent], in)
	}
	// Each agent's worker runs in its own goroutine: agents interleave in no fixed order.
	w.rng.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })
	for _, agent := range keys {
		items := perAgent[agent]
		for i, in := range items {
			var err error
			switch in.command {
			case "spawn":
				req := in.spawn
				err = w.intakeSpawn(r, &req)
			case "stop":
				req := in.stop
				err = r.rec.ApplyStop(w.ctx, &req)
			}
			if err == nil {
				w.queues.ack(r.id, in.item.id)
				continue
			}
			w.logf("%s: %s of %s refused (%v), redelivered in its place", r.id, in.command, short(agent), err)
			for j := len(items) - 1; j >= i; j-- {
				w.queues.redeliver(r.id, items[j].item.id)
			}
			break
		}
	}
}

// intakeSpawn models agent/server.go OnSpawn: admission, the guild's checks, the accepting write
// that mints the generation, the reply naming the launch, and the dispatch.
func (w *simWorld) intakeSpawn(r *simReplica, req *protocol.SpawnRequest) error {
	agent := req.AgentSpec.ID
	if req.LaunchID == "" {
		req.LaunchID = w.newLaunchID()
	}
	switch admission, live := r.rec.AdmitSpawn(w.ctx, req); admission {
	case SpawnDuplicate:
		w.replied[req.RequestID] = "ok:" + live
		w.logf("%s: %s launch …%s is a duplicate, not dispatched", r.id, short(agent), tail(req.LaunchID))
		return nil
	case SpawnRefused:
		w.replied[req.RequestID] = "ok:" + live
		w.logf("%s answered %s launch …%s with the live launch …%s", r.id, short(agent), tail(req.LaunchID), tail(live))
		return nil
	}
	if !r.db.reachable() {
		return errSimDBUnreachable // db.GetGuild
	}
	if w.guild.status == "stopped" {
		w.replied[req.RequestID] = "guild_stopped"
		return nil
	}
	req.OrganizationID = simOrg
	req.ResponseMode = protocol.SpawnResponseModeNone
	payload, _ := json.Marshal(req)
	accepted, err := r.pm.Accept(req.GuildID, agent, payload, agent == simManager)
	if err != nil {
		return err
	}
	w.replied[req.RequestID] = "ok:" + accepted.LaunchID
	w.logf("%s accepted %s launch …%s, generation %d", r.id, short(agent), tail(req.LaunchID), accepted.Generation)
	_ = r.rec.DispatchAccepted(w.ctx, req.GuildID, agent)
	return nil
}

// ---- nodes ----

func sortedKeys(m map[simLaunchKey]*simPrep) []simLaunchKey {
	keys := make([]simLaunchKey, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].agent != keys[j].agent {
			return keys[i].agent < keys[j].agent
		}
		if keys[i].launchID != keys[j].launchID {
			return keys[i].launchID < keys[j].launchID
		}
		return keys[i].generation < keys[j].generation
	})
	return keys
}

// record builds the node's lease record with its inventory (control/inventory.go Inventory).
func (w *simWorld) record(n *simNode) nodestate.NodeRecord {
	n.seq++
	rec := nodestate.NodeRecord{
		NodeID: n.id, Incarnation: n.incarnation, Seq: n.seq, Epoch: n.epoch,
		Capacity: nodestate.Capacity{CPUs: n.cpus, Memory: 1 << 20}, WrittenAt: time.Now(),
	}
	listed := map[simLaunchKey]int{}
	for _, k := range sortedKeys(n.preparing) {
		p := n.preparing[k]
		listed[k] = len(rec.Running)
		rec.Running = append(rec.Running, nodestate.RunningLaunch{
			GuildID: simGuild, AgentID: k.agent, LaunchID: k.launchID, Generation: k.generation, State: p.state, Since: p.since,
		})
	}
	agents := make([]string, 0, len(n.procs))
	for a := range n.procs {
		agents = append(agents, a)
	}
	sort.Strings(agents)
	for _, a := range agents {
		p := n.procs[a]
		state := nodestate.StateStarting
		switch {
		case p.fenced:
			state = nodestate.StateFenced
		case p.running:
			state = nodestate.StateRunning
		}
		e := nodestate.RunningLaunch{GuildID: simGuild, AgentID: a, LaunchID: p.launchID, Generation: p.generation, State: state}
		k := simLaunchKey{a, p.launchID, p.generation}
		if i, ok := listed[k]; ok {
			rec.Running[i] = e // the supervisor's listing wins
		} else {
			rec.Running = append(rec.Running, e)
		}
	}
	refused := make([]simLaunchKey, 0, len(n.refused))
	for k := range n.refused {
		refused = append(refused, k)
	}
	sort.Slice(refused, func(i, j int) bool { return refused[i].launchID < refused[j].launchID })
	for _, k := range refused {
		rec.Refused = append(rec.Refused, n.refused[k])
	}
	return rec
}

func (w *simWorld) claim(n *simNode) {
	now := time.Now()
	n.lastAttempt = now
	if !n.storeUp(now) {
		return
	}
	rec := w.record(n)
	w.records[n.id] = simRecordEntry{rec: rec, expiry: now.Add(nodestate.LeaseTTL)}
	w.keepStatuses(n, rec)
	n.lastOK, n.fenced, n.needClaim, n.claimed = now, false, false, true
}

// keepStatuses follows control/status_keeper.go KeepStatuses, which the lease calls after each
// write of its record: every listed launch but a fenced one has its status written again, guarded;
// the stored status of the same launch, generation and state as it is, otherwise one built from
// the listing.
func (w *simWorld) keepStatuses(n *simNode, rec nodestate.NodeRecord) {
	for _, l := range rec.Running {
		if l.State == nodestate.StateFenced {
			continue
		}
		k := simLaunchKey{l.AgentID, l.LaunchID, l.Generation}
		status := w.status(n, k, l.State, 0)
		if stored, _ := n.store.GetStatus(w.ctx, l.GuildID, l.AgentID); supervisor.StatusOfLaunch(stored, l.LaunchID, l.Generation) && stored.State == l.State {
			kept := *stored
			kept.Timestamp = time.Now()
			status = &kept
		}
		_, _ = n.store.PutStatusGuarded(w.ctx, l.GuildID, l.AgentID, status, simStatusTTL)
	}
}

// fence follows control/inventory.go Fence: every launch is killed at once, and each stays listed
// as fenced until the node receives a stop of it.
func (w *simWorld) fence(n *simNode) {
	if n.fenced {
		return
	}
	n.fenced = true
	n.epoch++ // before the kills: a spawn checked after this no longer matches
	w.logf("%s fences: no renewal for %ds, epoch %d", n.id, int(time.Since(n.lastOK).Seconds()), n.epoch)
	for _, p := range n.preparing {
		p.state = nodestate.StateFenced
	}
	for agent, p := range n.procs {
		if !p.fenced {
			p.fenced, p.running = true, false
			if agent == simManager && w.mgr != nil && w.mgr.node == n {
				w.mgr = nil
			}
		}
	}
}

// leaseStep follows nodestate/lease.go: claim first, then a fence check every second and a
// renewal every RenewEvery.
func (w *simWorld) leaseStep(n *simNode) {
	now := time.Now()
	if !n.claimed {
		w.claim(n)
		return
	}
	if !n.fenced && now.Sub(n.lastOK) >= nodestate.FenceTimeout {
		w.fence(n)
		n.needClaim = true
	}
	if now.Sub(n.lastAttempt) < nodestate.RenewEvery {
		return
	}
	if n.needClaim {
		w.claim(n)
		return
	}
	n.lastAttempt = now
	if !n.storeUp(now) {
		return
	}
	rec := w.record(n)
	cur, ok := w.records[n.id]
	if !ok || !now.Before(cur.expiry) || cur.rec.Incarnation != n.incarnation {
		w.keepStatuses(n, rec)
		w.logf("%s lost its lease", n.id)
		w.fence(n)
		n.needClaim, n.lastAttempt = true, time.Time{}
		return
	}
	w.records[n.id] = simRecordEntry{rec: rec, expiry: now.Add(nodestate.LeaseTTL)}
	w.keepStatuses(n, rec)
	n.lastOK = now
}

func (w *simWorld) nodeTick(n *simNode) {
	now := time.Now()
	if !n.up {
		if n.restartAt.IsZero() || now.Before(n.restartAt) {
			return
		}
		w.startNode(n)
		w.logf("%s restarted as %s", n.id, n.incarnation)
	}
	if now.Before(n.pausedUntil) {
		return // frozen: no renewal, no command, no supervisor
	}
	resumed := !n.pausedUntil.IsZero()
	n.pausedUntil = time.Time{}
	if resumed {
		// The listener takes what waits in the command list before the lease's fence check runs.
		w.logf("%s resumes after a pause", n.id)
		w.nodeCommands(n, now)
	}
	w.leaseStep(n)
	w.nodeCommands(n, now)
	for _, k := range sortedKeys(n.preparing) {
		p := n.preparing[k]
		if p.state == nodestate.StateFenced {
			continue
		}
		if now.Before(p.until) {
			continue
		}
		w.launchSupervisor(n, k)
	}
	agents := make([]string, 0, len(n.procs))
	for agent := range n.procs {
		agents = append(agents, agent)
	}
	sort.Strings(agents)
	for _, agent := range agents {
		p := n.procs[agent]
		if p.fenced {
			continue
		}
		k := simLaunchKey{agent, p.launchID, p.generation}
		if !p.running && !now.Before(p.runningAt) {
			p.running = true
			if n.storeUp(now) {
				_, _ = n.store.PutStatusGuarded(w.ctx, simGuild, agent, w.status(n, k, "running", 0), simStatusTTL)
			}
			w.logf("%s runs %s launch …%s g%d", n.id, short(agent), tail(p.launchID), p.generation)
			if agent == simManager {
				w.managerStarted(n, p.launchID)
			} else {
				w.memberBeat(n, agent, p)
			}
		}
	}
}

// nodeCommands takes the node's commands (control/handler.go): a command whose leader token is
// lower than one the node has seen is refused.
func (w *simWorld) nodeCommands(n *simNode, now time.Time) {
	if !n.storeUp(now) || !n.claimed {
		return
	}
	for _, raw := range w.queues.popAll(NodeControlTopic(n.id)) {
		var wrap simWrapper
		_ = json.Unmarshal(raw, &wrap)
		if wrap.Stamp != nil && wrap.Stamp.Token < n.maxToken {
			w.logf("%s refuses a %s of token %d: it has seen %d", n.id, wrap.Command, wrap.Stamp.Token, n.maxToken)
			continue
		}
		if wrap.Stamp != nil {
			n.maxToken = wrap.Stamp.Token
		}
		switch wrap.Command {
		case "spawn":
			var req protocol.SpawnRequest
			_ = json.Unmarshal(wrap.Payload, &req)
			if !w.leaseVouches(n, wrap.Stamp, now) {
				w.logf("%s drops %s launch …%s g%d: stale_epoch", n.id, short(req.AgentSpec.ID), tail(req.LaunchID), req.Generation)
				continue
			}
			w.nodeSpawn(n, &req)
		case "stop":
			var req protocol.StopRequest
			_ = json.Unmarshal(wrap.Payload, &req)
			w.nodeStop(n, &req)
		}
	}
}

// leaseVouches follows control/inventory.go leaseVouches: the node holds its lease (its last
// successful write within FenceTimeout, and no fence since), and the stamp names its incarnation
// and epoch. Every leader in the simulation stamps.
func (w *simWorld) leaseVouches(n *simNode, stamp *protocol.CommandStamp, now time.Time) bool {
	if stamp == nil || stamp.NodeIncarnation == "" {
		return false
	}
	held := !n.fenced && !n.lastOK.IsZero() && now.Sub(n.lastOK) < nodestate.FenceTimeout
	return held && stamp.NodeIncarnation == n.incarnation && stamp.NodeEpoch == n.epoch
}

func (w *simWorld) status(n *simNode, k simLaunchKey, state string, attempt int) *supervisor.AgentStatusJSON {
	return &supervisor.AgentStatusJSON{
		State: state, NodeID: n.id, Timestamp: time.Now(), LaunchID: k.launchID, Generation: k.generation, Attempt: attempt,
	}
}

// nodeSpawn models control/handler.go handleSpawn up to the preparing set: the dedupe by (launch
// id, generation) against the supervisor, then the guarded first status write.
func (w *simWorld) nodeSpawn(n *simNode, req *protocol.SpawnRequest) {
	agent := req.AgentSpec.ID
	k := simLaunchKey{agent, req.LaunchID, req.Generation}
	if p := n.procs[agent]; p != nil && !p.fenced {
		switch {
		case p.generation > req.Generation:
			w.logf("%s drops %s launch …%s g%d: it holds g%d", n.id, short(agent), tail(req.LaunchID), req.Generation, p.generation)
			return
		case p.generation < req.Generation:
			w.logf("%s stops %s g%d before g%d starts", n.id, short(agent), p.generation, req.Generation)
			w.stopProc(n, agent)
		case p.launchID == req.LaunchID:
			if p.running {
				_, _ = n.store.PutStatusGuarded(w.ctx, simGuild, agent, w.status(n, k, "running", 0), simStatusTTL)
			}
			return
		default:
			w.refuse(n, req, p)
			return
		}
	}
	written, _ := n.store.PutStatusGuarded(w.ctx, req.GuildID, agent, w.status(n, k, "starting", req.Attempt), simStatusTTL)
	if !written {
		w.logf("%s drops %s launch …%s g%d: a newer status holds the key", n.id, short(agent), tail(req.LaunchID), req.Generation)
		return
	}
	now := time.Now()
	p := &simPrep{state: nodestate.StateStarting, since: now, until: now, attempt: req.Attempt}
	if n.rng.Intn(3) == 0 { // a third of launches first prepare dependencies
		p.state = nodestate.StatePreparing
		p.until = now.Add(time.Duration(30+n.rng.Intn(150)) * time.Second)
		w.logf("%s prepares %s launch …%s g%d", n.id, short(agent), tail(req.LaunchID), req.Generation)
	}
	n.preparing[k] = p
}

// launchSupervisor ends a preparation: the supervisor takes the launch, unless it holds another
// launch of the agent, in which case this one is refused (asAlreadyManaged after sup.Launch).
func (w *simWorld) launchSupervisor(n *simNode, k simLaunchKey) {
	delete(n.preparing, k)
	now := time.Now()
	if held := n.procs[k.agent]; held != nil && !held.fenced {
		if held.launchID == k.launchID && held.generation == k.generation {
			return
		}
		if n.storeUp(now) {
			_, _ = n.store.DeleteStatusGuarded(w.ctx, simGuild, k.agent, k.launchID, k.generation)
		}
		req := &protocol.SpawnRequest{GuildID: simGuild, AgentSpec: protocol.AgentSpec{ID: k.agent}, LaunchID: k.launchID, Generation: k.generation}
		w.refuse(n, req, held)
		return
	}
	n.procs[k.agent] = &simProc{
		launchID: k.launchID, generation: k.generation,
		runningAt: now.Add(time.Duration(2+n.rng.Intn(20)) * time.Second),
	}
	w.logf("%s starts %s launch …%s g%d", n.id, short(k.agent), tail(k.launchID), k.generation)
}

// refuse follows handleAlreadyManaged: the refused launch is listed until a stop of it.
func (w *simWorld) refuse(n *simNode, req *protocol.SpawnRequest, held *simProc) {
	k := simLaunchKey{req.AgentSpec.ID, req.LaunchID, req.Generation}
	n.refused[k] = nodestate.RefusedLaunch{
		GuildID: simGuild, AgentID: k.agent, LaunchID: k.launchID, Generation: k.generation,
		RunningLaunchID: held.launchID, RunningGeneration: held.generation,
	}
	w.logf("%s refuses %s launch …%s g%d: it runs …%s g%d", n.id, short(k.agent), tail(k.launchID), k.generation, tail(held.launchID), held.generation)
}

// simStopCovers is control/inventory.go stopCovers.
func simStopCovers(req *protocol.StopRequest, launchID string, generation int64) bool {
	if req.Generation <= 0 {
		return true
	}
	if generation != req.Generation {
		return generation < req.Generation
	}
	return req.LaunchID == "" || req.LaunchID == launchID
}

// nodeStop follows control/handler.go handleStop: forgetAgentLaunches, then the supervisor's stop
// when the stop reaches its launch.
func (w *simWorld) nodeStop(n *simNode, req *protocol.StopRequest) {
	for k := range n.preparing {
		if k.agent == req.AgentID && simStopCovers(req, k.launchID, k.generation) {
			delete(n.preparing, k)
		}
	}
	for k := range n.refused {
		if k.agent != req.AgentID {
			continue
		}
		if req.Generation <= 0 && req.LaunchID == "" || k.launchID == req.LaunchID && simStopCovers(req, k.launchID, k.generation) {
			delete(n.refused, k)
		}
	}
	if p := n.procs[req.AgentID]; p != nil && simStopCovers(req, p.launchID, p.generation) {
		w.stopProc(n, req.AgentID)
	}
}

func (w *simWorld) stopProc(n *simNode, agent string) {
	p := n.procs[agent]
	if p == nil {
		return
	}
	delete(n.procs, agent)
	if !p.fenced {
		w.logf("%s stopped %s launch …%s g%d", n.id, short(agent), tail(p.launchID), p.generation)
		if n.storeUp(time.Now()) {
			_, _ = n.store.DeleteStatusGuarded(w.ctx, simGuild, agent, p.launchID, p.generation)
		}
	}
	if agent == simManager && w.mgr != nil && w.mgr.node == n && w.mgr.launchID == p.launchID {
		w.mgr = nil
	}
}

// ---- the guild manager ----

func (w *simWorld) managerStarted(n *simNode, launchID string) {
	if !w.guildOpen {
		return
	}
	w.mgr = &simGuildManager{
		launchID: launchID, node: n, records: map[string]*simRecord{}, pendingStops: map[string]*simPendingStop{},
		launched: map[string]bool{}, expected: map[string]string{}, seen: len(w.published),
	}
	for m := 0; m < simMembers; m++ {
		agent := memberID(m)
		if w.managerSeesRunning(agent) {
			// adopt_running: no launch id, no deadline. Running members answer the manager's
			// start-up health check.
			w.mgr.records[agent] = &simRecord{replied: true}
			defer w.answerHealthCheck(agent)
			w.logf("mgr: %s already running, not launched", agent)
			continue
		}
		w.managerLaunch(agent)
	}
}

// managerSeesRunning models forge-python's is_agent_running on the manager's host.
func (w *simWorld) managerSeesRunning(agent string) bool {
	m := w.mgr
	st, _ := m.node.store.GetStatus(w.ctx, simGuild, agent)
	if st == nil {
		return m.launched[agent]
	}
	if exp := m.expected[agent]; exp != "" && st.LaunchID != "" && st.LaunchID != exp {
		return m.launched[agent]
	}
	return st.State == "starting" || st.State == "running"
}

// managerLaunch follows forge-python's run_agent: a spawn that never reaches the queue is an
// observed failure (internal_error) and its launch isn't tracked; one that does waits for its reply.
func (w *simWorld) managerLaunch(agent string) {
	m := w.mgr
	id := w.newLaunchID()
	now := time.Now()
	m.launched[agent] = true
	m.expected[agent] = id
	delete(m.pendingStops, agent) // a newer spawn ends the stop's resends
	if !w.managerPushes() || !w.pushSpawn(agent, id, "m-"+tail(id)) {
		// forge-python keeps the launch tracked and resends the same spawn in the background
		// (agent-state-authority.md, "A spawn that can't be sent is resent until its deadline").
		m.records[agent] = &simRecord{
			launchID: id, deadline: now.Add(simLaunchDeadline), replied: true,
			unsent: true, resendAt: now.Add(simResendFirst), resendDelay: simResendFirst,
		}
		w.logf("mgr could not send the spawn of %s …%s; resending it", agent, tail(id))
		return
	}
	m.records[agent] = &simRecord{launchID: id, deadline: now.Add(simLaunchDeadline), requestID: "m-" + tail(id), sentAt: now}
	w.logf("mgr launches %s …%s", agent, tail(id))
}

// managerStop follows forge-python's stop_agent: the stop names the expected launch.
func (w *simWorld) managerStop(agent string) {
	m := w.mgr
	if rec := m.records[agent]; rec != nil {
		rec.unsent = false // the stop ends the resends before it is sent
	}
	launchID := m.expected[agent]
	delete(m.pendingStops, agent)
	if !w.managerPushes() || !w.pushStop(agent, launchID) {
		// Resent until it is sent, or a newer spawn of the agent ends it (agent-state-authority.md,
		// "A stop that can't be sent is resent until it is").
		m.pendingStops[agent] = &simPendingStop{launchID: launchID, at: time.Now().Add(simResendFirst), delay: simResendFirst}
		w.logf("mgr could not send the stop of %s …%s; resending it", agent, tail(launchID))
	}
	delete(m.launched, agent)
	delete(m.expected, agent)
}

// managerRetry follows launch_mixin.py retry_agent_launch for one agent.
func (w *simWorld) managerRetry(agent string) {
	m := w.mgr
	rec := m.records[agent]
	running := w.managerSeesRunning(agent)
	if running && (rec == nil || rec.failure == "") {
		w.logf("mgr: retry of %s refused, already running", agent)
		return
	}
	if running && rec.silent() {
		w.logf("mgr: retry of %s withdraws its %s failure: it runs", agent, rec.failure)
		rec.failure, rec.terminal, rec.deadline = "", false, time.Time{}
		return
	}
	w.managerStop(agent)
	w.managerLaunch(agent)
}

func (w *simWorld) answerHealthCheck(agent string) {
	for _, n := range w.copies(agent) {
		if p := n.procs[agent]; p.running {
			w.memberBeat(n, agent, p)
		}
	}
}

// memberBeat delivers a member's heartbeat (launch_tracker.py accept_heartbeat): members send one
// when ready (health.py send_first_heartbeat) and when they answer a health check.
func (w *simWorld) memberBeat(n *simNode, agent string, p *simProc) {
	now := time.Now()
	p.lastBeat = now
	if w.mgr == nil || !n.storeUp(now) || !w.mgr.node.storeUp(now) {
		return
	}
	rec := w.mgr.records[agent]
	w.followEngineLaunch(agent, p.launchID)
	switch {
	case rec == nil:
		w.mgr.records[agent] = &simRecord{launchID: p.launchID, ready: true, replied: true}
	case rec.launchID != "" && (rec.launchID != p.launchID || rec.failed()):
		w.logf("mgr ignores a heartbeat of %s launch …%s", agent, tail(p.launchID))
	default:
		rec.ready, rec.deadline, rec.failure, rec.terminal = true, time.Time{}, "", false
	}
}

// managerEvent follows launch_tracker.py apply and launch_mixin.py _apply_launch_event.
func (w *simWorld) managerEvent(e launchevents.Event) {
	m := w.mgr
	now := time.Now()
	if e.AgentID == simManager {
		return
	}
	if e.Phase == launchevents.PhaseAdopted {
		m.records[e.AgentID] = &simRecord{launchID: e.LaunchID, replied: true}
		m.expected[e.AgentID] = e.LaunchID // execution_engine.adopt_launch
		w.logf("mgr: %s adopted under launch …%s", e.AgentID, tail(e.LaunchID))
		return
	}
	w.followEngineLaunch(e.AgentID, e.LaunchID)
	rec := m.records[e.AgentID]
	if rec == nil {
		rec = &simRecord{launchID: e.LaunchID, deadline: now.Add(simLaunchDeadline), replied: true}
		m.records[e.AgentID] = rec
	} else if rec.launchID != "" && e.LaunchID != rec.launchID {
		return
	}
	if e.Phase == launchevents.PhaseRecovered {
		if rec.silent() {
			rec.failure, rec.terminal, rec.deadline = "", false, time.Time{}
			w.logf("mgr: %s launch …%s recovered, its failure withdrawn", e.AgentID, tail(e.LaunchID))
		}
		return
	}
	if rec.failed() {
		return
	}
	reason := ""
	if e.Reason != nil {
		reason = string(*e.Reason)
	}
	switch {
	case e.Phase == launchevents.PhaseReady:
		rec.deadline, rec.failure, rec.terminal = time.Time{}, "", false
	case e.Phase == launchevents.PhaseFailed && e.Terminal:
		rec.failure, rec.terminal, rec.deadline = reason, true, time.Time{}
		w.logf("mgr: %s launch …%s failed (%s)", e.AgentID, tail(e.LaunchID), reason)
	case e.Phase == launchevents.PhaseFailed, e.Phase == launchevents.PhaseRetrying:
		rec.failure, rec.terminal, rec.deadline = reason, false, now.Add(simLaunchDeadline)
	default:
		rec.deadline = now.Add(simLaunchDeadline)
	}
}

// followEngineLaunch follows launch_mixin.py _follow_engine_launch: a launch the engine names as
// the agent's live one (a resent spawn's reply named it) replaces the launch the record holds.
func (w *simWorld) followEngineLaunch(agent, launchID string) {
	m := w.mgr
	rec := m.records[agent]
	if rec == nil || rec.launchID == "" || rec.launchID == launchID || launchID == "" || m.expected[agent] != launchID {
		return
	}
	w.logf("mgr follows %s launch …%s, which the engine names live", agent, tail(launchID))
	rec.launchID = launchID
}

// managerResends follows execution_engine.py _resend_spawn, a thread of its own that runs
// whether or not the manager's store is up.
func (w *simWorld) managerResends(now time.Time) {
	m := w.mgr
	stopped := make([]string, 0, len(m.pendingStops))
	for agent := range m.pendingStops {
		stopped = append(stopped, agent)
	}
	sort.Strings(stopped)
	for _, agent := range stopped {
		ps := m.pendingStops[agent]
		if now.Before(ps.at) {
			continue
		}
		if !w.managerPushes() || !w.pushStop(agent, ps.launchID) {
			ps.delay = min(2*ps.delay, simResendMax)
			ps.at = now.Add(ps.delay)
			continue
		}
		delete(m.pendingStops, agent)
		w.logf("mgr resent the stop of %s …%s", agent, tail(ps.launchID))
	}
	agents := make([]string, 0, len(m.records))
	for agent, rec := range m.records {
		if rec.unsent {
			agents = append(agents, agent)
		}
	}
	sort.Strings(agents)
	for _, agent := range agents {
		rec := m.records[agent]
		if now.Before(rec.resendAt) {
			continue
		}
		if !rec.deadline.IsZero() && !now.Before(rec.deadline) {
			rec.unsent = false // gave up: the deadline stops the launch
			continue
		}
		reqID := fmt.Sprintf("m-%s-r%d", tail(rec.launchID), now.UnixNano())
		if !w.managerPushes() || !w.pushSpawn(agent, rec.launchID, reqID) {
			rec.resendDelay = min(2*rec.resendDelay, simResendMax)
			rec.resendAt = now.Add(rec.resendDelay)
			continue
		}
		rec.unsent, rec.resent = false, true
		rec.requestID, rec.sentAt, rec.replied = reqID, now, false
		w.logf("mgr resent the spawn of %s …%s", agent, tail(rec.launchID))
	}
}

func (w *simWorld) managerTick() {
	m := w.mgr
	now := time.Now()
	if m != nil && w.guildOpen {
		w.managerResends(now)
	}
	if m == nil || !m.node.storeUp(now) || !w.guildOpen {
		return
	}
	for ; m.seen < len(w.published); m.seen++ {
		w.managerEvent(w.published[m.seen])
	}
	agents := make([]string, 0, len(m.records))
	for agent := range m.records {
		agents = append(agents, agent)
	}
	sort.Strings(agents)
	for _, agent := range agents {
		rec := m.records[agent]
		if rec.failed() {
			continue
		}
		if !rec.replied && rec.requestID != "" {
			if reply, ok := w.replied[rec.requestID]; ok {
				rec.replied = true
				live, accepted := strings.CutPrefix(reply, "ok:")
				switch {
				case !accepted:
					rec.failure, rec.terminal, rec.deadline = reply, true, time.Time{}
					w.logf("mgr: %s launch …%s refused by Forge (%s)", agent, tail(rec.launchID), reply)
				case live != "" && live != rec.launchID && m.expected[agent] == rec.launchID && rec.resent:
					// The reply came after run_agent returned: the engine adopts the live launch,
					// and the record follows it from that launch's first heartbeat or event.
					w.logf("mgr: the engine names %s launch …%s live (resent spawn of …%s)", agent, tail(live), tail(rec.launchID))
					m.expected[agent] = live
				case live != "" && live != rec.launchID && m.expected[agent] == rec.launchID:
					// SpawnResponse.launch_id names the live launch: the engine adopts it, and the
					// record follows it, keeping its deadline until the launch is reported running.
					w.logf("mgr: %s launch …%s answered with the live launch …%s", agent, tail(rec.launchID), tail(live))
					rec.launchID = live
					m.expected[agent] = live
				}
			} else if now.Sub(rec.sentAt) >= simSpawnReply {
				// LaunchFailureError(dispatch_timeout), the launch kept.
				rec.replied = true
				rec.failure, rec.terminal, rec.deadline = string(launchevents.ReasonDispatchTimeout), true, time.Time{}
				w.logf("mgr: %s launch …%s got no spawn reply in 60 s", agent, tail(rec.launchID))
				continue
			}
		}
		if !rec.deadline.IsZero() && !now.Before(rec.deadline) {
			rec.failure, rec.terminal, rec.deadline = string(launchevents.ReasonLaunchDeadlineExceeded), true, time.Time{}
			w.managerStop(agent)
			w.logf("mgr: %s launch …%s missed its deadline, stopped", agent, tail(rec.launchID))
		}
	}
}

// ---- the rules ----

type simViolation struct {
	Rule   string
	Detail string
	At     time.Duration
}

// copies lists the nodes where a process of the agent runs or starts (a preparation is no copy),
// orphans of a crashed node process included. A paused node's host is frozen with its agents: they
// run again when it resumes, and its lease's fence check kills them in the same step.
func (w *simWorld) copies(agent string) []*simNode {
	var on []*simNode
	now := time.Now()
	for _, n := range w.nodes {
		if now.Before(n.pausedUntil) {
			continue
		}
		if p, ok := n.procs[agent]; n.up && ok && !p.fenced {
			on = append(on, n)
		} else if _, orphan := n.orphans[agent]; orphan {
			on = append(on, n)
		}
	}
	return on
}

func nodeIDs(ns []*simNode) string {
	ids := make([]string, len(ns))
	for i, n := range ns {
		ids[i] = n.id
	}
	return strings.Join(ids, " and ")
}

// livePlacement is the agent's live row in the placements table.
func (w *simWorld) livePlacement(agent string) (AgentPlacement, bool) {
	for _, row := range w.db.rows {
		if row.GuildID == simGuild && row.AgentID == agent && row.State != store.PlacementStopping && row.State != store.PlacementReserved {
			return placementFromRow(row), true
		}
	}
	return AgentPlacement{}, false
}

func (w *simWorld) checkAlways() *simViolation {
	now := time.Now()
	for _, agent := range simAgentIDs() {
		on := w.copies(agent)
		if len(on) > 1 {
			return &simViolation{Rule: "two copies", Detail: fmt.Sprintf("%s runs on %s", short(agent), nodeIDs(on)), At: w.elapsed()}
		}
		if !w.guildOpen && !w.guildStoppedAt.IsZero() && now.Sub(w.guildStoppedAt) > simStopGrace && len(on) > 0 {
			return &simViolation{Rule: "stopped agent runs", Detail: fmt.Sprintf("guild stopped at %ds, %s still runs on %s",
				int(w.guildStoppedAt.Sub(w.start).Seconds()), short(agent), on[0].id), At: w.elapsed()}
		}
		failedRunning := false
		if p, ok := w.livePlacement(agent); ok && p.State == SpawnFailed {
			for _, n := range on {
				if proc := n.procs[agent]; proc.running && proc.launchID == p.LaunchID {
					failedRunning = true
					since, seen := w.failedSince[agent]
					if !seen {
						w.failedSince[agent] = now
					} else if now.Sub(since) > simFailedGrace {
						return &simViolation{Rule: "running launch failed by Forge", Detail: fmt.Sprintf("%s launch …%s runs on %s, its placement failed it (%s) since %ds",
							short(agent), tail(p.LaunchID), n.id, p.LastReason, int(since.Sub(w.start).Seconds())), At: w.elapsed()}
					}
				}
			}
		}
		if !failedRunning {
			delete(w.failedSince, agent)
		}
	}
	return nil
}

func (w *simWorld) checkSettled() *simViolation {
	if !w.guildOpen {
		return nil
	}
	if w.guild.status == "error" {
		if on := w.copies(simManager); len(on) > 0 {
			return &simViolation{Rule: "guild in error while its manager runs", Detail: fmt.Sprintf(
				"the guild's last_error names manager launch …%s; launch …%s runs on %s",
				tail(w.guild.lastError), tail(on[0].procs[simManager].launchID), on[0].id), At: w.elapsed()}
		}
		return nil // a failed chat: the user's to retry
	}
	if len(w.copies(simManager)) == 0 {
		return &simViolation{Rule: "lost launch", Detail: "the guild is open and its manager runs nowhere", At: w.elapsed()}
	}
	for _, agent := range simAgentIDs() {
		on := w.copies(agent)
		var rec *simRecord
		if w.mgr != nil {
			rec = w.mgr.records[agent]
		}
		if agent != simManager && len(on) == 0 && (rec == nil || !rec.failed()) {
			return &simViolation{Rule: "lost launch", Detail: fmt.Sprintf("%s runs nowhere and the manager does not record it failed", agent), At: w.elapsed()}
		}
		if len(on) != 1 {
			continue
		}
		proc := on[0].procs[agent]
		if agent != simManager && w.mgr != nil && (rec == nil || rec.failed() || rec.launchID != "" && rec.launchID != proc.launchID) {
			state := "has no record of it"
			if rec != nil {
				state = fmt.Sprintf("records launch …%s", tail(rec.launchID))
				if rec.failed() {
					state += " as failed (" + rec.failure + ")"
				}
			}
			return &simViolation{Rule: "manager disagrees", Detail: fmt.Sprintf("%s launch …%s runs on %s, the manager %s", agent, tail(proc.launchID), on[0].id, state), At: w.elapsed()}
		}
		p, ok := w.livePlacement(agent)
		if !ok || p.State != SpawnRunning || p.NodeID != on[0].id || p.LaunchID != proc.launchID || p.Generation != proc.generation {
			claim := "no live placement row"
			if ok {
				claim = fmt.Sprintf("the placement row says %s on %s, launch …%s g%d", p.State, p.NodeID, tail(p.LaunchID), p.Generation)
			}
			return &simViolation{Rule: "placement disagrees", Detail: fmt.Sprintf("%s launch …%s g%d runs on %s; %s",
				short(agent), tail(proc.launchID), proc.generation, on[0].id, claim), At: w.elapsed()}
		}
	}
	return nil
}

// ---- running ----

type simResult struct {
	violation *simViolation
	trace     []string
}

func runSimulation(t *testing.T, seed int64, backend simBackend, events []simEvent) simResult {
	var res simResult
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		w := newSimWorld(ctx, seed, backend)
		w.guildOpen = true
		id := w.newLaunchID()
		w.pushSpawn(simManager, id, "studio-"+tail(id)) // guild created: its manager is enqueued
		w.trace = append(w.trace, "t=  0s guild created, manager launch …"+tail(id)+" enqueued")
		next := 0
		end := simFaultWindow + simQuietTail
		for elapsed := time.Duration(0); elapsed <= end; elapsed += time.Second {
			for next < len(events) && events[next].At <= elapsed {
				w.apply(events[next])
				next++
			}
			if elapsed == simFaultWindow {
				now := time.Now()
				w.store.downUntil = time.Time{}
				for _, n := range w.nodes {
					n.storeDown = time.Time{}
					if n.pausedUntil.After(now) {
						n.pausedUntil = now
					}
				}
				for _, r := range w.replicas {
					r.dbDownUntil = time.Time{}
					if r.pausedUntil.After(now) {
						r.pausedUntil = now
					}
				}
				w.logf("all faults healed")
			}
			w.queues.expire()
			for _, r := range w.replicas {
				w.replicaTick(r)
			}
			for _, n := range w.nodes {
				w.nodeTick(n)
			}
			w.managerTick()
			if elapsed == time.Second {
				w.openChat() // Studio opens the new chat
			}
			w.studioTick()
			if v := w.checkAlways(); v != nil {
				res.violation = v
				break
			}
			time.Sleep(time.Second)
		}
		if res.violation == nil {
			res.violation = w.checkSettled()
		}
		res.trace = w.trace
	})
	return res
}

// The real code iterates over Go maps, so one seed's runs can differ in the order of a few
// operations. reproduce reruns a case and returns a run that breaks the rule, with how many of
// n runs did.
func reproduce(t *testing.T, seed int64, backend simBackend, events []simEvent, rule string, n int) (simResult, int) {
	var hit simResult
	hits := 0
	for i := 0; i < n; i++ {
		if r := runSimulation(t, seed, backend, events); r.violation != nil && r.violation.Rule == rule {
			if hits == 0 {
				hit = r
			}
			hits++
		}
	}
	return hit, hits
}

// shrink drops events, one at a time, while the same rule still breaks in most runs.
func shrink(t *testing.T, seed int64, backend simBackend, events []simEvent, rule string) []simEvent {
	fails := func(evs []simEvent) bool {
		_, hits := reproduce(t, seed, backend, evs, rule, 5)
		return hits >= 3
	}
	for changed := true; changed; {
		changed = false
		for i := range events {
			cand := append(append([]simEvent(nil), events[:i]...), events[i+1:]...)
			if fails(cand) {
				events, changed = cand, true
				break
			}
		}
	}
	return events
}

func TestSimulation_AgentStateAuthority(t *testing.T) {
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer slog.SetDefault(prev)

	seeds := 300
	if testing.Short() {
		seeds = 30
	}
	if v, err := strconv.Atoi(os.Getenv("FORGE_SIM_SEEDS")); err == nil && v > 0 {
		seeds = v
	}
	first := int64(1)
	if v, err := strconv.ParseInt(os.Getenv("FORGE_SIM_SEED"), 10, 64); err == nil {
		first, seeds = v, 1
	}
	backends := simBackends
	if name := os.Getenv("FORGE_SIM_BACKEND"); name != "" {
		backends = nil
		for _, b := range simBackends {
			if b.name == name {
				backends = append(backends, b)
			}
		}
	}

	type example struct {
		seed   int64
		events []simEvent
	}
	var b strings.Builder
	failed := false
	for _, backend := range backends {
		counts := map[string]int{}
		examples := map[string]example{}
		for seed := first; seed < first+int64(seeds); seed++ {
			events := generateEvents(seed)
			r := runSimulation(t, seed, backend, events)
			if os.Getenv("FORGE_SIM_TRACE") != "" {
				t.Logf("%s, seed %d:\n%s", backend.name, seed, strings.Join(r.trace, "\n"))
			}
			if r.violation == nil {
				continue
			}
			counts[r.violation.Rule]++
			if ex, seen := examples[r.violation.Rule]; !seen || len(events) < len(ex.events) {
				examples[r.violation.Rule] = example{seed: seed, events: events}
			}
		}
		rules := make([]string, 0, len(counts))
		for rule := range counts {
			rules = append(rules, rule)
		}
		sort.Strings(rules)
		fmt.Fprintf(&b, "\n######## %s: %d seeds, %d rules broken\n", backend.name, seeds, len(rules))
		for _, rule := range rules {
			failed = true
			ex := examples[rule]
			small := shrink(t, ex.seed, backend, ex.events, rule)
			r, hits := reproduce(t, ex.seed, backend, small, rule, 20)
			if hits == 0 {
				small = ex.events
				r, hits = reproduce(t, ex.seed, backend, small, rule, 20)
			}
			v := r.violation
			if v == nil {
				v = &simViolation{Rule: rule, Detail: "(seen once, not reproduced in 20 reruns)"}
			}
			fmt.Fprintf(&b, "\n== %s: %d of %d seeds. Shortest case (seed %d, breaks in %d of 20 reruns): %s at %ds\n", rule, counts[rule], seeds, ex.seed, hits, v.Detail, int(v.At.Seconds()))
			fmt.Fprintf(&b, "   events:\n")
			if len(small) == 0 {
				fmt.Fprintf(&b, "     (none: the guild launch alone)\n")
			}
			for _, e := range small {
				fmt.Fprintf(&b, "     %s\n", e)
			}
			fmt.Fprintf(&b, "   trace:\n")
			for _, line := range r.trace {
				fmt.Fprintf(&b, "     %s\n", line)
			}
		}
	}
	if failed {
		t.Fatal(b.String())
	}
}
