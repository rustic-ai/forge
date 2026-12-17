# Placement & Reconciliation

Every agent spawn in Forge is accepted fast, placed in the background, and healed continuously. The placements table records what should be running where, each node reports what it does run, and the `Reconciler` is the leader-gated loop that brings the two together even when nodes die, messages go missing, or launches stall.

## The AgentPlacement record

Placements are rows in the server's database, in the `placements` table (`guild/store/placement.go`). The leader's `scheduler.GlobalPlacementMap`, keyed on `"guildID:agentID"` and guarded by an RWMutex, is a write-through cache of it. Each entry is an `AgentPlacement`:

- `GuildID`, `AgentID`, `NodeID` — identity and current binding.
- `NodeIncarnation` — the node incarnation the launch was seen running under.
- `SpawnState` — where the spawn is in its lifecycle (below).
- `AcceptedAt`, `DispatchedAt`, `AckedAt`, `PlacedAt` — timestamps stamped at each transition, used by the reconciler to detect staleness.
- `Attempts` — incremented on every dispatch, compared against `MaxAttempts`.
- `Payload []byte` — the `SpawnRequest`, kept so the placement can be sent again or placed again without reconstructing anything.
- `LaunchID`, `Generation` — the launch the placement serves and the generation it runs. Intake mints a generation for every new launch, and the reconciler mints a new one each time it places the launch again (`NextAgentGenerationFenced`, a per-agent counter in the `agent_generations` table that only grows).
- `LastReason`, `LastObservedReason` — the last failure reason, and the last one a node reported rather than one inferred from silence.

!!! note "Durable, and fenced"
    Every change is written to the `placements` table first, under the leader lease's token, and the map takes it only if the write commits (`scheduler/placement_durable.go`). A new leader loads the table when its term starts and restarts every placement's timers from the takeover. So a restart or failover loses no in-flight launch, and a deposed leader's late write is refused by the database.

The table also holds two other kinds of row: **reserved** rows (a launch preparation's hold on a node's capacity, expiring on the database's clock) and **stopping tombstones** (a stopped launch, kept until no inventory lists it). The partial unique index `placements_one_live_per_agent` allows one live row (`accepted`, `dispatched`, `acknowledged`, `running`, `retry_wait`) per agent; a tombstone coexists with a new launch of the same agent.

### The SpawnState machine

```
accepted → dispatched → acknowledged → running
                ↓              ↓
            retry_wait ←───────┘        (not listed / not running in time)
                ├→ dispatched           (backoff passed: resent to same node, same generation)
                └→ accepted             (node no longer registered: new generation)

dispatched / acknowledged / running → accepted   (observed failure, or node_lost: new generation)
retry_wait / failed → running                     (a node lists a launch that failed from silence: recovered)
accepted / dispatched / acknowledged / running → failed   (terminal: MaxAttempts reached, or a terminal failure)
```

Transitions are exposed as methods on the placement map, each stamping the relevant timestamp:

| Method | Effect |
|---|---|
| `MarkAccepted` | Queued for background placement (sets/refreshes `AcceptedAt`) |
| `MarkDispatched` | Increments `Attempts`; resets to `1` if the placement was previously `failed` |
| `MarkAcknowledgedOn` | The node lists the launch preparing or starting (`AckedAt`, node incarnation) |
| `MarkRunningOn` | The node lists the launch running (`PlacedAt`, node incarnation) |
| `MarkRetryWait` | Silence (`dispatch_timeout`/`launch_timeout`): holds the launch in `retry_wait` until `RetryAt`, then it is resent to its node with the same generation |
| `Replace` | Observed failure or `node_lost`: back to `accepted` in the same row, no node, new generation, placed again once `RetryAt` passes |
| `Recover` | A launch failed from silence that a node lists: back to running, the failure withdrawn |
| `FailLaunch` / `MarkFailed` | Terminal — exhausted retries, or a terminal failure |
| `Tombstone` / `RemoveTombstone` | A stop turns the placement into a `stopping` tombstone; it is removed once no inventory lists the launch |

Query helpers feed the reconciler directly: `GetAccepted`, `InFlight`, `GetStaleDispatches(timeout)`, `GetStaleAcks(timeout)`, `GetRetriesDue(now)`, `GetFailedOlderThan(age)`, `AgentsOnNode(nodeID)`, `Tombstones`, plus `Find`, `Put`, `Remove`.

The server's admission check is `AdmitSpawn`: intake treats a spawn with the launch id already placed as a duplicate, and answers a new launch id with the live launch, instead of placing it, while the placed launch is still live: the caller adopts the launch that runs. Launch ids are names, not order: retries and re-placements never come back through intake.

## Two-phase spawn: accept fast, place in the background

Only the leader consumes the global queue (`control/intake.go`), applying one agent's requests in queue order and acknowledging each only after its handler returns. The server never places synchronously on the request path. `OnSpawn`:

1. Checks admission with `AdmitSpawn` — the same launch id is a duplicate; a new launch id while the placed launch is live is refused.
2. Drops a spawn for a guild that is stopping or stopped.
3. Rebuilds the request from the database: `OrganizationID`, the guild's messaging config, the stored agent spec, and `ClientProperties` replaced with `{guild_spec, organization_id}`, so DB-less workers can self-configure and a caller's spec can't override what the store holds.
4. Mints the launch's generation (`NextAgentGenerationFenced`), sets `ResponseMode=none`, and calls `MarkAccepted` with the serialized payload.
5. Acks the caller ("spawn request accepted") once the placement row has committed. A refused write returns an error instead, and the request is redelivered.
6. In a goroutine, calls `dispatchAcceptedSpawn`, which runs `Scheduler.Schedule`, calls `MarkDispatched`, and pushes the wrapped command to `forge:control:node:<nodeID>`.

If scheduling or the push fails, `dispatchAcceptedSpawn` reverts the placement to `MarkAccepted` — bumping `Attempts` — rather than failing the request outright. This defers the retry to the reconciler's `reconcileAccepted` pass instead of surfacing an error to the caller.

`ResponseMode=none` matters here: the synchronous caller was already acked at accept time, so the eventual worker `SpawnResponse` is suppressed to avoid a duplicate reply.

## Node records: what each node runs

Each node writes a record to the broker's store every 5s (Redis `forge:node:{node_id}`, or the NATS KV bucket `forge-nodes`), which the store expires 50s after the last write (`nodestate/record.go`). The record is the node's lease and its inventory: every launch it is preparing or holds, with its state (`preparing`, `starting`, `running`, `restarting`, `failed`, `fenced`), and every launch it refused because it runs the agent under another launch. A node that cannot renew for 30s fences: it kills every launch it holds and lists them `fenced`.

## The Reconciler

`NewReconciler(registry, placementMap, transport, elector, statusStore, config, WithNodeRecords(...))` builds a background loop with three tickers: a record poll every 5s on every replica, a full pass every `ReconcileInterval`, and a retry check every second:

```go
case <-recordTicker.C:
    r.pollRecords(ctx, false) // every replica: refresh the registry; the leader reconciles changed records
case <-ticker.C:
    if r.elector != nil && !r.elector.IsLeader() {
        continue
    }
    r.reconcile(ctx)
```

Reconciliation only acts on the leader, and only once its term has loaded the placements — this is what prevents two replicas from scheduling the same agent. See [Leader Election](../internals/leader-election/) for the database lease that decides it.

### The ordered passes

`reconcile` always runs these in the same order:

```go
r.pollRecords(ctx, true)
r.reconcileStatuses(ctx)
r.reconcileAccepted(ctx)
r.reconcileStaleDispatches(ctx)
r.reconcileStaleAcks(ctx)
r.processDueRetries(ctx)
r.cleanupFailedPlacements()
```

The order is deliberate: the inventories are applied first, so launches the nodes list are acknowledged or running before the staleness checks look at them, and lost nodes' launches are back to `accepted` before `reconcileAccepted` places them. `reconcileStatuses` acts on a `failed` status of an in-flight launch's own generation. Cleanup runs last and only touches terminal state. `processDueRetries` also runs on its own ticker, every `RetryCheckInterval` (1s by default), behind the same leader check.

```mermaid
flowchart TD
    P[pollRecords: inventories, lost nodes] --> S[reconcileStatuses]
    S --> B[reconcileAccepted]
    B --> C[reconcileStaleDispatches]
    C --> D[reconcileStaleAcks]
    D --> R[processDueRetries]
    R --> E[cleanupFailedPlacements]
```

### Timeouts and thresholds

```go
ReconcilerConfig{
    ReconcileInterval:  15 * time.Second,
    AckTimeout:         30 * time.Second,
    LaunchTimeout:      120 * time.Second,
    MaxAttempts:        5,
    DeadNodeTimeout:    15 * time.Second, // unused
    FailedCleanupAge:   5 * time.Minute,
    RetryBackoff:       []time.Duration{5 * time.Second, 15 * time.Second, 45 * time.Second, 2 * time.Minute},
    RetryCheckInterval: time.Second,
}
```

| Setting | Default | Governs |
|---|---|---|
| `ReconcileInterval` | 15s | How often the leader runs a full reconcile pass |
| `AckTimeout` | 30s | Dispatched placements older than this that no inventory lists are "stale dispatches" |
| `LaunchTimeout` | 120s | Acknowledged placements older than this without reaching `running` are "stale acks" |
| `MaxAttempts` | 5 | Attempts allowed before a placement is marked `failed` |
| `DeadNodeTimeout` | 15s | Unused: node loss is decided by the node's lease |
| `FailedCleanupAge` | 5m | How long a `failed` placement lingers before cleanup removes it |
| `RetryBackoff` | 5s, 15s, 45s, 2m | Least time between the starts of consecutive attempts of one launch; the last entry repeats |
| `RetryCheckInterval` | 1s | How often launches waiting out a backoff are checked (`processDueRetries`) |

| Node and record setting | Value | Governs |
|---|---|---|
| `RecordPollInterval` | 5s | How often every replica reads the node records |
| `nodestate.LeaseTTL` | 50s | How long a node's record outlives its last write |
| `nodestate.FenceTimeout` | 30s | How long a node runs without a renewal before it kills its launches |
| `MaxPrepare` | 30 min | How long a launch may stay `preparing` before its launch timeout decides |

### Pass 1: inventories and lost nodes

`pollRecords` compares each node's inventory with its placements (`scheduler/inventory.go`). In summary:

| The node lists | The leader |
|---|---|
| The placement's launch, `preparing` or `starting` | Marks it acknowledged; a launch still preparing within `MaxPrepare` renews its acknowledgement |
| The placement's launch, `running` or `restarting` | Marks it running and records the node incarnation |
| The placement's launch, `failed` | An observed failure: retried, or failed for good on a terminal reason |
| The placement's launch, `fenced` | Stops it and places it again as `node_lost` |
| Nothing, for a running placement | Fails it as `crashed` |
| Nothing, under a new incarnation, for an in-flight placement | Places it again as `node_lost` |
| A launch failed or retrying from silence | Recovers it, with a `recovered` event |
| A refusal of the dispatched launch | Adopts the launch the node runs, with an `adopted` event |
| A launch of a lower generation, or on the wrong node | Stops it |
| A tombstoned launch | Stops it again; the tombstone goes once no inventory lists it |
| A launch no placement holds | Adopts it if its guild is live, otherwise stops it |

A node whose record expired has its in-flight launches placed again as `node_lost`, at most 20 a second, guild managers first, and is deregistered from the replica's `NodeRegistry`.

A launch of a guild that is stopping or stopped, or of a deleted agent, is never placed again: before the leader retries, resends, re-places (`node_lost` included) or dispatches a placement, it reads the guild and the agent, and when either is gone it tombstones the launch and sends its node a stop, as a stop from intake would. A guild's stop reaches its agents through the guild manager, which may be on a node cut off from the store; this keeps such a chat stopped once the node's fence is read. The API writes a guild `stopping` as soon as it accepts its stop, before forwarding the request to the manager, so the rule holds even when the manager never gets it. The manager stops the guild's agents; if the guild is still `stopping` 60 s after the leader first saw it so (a manager cut off from Forge, killed by its node's fence, or whose stop failed), the leader ends every launch of the guild still alive, on any node. Once a stopping guild has no live placement, no tombstone and no launch listed by any node, the leader records it `stopped` (only after its term has settled, as for tombstones). A new leader waits until a node has written a record since the takeover, or `LeaseTTL` has passed, before judging it. The full ordered table is in [Reconciler internals](../internals/reconciler-recovery/#the-reconcile-rows).

### Pass 2: accepted

`reconcileAccepted` retries placements sitting in `accepted` whose backoff has passed — ones that reverted there after a failed `dispatchAcceptedSpawn`, and ones the reconciler put back with a new generation. It re-runs the same schedule/dispatch path the initial spawn used.

### Pass 3: stale dispatches

A placement can sit in `dispatched` past `AckTimeout` because the command never reached the node, or because the node took it and the record poll has not seen it yet. The inventory decides: a launch any record lists was acknowledged, and one no record lists has failed from silence (`dispatch_timeout`):

```go
stale := r.placementMap.GetStaleDispatches(r.config.AckTimeout) // 30s
for _, p := range stale {
    if _, _, listed := r.listedEntry(p); listed {
        continue
    }
    r.retryOrFail(ctx, p, launchevents.ReasonDispatchTimeout, ...) // silence: resend
}
```

The silence is answered by a resend: after backoff, the same payload — same launch id, same generation — goes only to the node the placement names. A node that already runs that launch answers it as already running. If that node is no longer registered (`NodeRegistry.IsRegistered`), the launch is placed again with a new generation instead.

### Pass 4: stale acks

`reconcileStaleAcks` handles placements stuck in `acknowledged` past `LaunchTimeout` (120s) without running. A launch still preparing renews its acknowledgement through pass 1 for up to `MaxPrepare`; any other is retried as `launch_timeout`, with the same resend logic.

### Pass 5: cleanup failed

`cleanupFailedPlacements` removes placements that have been `failed` for longer than `FailedCleanupAge` (5m), unless an inventory still lists the launch: such a placement stays, so the launch is never adopted. Failed placements linger so operators and telemetry have a window to observe them before they disappear.

## Silence, observation, and the terminal failed state

Every retryable failure funnels through `retryOrFailFrom`, which tells two kinds of failure apart (`launchevents.IsSilence`):

- **Silence** — `dispatch_timeout`, `launch_timeout`, `node_lost`: the leader inferred the failure from what it did not hear. A silent placement on a registered node waits out its backoff and is resent with the same generation; `node_lost` is placed again with a new generation. If a node later lists the launch, the failure is withdrawn (`recovered`), and a guild manager's recorded launch error is cleared.
- **Observation** — a reason a node reported (`crashed`, `exec_failed`, …). The placement goes back to `accepted` in the same row with a new generation (`replace`), to be placed on any node after backoff.

`MarkDispatched` itself resets `Attempts` to `1` if the placement had previously been `failed`, so a placement revived after failing starts its retry budget fresh. Under normal handling `Attempts` only climbs — once it reaches `MaxAttempts` (5), the placement is marked `failed`, naming the last observed reason if the attempts included one. It then sits, visible, until `cleanupFailedPlacements` reaps it.

## Why retries stay in their placement row

Nothing the reconciler does goes back onto the global queue, `forge:control:requests`. A resend goes straight to the node the placement names; a re-placement puts the row back to `accepted` with a new generation, and `reconcileAccepted` pushes it to whichever node `Scheduler.Schedule` picks.

This is deliberate, not incidental:

- **Capacity is re-accounted naturally.** Before each reconcile the leader rebuilds every node's used capacity from the in-flight placements and reservations, and a re-placed spawn re-runs `Scheduler.Schedule` from scratch against that state. A lost node has been deregistered, so the scheduler simply sees more room elsewhere.
- **The launch keeps its identity.** Its launch id, attempt count and tried nodes stay in its row, so admission never has to tell a retry from a new launch: launch ids are names, not order. Only the generation moves, and a higher generation always wins — the leader stops a listed lower generation, every status write is guarded, a node stops a held lower generation, and a spawn of an overtaken generation is dropped.
- **It naturally spreads load.** The scheduler's scoring — `remMem + remCPUs*1024`, favoring the node with the most free capacity — means a re-placed agent is likely to land on a different, healthier node without any dedicated anti-affinity logic.

```go
func (s *Scheduler) score(n *NodeState, reqCPUs, reqMem, reqGPUs float64) float64 {
    remCPUs := n.TotalCapacity.CPUs - n.UsedCapacity.CPUs
    remMem := n.TotalCapacity.Memory - n.UsedCapacity.Memory
    remGPUs := n.TotalCapacity.GPUs - n.UsedCapacity.GPUs
    if remCPUs >= reqCPUs && remMem >= reqMem && remGPUs >= reqGPUs {
        return remMem + (remCPUs * 1024)
    }
    return -1
}
```

## Worked example: a reconciler tick

Say node-7 crashed with three agents on it, and another launch has sat `dispatched` past `AckTimeout`:

```
record poll (leader):
  node-7: no record (its lease expired 50s after its last write)
    Deregister(node-7)
    in flight on node-7 = [g1:a1, g1:a2, g2:a5]
    for each, 50ms apart, managers first: Replace -> accepted, no node, new generation (node_lost)
  node-3: lists g3:a9 (starting)
    g3:a9 dispatched -> MarkAcknowledgedOn(node-3's incarnation)   # no re-send

full pass:
  reconcileAccepted:
    g1:a1, g1:a2, g2:a5 -> Schedule, MarkDispatched, push to their new nodes

  reconcileStaleDispatches:
    (g3:a9 is acknowledged now; nothing stale)

  cleanupFailedPlacements:
    g0:a0 failed 5m12s ago > FailedCleanupAge(5m), listed nowhere -> removed
```

Note that `g1:a1`, `g1:a2` and `g2:a5` are placed under their new generations, so the staleness passes see them as fresh dispatches, not stale ones. If node-7 comes back, its new incarnation's orphan sweep has already killed the old processes; if it somehow still lists an old launch, the leader stops it as a lower generation.

## Related pages

- [Leader Election](../internals/leader-election/) for how the reconciler's single-writer guarantee is enforced.
- [Reconciler internals](../internals/reconciler-recovery/) for the full reconcile table.
- [Control Plane & Transports](distributed-control-plane/) for the Redis/NATS queue mechanics.
- [Quickstart](../getting-started/quickstart/) for standing up a cluster.
