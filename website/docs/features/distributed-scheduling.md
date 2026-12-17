# Distributed Scheduling & Placement

Forge spreads guild agents across a fleet of worker nodes, tracking every spawn from acceptance to a running process — and repairing the cluster when a node is lost mid-flight. This page covers how nodes are registered, how placement decisions are made, and how the spawn lifecycle is tracked and recovered.

## The pieces

Four collaborating components make up the scheduling subsystem, all in `forge-go`:

- **`NodeRegistry`** — each server replica's view of the health and capacity of every worker node, refreshed from the nodes' records.
- **`Scheduler`** — picks the best node for a new agent.
- **`PlacementMap`** — agent→node bindings and spawn state, a write-through cache of the database's `placements` table.
- **`Reconciler`** — a leader-gated background loop that compares each node's inventory with the placements, re-places launches whose node was lost, and retries stuck spawns.

Control commands (spawn, stop) flow between these components over pluggable queue transports — Redis lists or NATS JetStream work-queue streams — sitting behind a common `control.ControlTransport` interface. Leadership is a lease row in the server's database (see [Leader election](#leader-election)).

```mermaid
flowchart LR
    A[Client / GuildManager] -->|Push SpawnRequest| Q1["forge:control:requests"]
    Q1 --> S[Leader IntakeListener]
    S -->|MarkAccepted commits, ack caller| A
    S -->|goroutine: Schedule + MarkDispatched| Q2["forge:control:node:&lt;id&gt;"]
    Q2 --> W[Worker ControlQueueHandler]
    W -->|PutStatusGuarded starting, Launch| P[ProcessSupervisor]
    W -->|record: lease + inventory, every 5s| NS[(Node records)]
    NS -->|polled every 5s| R[Reconciler]
    R -->|leader only| PM[PlacementMap / placements table]
    R -->|resend or re-place, own row| Q2
```

## NodeRegistry: health and capacity

`scheduler.GlobalNodeRegistry` is an in-memory `map[string]*NodeState` guarded by a `RWMutex`, kept by every server replica. Each `NodeState` tracks:

- `NodeID`
- `TotalCapacity` / `UsedCapacity` — both `ResourceCapacity{CPUs, Memory, GPUs int}`
- `ReadyDependencyProfiles` and `Capabilities`
- `LastHeartbeat time.Time`

**Node records.** Every node writes a record to the shared store every 5 seconds: Redis key `forge:node:{node_id}`, or a key in the NATS KV bucket `forge-nodes` (`nodestate/`). The store expires it 50 seconds after the last write. The record carries the node's incarnation (fresh at every start), capacity, capabilities, ready dependency profiles and inventory: the launches it is preparing or holds, and those it refused. Every replica polls the records every 5 seconds (`RecordPollInterval`), registers each node with a record, and deregisters a node whose record expired, except its own built-in node.

A node also registers over HTTP at startup and sends periodic heartbeats to the server it is configured with:

```bash
curl -X POST $SERVER/nodes/register \
  -d '{"node_id":"worker-3","capacity":{"cpus":8,"memory":16384,"gpus":0}}'

curl -X POST $SERVER/nodes/worker-3/heartbeat
```

`IsHealthy` / `ListHealthy` consider a node healthy while `time.Since(LastHeartbeat) < 10s`; the record poll and the heartbeat both refresh it. If the heartbeat comes back `404` (that replica's registry has forgotten the node), the client re-registers.

!!! warning "Selectable is not the same as lost"
    A node that stops writing its record stops being selectable within about 10s. Its launches are placed again only once its record has expired (50s after its last write). A node that cannot renew for 30s fences first: it kills every launch it holds, so a node that was only cut off does not keep running agents the leader places elsewhere.

## Scheduler: most-free placement

`scheduler.GlobalScheduler.Schedule(agentSpec protocol.AgentSpec) (string, error)` reads the request from `agentSpec.Resources` — a `protocol.ResourceSpec{NumCPUs *float64, NumGPUs *float64, CustomResources["memory"] float64}` — filters to healthy nodes with enough remaining capacity, and picks a winner.

This is often described as "best-fit," but it's actually the opposite: a **worst-fit / most-free spread**. Among nodes that satisfy the request, the scheduler scores each by how much slack it has left and picks the highest score — biasing load toward the emptiest healthy node in the cluster.

```go
for _, n := range nodes {
    remCPUs := n.TotalCapacity.CPUs - n.UsedCapacity.CPUs
    remMem := n.TotalCapacity.Memory - n.UsedCapacity.Memory
    remGPUs := n.TotalCapacity.GPUs - n.UsedCapacity.GPUs
    if remCPUs >= reqCPUs && remMem >= reqMem && remGPUs >= reqGPUs {
        score := remMem + (remCPUs * 1024)
        if bestNode == "" || score > bestFitScore {
            bestFitScore = score
            bestNode = n.NodeID
        }
    }
}
```

The formula `remMem + remCPUs*1024` mixes raw memory (MB) with CPU count scaled by 1024, so CPU headroom dominates the score unless memory differences are large. On success, the scheduler immediately calls `AllocateCapacity` on the winning node — so a burst of spawns fans out correctly instead of racing onto the same node before any heartbeat/usage update lands.

Failure modes are explicit and distinguishable:

| Condition | Error |
|---|---|
| No node is currently healthy | `no healthy nodes available in the cluster` |
| Healthy nodes exist but none have room | `no node with sufficient capacity [...]` |

Placement is wrapped in a telemetry timer (placement-duration) and an error counter, so scheduling latency and failure rate are both observable out of the box.

## PlacementMap: the spawn state machine

`scheduler.GlobalPlacementMap` keys agents as `"guildID:agentID"` and stores an `AgentPlacement` for each: `GuildID`, `AgentID`, `NodeID`, a `SpawnState`, timestamps (`AcceptedAt`/`DispatchedAt`/`AckedAt`/`PlacedAt`), an `Attempts` counter, and the original `Payload []byte` — the exact bytes of the `SpawnRequest`, kept so the agent can be rescheduled byte-for-byte identically later.

The state machine:

```mermaid
stateDiagram-v2
    [*] --> accepted
    accepted --> dispatched: Scheduler.Schedule succeeds, pushed to node queue
    dispatched --> acknowledged: node lists it preparing or starting
    acknowledged --> running: node lists it running
    dispatched --> retry_wait: no ack within AckTimeout
    acknowledged --> retry_wait: not running within LaunchTimeout
    retry_wait --> dispatched: backoff passed, resent to same node, same generation
    retry_wait --> accepted: backoff passed, node no longer registered, new generation
    dispatched --> accepted: observed failure or node_lost, new generation
    acknowledged --> accepted: observed failure or node_lost, new generation
    running --> accepted: observed failure or node_lost, new generation
    retry_wait --> running: node lists a launch failed from silence (recovered)
    failed --> running: node lists a launch failed from silence (recovered)
    accepted --> failed: MaxAttempts exceeded
    dispatched --> failed: MaxAttempts exceeded or terminal failure
    acknowledged --> failed: MaxAttempts exceeded or terminal failure
    running --> failed: terminal failure
    failed --> [*]: cleaned up after 5m
    running --> [*]
```

A launch whose node lacks its agent class (`agent_class_not_found`) is dispatched straight to an untried node with a new generation (`placeOnUntriedNode`) rather than going back to `accepted`.

Transition methods: `MarkAccepted`, `MarkDispatched` (increments `Attempts`, resets to 1 if the placement was previously failed or serves another launch), `MarkAcknowledged`, `MarkRunning`, `MarkRetryWait`, `Replace`, `FailLaunch`, `MarkFailed`. Query helpers — `GetAccepted`, `InFlight`, `GetStaleDispatches(timeout)`, `GetStaleAcks(timeout)`, `GetRetriesDue(now)`, `GetFailedOlderThan(age)`, `AgentsOnNode(nodeID)`, `Find`, `Put`, `Remove` — feed directly into the reconciler's passes.

!!! note "Placements are durable"
    `GlobalPlacementMap` is a write-through cache of the `placements` table in the server's database (`scheduler/placement_durable.go`). Every change is written there first, fenced by the leader lease's token, and the map takes it only if the write commits. A new leader loads the table at the start of its term, so a restart or failover loses no in-flight launch. Stopped launches are kept there too, as `stopping` tombstones, until no inventory lists them.

## Two-phase spawn: accepted, then dispatched

A spawn is never placed synchronously on the request path. Only the leader consumes `forge:control:requests`, one agent's requests in queue order, acknowledging each one only after its handler returns (`control/intake.go`). Its `OnSpawn` handler:

1. Runs `AdmitSpawn` — a request with the same launch id as the agent's placement is a duplicate and is answered as already accepted; a new launch id while the placed launch is still live is not placed, and is not a failure: the caller is answered with success and the live launch's id (`SpawnResponse.launch_id`), which the guild manager adopts, and, when an inventory lists that launch, an `adopted` launch event names the refused launch as `replaced_launch_id`; anything else is admitted.
2. Drops a spawn for a guild that is stopping or stopped, then rebuilds the request from the database: `OrganizationID`, the guild's messaging config, the stored agent spec, and `ClientProperties` replaced with `{guild_spec, organization_id}`, so DB-less workers can self-configure without a round trip.
3. Forces `ResponseMode = "none"` — because the caller is about to get an ack, the eventual worker `SpawnResponse` would be a duplicate reply.
4. Mints the launch's generation (`NextAgentGenerationFenced`) into `SpawnRequest.Generation`, then calls `MarkAccepted` with the serialized payload and, once that placement row has committed, **acks the caller** ("spawn request accepted"). A refused write returns an error, and the request is redelivered rather than lost. The guild manager (`ForgeExecutionEngine`, in forge-python) waits 60 s for this answer, longer than a leader failover takes. With no answer, it records the launch as failed from silence (`dispatch_timeout`) and keeps tracking its launch id: the spawn may still be accepted, and the launch's own heartbeat, or a `recovered` event, withdraws the failure. A spawn it could not send at all is an observed failure (`internal_error`).
5. In a goroutine, runs `dispatchAcceptedSpawn`: calls `Scheduler.Schedule`, then `MarkDispatched`, then pushes the wrapped command onto `forge:control:node:<nodeID>`.

If scheduling or the push fails, the placement reverts to `MarkAccepted` (bumping `Attempts`) instead of failing the request — the reconciler's `reconcileAccepted` phase will retry it on the next tick.

The message on the wire is a small envelope, `ControlMessageWrapper`:

```json
{
  "command": "spawn",
  "payload": {
    "guild_id": "guild-042",
    "agent_id": "summarizer-7",
    "agent_spec": {
      "resources": {
        "num_cpus": 1.0,
        "num_gpus": 0.0,
        "custom_resources": { "memory": 512.0 }
      }
    },
    "response_mode": "none"
  }
}
```

The same envelope shape carries a fresh spawn onto the global queue and the reconciler's resends and re-placements onto a node queue. The payload also carries `launch_id`, `attempt` and `generation`, which is all that differs between a first placement and a later one.

## Control queues

Two queue keys carry every control command:

| Queue | Scope | Who reads it |
|---|---|---|
| `forge:control:requests` | Global | The leader's `IntakeListener` |
| `forge:control:node:<node_id>` | Per-node | That node's `ControlQueueHandler` |

Both are backed by the same transport-agnostic `control.ControlTransport`: Redis lists, or NATS JetStream work-queue streams (`CTRL_<sanitized-key>`, 5m `MaxAge`). A node pops its queue (`BRPOP` on Redis). Intake instead takes a request without removing it for good: Redis `BLMOVE` into `forge:control:processing:<owner>`, acknowledged with `LREM`; NATS `Fetch`, acknowledged with `AckSync` or redelivered with `Nak`. A new leader moves every Redis processing list back to the queue's head before it consumes. Responses, when used, go to `forge:control:response:<request_id>` (Redis) or the shared `CTRL_RESPONSES` stream (NATS, 60s `MaxAge`).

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

On the worker side, `control.ControlQueueHandler.handleSpawn` pops from its own node queue, emits an infra event, resolves the agent class from the `registry.Registry`, builds the environment, picks a per-org supervisor via `SupervisorFactory`, and calls `sup.Launch`. For `ProcessSupervisor` it polls up to 5×100ms for a real PID before replying with `SpawnResponse{NodeID, PID}`. `handleStop` follows the same org-resolution path into `sup.Stop`, for the launches the stop covers: a stop names a launch and generation, and covers a lower generation, or the same launch at that generation; a stop with no generation covers every launch of the agent.

## Duplicate spawns: launch ids and generations

Redelivery is expected — queue pops can be retried, the reconciler resends a spawn its node never acknowledged, and clients may resend on timeout. Forge settles duplicates with two names every spawn carries: its **launch id**, and the **generation** the leader minted for this placement (`NextAgentGenerationFenced`, a per-agent counter in the `agent_generations` table that only grows; a new one for every new launch and every re-placement).

1. **Server: `AdmitSpawn`.** `OnSpawn` treats a spawn with the launch id already placed as a duplicate, and answers a new launch id with the live launch, instead of placing it, while the placed launch is live. Launch ids are names, not order: retries and re-placements never come back through intake.
2. **Worker: its own supervisor.** `handleSpawn` first asks its own supervisor what it holds for the agent. The same launch and generation is answered as already running; a held higher generation makes the spawn stale and it is dropped; a held lower generation is stopped before the new one starts. Another launch at the same generation is refused and listed in the node's record as a refusal; the leader adopts the running launch.
3. **Worker: the guarded `starting` write.** The spawn's first status write goes through `PutStatusGuarded`. If a higher generation, or a failure of the same generation, holds the key — the launch was placed again, here or on another node — the write is refused and the spawn is dropped without launching:

    ```go
    written, err := h.statusStore.PutStatusGuarded(ctx, req.GuildID, req.AgentSpec.ID,
        h.launchStatus(req, "starting"), startingStatusTTL) // 120s
    if err == nil && !written {
        // spawn-rejected infra event, reason "stale_generation"; answer with an error
        h.dropStaleSpawn(ctx, req, currentLaunch, currentGeneration)
        return
    }
    ```

4. **`MarkDispatched` attempt counting.** Every dispatch attempt increments `Attempts` on the placement; once `Attempts >= MaxAttempts` (5), the reconciler marks the placement `failed` instead of retrying indefinitely.

A spawn that waited in a node's queue across a fence or a restart never starts. Every spawn the leader sends carries a stamp beside its payload: the incarnation and epoch of the node's record it last read. A node's epoch rises once each time it fences or loses its lease. When the spawn's handler runs, the node takes it only while it holds its lease and the stamp names its own incarnation and epoch; otherwise it drops the spawn with a `stale_epoch` infra event. The leader resends a dropped spawn at once with the current stamp, without counting an attempt. See [Control Plane internals](../internals/control-plane/#handlespawn).

Every status write — the node's and the supervisor's — passes the same guard (`StatusWriteAllowed`): it goes ahead if nothing is stored; otherwise the higher generation wins; with the same generation, a `failed` status is never replaced by one that is not failed. Together these mean a redelivered spawn is inert almost everywhere it can land: a duplicate at accept time, answered as already running on the node that holds it, dropped as stale anywhere a newer generation has taken over, and capped in retry count if genuinely stuck.

## Reconciliation and recovery

The `Reconciler` (`NewReconciler(registry, placementMap, transport, elector, statusStore, config, WithNodeRecords(...))`) polls the node records every 5s on every replica, and runs a full pass every `ReconcileInterval` (15s default). Only the leader acts — reconciliation is strictly single-writer:

```go
case <-recordTicker.C:
    r.pollRecords(ctx, false) // every replica; the leader reconciles changed records
case <-ticker.C:
    if r.elector != nil && !r.elector.IsLeader() {
        continue
    }
    r.reconcile(ctx)
```

The full pass runs, in order:

```go
r.pollRecords(ctx, true)
r.reconcileStatuses(ctx)
r.reconcileAccepted(ctx)
r.reconcileStaleDispatches(ctx)
r.reconcileStaleAcks(ctx)
r.processDueRetries(ctx)
r.cleanupFailedPlacements()
```

`processDueRetries` also runs on its own ticker, every `RetryCheckInterval` (1s by default), behind the same leader check.

**Inventory reconcile.** For each node record, the leader compares the inventory with its placements (`scheduler/inventory.go`): a listed launch is acknowledged or marked running, one listed as failed is retried or failed, a running placement the node no longer lists crashed, and a launch of a lower generation or on the wrong node is stopped. A launch no placement holds is adopted if its guild is live, otherwise stopped. The full table is in [Reconciler internals](../internals/reconciler-recovery/#the-reconcile-rows).

**Node loss.** A node whose record expired, or whose new incarnation no longer lists a launch, has its in-flight launches placed again as `node_lost`, at most 20 a second, guild managers first:

```go
// state accepted, no node, new generation; reconcileAccepted places it
r.retryOrFailFrom(ctx, p, launchevents.ReasonNodeLost, message, from)
```

Used capacity is rebuilt from the in-flight placements and reservations before each reconcile, so the re-placed spawn runs through `Schedule` like a first-time request, on a healthy node with correctly accounted capacity. Its new generation means that if the old node comes back still holding the agent, the leader stops the old launch.

**Stale dispatch/ack recovery.** A placement stuck `dispatched` past `AckTimeout` (30s) that no inventory lists, or `acknowledged` past `LaunchTimeout` (120s) without running, has failed from silence (`dispatch_timeout`, `launch_timeout`). A launch still preparing renews its acknowledgement for up to `MaxPrepare` (30 min).

Silence is answered by a resend, failure by a new generation. A silent placement waits out its backoff in `retry_wait`, then `resendOrReplace` sends the same payload — same launch id, same generation — only to the node the placement names; a node that already runs it answers it as already running. If `NodeRegistry.IsRegistered` no longer knows that node, the launch is placed again with a new generation instead. If a node later lists a launch failed from silence, the failure is withdrawn (`recovered`). An observed failure is retried in the same placement row with a new generation after backoff. Past `MaxAttempts` the launch is marked `failed`, naming the last observed reason if there was one.

`cleanupFailedPlacements` finally purges `failed` placements older than `FailedCleanupAge` (5m) that no inventory lists, leaving a short observation window before they vanish.

### Reconciler defaults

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

## Leader election

Only the leader consumes intake, writes placements and runs reconciliation, which is what makes multi-replica servers safe. The leader is whichever replica holds the lease in the database's single-row `leader` table (`DBElector`, `scheduler/leader/db_elector.go`; `guild/store/leader.go`):

| Setting | Value |
|---|---|
| Lease TTL (`DBLeaseTTL`), judged on the database's clock | 15s |
| Leader renews (`DBRenewEvery`) | every 5s |
| Followers try to acquire (`DBAcquireEvery`) | every 1s |

Acquiring raises the lease's token, and every placement write runs in a transaction that first checks the token is still current (on Postgres, `SELECT token FROM leader WHERE token = ? FOR SHARE`), so a deposed leader's late write fails with `ErrNotLeader`. The leader stops deciding 10s after its last successful renewal, before the lease can expire, and releases the lease on shutdown. On SQLite (desktop) one process owns the database, so acquisition is unconditional.

Followers forward the API routes that decide placements (relaunch, retry, app upgrades, launch preparations) to the leader's `api_address`, and answer `503` with `Retry-After` when no leader is live. The Redis, Raft and single-node electors are gone; a server configured for Raft refuses to start. See [Leader Election internals](../internals/leader-election/).

## Reference

| Concept | Where |
|---|---|
| `NodeRegistry`, `GlobalNodeRegistry` | `scheduler/registry.go` |
| `Scheduler`, `GlobalScheduler` | `scheduler/scheduler.go` |
| `PlacementMap`, `GlobalPlacementMap`, `AgentPlacement`, `SpawnState` | `scheduler/placement.go`, `scheduler/placement_durable.go` |
| `placements` table | `guild/store/placement.go` |
| `Reconciler`, `ReconcilerConfig` | `scheduler/reconciler.go` |
| Inventory reconcile, adoption, `ApplyStop` | `scheduler/inventory.go` |
| Node records (lease and inventory) | `nodestate/`, `control/inventory.go` |
| Intake | `control/intake.go` |
| `LeaderElector`, `DBElector` | `scheduler/leader/` |
| `leader` table, fenced writes | `guild/store/leader.go` |
| `ControlQueueHandler` | `control/handler.go` |
| `AgentStatusStore` | `supervisor/` |
| `NextAgentGenerationFenced`, `agent_generations` | `guild/store/leader.go`, `guild/store/agent_generation.go` |

| Route | Purpose |
|---|---|
| `GET /nodes` | List healthy nodes |
| `POST /nodes/register` | Register a node's capacity (`201`; empty `node_id` → `422`) |
| `POST /nodes/{node_id}/heartbeat` | Refresh a node's `LastHeartbeat` (`404` if unknown) |
| `DELETE /nodes/{node_id}` | Deregister a node (`204`) |

See also: [Quickstart](../getting-started/quickstart/) for standing up a cluster, and the agent runner details in the registry/supervisor pages for how a scheduled spawn turns into a running process.
