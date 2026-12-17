# Reconciler & Recovery Internals

The Reconciler is Forge's self-healing loop: it compares what each node reports it runs with the placements the leader holds, retries stuck dispatches, and re-places launches whose node lost them. It acts only on the server replica that holds the [leader lease](leader-election/), and only once that replica's term has started.

## Tickers and leader gating

`NewReconciler(registry, placementMap, transport, elector, statusStore, config, opts...)` runs three tickers (`scheduler/reconciler.go`):

| Ticker | Period | Runs on | Does |
|---|---|---|---|
| Record poll | `RecordPollInterval` (5s) | Every replica | Reads every node record into its `NodeRegistry`; on the leader, reconciles the nodes whose record changed and those whose lease expired |
| Full pass | `ReconcileInterval` (15s) | Leader only | The ordered passes below |
| Retry check | `RetryCheckInterval` (1s) | Leader only | `processDueRetries` |

```go
case <-recordTicker.C:
    // Every replica reads the records into its registry; only the leader acts on them.
    r.pollRecords(ctx, false)
case <-ticker.C:
    if r.elector != nil && !r.elector.IsLeader() {
        continue
    }
    r.reconcile(ctx)
```

The server wraps the elector so `IsLeader()` is false until the new term has loaded the placements table (`termElector`, `agent/leader_term.go`). So the reconciler never judges an empty cache. Every placement write it makes is also fenced by the leader token, so a deposed leader's late write is refused by the database.

## The ordered passes

Each full pass runs, in order:

```go
r.pollRecords(ctx, true)      // every record, changed or not
r.reconcileStatuses(ctx)
r.reconcileAccepted(ctx)
r.reconcileStaleDispatches(ctx)
r.reconcileStaleAcks(ctx)
r.processDueRetries(ctx)
r.cleanupFailedPlacements()
```

| Pass | Looks at | Triggers on |
|---|---|---|
| `pollRecords` | Node records (lease and inventory) | The rows of the table below; expired leases |
| `reconcileStatuses` | In-flight placements | A `failed` status of the placement's launch and generation (the inventory decides everything else) |
| `reconcileAccepted` | Placements in `accepted` | `RetryAt` has passed |
| `reconcileStaleDispatches` | Placements in `dispatched` | Older than `AckTimeout` and not listed in any inventory |
| `reconcileStaleAcks` | Placements in `acknowledged` | Older than `LaunchTimeout`, whose acknowledgement no inventory renewed |
| `processDueRetries` | Placements in `retry_wait` | `RetryAt` has passed |
| `cleanupFailedPlacements` | Placements in `failed` | Older than `FailedCleanupAge` and listed by no inventory |

## Node records

Each node writes one record to the store its statuses use: NATS KV bucket `forge-nodes` (key `KVSanitize(node_id)`) or Redis key `forge:node:{node_id}`, with a TTL the store enforces (`nodestate/`). The record carries the node's incarnation (fresh at every start), a sequence number, an epoch, capacity, capabilities, ready dependency profiles, the launches it holds (`running`) and the launches it refused (`refused`).

| Setting | Value | Meaning |
|---|---|---|
| `LeaseTTL` | 50s | How long the store keeps a record after the node wrote it |
| `RenewEvery` | 5s | How often the node writes it (a compare-and-swap) |
| `FenceTimeout` | 30s | A node that has not renewed for this long fences |
| `FenceKillBound` | 3s | The most time fencing takes to kill every launch |

A node's inventory (`control/inventory.go`) is the launches it is preparing, plus each supervisor's `ListManaged`, plus its refusals. A node that cannot renew within `FenceTimeout`, or finds its key taken, **fences**: it kills every launch, abandons preparations, and lists those launches as `fenced` until it receives their stop. Because `LeaseTTL` exceeds the fence timeout plus the kill bound, a node has killed its launches before the leader re-places them. **Epoch and stamps.** The epoch rises once when the node fences or loses its lease, and every claim after that carries the same value; a new incarnation starts at zero. Every spawn and prepare command the leader sends, resends included, is stamped beside its payload with the incarnation and epoch of the record it last read, and the placement records the stamp it was sent under. A node takes a spawn only while it holds its lease and the stamp is its own; otherwise it drops it as `stale_epoch`, having started nothing ([Control Plane internals](control-plane/#handlespawn)). So a spawn that waited in the node's queue across a fence or a restart never starts a second copy, or a stopped chat. Row 16a resends it; row 1 re-places one sent to an incarnation that is gone.

A server's built-in node is exempt from the lease while that server leads (`ClientConfig.LeaseExempt`, set to the elector's `IsLeader`): it never fences then, since its liveness is the leader's own.

**Registry.** Every replica registers each node with a record and deregisters a node whose record expired, except its own built-in node. There is no heartbeat-based eviction: the `DeadNodeTimeout` field remains in `ReconcilerConfig` but nothing reads it.

**Takeover wait.** A new leader acts on a node's record only after the node has written one since the takeover (a higher sequence or a new incarnation), or after `LeaseTTL` has passed since the takeover. Until then it neither re-places that node's launches nor removes its tombstones.

**Used capacity.** Before acting, the leader rebuilds every node's used capacity from the in-flight placements and the launch-preparation reservations (`rebuildUsedCapacity`), so admission never reads a count that drifted across a takeover.

## The reconcile rows

`reconcileNode` and `reconcileEntry` (`scheduler/inventory.go`) apply these rows, in order, to each inventory entry and each placement on the node:

| Row | Situation | Action |
|---|---|---|
| 1 | A dispatched, acknowledged or running placement the node's **new incarnation** doesn't list | Re-place as `node_lost` |
| 2 | The listed launch is `fenced` | Stop it, and re-place an in-flight placement as `node_lost` |
| 3 | The node **refused** the dispatched launch because it runs another launch of the agent | Adopt the running launch: raise the agent's generation counter to it, point the placement at it, publish an `adopted` event with `replaced_launch_id` |
| 4 | The refusal names a launch the node lists as fenced or failed | Wait for an inventory that settles it |
| 5 | A higher generation exists for the agent | Stop the listed launch |
| 6 | The same launch, listed on a node other than the placement's | Stop it there |
| 7 | A stopped launch (a tombstone) still listed | Stop it again, on every reconcile while it is listed |
| 8 | A tombstone no inventory lists | Remove it |
| 9 | The placement failed from an observation | It stays failed; stop the listed launch |
| 10 | The node lists the launch as `failed` | An observed failure with the listed reason: terminal reasons fail the launch, others retry |
| 11 | Listed `running` or `restarting` | Mark the placement running and record the node's incarnation |
| 12 | Listed `preparing` or `starting` | Mark it acknowledged; a launch still preparing within `MaxPrepare` (30 min) renews its acknowledgement |
| 13 | A running placement, listed | Stays running; the incarnation is recorded once |
| 14 | The placement failed or waits for a retry because of **silence** (`dispatch_timeout`, `launch_timeout`, `node_lost`), and the node lists it | Recover: back to running, a `recovered` event naming the withdrawn reason, and, for a guild manager, the guild's launch error cleared (`ClearGuildLaunchError`) |
| 15 | A placement waiting for an observed-failure retry | The retry decides |
| 16a | Dispatched under an older epoch of the incarnation the node's record names, and not listed | Resend at once with the record's stamp and the same generation; no attempt is counted |
| 16–17 | Dispatched or acknowledged and not listed | The dispatch and launch timeouts decide |
| 18 | A running placement the node no longer lists | Crashed |
| 19 | A launch no placement holds, of a live guild's agent | Adopt it, with a minimal payload `{organization_id, guild_id, agent_spec: {id}, launch_id, generation}`; intake's rebuild fills the rest if it is ever dispatched again |
| 20 | Any other launch no placement holds | Stop it |

A launch is "of a live guild's agent" when its guild exists and is neither stopping nor stopped, and the agent is the guild manager or an agent row that isn't deleted.

### Node loss

A node whose record expired, and an in-flight placement on a node with no record once `LeaseTTL` has passed since the takeover, are re-placed as `node_lost` (`replaceLost`). Re-placements are paced at 20 a second, guild managers first. The built-in node is never judged this way.

### Silence and observation

Failure reasons are of two kinds (`launchevents.IsSilence`):

- **Silence** — `dispatch_timeout`, `launch_timeout` and `node_lost`: the leader inferred the failure from what it did not hear. Evidence that the launch runs withdraws it (row 14).
- **Observation** — any reason a node reported, such as `crashed`, `exec_failed` or `agent_import_failed`. It stands.

Each placement keeps the last observed reason among its attempts (`LastObservedReason`). When a launch finally fails from silence after an earlier observed failure, the final failure names the observed reason.

The guild manager uses the same rule. A `dispatch_timeout` it records itself, when forge-python's engine hears no answer to a spawn within 60 s, is withdrawn by the launch's own heartbeat, or by a `started` or `ready` event of that launch, as well as by a `recovered` event. A Retry withdraws a silence failure, stopping and starting nothing, only when the failed launch itself runs: the status Forge stores for the agent names that launch, running or starting. An observed failure, `launch_deadline_exceeded` included, still rejects the launch's heartbeats until a Retry.

## Stops and tombstones

A stop taken from intake goes through `Reconciler.ApplyStop`:

- With a placement, the placement becomes a **stopping tombstone** (a row with `state = 'stopping'`, `store.PlacementStopping`) and the stop is sent to its node, naming the launch and generation. A placement never dispatched leaves no tombstone.
- With no placement, every inventory listing of the agent is tombstoned and stopped, so no later reconcile adopts it.
- A stop with no launch id (an older caller; forge-python's `stop_agent` names the launch it tracks) stops the placement the leader holds for the agent, accepted before the stop in queue order, never a launch accepted after it; with no placement, every listing of the agent.
- A refused tombstone write returns an error, and intake redelivers the stop.

A tombstone coexists with a new launch of the same agent. Rows 7 and 8 keep re-sending its stop until an inventory read in this term omits the launch, or the node's lease expires.

On the node, a `StopRequest` carrying `launch_id` and `generation` covers a lower generation, and at the same generation only the same launch (`stopCovers`). A stop with no generation covers every launch of the agent.

## Generations and re-placement

Nothing the Reconciler does goes back through the intake queue. A launch keeps its placement row, launch id and attempt count for its whole life. What changes when it is placed again is its **generation**, a per-agent counter in `agent_generations` that only grows. The leader mints it with `NextAgentGenerationFenced` and raises it to an adopted launch's with `RaiseAgentGenerationFenced`, both under its token.

A new generation is minted when a launch is placed again:

- after an observed failure;
- as `node_lost`;
- on an untried node after `agent_class_not_found` (`placeOnUntriedNode`).

Because `AgentPlacement.Payload` stores the `SpawnRequest`, re-placement only rewrites its `attempt` and `generation` fields. The new generation makes the old launch harmless if it comes back: row 5 stops it, a node drops a spawn whose generation has been overtaken, and status writes are guarded so the higher generation wins the key.

## Stale-dispatch and stale-ack recovery

**`reconcileStaleDispatches`** handles placements stuck in `dispatched` for longer than `AckTimeout` (30s). The inventory decides: a launch listed in any record was acknowledged (the record poll marks it), and one listed nowhere is retried as `dispatch_timeout`.

**`reconcileStaleAcks`** handles placements in `acknowledged` for longer than `LaunchTimeout` (120s). A launch still preparing within `MaxPrepare` renews its acknowledgement through row 12. One still listed past that, or not listed, is retried as `launch_timeout`.

Agent statuses no longer move a placement to running or acknowledged when node records are on. A `failed` status of the placement's launch and generation is still acted on (`reconcileStatuses`). Without records (a reconciler built without `WithNodeRecords`), the status store decides as before.

## Attempt counting and terminal failure

Both stale checks, node loss and every observed failure go through `retryOrFailFrom`:

- **`Attempts >= MaxAttempts` (5)** → `failLaunch`: the placement moves to the terminal `failed` state.
- **`dispatch_timeout` / `launch_timeout`** → the placement waits out its backoff in `retry_wait`, then `processDueRetries` resends the same payload (same launch, same generation) to the node the placement names. A node already running that launch answers it as already running. If the node is no longer registered, the launch is placed again with a new generation.
- **Observed failure or `node_lost`** → a new generation, and the placement goes back to `accepted` in the same row, to be placed on any node once its backoff (`RetryBackoff`: 5s, 15s, 45s, 2m) has passed.

`MarkDispatched` increments `Attempts` on every placement attempt, so every retry is bounded.

## Failed placements

`cleanupFailedPlacements` removes a `failed` placement once it is older than `FailedCleanupAge` (5m), unless an inventory still lists the launch. A listed failed launch keeps its placement so row 19 never adopts it.

## Placements survive the leader

Placements live in the database, in the `placements` table, and the leader's `PlacementMap` is a write-through cache of it. A new leader loads the table at the start of its term, restarts every placement's timers from the takeover, then reads the node records under the takeover wait above. So a failover loses neither in-flight launches nor tombstones; see [Scheduler internals](scheduler-placement/#durable-placements).

## ReconcilerConfig defaults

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

| Field | Default | Governs |
|---|---|---|
| `ReconcileInterval` | 15s | How often the leader runs the full pass. |
| `AckTimeout` | 30s | Max time a placement may sit `dispatched`, unlisted, before it is stale. |
| `LaunchTimeout` | 120s | Max time a placement may sit `acknowledged` before it is stale. |
| `MaxAttempts` | 5 | Placement attempts allowed before a placement is terminally `failed`. |
| `DeadNodeTimeout` | 15s | Unused: node loss is decided by the node's lease. |
| `FailedCleanupAge` | 5m | How long a `failed` placement lingers before removal. |
| `RetryBackoff` | 5s, 15s, 45s, 2m | Least time between the starts of consecutive attempts of one launch (the last entry repeats). |
| `RetryCheckInterval` | 1s | Period of the leader-gated ticker that runs `processDueRetries`. |

### Reasoning about tuning

- **Failover latency for a node** is bounded by the node lease: a dead node's record expires `LeaseTTL` (50s) after its last write, and the next record poll (5s) re-places its launches.
- **`AckTimeout` / `LaunchTimeout`** should exceed your slowest launch path (image pulls, package resolution, cold starts). A launch that is preparing renews its acknowledgement for up to `MaxPrepare`, so a long dependency install does not time out.
- **`MaxAttempts`** is the circuit breaker against permanently broken agent specs.

## Related pages

- [Leader Election](leader-election/) — the database lease and its token.
- [Scheduling & Placement](scheduler-placement/) — `NodeRegistry`, `Scheduler.Schedule`, durable placements and the `SpawnState` machine.
- [Control Plane Transports](control-plane/) — intake and node queues on Redis and NATS.
