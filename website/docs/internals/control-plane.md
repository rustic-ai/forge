# Control Plane Internals

A spawn request travels from a single global queue to a specific process on a specific worker node through an admission check on the server, a generation check on the worker, a guarded distributed ACK, and an accept-then-dispatch handoff that never blocks the caller on scheduling. This page traces that path end to end.

!!! note "Scope"
    This page covers the control-message pipeline: ingest, scheduling handoff, and worker-side launch. For placement algorithms, the reconciler, and node health, see [Scheduler & Placement](scheduler-placement/).

## The two hops

A new spawn crosses exactly two queues; a resend or re-placement by the reconciler crosses only the second:

1. **Global control queue** — `forge:control:requests`. Every new spawn/stop request, from any source (API, GuildManager), lands here first. The reconciler never pushes here: retries and re-placements stay in their placement row.
2. **Per-node queue** — `forge:control:node:<node_id>`. Once the server has picked a node, it pushes the command here, and only that node's `ControlQueueHandler` consumes it. This is also where the reconciler sends a resend (to the node the placement names) and a re-placement (to the node `Scheduler.Schedule` picks).

```mermaid
sequenceDiagram
    participant Caller
    participant GlobalQ as forge:control:requests
    participant Server as IntakeListener (leader)
    participant NodeQ as forge:control:node:<id>
    participant Worker as ControlQueueHandler (worker)
    participant Status as AgentStatusStore

    Caller->>GlobalQ: Push({command:"spawn", payload:SpawnRequest})
    Server->>GlobalQ: Take (kept until acked)
    Server->>Server: AdmitSpawn (same launch id? live launch?)
    Server->>Server: rebuild from the database (org, messaging config, guild_spec)
    Server->>Server: NextAgentGenerationFenced -> SpawnRequest.Generation
    Server->>Server: MarkAccepted (placement row commits), ResponseMode=none
    Server-->>Caller: ack "spawn request accepted"
    Server->>GlobalQ: Ack
    Server->>Server: dispatchAcceptedSpawn (async)
    Server->>Server: Scheduler.Schedule -> nodeID
    Server->>Server: MarkDispatched
    Server->>NodeQ: Push(wrapped command)
    Worker->>NodeQ: Pop
    Worker->>Worker: lease held, stamp current? (else drop: stale_epoch)
    Worker->>Worker: own supervisor holds (launch id, generation)?
    Worker->>Worker: registry.Lookup
    Worker->>Status: PutStatusGuarded("starting", nodeID, generation, TTL 120s)
    Worker->>Worker: build env, sup.Launch
    Worker-->>Status: (later) guarded put, state -> "running"
```

The server never talks to a worker directly. Placement, dispatch, and launch are all queue-mediated, which is what lets the [reconciler](reconciler-recovery/) recover from a lost node by placing the stored payload again, with a new generation, from the placement's own row.

## Intake: leader-only and ordered

Only the replica holding the [leader lease](leader-election/) consumes `forge:control:requests`, and only once its term has started (`IntakeListener.Active`, `control/intake.go`). Requests are taken without being removed for good:

| Transport | Take | Ack (after the handler returns nil) | Redeliver (handler error) | New leader |
|---|---|---|---|---|
| Redis | `BLMOVE` into `forge:control:processing:<owner>` | `LREM` from that list | Back to the queue's head | `Recover` moves every processing list back to the queue's head, in order |
| NATS | `Fetch` without ack | `AckSync` | `Nak` | Unacknowledged messages are redelivered by JetStream |

One agent's requests are applied in queue order by a per-agent worker; other agents' requests don't wait. A request is acknowledged only after its handler returns nil, that is after the write it causes has committed. A handler error, such as a write refused because the lease moved, redelivers the request in place, with that agent's later requests behind it. So a leader that dies mid-request loses nothing: the next leader takes the request again, and admission answers a duplicate as already accepted.

## OnSpawn

`OnSpawn` runs on the leader, for each spawn taken from `forge:control:requests`. It does **not** place the agent synchronously — placement is deferred to a background dispatch step so that a slow or momentarily unhealthy scheduler never blocks the caller.

**Admission.** Before anything else, `OnSpawn` runs `scheduler.AdmitSpawn`. A request with the same launch id as the agent's placement is a duplicate (redelivery or race) and is answered as already accepted, without a second placement; a new launch id while the placed launch is still live is not placed and is not a failure: a newer launch never replaces a live older one by itself. The caller is answered with success and the live launch's id (`SpawnResponse.launch_id`), which the guild manager's engine adopts at once, and, when an inventory lists the live launch, an `adopted` launch event names the refused launch as `replaced_launch_id`. A live launch that is only dispatched or acknowledged is answered with its id and no event; the manager keeps its launch deadline until that launch is reported running. Anything else is admitted and replaces the placement. Launch ids are names, not order: retries and re-placements stay in their placement row and never come back through intake, so admission only compares the request's launch id with the placement's.

**Stopped guilds.** A spawn for a guild that is stopping or stopped is dropped, and the caller gets an error.

**Rebuilt from the database.** The caller's spec is never trusted. The listener sets, from the stored guild (`agent/server.go`):

- `OrganizationID`, from the guild row.
- The guild's **messaging config** (`protocol.MessagingConfig{BackendModule, BackendClass, BackendConfig}`), so the spawned agent's Python runtime constructs the matching backend without querying anything itself.
- `ClientProperties`, replaced with `{guild_spec, organization_id}`: the caller's keys are dropped. The **full `guild_spec`** lets a worker node with no database access hydrate the guild it's launching into.
- The agent spec and dependency profiles from the stored agent row, or, for the guild manager, a spec rebuilt from the stored guild.

So a minimal spawn (`{organization_id, guild_id, agent_spec: {id}, launch_id, generation}`, as an adopted launch carries) dispatches correctly.

**ResponseMode=none.** The listener forces `ResponseMode = none` on the request before dispatch. The synchronous caller is acked once the `accepted` placement row has committed ("spawn request accepted"); if the eventual worker `SpawnResponse` were also delivered on the response transport, the caller would see a duplicate reply.

**Accept-then-dispatch.** The sequence is:

1. Mint the launch's generation with `NextAgentGenerationFenced` and set `SpawnRequest.Generation` (see [Generations](#generations) below). A mint refused because the lease moved returns an error, and intake redelivers the request.
2. `MarkAccepted` with the serialized payload: a fenced write of the `accepted` row to the `placements` table (this is the copy the reconciler places again when a node is lost, with a new generation).
3. Ack the caller, now that the row has committed. The guild manager's `ForgeExecutionEngine` (forge-python) waits 60 s for this answer (`SPAWN_REPLY_TIMEOUT_SECONDS`), longer than a leader failover. With no answer it raises `LaunchFailureError(dispatch_timeout)`, a silence reason, and keeps the launch id tracked: the spawn may still be accepted after a failover, and the launch's own heartbeat withdraws the manager's failure, as a `recovered` event does. A spawn the engine could not push onto the queue (the store is down or unreachable) is no failure, since Forge has learned nothing: the engine keeps the launch id tracked, returns as for a sent spawn, and resends the same spawn, same launch id, in the background every few seconds (backing off to 15 s) until a push succeeds, the agent is stopped, or the guild's launch deadline passes. The manager records no failure meanwhile, and its launch deadline runs as for any launch. A stop, the deadline's included, ends the resends before it is sent. A stop the engine could not push is resent the same way, with no deadline, until a push succeeds or a newer spawn or stop of the agent replaces it: lost, it would leave the agent running. When a resend is answered with the agent's live launch, the reply arrives after `run_agent` returned, so the manager follows that launch from its first heartbeat or launch event.
4. Launch `dispatchAcceptedSpawn` in a goroutine.

The caller's round trip ends at step 3 — scheduling latency, node selection, and queue pushes all happen after the response has already gone out.

## dispatchAcceptedSpawn

This is the async half of the handoff, and it's a three-step chain with a single failure path:

```go
nodeID, err := scheduler.GlobalScheduler.Schedule(agentSpec)
if err != nil {
    // revert: back to accepted, Attempts++, reconciler retries later
}
placementMap.MarkDispatched(guildID, agentID, nodeID)
if err := transport.Push(ctx, nodeQueueKey(nodeID), wrapped); err != nil {
    // revert: back to accepted, Attempts++, reconciler retries later
}
```

- **Schedule** picks a node via best-fit-most-free placement (see [Scheduler & Placement](scheduler-placement/)).
- **MarkDispatched** transitions the placement `accepted -> dispatched`, stamps `DispatchedAt`, and increments `Attempts`.
- **Push** wraps the payload as a `ControlMessageWrapper` and pushes it onto `forge:control:node:<nodeID>`.

If either `Schedule` or `Push` fails, the placement is **not** marked failed outright — it reverts to `accepted` (bumping `Attempts`), which puts it back in the pool the reconciler's `reconcileAccepted` phase will retry on its next 15s tick. Only after `MaxAttempts` (5) does a placement become terminally `failed`. This defers all retry logic to one place — the reconciler — rather than duplicating backoff logic at the dispatch site.

!!! tip "Why revert instead of fail"
    A push failure is very often transient (queue backend hiccup, momentary node registry inconsistency). Reverting to `accepted` costs one reconciler tick; failing outright would require a second recovery path just for dispatch-time errors.

## Worker ControlQueueHandler: handleSpawn / handleStop

Each worker node runs a `ControlQueueHandler` that blocks on its own queue, `forge:control:node:<node_id>`, and never sees a message intended for another node.

### handleSpawn

```go
// Dedupe against this node's own supervisor first.
if held, managed := supervisor.ManagedLaunch(sup, req.GuildID, req.AgentSpec.ID); managed {
    switch {
    case held.Generation > req.Generation:
        h.dropStaleSpawn(ctx, req, held.LaunchID, held.Generation) // stale spawn
        return
    case held.Generation < req.Generation:
        _ = sup.Stop(ctx, req.GuildID, req.AgentSpec.ID) // stop the older generation
    default:
        h.handleAlreadyManaged(ctx, req, orgID, sup, ...) // same launch: already running
        return
    }
}
// ...registry lookup...
written, err := h.statusStore.PutStatusGuarded(ctx, req.GuildID, req.AgentSpec.ID,
    h.launchStatus(req, "starting"), startingStatusTTL) // 120s
if err == nil && !written {
    h.dropStaleSpawn(ctx, req, currentLaunch, currentGeneration) // never launches
    return
}
```

Step by step:

1. **Emit an infra event** so the spawn attempt is observable.
2. **Lease and stamp check.** A spawn sent before a fence or restart never starts. Every spawn the leader sends, resends included, carries a stamp beside its payload, never in it: `node_incarnation` and `node_epoch`, from the node's record the leader last read. The node's epoch rises once when it fences or loses its lease; a new incarnation starts at zero. When the handler runs (not when the spawn is taken from the queue), it checks under the inventory lock that `Fence` also takes that its last successful record write was sent within `FenceTimeout`, and that the stamp names its own incarnation and epoch; the spawn enters the preparing set under the same lock. Otherwise the spawn is dropped with a `stale_epoch` infra event: it started nothing, and the leader resends it with the current stamp ([row 16a](reconciler-recovery/#the-reconcile-rows)) or re-places it ([row 1](reconciler-recovery/#the-reconcile-rows)). A spawn that carries the leader's token but no stamp is refused. Prepare commands are stamped and checked the same way; stops are not, since they name their launch. The exempt built-in node never fences, so its epoch never moves.
3. **Supervisor selection.** A per-org supervisor is selected via `SupervisorFactory`.
4. **Dedupe by (launch id, generation).** The handler asks its own supervisor what it holds for this agent. The same launch and generation is answered as already running: `handleAlreadyManaged` writes that launch's status, guarded, and replies with success. A held higher generation makes this spawn stale and it is dropped. A held lower generation is stopped before the new one starts.
5. **Class lookup.** The agent's `ClassName` is resolved via the `registry.Registry` (loaded from `FORGE_AGENT_REGISTRY` / `conf/forge-agent-registry.yaml`), yielding `RuntimeType`, package/image/executable, dependencies, secrets, network egress, and filesystem mounts.
6. **Distributed ACK, guarded.** The handler writes `state: "starting", node_id: h.nodeID`, with the spawn's launch id and generation, through `PutStatusGuarded` with a **120s TTL**. From here the launch is also listed in the node's inventory as `preparing` or `starting`, which is what the leader reads as the acknowledgement: the next record poll moves the placement to `acknowledged` without re-sending anything. When the store refuses the write because a higher generation, or a failure of the same generation, holds the key, the spawn is dropped without launching (`dropStaleSpawn`): it emits an `agent.spawn.rejected` infra event with reason `stale_generation` and answers with an error. There is no check of which node holds the agent: the generation alone decides.
7. **Env build.** Environment variables are assembled from the (re-hydrated) guild spec, messaging config, and org context. The agent's `forge_extra_deps` is also restored from that re-hydrated spec when the incoming payload carries none — rustic-ai core does not model the field, so it is dropped whenever the Python `GuildManagerAgent` re-serializes a spec to issue the spawn.
8. **Supervisor launch.** `sup.Launch` execs the agent (for `ProcessSupervisor`, typically the Python `rustic_ai.forge.agent_runner` via `uvx`). On success, the handler polls up to 5×100ms for a real PID and returns `SpawnResponse{NodeID, PID}`. If the supervisor refuses because another spawn of the agent won the race to it, the handler deletes its own status, guarded (`clearOwnStatus`), instead of restoring the previous one.

Every status the handler writes — `starting`, `preparing`, `failed`, and the already-running answer — is a guarded put carrying the generation; the supervisor's own `running`, `restarting` and `failed` writes are too (see [Process Supervisors](supervisors/#guarded-status-writes)).

### Commands in order, and refusals

The node's `ControlQueueListener` runs one agent's commands in queue order (`inOrder`, `control/listener.go`). A spawn holds its agent's next command only until its launch is listed in the node's inventory (`Accepted(ctx)`), not for its whole preparation, so a stop taken after a spawn finds the preparation and cancels it.

A spawn the supervisor refuses because it runs the agent under another launch at the same generation is not reported as a failure. The node lists it under `refused` in its [node record](reconciler-recovery/#node-records), naming the running launch, and the leader adopts the running launch. The refusal stays listed until the node receives a stop of the refused launch, or an unscoped stop of the agent.

### handleStop

A `StopRequest` carries `launch_id` and `generation`. It covers a held launch of a lower generation, and at the same generation only the named launch; a stop with no generation covers every launch of the agent (`stopCovers`, `control/inventory.go`). The leader always fills both before it sends a stop to a node: a caller's stop with no launch id stops the launch the leader placed for the agent before that stop, in queue order, or every launch a node lists for the agent when it holds no placement ([Stops and tombstones](reconciler-recovery/#stops-and-tombstones)). For a covered launch, `handleStop` cancels any preparation, resolves the org for the target agent and calls `sup.Stop`, which — per the supervisor's graceful-shutdown contract — signals the process group rather than killing it outright (see [Graceful shutdown](#graceful-shutdown-via-signal-cancelled-contexts) below).

## Generations

Every placement of an agent runs under a **generation**: a per-agent counter in the `agent_generations` table (`guild/store/agent_generation.go`) that only grows. `NextAgentGenerationFenced` is one atomic insert-or-increment returning the new value, in a transaction that first checks the leader token (`guild/store/leader.go`), so only the current leader mints; `RaiseAgentGenerationFenced` raises the counter to an adopted launch's generation. The row is deleted only when the guild is purged. Intake mints one for every new launch, and the reconciler mints a new one whenever it places a launch again (see [Scheduler & Placement](scheduler-placement/)). `AgentPlacement.Generation` carries it on the leader, `SpawnRequest.Generation` carries it to the node, and every status the node writes carries `generation`. A higher generation always wins the status key and always beats a lower one on a node.

## How the persisted guild spec is re-hydrated on every spawn

Worker nodes are intentionally DB-less: they never query a metastore to find out what a guild looks like. Instead, the **entire `guild_spec` is embedded in the control message** by the server's enrichment step in `OnSpawn`, riding inside `ClientProperties` alongside the messaging config. When `handleSpawn` builds the agent's environment, it reads the spec straight out of the message it just received.

This has a direct consequence for recovery: when the reconciler places a lost node's launch again, it sends the serialized `Payload` stored in the `AgentPlacement` — the same request, guild spec and all, with only its attempt and a new generation set. The new node that eventually receives it re-hydrates from that same embedded spec, with no round trip back to any store. Rescheduling therefore needs nothing a first-time spawn doesn't, and node failure does not depend on any node retaining local state about a guild it never persisted in the first place.

## Control message envelope and queue keys

Every message on either queue — global or per-node — is wrapped identically:

```json
{
  "command": "spawn",
  "payload": { "...": "underlying SpawnRequest or StopRequest" }
}
```

| Key | Direction | Purpose |
|---|---|---|
| `forge:control:requests` | any producer → server | Global ingest queue for all spawn/stop requests from callers; the reconciler never pushes here |
| `forge:control:node:<node_id>` | server → one worker | Per-node dispatch queue; only that node's handler pops it |
| `forge:control:response:<request_id>` (Redis) | worker → caller | Response list, one per request, used when `ResponseMode != none` |
| `ctrl.response.<request_id>` (NATS) | worker → caller | NATS subject on the `CTRL_RESPONSES` JetStream stream (60s MaxAge) |

### Response transport: Redis vs NATS

The command envelope is identical on both backends, but the response path differs structurally:

- **Redis** — responses are pushed onto a per-request Redis list keyed `forge:control:response:<request_id>`; the caller `BRPOP`s that key.
- **NATS** — responses are published to a per-request subject `ctrl.response.<request_id>`, carried on a shared `CTRL_RESPONSES` work-queue stream with a 60s `MaxAge`. Control queues themselves (`forge:control:requests`, `forge:control:node:<node_id>`) map onto NATS as `WorkQueuePolicy` streams named `CTRL_<sanitized-key>` with a 5-minute `MaxAge` and `AckSync` per message.

Since `OnSpawn` forces `ResponseMode=none` before dispatch, the response-transport distinction is largely invisible for spawns — the accept-time ack is what the caller actually sees, and the worker's eventual `SpawnResponse` is suppressed rather than delivered. It matters for other request types that don't go through the accept-then-dispatch pattern.

Both backends are selected from a single `--backend redis|nats` flag; see [Messaging](messaging-backends/) for the full Backend interface these queues share transport plumbing with.

## Graceful shutdown via signal-cancelled contexts

Both `forge server` and `forge client` wire lifetime to a `signal.NotifyContext` covering `SIGINT`/`SIGTERM`:

```go
ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
defer cancel()
if err := agent.StartServer(ctx, cfg); err != nil { os.Exit(1) }
```

Cancellation propagates into every long-running loop hung off that context: the `IntakeListener`'s consume loop on the server, the `ControlQueueHandler`'s consume loop on each worker, and the reconciler's ticker. On signal, each loop's blocking take (`BLMOVE`/JetStream pull) unblocks on context cancellation rather than waiting out its timeout, so shutdown is prompt rather than tied to queue polling intervals.

!!! note "Placements survive a restart"
    `GlobalPlacementMap` is a cache of the `placements` table. A server restart, or a leader failover, reloads it at the start of the next term, and requests the old leader took but never acknowledged return to the queue. See [Durable placements](scheduler-placement/#durable-placements).

On shutdown the leader also releases its lease, so another replica takes over within a second.

## Related

- [Scheduler & Placement](scheduler-placement/) — `NodeRegistry`, `Scheduler.Schedule`, `PlacementMap` state machine and durable placements.
- [Reconciler & Recovery](reconciler-recovery/) — node records and the reconcile rows.
- [Messaging](messaging-backends/) — the `Backend` interface and Redis/NATS transports shared by the data plane, control plane, and status store.
