# Scheduler & Placement Internals

Every agent spawn in Forge has to answer one question fast and correctly: which node runs this. This page is the SRE-level trace through the three data structures that answer it — `NodeRegistry`, `Scheduler`, `PlacementMap` — and how placements survive a restart or a leader failover.

## NodeRegistry: capacity and health

`scheduler.GlobalNodeRegistry` is a `map[string]*NodeState` behind a single `RWMutex`. It is each replica's live view of worker capacity, and nothing about it is persisted: every replica rebuilds it from the node records it polls every 5s (`RecordPollInterval`, `scheduler/inventory.go`), and from node registrations and heartbeats sent to it over HTTP. A node whose record expired is deregistered at the next poll, except the replica's own built-in node.

Each `NodeState` holds:

```go
type NodeState struct {
    NodeID        string
    TotalCapacity ResourceCapacity // {CPUs, Memory, GPUs int}
    UsedCapacity  ResourceCapacity
    LastHeartbeat time.Time
}
```

**Mutating operations:**

- `Register` sets or updates a node's `TotalCapacity` and stamps `LastHeartbeat`. Re-registering an already-known node is safe and idempotent. The record poll calls it for every node with a record, which keeps `LastHeartbeat` fresh.
- `Heartbeat` refreshes `LastHeartbeat` for a known node and returns `false` if the node isn't in the map. That `false` is the signal the HTTP layer turns into a 404, which in turn tells the node client to re-register.
- `Deregister` deletes the node's entry outright.
- `AllocateCapacity` / `DeallocateCapacity` adjust `UsedCapacity` as agents are placed and removed. Both are **clamped at zero** — a deallocation can never drive `UsedCapacity` negative, which protects the registry from arithmetic drift if dealloc events arrive out of order or are double-processed.

!!! note "Every mutation emits metrics"
    `Register`, `Heartbeat`, `Deregister`, `AllocateCapacity`, and `DeallocateCapacity` all call `recordMetricsLocked` before releasing the lock. This keeps the nodes-registered count and available-slots gauges consistent with the mutex-protected state — there's no separate metrics pass that could observe a torn read.

## Scheduler: most-free placement

`scheduler.GlobalScheduler` wraps the registry and exposes one entry point:

```go
func (s *Scheduler) Schedule(agentSpec protocol.AgentSpec) (string, error)
```

**Reading the request.** CPU and GPU requirements come from `agentSpec.Resources.NumCPUs` / `NumGPUs` (`*float64`, so a nil pointer means "no requirement"). Memory is pulled from `Resources.CustomResources["memory"]` as a `float64` — there's no dedicated `Memory` field on `ResourceSpec`, it rides in the custom-resources map.

**Filtering.** `Schedule` calls `ListHealthy()` to get only nodes whose `LastHeartbeat` is within the health window (see below), then filters that set to nodes whose remaining CPUs, memory, and GPUs are all `>=` the request.

**Scoring.** Among the survivors, the node with the *highest* score wins:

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

!!! warning "This is most-free, not best-fit"
    The name `Schedule` and the docstring vocabulary say "best-fit," but the formula `remMem + remCPUs*1024` rewards nodes with the *most* remaining capacity, not the *tightest* fit. It's a worst-fit / load-spreading strategy: CPUs are weighted into the same scale as memory (raw MB) by multiplying by 1024, so a node with more free CPU cores dominates the score even if its free memory is comparable to a busier node's. The practical effect is that load spreads evenly across the fleet instead of packing tightly onto a few nodes.

**Allocation is immediate.** As soon as a node is chosen, `Schedule` calls `AllocateCapacity` on it before returning. There's no separate confirm step — the capacity is reserved synchronously in the same call that picks the winner, which is what makes concurrent `Schedule` calls safe against double-booking the same slot.

**Failure modes** are two distinct errors, both worth alerting on separately:

| Error | Cause |
|---|---|
| `no healthy nodes available in the cluster` | `ListHealthy()` returned an empty set — the whole fleet is down or unregistered |
| `no node with sufficient capacity [...]` | Healthy nodes exist, but none has enough free CPUs/memory/GPUs |

The whole call is wrapped in a placement-duration telemetry timer, and any error increments a placement-error counter — dashboard on both if you're tracking scheduler health.

### Best-fit selection in practice

```go
agentSpec := protocol.AgentSpec{
    Resources: protocol.ResourceSpec{
        NumCPUs: ptrFloat64(2),
        CustomResources: map[string]float64{"memory": 4096},
    },
}
nodeID, err := scheduler.GlobalScheduler.Schedule(agentSpec)
if err != nil {
    // "no healthy nodes available" or "no node with sufficient capacity"
}
```

## Selectable versus lost

Whether a node can take new work and whether its launches are lost are decided separately:

| Check | Threshold | Effect |
|---|---|---|
| `NodeRegistry.IsHealthy` / `ListHealthy` | `time.Since(LastHeartbeat) < 10s` | Node is selectable by `Schedule` |
| Node record expired (`nodestate.LeaseTTL`, 50s after its last write) | Read at the next record poll | Node is deregistered, and the leader re-places its in-flight launches as `node_lost` |

A node that stops writing its record leaves the scheduler's view within about 10s (the record poll stops refreshing it), but its launches are re-placed only once its lease has expired. By then the node has fenced: after `FenceTimeout` (30s) without a renewal it kills every launch, so a node that was only cut off does not keep running an agent the leader has placed elsewhere. See [Reconciler internals](reconciler-recovery/#node-records).

## PlacementMap: the spawn state machine

`scheduler.GlobalPlacementMap` is a `map["guildID:agentID"]AgentPlacement` behind its own `RWMutex`, and a write-through cache of the `placements` table (see [Durable placements](#durable-placements)). Each `AgentPlacement` carries `GuildID`, `AgentID`, `NodeID`, a `SpawnState`, timestamps for each transition (`AcceptedAt`/`DispatchedAt`/`AckedAt`/`PlacedAt`), an `Attempts` counter, the original `Payload []byte` — the `SpawnRequest` sent again if the spawn needs rescheduling — and the `LaunchID` and `Generation` it runs under. Every placement of an agent gets a generation: intake mints one per new launch, and the reconciler mints a new one each time it places the launch again (`NextAgentGenerationFenced`, a per-agent counter in the `agent_generations` table that only grows, minted under the leader token). Each placement also records the node incarnation it was seen running under (`NodeIncarnation`) and the last observed failure reason among its attempts (`LastObservedReason`).

```mermaid
stateDiagram-v2
    [*] --> accepted: MarkAccepted
    accepted --> dispatched: MarkDispatched
    dispatched --> acknowledged: MarkAcknowledged
    acknowledged --> running: MarkRunning
    accepted --> failed: MaxAttempts exceeded
    dispatched --> failed: MaxAttempts exceeded or terminal failure (FailLaunch)
    acknowledged --> failed: MaxAttempts exceeded or terminal failure (FailLaunch)
    running --> failed: terminal failure (FailLaunch)
    dispatched --> retry_wait: no ack (AckTimeout), MarkRetryWait
    acknowledged --> retry_wait: not running (LaunchTimeout), MarkRetryWait
    retry_wait --> dispatched: backoff passed, resend to same node, same generation (MarkDispatched)
    retry_wait --> accepted: backoff passed, node no longer registered, Replace (new generation)
    dispatched --> accepted: observed failure or node_lost, Replace (new generation)
    acknowledged --> accepted: observed failure or node_lost, Replace (new generation)
    running --> accepted: observed failure or node_lost, Replace (new generation)
    retry_wait --> running: a silence failure the inventory withdraws (Recover)
    failed --> running: a silence failure the inventory withdraws (Recover)
    running --> [*]
```

`MarkDispatched` increments `Attempts`, and resets it to 1 if the placement was previously `failed` or serves another launch — so a new launch doesn't inherit a stale attempt count from an earlier failure cycle.

Nothing goes back through the intake queue. Silence (no inventory listing within `AckTimeout`, or no `running` listing within `LaunchTimeout`) is answered by a resend: after backoff, `resendOrReplace` sends the same payload — same launch id, same generation — only to the node the placement names, if `NodeRegistry.IsRegistered` still knows it; a node that already runs that launch answers it as already running. If the node is gone, the launch is placed again with a new generation. An observed failure (a `failed` status or listing) and a lost node (`node_lost`) are answered by `replace`: `PlacementMap.Replace` puts the placement back to `accepted` in its own row, with no node and a new generation, and the reconciler places it once its backoff has passed. The one failure placed straight away is `agent_class_not_found`: `placeOnUntriedNode` mints a new generation and dispatches the launch to a healthy node it has not been on yet.

### Query helpers that feed the reconciler

The `Reconciler` never scans the map ad hoc; it goes through a fixed set of query helpers, each backing one reconciliation phase:

- **`GetAccepted`** — placements stuck in `accepted` (queued but never dispatched), driving `reconcileAccepted`.
- **`GetStaleDispatches(timeout)`** — `dispatched` placements older than `AckTimeout` (30s) that never got acknowledged, driving `reconcileStaleDispatches`.
- **`GetStaleAcks(timeout)`** — `acknowledged` placements older than `LaunchTimeout` (120s) that never reached `running`, driving `reconcileStaleAcks`.
- **`AgentsOnNode(nodeID)`** — every placement bound to a given node, used to compare a node's inventory with its placements and to re-place a lost node's launches.
- **`GetRetriesDue(now)`** — `retry_wait` placements whose backoff has passed, driving `processDueRetries`.

Two more helpers round out cleanup: `GetFailedOlderThan(age)` for `cleanupFailedPlacements` (failed placements linger for `FailedCleanupAge`, 5 minutes, before being purged — so they're observable before they vanish), and `Find`/`Put`/`Remove` as the raw accessors everything else is built on. Stopping tombstones have their own: `Tombstone`, `AddTombstone`, `FindTombstone`, `Tombstones` and `RemoveTombstone`.

## Durable placements

Placements live in the server's database, in the `placements` table (`guild/store/placement.go`), keyed by guild, agent and launch. The partial unique index `placements_one_live_per_agent` allows one row per agent in a live state (`accepted`, `dispatched`, `acknowledged`, `running`, `retry_wait`). Two other kinds of row share the table:

- **Reserved rows** (`state = 'reserved'`, empty `launch_id`) hold a launch preparation's capacity on a node until an expiry set on the database's clock.
- **Stopping tombstones** (`state = 'stopping'`) record a stopped launch until no inventory lists it. A tombstone coexists with a new launch of the same agent.

`PlacementMap.SetDurable` makes the map a cache of the table: every change is written there first, under the leader token, and the map takes it only if the write commits (`commitLocked`, `scheduler/placement_durable.go`). A write the database refuses, because another replica now holds the lease, leaves the map unchanged and fails the operation that caused it.

**A spawn is acknowledged after its row commits.** Intake mints the launch's generation, writes the `accepted` placement, and only then answers the caller (`agent/server.go`). A crash before the write leaves the request in the intake queue, to be redelivered; a crash after it leaves a row the next leader dispatches. No accepted spawn is lost.

**A new term.** When a replica acquires the leader lease it loads every row into its `PlacementMap` and its reservations into the prepared-placement map (`PlacementMap.Load`), restarting each placement's timers from the takeover, so no launch times out for the time the old leader was gone (`agent/leader_term.go`). It then returns every request an earlier leader took from the intake queue to the queue's head, and starts the reconciler's term. On desktop (SQLite), the first term deletes the rows of the earlier run: the built-in node took its agents down with the server.

**Used capacity** is rebuilt from the in-flight placements and the reservations before every reconcile, so it is the same on whichever replica leads.

## Node control HTTP handlers

Four routes drive the registry of the replica that receives them. They are not the node's liveness: that is its record in the store, which every replica reads.

| Route | Handler | Success | Failure |
|---|---|---|---|
| `POST /nodes/register` | `RegisterNodeHandler` | `201 Created` | Empty/absent `node_id` → `422` |
| `POST /nodes/{node_id}/heartbeat` | `NodeHeartbeatHandler` | refreshes `LastHeartbeat` | Unknown node → `404` |
| `DELETE /nodes/{node_id}` | `NodeDeregisterHandler` | `204 No Content` | — |
| `GET /nodes` | `ListNodesHandler` | JSON array of healthy `NodeState` | — |

The register body is a `NodeRegistrationRequest{node_id, capacity{cpus, memory, gpus}}`. The `404` on heartbeat is load-bearing: it's the signal a node client uses to detect that the registry has forgotten it (for example, after a server restart, or after its record expired and the record poll deregistered it) and re-register from scratch.

### Register and heartbeat in practice

```go
// Register a node with the control plane.
resp, err := client.Post(serverURL+"/nodes/register", "application/json", bytes.NewReader(body))
// 201 Created on success, 422 if node_id is missing.

// Heartbeat every few seconds; a 404 means the registry evicted us.
hbURL := fmt.Sprintf("%s/nodes/%s/heartbeat", serverURL, nodeID)
r, err := client.Do(req)
if err == nil && r.StatusCode == http.StatusNotFound {
    _ = registerNode(ctx, serverURL, body) // re-register from scratch
}
```

`ListNodesHandler` only ever returns nodes that pass the registry's own 10s health check — it's the same `ListHealthy()` the scheduler uses, so `GET /nodes` is an accurate proxy for "what the scheduler can currently place onto," not a raw dump of every node that ever registered.

## Related

- [Reconciler & Recovery](reconciler-recovery/) for the reconciliation passes that consume these query helpers.
- [Leader Election](leader-election/) for the lease whose token fences every placement write.
- [Control Plane Transports](control-plane/) for the Redis/NATS queue mechanics behind dispatch and resend.
- [Quickstart](../getting-started/quickstart/) for standing up a node and watching registration/heartbeat end to end.
