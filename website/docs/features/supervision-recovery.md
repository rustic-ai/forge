# Supervision & Recovery

Agents crash, processes get killed, and worker nodes go dark. Forge assumes all three will happen and recovers from each without operator intervention — locally through a process supervisor, and cluster-wide through a leader-gated reconciler.

Recovery in Forge happens at two layers, and it's important to keep them distinct:

- **Process Supervisor** — owns the OS-level lifecycle of a single agent process on the node it runs on: launch, signal, restart, kill.
- **Reconciler** — owns cluster-level truth: is the node this agent lives on still alive, did a dispatched command ever get acknowledged, did a spawn ever reach `running`.

Together they mean a dead process gets restarted in place, and a lost *node* gets its agents placed again elsewhere — automatically.

## Process Supervisor: OS-level lifecycle

Every worker node runs agent processes under a supervisor. The supervisor is what actually launches the OS process, watches it, and tears it down:

- **Launch** via `exec.CommandContext`, with the child placed in its own process group (`Setpgid`) so it can be torn down as a unit. By default the group is detached, so an agent outlives a client that dies, until the client's next start sweeps it (see [Orphan sweep](#orphan-sweep-at-node-start)); passing `--client-attach-process-tree` instead binds them to the server's own process tree so they exit with it.
- **Stop** via POSIX signals sent to the process group, not just the child PID — this ensures any subprocesses the agent itself spawns are also terminated.
- **Resource limits** applied through cgroups v2 where the runtime supports it (Linux) — a default 512 MB `memory.max`, a 100-`pids.max` cap, and `cpu.max` derived from the spec's CPU request — so a runaway agent can't starve its node.

Forge ships more than one supervisor implementation, selected node-wide (with a bare `process` supervisor as the fallback):

| Supervisor | Selected via | Use case |
|---|---|---|
| `docker` | `--client-default-supervisor docker` / `--default-supervisor docker` | Container isolation, image-based agents |
| `bwrap` | `--client-default-supervisor bwrap` / `--default-supervisor bwrap` | Lightweight sandboxing without a container runtime |

The worker's `ControlQueueHandler` resolves a supervisor through a `SupervisorFactory` keyed by the spawn's organization ID before calling `sup.Launch`. Each org gets its own `DispatchingSupervisor` instance — which keeps working directories and managed-agent bookkeeping isolated per org — but every one of them is built with the same node-wide default kind. The concrete kind for a given agent is chosen by `DispatchingSupervisor` from the node default (`--default-supervisor`) and, when no node default is set, the agent's registry `runtime`, not from any per-org isolation policy.

!!! note
    On the control-plane server, `--client-default-supervisor` configures the in-process node started by `--with-client`. On a standalone worker, the equivalent flag is `--default-supervisor`.

### Local crash recovery

When an agent process dies unexpectedly, the supervisor restarts it in place using exponential backoff — it does not immediately give up, and it does not hammer a process that's failing fast:

| Parameter | Value |
|---|---|
| Base delay | 1s |
| Max delay | 30s |
| Jitter | ±25% |
| Max retries | 10 |
| StableTime | 60s |

If the process stays up for `StableTime` (60s) after a restart, the retry counter resets to zero — a long-lived agent that eventually crashes once gets the full 10 retries again, rather than inheriting exhaustion from a prior incident. Exhausting all 10 retries without reaching stability is a hard failure: the agent is marked failed and is no longer restarted locally.

Graceful shutdown follows the same signal-first discipline as everywhere else in Forge: SIGTERM to the process group first, then SIGKILL if the process doesn't exit in time. This gives the agent a chance to flush state or close connections before it's forced down.

```mermaid
flowchart LR
    A[Agent process] -->|crashes| B{Retry < 10 and\nnot cooling down?}
    B -->|yes| C[Backoff: base 1s,\nmax 30s, ±25% jitter]
    C --> D[Relaunch via\nexec.CommandContext]
    D -->|stable 60s| E[Reset retry counter]
    D -->|crashes again| B
    B -->|no| F[Mark failed]
```

## Orphan sweep at node start

A node restart leaves no orphans (`supervisor/orphans.go`). The process and bubblewrap supervisors write a process record beside each launch's manifest (`<launchfile>.proc`: PID, process group, start time, launch id). At start, before the node writes its first record or launches anything, `SweepOrphans` kills:

- the recorded process, if its start time still matches (a reused PID is never killed);
- members of the recorded process group, when the group is proven to be the launch's: its leader is alive with the recorded start time, or the leader is gone and members remain. Where a process's environment is readable (Linux), it must also carry the launch's id; macOS exposes none, so the group proof alone decides there.

It then removes the node's launch files. `SweepDockerOrphans` removes every container labelled with the node's id (`ai.forge.node`; each container also carries `ai.forge.launch`). Windows has no process groups, so only the recorded process is killed there. The leader then sees the new incarnation's inventory omit the old launches and places them again as `node_lost`.

## Cluster recovery: the Reconciler

Process-level restarts only help while the *node* is alive. If the node itself dies — network partition, host crash, OOM kill of the whole client — every agent placed there needs to be rescheduled onto a healthy node. That's the job of the `Reconciler`, which compares what each node reports it runs with the placements the leader holds.

### Node records: the lease and the inventory

Every node writes one record to the shared store every 5 seconds (`RenewEvery`): Redis key `forge:node:{node_id}`, or a key in the NATS KV bucket `forge-nodes`. The store expires it 50 seconds after the last write (`LeaseTTL`, `nodestate/record.go`). The record carries the node's incarnation (fresh at every start), its capacity, and its inventory: every launch it is preparing or holds, with its state, and every launch it refused because it runs the agent under another launch.

A node that has not renewed for 30 seconds (`FenceTimeout`), or finds its key taken, **fences**: it kills every launch within 3 seconds (`FenceKillBound`), abandons preparations, and lists the killed launches as `fenced` until it receives their stops. Since the lease outlasts the fence, a node cut off from the store has stopped its agents before the leader places them elsewhere. Its epoch rises at the fence, so a spawn that waited in its queue meanwhile, stamped with the older epoch, is dropped (`stale_epoch`) instead of starting a second copy, and the leader resends it with the current stamp if it still stands.

### The reconcile loop

The Reconciler runs on every server replica, but only the replica holding the database's [leader lease](../internals/leader-election/) acts:

```go
case <-recordTicker.C:          // every 5s, on every replica
    r.pollRecords(ctx, false)   // registry refresh; the leader also reconciles changed records
case <-ticker.C:                // every 15s
    if r.elector != nil && !r.elector.IsLeader() {
        continue
    }
    r.reconcile(ctx)
// reconcile runs these passes in order:
r.pollRecords(ctx, true)
r.reconcileStatuses(ctx)
r.reconcileAccepted(ctx)
r.reconcileStaleDispatches(ctx)
r.reconcileStaleAcks(ctx)
r.processDueRetries(ctx)
r.cleanupFailedPlacements()
```

`processDueRetries` also runs on its own ticker, every `RetryCheckInterval` (1s by default), behind the same leader check, so a launch waiting out its backoff in `retry_wait` is resent (or, if its node is gone, put back to `accepted` with a new generation) about a second after the backoff passes rather than on the next 15s tick.

For each node record, the leader compares the inventory with its placements (`scheduler/inventory.go`; the full table is in [Reconciler internals](../internals/reconciler-recovery/#the-reconcile-rows)):

| The inventory shows | The leader |
|---|---|
| The placement's launch, `preparing` or `starting` | Marks it acknowledged |
| The placement's launch, `running` | Marks it running |
| The placement's launch, `failed` | Retries it, or fails it on a terminal reason |
| The placement's launch, `fenced` | Stops it and places it again as `node_lost` |
| Nothing, for a running placement | Fails it as `crashed` |
| A new incarnation without the placement's launch | Places it again as `node_lost` |
| A launch the leader had failed or was retrying for silence | Recovers it: back to running, with a `recovered` event |
| A refusal: the node runs another launch of the agent | Adopts the running launch, with an `adopted` event |
| A lower generation, or the launch on the wrong node | Stops it |
| A launch no placement holds | Adopts it if its guild is live, otherwise stops it |

A node whose record expired has its in-flight launches placed again as `node_lost`, at most 20 a second, guild managers first. A new leader waits until a node has written a record since the takeover, or a full `LeaseTTL` has passed, before judging it.

**The critical detail is the new generation.** Placing a launch again mints the agent's next generation (`NextAgentGenerationFenced`, a per-agent counter in the `agent_generations` table that only grows) and puts the placement back to `accepted` in the same row, with no node and the new generation written into its stored `SpawnRequest`. Nothing goes back onto the global queue `forge:control:requests`. `reconcileAccepted` then schedules it exactly as it would any accepted spawn. If the old node comes back still running the agent, its listed launch carries the lower generation and the leader stops it.

### Silence versus observation

A failure is either **observed** (a node reported it: `crashed`, `exec_failed`, `agent_import_failed`, …) or inferred from **silence**: `dispatch_timeout` (no listing within `AckTimeout`, 30s), `launch_timeout` (not running within `LaunchTimeout`, 120s), or `node_lost`. A silence failure is withdrawn if a node later lists the launch running, and a guild manager's recorded launch error is cleared with it. When a launch finally fails after an earlier observed failure, it names the observed reason.

Silence on a node that is still registered is answered by a resend: after backoff, the same payload, same launch id and generation, goes only to the node the placement names, which answers it as already running if it holds it. Observed failures and `node_lost` are retried in the same placement row with a new generation after backoff. After `MaxAttempts` (5) the placement is terminally `failed`.

### ReconcilerConfig defaults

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

### Placements survive the leader

Placements are rows in the server's database (`placements` table); the leader's `PlacementMap` is a write-through cache, and every write is fenced by the leader lease's token. A server restart or a failover reloads them, so in-flight launches are not lost and a deposed leader's late write is refused.

### Failed placements linger for observability

Once a placement is marked `failed` it isn't deleted immediately. `cleanupFailedPlacements` only removes placements via `GetFailedOlderThan(FailedCleanupAge)`, and `FailedCleanupAge` defaults to 5 minutes, so operators and telemetry have a window to observe the failure. A failed launch some inventory still lists keeps its placement, so it is never adopted.

## Putting it together

```mermaid
sequenceDiagram
    participant Node as Node X
    participant Store as Store (node records)
    participant Reconciler as Reconciler (leader)
    participant DB as placements table
    participant Queue as forge:control:node:<id>

    Node->>Store: record (lease + inventory), every 5s
    Note over Node: node X dies
    Note over Store: X's record expires after 50s
    Reconciler->>Store: poll records, every 5s
    Store-->>Reconciler: X has no record
    Reconciler->>DB: Replace (accepted, no node, new generation, node_lost)
    Reconciler->>Queue: reconcileAccepted schedules and pushes {command: spawn, payload}
    Note over Reconciler: next record of the new node lists the launch
    Reconciler->>DB: MarkRunning
```

The two layers compose cleanly: the Process Supervisor absorbs the common case (a single agent crashing) without ever involving the cluster, while the Reconciler absorbs the rarer, more expensive case (a whole node disappearing) by placing the stored spawn request again, under a new generation, through the ordinary scheduling path.

## Related

- [Scheduling & Placement](distributed-scheduling/) — how `Scheduler.Schedule` picks a node for both first-time spawns and re-placements.
- [Distributed Architecture](../concepts/distributed-control-plane/) — how the control plane, worker nodes, and message broker fit together.
- [Getting Started: Quickstart](../getting-started/quickstart/) — running Forge in single-process vs distributed mode.
