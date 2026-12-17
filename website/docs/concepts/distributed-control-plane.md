# Distributed Control Plane

Forge places, tracks, and recovers agent workloads across a fleet of worker nodes. Every decision flows through a small set of queues and a single leader, and rests on three kinds of durable state: the server's database (placements, generations and the leader lease), the queues on the broker, and the records each node keeps in the broker's store. Everything else is in-memory bookkeeping that is rebuilt from those after a crash.

This page explains how those pieces fit together: the queues that carry control traffic, the leader lease that keeps only one replica deciding at a time, the node records that say what each node runs, and the split between what lives in memory and what is durable.

## The queue topology

Control traffic moves through three kinds of queues, all addressed by well-known keys:

| Queue | Key | Direction |
|---|---|---|
| Global control queue | `forge:control:requests` | Single ingest point for all spawn/stop requests |
| Per-node dispatch queue | `forge:control:node:<node_id>` | Leader → one specific worker node |
| Response queue/subject | `forge:control:response:<request_id>` (Redis) / `ctrl.response.<request_id>` on `CTRL_RESPONSES` (NATS) | Worker or leader → original caller |

Every request funnels through the **same** global queue regardless of which node eventually runs it. Only the leader consumes `forge:control:requests` (`IntakeListener`, `control/intake.go`); it decides placement and pushes the (wrapped) request onto the winning node's dispatch queue. Workers never read the global queue directly, and they never write to another node's dispatch queue — each `ControlQueueHandler` owns exactly one key, `forge:control:node:<node_id>`.

Messages on every queue share one envelope, the `ControlMessageWrapper`:

```json
{
  "command": "spawn",
  "payload": { "...": "SpawnRequest or StopRequest" }
}
```

Retrying a failed or lost agent never goes back through `forge:control:requests`. The reconciler keeps the launch in its own placement row and either resends the same wrapper to the node it names, or puts the row back to `accepted` with a new generation and places it like a first-time spawn — the scheduler doesn't need a special "reschedule" code path.

```mermaid
sequenceDiagram
    participant Caller
    participant GQ as forge:control:requests
    participant Leader as IntakeListener (leader)
    participant DB as placements table
    participant NQ as forge:control:node:<id>
    participant Worker as ControlQueueHandler

    Caller->>GQ: Push(spawn)
    Leader->>GQ: Take (kept until acked)
    Leader->>DB: MarkAccepted (fenced write)
    Leader-->>Caller: ack "spawn request accepted"
    Leader->>GQ: Ack
    Leader->>Leader: Schedule() (background goroutine)
    Leader->>NQ: Push(spawn) to chosen node
    Worker->>NQ: Pop
    Worker->>Worker: sup.Launch(agent)
```

!!! note "Two-phase accept, then dispatch"
    `OnSpawn` does not place synchronously. It checks admission with `AdmitSpawn` (the same launch id is a duplicate; a new launch id while the placed launch is live is refused), drops a spawn for a stopping or stopped guild, rebuilds the request from the database, mints the launch's generation (`NextAgentGenerationFenced`), forces `ResponseMode=none`, calls `MarkAccepted`, and acks the caller once that placement row has committed. A background goroutine then runs `Scheduler.Schedule`, `MarkDispatched`, and pushes to the node queue. If either step fails, the placement reverts to `Accepted` — bumping `Attempts` — and the [Reconciler](#single-writer-reconciliation)'s `reconcileAccepted` pass retries it later.

### Intake is ordered and loses nothing

The leader takes each request without removing it for good, and acknowledges it only after its handler returns nil — after the write it causes has committed:

| | Redis | NATS |
|---|---|---|
| Take | `BLMOVE` into `forge:control:processing:<owner>` | `Fetch` without ack |
| Ack | `LREM` from the processing list | `AckSync` |
| Redeliver on handler error | Back to the queue's head, with the agent's later requests | `Nak` |
| A new leader | Moves every processing list back to the queue's head | JetStream redelivers unacknowledged messages |

One agent's requests are applied in queue order by a per-agent worker, so a stop never overtakes the spawn before it; other agents' requests don't wait. A stop goes through `Reconciler.ApplyStop`, which turns the placement into a `stopping` tombstone (or tombstones every inventory listing of the agent when no placement holds it) and sends the stop, naming the launch and generation, once that write commits.

## Transport-agnostic by design

The control plane doesn't care whether the queues above are backed by Redis or NATS — both implementations sit behind the same interfaces (`control.ControlTransport`, `control.IntakeTransport`, `ResponseTransport`, `ControlPlane`, `protocol.ControlPusher`), and the server picks one at startup via `--backend redis|nats` (default `redis`).

**Redis** uses plain lists. A node pops its own queue:

```go
func (t *RedisControlTransport) Push(ctx context.Context, queueKey string, payload []byte) error {
    return t.rdb.LPush(ctx, queueKey, payload).Err()
}

func (t *RedisControlTransport) Pop(ctx context.Context, queueKey string, timeout time.Duration) ([]byte, error) {
    res, err := t.rdb.BRPop(ctx, timeout, queueKey).Result()
    if errors.Is(err, redis.Nil) {
        return nil, nil // timeout, not an error
    }
    // res[1] is the payload
}
```

**NATS** uses JetStream work-queue streams instead of lists: each control queue key becomes a stream `CTRL_<sanitized-key>` with `WorkQueuePolicy` and 5-minute `MaxAge`, so a message is redelivered if a consumer dies mid-processing. Responses share a single `CTRL_RESPONSES` stream (60s `MaxAge`). `QueueDepth` reports stream pending-message counts under NATS versus `LLEN` under Redis — same semantic, different accounting.

Because messaging, the control plane, the node records and the [agent status store](#the-agentstatusstore) all reuse the *same* connection handle chosen at server startup, switching `--backend` moves the entire broker-side story at once — there's no partial-Redis, partial-NATS deployment.

!!! tip "Single-process mode still uses the queues"
    `forge server --with-client` runs the scheduler and a worker node in one process, backed by embedded Redis (miniredis). The control queues are still real — the in-process node still pops its own dispatch queue — which is why single-process and distributed mode behave identically from the scheduler's point of view.

## Single-writer reconciliation

Multiple `forge server` replicas can run for HTTP availability, but only one of them decides placements at a time: the replica holding the leader lease in the database's single-row `leader` table (`DBElector`, `scheduler/leader/db_elector.go`).

| Setting | Value |
|---|---|
| Lease TTL (`DBLeaseTTL`), judged on the database's clock | 15s |
| Leader renews (`DBRenewEvery`) | every 5s |
| Followers try to acquire (`DBAcquireEvery`) | every 1s |

Each acquisition raises the lease's token. Every placement write, and every generation minted, runs in a transaction that first checks the token is still current (on Postgres, `SELECT token FROM leader WHERE token = ? FOR SHARE`), so a deposed leader's late write fails with `ErrNotLeader` instead of overwriting its successor's. The leader stops deciding 10s after its last successful renewal, before the lease can expire, and releases it on shutdown. On SQLite (desktop) one process owns the database, so acquisition is unconditional. The Redis, Raft and single-node electors are gone.

```go
case <-ticker.C:
    if r.elector != nil && !r.elector.IsLeader() {
        continue
    }
    r.reconcile(ctx)
```

A follower still serves HTTP, polls the node records into its own registry, and forwards the routes that decide placements — relaunch, retry, app upgrades, launch preparations — to the leader's `api_address` (`api/leader_forwarding.go`). With no live leader it answers `503` with `Retry-After`. It never consumes intake, writes placements or reconciles.

!!! note "A new term starts from the database"
    When a replica acquires the lease it loads the `placements` table and its reservations into memory, restarting every placement's timers from the takeover, returns every request an earlier leader took but never acknowledged to the queue's head, and only then starts deciding (`agent/leader_term.go`). It acts on a node's record only once that node has written one since the takeover, or once a node lease's TTL (50s) has passed.

### Node records

Every node writes a record to the broker's store every 5s: Redis key `forge:node:{node_id}`, or a key in the NATS KV bucket `forge-nodes` (`nodestate/`). The store expires it 50s after the last write. The record is the node's lease and its inventory: its incarnation (fresh at every start), capacity, capabilities, the launches it is preparing or holds with their states, and the launches it refused because it runs the agent under another launch. No server is on this path, so a server restart or failover changes nothing for the nodes.

A node that has not renewed for 30s, or finds its key taken, fences: it kills every launch it holds within 3s and lists them `fenced` until it receives their stops. Because the lease outlives the fence, a node cut off from the store has stopped its agents before the leader places them elsewhere.

### The reconciler's passes

Every replica polls the records every 5s; the leader reconciles each changed record at once, and runs a full pass every `ReconcileInterval` (15s):

```go
r.pollRecords(ctx, true)
r.reconcileStatuses(ctx)
r.reconcileAccepted(ctx)
r.reconcileStaleDispatches(ctx)
r.reconcileStaleAcks(ctx)
r.processDueRetries(ctx)
r.cleanupFailedPlacements()
```

- **`pollRecords`** — compares each inventory with the placements: a listed launch is acknowledged or marked running; one listed `failed` is retried or failed; a running placement the node no longer lists crashed; a lower generation, a launch on the wrong node, or a tombstoned launch is stopped; a launch no placement holds is adopted if its guild is live, otherwise stopped. A node whose record expired, or whose new incarnation omits a launch, has its in-flight launches placed again as `node_lost`.
- **`reconcileStatuses`** — acts on a `failed` status of an in-flight launch's own launch and generation.
- **`reconcileAccepted`** — places `Accepted` placements whose backoff has passed.
- **`reconcileStaleDispatches`** — placements `Dispatched` longer than `AckTimeout` (30s) that no inventory lists have failed from silence.
- **`reconcileStaleAcks`** — placements `Acknowledged` longer than `LaunchTimeout` (120s) without reaching `Running`.
- **`processDueRetries`** — resends `retry_wait` placements whose backoff has passed to their node, with the same launch and generation, or places them again with a new generation if that node is no longer registered. It also runs on its own 1s ticker.
- **`cleanupFailedPlacements`** — removes `Failed` placements older than `FailedCleanupAge` (5m) that no inventory lists.

A failure inferred from silence (`dispatch_timeout`, `launch_timeout`, `node_lost`) is withdrawn if a node later lists the launch running.

```go
ReconcilerConfig{
    ReconcileInterval:  15 * time.Second,
    AckTimeout:         30 * time.Second,
    LaunchTimeout:      120 * time.Second,
    MaxAttempts:        5,
    DeadNodeTimeout:    15 * time.Second, // unused: node loss is the node's lease
    FailedCleanupAge:   5 * time.Minute,
    RetryBackoff:       []time.Duration{5 * time.Second, 15 * time.Second, 45 * time.Second, 2 * time.Minute},
    RetryCheckInterval: time.Second,
}
```

## Where cluster state actually lives

| State | Location | Durable? |
|---|---|---|
| Node capacity/health (`NodeRegistry`) | In-memory, every replica | No — rebuilt from the node records every 5s |
| Agent→node bindings (`PlacementMap`) | The database's `placements` table, cached in the leader's memory | Yes |
| Leader lease | The database's `leader` table | Yes, until its expiry |
| Generations (`agent_generations`) | The database | Yes; they only grow |
| Node records (lease and inventory) | Redis key / NATS KV, TTL'd | Yes, until 50s after the node's last write |
| Control transport (queues) | Redis lists / NATS JetStream | Yes |
| Agent status (`AgentStatusStore`) | Redis/NATS KV, TTL'd | Yes, until TTL expiry |

If the leader process restarts, a follower acquires the lease within about a second of its release (or 15s after its last renewal, if it died). The new leader loads the placements, recovers the intake requests in flight, waits for each node's next record, and carries on. Nothing is reconstructed from statuses.

### The AgentStatusStore

`supervisor.AgentStatusStore` (Redis key `forge:agent:status:<guild_id>:<agent_id>`, or a NATS KV equivalent) holds each agent's latest status. The worker writes `state: "starting"` (TTL 120s) the moment it accepts a spawn, and the supervisor writes `running`, `restarting` and `failed` later. Every status carries the launch id and generation, and every write is guarded (`PutStatusGuarded`): it goes ahead if nothing is stored; otherwise the higher generation wins; with the same generation, a `failed` status is never replaced by one that is not failed. So the `starting` write also settles duplicates: if the launch was placed again (a higher generation holds the key) or this generation has already failed, the write is refused and the spawn is dropped without launching.

```go
written, err := h.statusStore.PutStatusGuarded(ctx, req.GuildID, req.AgentSpec.ID,
    h.launchStatus(req, "starting"), startingStatusTTL) // 120s
if err == nil && !written {
    // a higher generation, or a failure of this one, holds the key
    h.dropStaleSpawn(ctx, req, currentLaunch, currentGeneration) // reason "stale_generation"
    return
}
```

With node records on, the reconciler moves a placement forward only on what the inventory lists; a status counts only when it is a `failed` status of the placement's own launch and generation. Expiry is the store's own — Redis writes with `SET ... PX`, NATS uses JetStream per-message TTLs — so readers never judge expiry by their own clock.

## Node registration and heartbeat

Worker nodes also announce themselves to the server they are configured with, through three HTTP routes:

- `POST /nodes/register` — body `NodeRegistrationRequest{node_id, capacity{cpus, memory, gpus}}` → `201 Created`. An empty/missing `node_id` is a `422`.
- `POST /nodes/{node_id}/heartbeat` — refreshes `LastHeartbeat` and ready dependency profiles on that replica; an unknown node gets `404`.
- `DELETE /nodes/{node_id}` — deregisters, `204 No Content`.

The node client heartbeats every 5 seconds and treats a `404` as "this registry has forgotten me" — it re-registers rather than erroring out. These routes keep that replica's registry fresh; they are not the node's liveness. A node is selectable while `time.Since(LastHeartbeat) < 10s` (the record poll refreshes it too), and its launches are placed again only once its record has expired.

## Putting it together

A spawn's journey through the control plane looks like this end to end:

1. A caller pushes a `spawn` command onto `forge:control:requests`.
2. The leader's `IntakeListener` takes it, checks admission against the `PlacementMap` (`AdmitSpawn`), rebuilds it from the database, mints its generation, writes the `accepted` placement row, acks the caller, and then acknowledges the queue entry.
3. A background goroutine calls `Scheduler.Schedule`, marks the placement `Dispatched`, and pushes onto `forge:control:node:<chosen_node>`.
4. The target `ControlQueueHandler` pops it, checks what its own supervisor holds for the agent (same launch and generation: already running; higher generation: drop; lower: stop it first), writes `state: "starting"` through the guarded put, lists the launch in its inventory, and calls `sup.Launch`.
5. The node's next record lists the launch; the leader marks the placement acknowledged, then running. If the node dies before or during any of this, its record expires and the leader places the launch again with a new generation (`node_lost`); if the node is merely silent, the leader resends the same launch and generation to it after backoff. Nothing goes back onto the global queue.

See also: [Placement & Reconciliation](placement-reconciliation/) for the placement record and the reconcile passes, and [Getting Started: Distributed Mode](../getting-started/quickstart/) for running a server and worker client side by side.
