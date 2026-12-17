# Distributed Cluster

Forge scales from a laptop process to a fleet of worker nodes without changing a single agent spec. One or more control-plane servers sharing a database, any number of clients, one shared broker — and the cluster keeps placing, tracking, and repairing agent workloads on its own.

## Architecture

A distributed Forge deployment has four moving parts: one or more control-plane **servers**, the servers' **database** (Postgres for more than one server; it holds guilds, placements and the leader lease), a set of **worker nodes**, and a shared **broker** (Redis or NATS JetStream) that carries control traffic, the node records and the message bus.

```mermaid
flowchart TB
    subgraph Broker["Redis / NATS JetStream"]
        RQ["forge:control:requests"]
        NQ1["forge:control:node:node-1"]
        NQ2["forge:control:node:node-2"]
        NR["node records\nforge:node:{id} / forge-nodes KV"]
    end
    DB[("Database\nplacements, leader lease")]

    Client["API client / GuildManager"] -->|"POST spawn"| Server
    Server["Forge Server\n(NodeRegistry, Scheduler,\nPlacementMap, Reconciler)"] -->|LPUSH/Publish| RQ
    RQ -->|"BLMOVE/Fetch (leader only)"| Server
    Server -->|dispatch| NQ1
    Server -->|dispatch| NQ2
    NQ1 --> W1["Worker node-1\nControlQueueHandler"]
    NQ2 --> W2["Worker node-2\nControlQueueHandler"]
    Server <-->|"placements, leader lease"| DB
    W1 -->|"record every 5s"| NR
    W2 -->|"record every 5s"| NR
    NR -->|"polled every 5s"| Server
```

The server never talks to a worker directly. Every message — spawn requests, dispatch commands, node records — flows through the broker, which means the server and every worker can restart, reconnect, or fail independently. A node's liveness is its record in the broker's store, not a connection to any server, so a server restart or failover changes nothing for the nodes.

## Bringing up the fleet

Start the control-plane server pointed at a shared Redis instance:

```bash
forge server --listen :3001 --redis redis://redis.internal:6379
```

Then bring up worker nodes as separate client processes, each with its own identity and declared capacity:

```bash
# node-1: a beefier box
forge server --with-client \
  --client-node-id node-1 \
  --client-cpus 16 --client-memory 32768 --client-gpus 1 \
  --server http://forge-control:3001 \
  --redis redis://redis.internal:6379 \
  --client-metrics-addr 0.0.0.0:9091

# node-2: a smaller box
forge server --with-client \
  --client-node-id node-2 \
  --client-cpus 4 --client-memory 8192 \
  --server http://forge-control:3001 \
  --redis redis://redis.internal:6379 \
  --client-metrics-addr 0.0.0.0:9091
```

Each client registers itself with the server (`POST /nodes/register`, body `NodeRegistrationRequest{node_id, capacity{cpus, memory, gpus}}`), then heartbeats every few seconds; a `404` on `POST /nodes/{node_id}/heartbeat` makes it re-register. Its liveness, though, is the record it writes to the broker every 5 seconds: its lease, which the store expires 50 seconds after the last write, and its inventory of the launches it holds. Every server replica reads these records. Before writing its first record, a client kills whatever its previous run left running (`supervisor/orphans.go`).

!!! note "Node IDs are stable identities, not ephemeral tokens"
    `--client-node-id` is how the scheduler, the placement map, and the reconciler all refer to a machine. Pick something durable (hostname, instance ID) — reusing an ID across restarts is fine, reusing it across two live machines is not.

### Upgrading the fleet

Nodes run the same Forge version as the servers, or a newer one. Upgrade nodes before or with servers: a server refuses a node that runs an older Forge, with `426 Upgrade Required` naming both versions, and places nothing on it. The refused node logs `Server refused this node` and keeps retrying, so it joins as soon as it is upgraded or the server is rolled back. A refusal doesn't stop agents the older node is already running.

## Capacity-aware best-fit placement

Every worker publishes `TotalCapacity` (CPUs, memory, GPUs) when it registers, and the server tracks `UsedCapacity` as agents land on it. When a spawn request arrives, `Scheduler.Schedule` reads the requested resources off `protocol.AgentSpec.Resources` — `NumCPUs`/`NumGPUs` from `ResourceSpec`, memory from `CustomResources["memory"]` — filters the healthy fleet down to nodes with enough headroom, and picks a winner.

The scoring function is deliberately a **spread**, not a **pack**:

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

The node with the most free memory and CPU (weighted by 1024 to keep CPU headroom meaningfully comparable to memory in MB) wins. In practice this means new agents flow to the emptiest node in the fleet rather than bin-packing onto whichever node happens to already be busy — a deliberate choice that keeps any single node from becoming a hot spot as load grows. `Schedule` fails loudly with `no healthy nodes available in the cluster` if the fleet is empty, or `no node with sufficient capacity [...]` if every healthy node is full.

Placement is asynchronous by design. Only the leader consumes the global queue, and its `OnSpawn` doesn't schedule inline — it checks admission (`AdmitSpawn`: the same launch id is a duplicate, a new one is refused while the placed launch is live), rebuilds the request from the database, mints the launch's generation, `MarkAccepted`s it (a placement row in the database), and acks the caller with "spawn request accepted" once that row has committed. Scheduling happens moments later in a background goroutine (`dispatchAcceptedSpawn`), which calls `Scheduler.Schedule`, `MarkDispatched`s the placement, and pushes the wrapped command onto `forge:control:node:<nodeID>`. If scheduling fails, the placement reverts to `accepted` (bumping `Attempts`) rather than failing the caller — the [Reconciler](#self-healing) retries it on the next tick.

Each `AgentPlacement` moves through a small state machine as the worker picks it up:

```
accepted → dispatched → acknowledged → running
                ↓              ↓
            retry_wait ←───────┘        (no ack / not running in time)
                ├→ dispatched           (backoff passed: resent to same node, same generation)
                └→ accepted             (node no longer registered: new generation)

dispatched / acknowledged / running → accepted   (observed failure, or node_lost: new generation)
retry_wait / failed → running   (a node lists a launch that failed from silence: recovered)
accepted / dispatched / acknowledged / running → failed   (MaxAttempts reached, or a terminal failure)
```

## Self-healing

Nodes die. Processes get killed mid-launch. Messages get delivered to a node that crashes before it can finish spawning. Forge's `Reconciler` repairs all of these by comparing what each node reports it runs with the placements the leader holds. Every replica polls the node records every 5 seconds; the leader acts on them, and also runs a full pass every `ReconcileInterval` (15s by default):

```go
r.pollRecords(ctx, true)
r.reconcileStatuses(ctx)
r.reconcileAccepted(ctx)
r.reconcileStaleDispatches(ctx)
r.reconcileStaleAcks(ctx)
r.processDueRetries(ctx)
r.cleanupFailedPlacements()
```

`processDueRetries` also runs on its own ticker, every `RetryCheckInterval` (1s by default), behind the same leader check, so a launch waiting out its backoff in `retry_wait` is resent (or, if its node is gone, put back to `accepted` with a new generation) about a second after the backoff passes rather than on the next 15s tick.

### Node loss and re-placement

A node's launches are placed again as `node_lost` when its record expires (50s after its last write), or when it restarts and its new incarnation no longer lists them. Re-placements are paced at 20 a second, guild managers first. A node that loses contact with the store for 30s fences first: it kills every launch it holds, so a node that was only cut off doesn't keep running an agent the leader has placed elsewhere.

Re-placement doesn't reconstruct anything, and nothing goes back onto the global queue. It mints the agent's next **generation** (`NextAgentGenerationFenced`, a per-agent counter in the `agent_generations` table that only grows) and puts the placement back to `accepted` in its own row, with no node and the new generation written into its stored `SpawnRequest`. It then re-enters the same accepted → dispatched pipeline and lands on the best-fit node in the *current* fleet; a node whose record expired has been deregistered.

### What the inventory settles

Each node's inventory is compared with the placements (`scheduler/inventory.go`):

- a listed launch is acknowledged (`preparing`, `starting`) or marked running;
- a launch listed as `failed` is retried, or failed for good on a terminal reason;
- a running placement the node no longer lists has crashed;
- a launch of a lower generation, or on a node other than its placement's, is stopped;
- a launch no placement holds is adopted if its guild is live, otherwise stopped.

A dispatched placement no inventory lists within `AckTimeout` (30s), or one not running within `LaunchTimeout` (120s), has failed from silence (`dispatch_timeout`, `launch_timeout`). Silence is answered by a resend: the same payload, same launch id and generation, goes after backoff only to the node the placement names; if that node is no longer registered, the launch is placed again with a new generation. If a node later lists the launch running, the failure is withdrawn (a `recovered` event). An observed failure is retried in the same placement row with a new generation after backoff. Placements only become terminally `failed` after `MaxAttempts` (5) attempts, and even then they aren't deleted immediately — `cleanupFailedPlacements` leaves them visible for `FailedCleanupAge` (5m) so operators and telemetry can observe the failure before it's swept away.

| Config field | Default | Purpose |
|---|---|---|
| `ReconcileInterval` | 15s | Tick frequency of the full reconcile pass |
| `AckTimeout` | 30s | How long a `dispatched` placement waits for an inventory listing |
| `LaunchTimeout` | 120s | How long an `acknowledged` placement waits to be running |
| `MaxAttempts` | 5 | Attempts before a placement is marked `failed` |
| `FailedCleanupAge` | 5m | How long `failed` placements linger before cleanup |
| `RetryBackoff` | 5s, 15s, 45s, 2m | Least time between the starts of consecutive attempts of one launch; the last entry repeats |
| `RetryCheckInterval` | 1s | How often launches waiting out a backoff are checked (`processDueRetries`) |

| Node setting (`nodestate/record.go`) | Value | Purpose |
|---|---|---|
| `RenewEvery` | 5s | How often a node writes its record |
| `LeaseTTL` | 50s | How long the store keeps a record after its last write |
| `FenceTimeout` | 30s | Time without a renewal before a node kills its launches |

### Duplicate spawns and generations

Because resends and re-placements both exist, a spawn command can in principle be delivered more than once, or an old launch can outlive its replacement on a node that came back. Forge settles this by generation, not by node. Every spawn carries its launch id and the generation the leader minted for this placement, and the worker's `ControlQueueHandler` checks both:

```go
if held, managed := supervisor.ManagedLaunch(sup, req.GuildID, req.AgentSpec.ID); managed {
    switch {
    case held.Generation > req.Generation:
        h.dropStaleSpawn(ctx, req, held.LaunchID, held.Generation) // stale spawn
        return
    case held.Generation < req.Generation:
        _ = sup.Stop(ctx, req.GuildID, req.AgentSpec.ID) // stop the older generation first
    default:
        h.handleAlreadyManaged(ctx, req, orgID, sup, ...) // same launch: already running
        return
    }
}
// later: the first status write is guarded
written, err := h.statusStore.PutStatusGuarded(ctx, req.GuildID, req.AgentSpec.ID,
    h.launchStatus(req, "starting"), startingStatusTTL)
if err == nil && !written {
    h.dropStaleSpawn(ctx, req, currentLaunch, currentGeneration) // never launches
    return
}
```

Every status write in the `AgentStatusStore` (Redis or NATS KV) is guarded: a higher generation always wins the key, and with the same generation a `failed` status is never replaced by a non-failed one. So when a higher generation already holds the key — on this node or any other — the spawn is dropped without launching, with an `agent.spawn.rejected` infra event (reason `stale_generation`). Together with `AdmitSpawn` on accept, `MarkDispatched` attempt counting, and the leader stopping any listed launch of a lower generation, this is what makes it safe for the reconciler to resend on silence and re-place on failure.

## HA control plane

The server itself can run as multiple replicas for availability, but placement decisions must have exactly one writer — otherwise two replicas could both re-place a lost node's agents. The leader is the replica holding the lease in the database's `leader` table (`scheduler/leader/db_elector.go`): a 15s lease, renewed every 5s, that followers try to acquire every second. Each acquisition raises the lease's token, and every placement write checks that token in the same transaction, so a deposed leader's late write is refused.

Run every replica against the same Postgres database and broker, and give each one an address the others can reach:

```bash
# on each of three replicas
forge server --listen :3001 \
  --db postgres://forge:secret@db.internal:5432/forge \
  --redis redis://redis.internal:6379 \
  --manager-api-base-url http://10.0.0.1:3001
```

`--manager-api-base-url` is the address written into the lease as `api_address`; followers forward the routes that decide placements (relaunch, retry, app upgrades, launch preparations) there. Without it, a replica derives `http://127.0.0.1:<port>` from `--listen`, which the other replicas cannot reach. Guild managers don't call that address: each node gives the guild managers it starts its own `--server` address, so point nodes at a load balancer over the replicas, and any replica serves the managers. SQLite cannot be shared by replicas: on SQLite a server takes the lease unconditionally.

Only the leader consumes the global control queue and runs the reconciler; the others keep serving the API, poll the node records into their own registries, and forward what only the leader decides, answering `503` with `Retry-After` while no leader is live. Placements are rows in the database, so a leader handoff loses nothing: the new leader loads them, returns any request the old leader took but never acknowledged to the queue, and waits for each node to write a fresh record (or for 50s to pass) before judging it.

## Fleet observability

Every server and worker in the cluster emits OpenTelemetry metrics and spans through the shared `telemetry` package, and each worker additionally exposes its own metrics endpoint so you can see per-node resource pressure without going through the control plane.

Point the whole fleet at an external OTLP collector:

```bash
forge server --listen :3001 --redis redis://redis.internal:6379 \
  --otel-enabled \
  --otel-mode external_otlp \
  --otel-endpoint http://otel-collector:4318 \
  --otel-service-name forge-server
```

Each worker client serves its own Prometheus text endpoint (and health checks) on `--client-metrics-addr`:

```bash
curl http://node-1:9091/metrics    # forge_node_cpu_utilization, forge_node_ram_bytes, ...
curl http://node-1:9091/healthz    # {"status":"ok"}
curl http://node-1:9091/readyz     # {"status":"ready"}
```

Cluster-relevant metrics to dashboard:

| Metric | What it tells you |
|---|---|
| `forge_nodes_registered_total` | Fleet size over time |
| `forge_node_version_refusals` | Registrations refused because a node runs an older Forge than the server |
| `forge_available_agent_slots` | Remaining placement headroom across the fleet |
| `forge_scheduler_placement_duration_seconds` | Placement latency (fine-grained sub-second buckets) |
| `forge_scheduler_placement_errors` | Failed-to-place spawns (capacity exhaustion, empty fleet) |
| `forge_agent_evictions` | Defined but no longer incremented: it counted heartbeat-based dead-node evictions, which are gone |
| `forge_node_cpu_utilization`, `forge_node_ram_bytes`, `forge_node_disk_free_bytes` | Per-node resource pressure, sampled by each worker |
| `forge_queue_depth` | Backlog on `forge:control:requests` / per-node queues |

The main API server also serves `/metrics` on its own listen address for control-plane-side metrics (queue depth, API request rates, scheduler timings), independent of the per-node client endpoints.

!!! tip "Desktop sqlite-otel for local debugging"
    For a single-box trial of the cluster wiring, `--otel-mode desktop_sqlite` (the default when `--otel-enabled` is set) launches a bundled sqlite-otel sidecar and queries it back through `/rustic/observe/guilds/:guild_id/messages/:msg_id/spans` — no external collector required. Switch to `external_otlp` once you're running real worker nodes so all of them ship into one place.

## Related pages

- [Quickstart](../getting-started/quickstart/) — bring up a single-process Forge server before scaling out.
- [Messaging Backends](../concepts/messaging-protocol/) — Redis vs. NATS JetStream as the shared broker.
- [Telemetry & Metrics](../features/telemetry/) — full metric reference and OTLP configuration.
