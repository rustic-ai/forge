# Leader Election Internals

Forge's control plane is single-writer: only one server replica decides placements at a time. One mechanism makes that hold in every deployment, desktop and hosted: a leader lease kept in the server's own database, in a single-row `leader` table (`scheduler/leader/db_elector.go`, `guild/store/leader.go`).

## The elector contract

The `Reconciler`, intake and the API ask one question: "may I decide now?" The elector interface (`scheduler/leader/elector.go`) stays narrow:

```go
type LeaderElector interface {
    Acquire(ctx context.Context) error
    IsLeader() bool
    Resign(ctx context.Context) error
    Watch() <-chan bool
}
```

- **Acquire** — runs the lease until the context ends: a follower tries to acquire every second, the leader renews.
- **IsLeader** — a cheap, synchronous check consulted before every decision.
- **Resign** — releases the lease on clean shutdown.
- **Watch** — emits `true` when this replica starts deciding and `false` when it stops.

`DBElector` is the only implementation. The Redis lock, Raft and single-node electors are gone; a server configured with `LeaderElectionMode: "raft"` refuses to start (`agent/server.go`).

## The `leader` row

The table holds exactly one row (`id SMALLINT CHECK (id = 1)`), seeded with `ON CONFLICT DO NOTHING`, so replicas starting together on an empty database create one row. Its columns are the lease `token`, the `holder` (the replica's name), the `api_address` other replicas forward to, and `expires_at`.

| Step | SQL shape | Clock |
|---|---|---|
| Acquire | `UPDATE leader SET token = token + 1, holder = …, api_address = …, expires_at = now() + ttl WHERE id = 1 AND expires_at < now()` | The database's |
| Renew | `UPDATE leader SET expires_at = now() + ttl WHERE token = :mine` | The database's |
| Release | `UPDATE leader SET expires_at = now() WHERE token = :mine` | The database's |

Every acquisition raises the token, so each term has its own. Expiry is judged on the database's clock only; no replica compares `expires_at` with its own.

| Setting | Value |
|---|---|
| `DBLeaseTTL` | 15 s |
| `DBRenewEvery` | 5 s |
| `DBAcquireEvery` (followers) | 1 s |

**Stepping down before expiry.** A leader stops deciding when a renewal fails, or once `DBLeaseTTL − DBRenewEvery` (10 s) has passed since it sent its last successful renewal, measured by the larger of its monotonic and wall-clock deltas. So it has stopped before any other replica can acquire, even after a pause or a clock jump. A renewal that finds another token in the row drops the term and returns to acquisition.

**Release on shutdown.** `Resign` expires the lease guarded by its own token, so a deposed leader shutting down can't release its successor's lease, and a replacement takes over within a second.

**SQLite (desktop).** One process owns the database, so acquisition is unconditional and a failed renewal is retried without stepping down.

```mermaid
sequenceDiagram
    participant A as Replica A (leader)
    participant DB as leader row
    participant B as Replica B
    A->>DB: renew WHERE token = 7 (every 5 s)
    B->>DB: acquire WHERE expires_at < now() (every 1 s) → no row
    Note over A: A dies
    B->>DB: acquire → token 8
    Note over B: new term: load placements, recover intake
```

## The token fences every write

The timer only keeps replicas apart in time. What makes a deposed leader harmless is the token: every placement, reservation and tombstone write, and every generation minted or raised in `agent_generations`, runs in a transaction that begins with `SELECT token FROM leader WHERE token = :mine` (`FOR SHARE` on Postgres) and aborts with `ErrNotLeader` when no row comes back (`guild/store/leader.go`). On Postgres the share lock makes a new acquisition wait for a write in flight, so the new leader's load sees it. A refused write changes nothing in the in-memory cache, and the command or event it would have caused is not sent.

## A new term

When a replica acquires, `OnNewTerm` callbacks run before it decides anything (`agent/leader_term.go`):

1. It loads the `placements` table into its `PlacementMap` and restarts every placement timer from now ([Scheduler internals](scheduler-placement/)).
2. It loads launch-preparation reservations.
3. It moves every other replica's in-flight intake requests back to the head of the queue.
4. It starts the reconciler's term: it acts on a node's record only once that node has written one since the takeover, or once a node lease's TTL has passed.

Until those finish, `IsLeader` reports false to intake and the reconciler, so a new leader never judges an empty cache. On desktop's first term, the placements of an earlier run are deleted: the built-in node took its agents down with the server.

## What only the leader does

- **Reconciliation.** Every reconciler pass checks `IsLeader()` first ([Reconciler internals](reconciler-recovery/)). Every replica still reads the node records into its own node registry.
- **Intake.** Only the leader consumes the control queue (`control/intake.go`).
- **Placement-deciding API routes.** A follower forwards relaunch, retry, app upgrade runs and launch preparations to the leader's `api_address`, and answers `503` with `Retry-After` when there is no live leader (`api/leader_forwarding.go`).

## Related

- [Scheduler internals](scheduler-placement/) for durable placements and the reconciler passes.
- [Distributed control plane](../concepts/distributed-control-plane/) for how intake, nodes and the leader fit together.
