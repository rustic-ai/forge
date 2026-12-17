# Architecture

Forge splits a single binary into two roles — a control plane that decides *where* agents run, and worker nodes that actually run them — connected by a message broker instead of direct RPC. This page is the whole-system mental model: how the CLI, control plane, broker, workers, and the Python bridge fit together.

## Entry point: one CLI, two roles

Everything starts in `forge-go/main.go`, a single Cobra CLI (module `github.com/rustic-ai/forge/forge-go`) with three subcommands: `server`, `client`, and `version`. There is no separate binary per role — `forge server` and `forge client` are the same executable dispatching into different startup paths.

`command/server.go` (`ServerCmd`) parses flags into an `agent.ServerConfig` and calls `agent.StartServer(ctx, cfg)`. `command/client.go` (`ClientCmd`) parses flags into an `agent.ClientConfig` and calls `agent.StartClient(ctx, cfg)`. Both wrap `context.Background()` in `signal.NotifyContext` for `SIGINT`/`SIGTERM` so shutdown is graceful; a startup error logs and exits with `os.Exit(1)`.

```go
cfg := &agent.ServerConfig{
    DatabaseURL:   db,            // default: sqlite://<forge-home>/data/forge.db
    RedisURL:      serverRedis,   // default: embedded miniredis
    Backend:       serverBackend, // "redis" or "nats"
    ListenAddress: serverListen,  // default :9090
    WithClient:    serverWithClient,
    // ...telemetry, client, oauth fields
}
ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
defer cancel()
if err := agent.StartServer(ctx, cfg); err != nil { os.Exit(1) }
```

Persistent flags apply to all three subcommands: `--log-level` (default `info`), `--log-format` (default `text`), and `--forge-home` (base data directory; falls back to `FORGE_HOME` env, then `~/.forge`). `forgepath.Resolve(sub)` derives every other path — the SQLite DSN, the data directory, config file locations — from this one root.

!!! tip
    `forge version` prints Forge Version, Git Commit, Build Date, Go Version, and OS/Arch. The Makefile injects real values via `-ldflags -X`; the in-source defaults (`Version="0.5.0"`, `GitCommit="none"`) only show up in a dev build that skipped `make build`.

## Control plane components

`agent.StartServer` wires up six collaborating pieces that make up the control plane:

| Component | Responsibility |
|---|---|
| **API server** | HTTP surface for node lifecycle: `POST /nodes/register`, `POST /nodes/{node_id}/heartbeat`, `DELETE /nodes/{node_id}`, `GET /nodes`, `GET /healthz`, plus `/rustic/*` and `/manager/*` application routes. |
| **Scheduler** (`scheduler.GlobalScheduler`) | Best-fit placement. `Schedule(agentSpec)` reads requested CPUs/GPUs/memory from `protocol.ResourceSpec`, filters healthy nodes with enough remaining capacity, and picks the node with the highest `remMem + remCPUs*1024` score — a most-free / spread bias, not tight bin-packing. |
| **Node registry** (`scheduler.GlobalNodeRegistry`) | Each replica's in-memory `map[string]*NodeState` tracking `TotalCapacity`/`UsedCapacity` and `LastHeartbeat`, refreshed from the node records every 5s. A node is healthy while `time.Since(LastHeartbeat) < 10s`; a node whose record expired is deregistered. |
| **Placement map** (`scheduler.GlobalPlacementMap`) | Agent → node bindings keyed `guildID:agentID`, each with a `SpawnState` (`accepted → dispatched → acknowledged → running`, `retry_wait` while a launch waits out its backoff, or terminal `failed`), attempt count, generation, and the spawn payload to send again. A write-through cache of the database's `placements` table, which also keeps stopped launches as `stopping` tombstones. |
| **Reconciler** | Leader-gated background loop that compares each node's inventory with the placements and repairs the cluster (see below). |
| **Leader lease** (`leader.DBElector`) | A single-row `leader` table in the database; the replica holding it consumes intake, writes placements and reconciles. |

Spawn requests are accepted in two phases, not placed synchronously. Only the leader consumes intake (`control/intake.go`), one agent's requests in queue order. Its `OnSpawn` checks admission with `AdmitSpawn` (the same launch id is a duplicate; a new one is refused while the placed launch is live), rebuilds the request from the database, mints the launch's generation, marks the placement `accepted`, and acks the caller once that row commits — placement itself happens in a goroutine (`dispatchAcceptedSpawn`) that calls `Scheduler.Schedule`, marks the placement `dispatched`, and pushes the command to the target node's queue. If scheduling or the push fails, the placement reverts to `accepted` so the reconciler retries later.

Every node writes a record to the broker's store every 5s: its lease (expired by the store 50s after the last write) and its inventory, the launches it holds (`nodestate/`). Every replica polls the records; only the replica holding the database's leader lease (`leader.LeaderElector.IsLeader()`, a `DBElector`) acts on them, and runs the full pass every 15s:

```go
case <-ticker.C:
    if r.elector != nil && !r.elector.IsLeader() {
        continue
    }
    r.reconcile(ctx)
// reconcile:
r.pollRecords(ctx, true)         // compare every inventory with the placements; re-place lost nodes' launches
r.reconcileStatuses(ctx)         // act on a failed status of an in-flight launch
r.reconcileAccepted(ctx)         // place accepted launches whose backoff has passed
r.reconcileStaleDispatches(ctx)  // dispatched, listed nowhere after 30s
r.reconcileStaleAcks(ctx)        // acked but never reached "running" after 120s
r.processDueRetries(ctx)         // resend launches whose backoff has passed (also its own 1s ticker)
r.cleanupFailedPlacements()      // drop failed placements older than 5m that no inventory lists
```

When a node's record expires, or its new incarnation no longer lists a launch, the reconciler puts each of its in-flight placements back to `accepted` in its own row with a new generation (`node_lost`), to be scheduled like a fresh spawn — nothing goes back onto the global queue. A listed launch is acknowledged or marked running, a launch of a lower generation or on the wrong node is stopped, and a launch no placement holds is adopted if its guild is live. A failure the leader inferred from silence is withdrawn if a node later lists the launch, so a slow-but-alive worker isn't punished for a merely slow acknowledgment.

!!! note
    A node that stops writing its record stops being schedulable within about 10s, but its launches are re-placed only once its lease expires at 50s. A node that cannot renew for 30s fences first, killing every launch it holds, so a node that was only cut off does not keep running agents placed elsewhere.

## The broker carries placement, not RPC

The control plane never calls a worker directly. Every spawn, stop, and status update travels as a message on a shared broker — Redis (default, using an embedded miniredis if `--redis` isn't set) or NATS (`--backend nats`, using embedded JetStream NATS if `--nats` isn't set). Messages are wrapped uniformly:

```json
{
  "command": "spawn",
  "payload": { "...": "underlying SpawnRequest/StopRequest" }
}
```

There are two queue shapes:

- **Global control queue** `forge:control:requests` — every spawn/stop request lands here first; the leader takes it with `BLMOVE` into a processing list (Redis) or an unacknowledged JetStream fetch (NATS), and acknowledges it only after the write it causes commits.
- **Per-node queue** `forge:control:node:<node_id>` — once the scheduler has picked a node, it `LPUSH`es the wrapped command here; that node's `ControlQueueHandler` is the sole consumer.

```go
func (t *RedisControlTransport) Push(ctx context.Context, queueKey string, payload []byte) error {
    return t.rdb.LPush(ctx, queueKey, payload).Err()
}
func (t *RedisControlTransport) Pop(ctx context.Context, queueKey string, timeout time.Duration) ([]byte, error) {
    res, err := t.rdb.BRPop(ctx, timeout, queueKey).Result()
    if errors.Is(err, redis.Nil) { return nil, nil } // timeout
    // ... res[1] is the payload
}
```

The same transport handle is reused for four otherwise-separate subsystems, which is why `--backend`/`--redis`/`--nats` is a single decision rather than four:

1. **Messaging** (`messaging.Backend`) — the data-plane message bus that carries `protocol.Message` traffic between agents, using Redis ZSETs/PubSub or NATS JetStream streams/KV/core pub-sub.
2. **Control plane** (`control.ControlTransport`) — the spawn/stop queues described above.
3. **Agent status store** (`supervisor.AgentStatusStore`) — a TTL'd key per agent (`forge:agent:status:<guild_id>:<agent_id>`) holding `{state, node_id, pid, timestamp}`, written by the worker (`state="starting"`, 120s TTL, then the supervisor's states), guarded by generation; the reconciler acts on a `failed` status.
4. **Node records** (`nodestate.LeaseStore`) — one key per node (`forge:node:{node_id}`, or the `forge-nodes` KV bucket) holding its lease and inventory, which the reconciler reads.

`natsURL != ""` is the actual switch in `agent/server.go` that moves messaging, control, status and node records all onto NATS together — there's no split-backend mode.

## Worker nodes: the process supervisor and the Python bridge

`forge client` kills whatever its previous run left running (`supervisor/orphans.go`), registers with the server, reports its `--cpus`/`--memory`/`--gpus` capacity, writes its record (lease and inventory) every 5s, sends a heartbeat every 5s, and listens on its own `forge:control:node:<node_id>` queue. A heartbeat that gets `404` (that server's registry has forgotten the node) triggers automatic re-registration.

`ControlQueueHandler.handleSpawn` on the worker: dedupes by (launch id, generation) against what its own supervisor holds (same launch: already running; higher generation held: drop the spawn; lower generation held: stop it first), looks up the agent class in the agent registry, writes its own `starting` status as a guarded distributed ack (dropping the spawn if a higher generation, or a failure of the same generation, holds the key), resolves the guild spec, builds environment variables, and hands off to a **Process Supervisor** (`docker` or `bwrap`, chosen via `--default-supervisor` / `--client-default-supervisor`) that actually launches the OS process via `exec.CommandContext`.

That launched process is where the **Go↔Python bridge** lives. Agent templates in the agent registry (`FORGE_AGENT_REGISTRY`, default `conf/forge-agent-registry.yaml`) declare a `RuntimeType` of `uvx`, `docker`, or `binary`; for `uvx` entries, `registry.ResolveCommand` builds an argv like `uvx --with <FORGE_PYTHON_PKG> ... python -m rustic_ai.forge.agent_runner`, adding a `--with` for each package the registry entry, the guild-wide `FORGE_EXTRA_DEPS`, or the agent's own `forge_extra_deps` asks for. `FORGE_PYTHON_PKG` points at the `forge-python` checkout, and `uv`/`uvx` must be on `PATH` (Forge bootstraps `uvx` itself if it's missing — bundled binary, then `PATH`, then `~/.forge/bin`, then download). The spawned Python process runs `forge-python`'s execution bridge and system agents (notably `GuildManagerAgent`), and talks back to the Go side over a ZeroMQ PAIR socket (`AgentMessagingBridge`, IPC by default, TCP via `--zmq-bridge-mode tcp`) rather than connecting to Redis/NATS directly — so distributed Python agents never need broker credentials of their own.

Supervisor-side crash recovery uses exponential backoff (base 1s, max 30s, ±25% jitter, 10 retries, `StableTime` 60s to reset the counter). Graceful stop sends `SIGTERM` to the process group, polls for exit up to ~5s, then `SIGKILL`.

## Single-process vs. distributed topology

Forge runs the same binary either as one process or as a real cluster.

**Single-process** — `forge server --with-client` starts the control plane and an in-process worker node together, with embedded Redis and a SQLite metastore, all in one OS process:

```bash
FORGE_PYTHON_PKG="$FORGE_REPO_DIR/forge-python" \
"$FORGE_REPO_DIR/forge-go/bin/forge" server \
  --listen :3001 \
  --db sqlite:////tmp/forge-local.db \
  --with-client \
  --client-node-id local-single-node \
  --client-metrics-addr 127.0.0.1:19091

curl -sS http://127.0.0.1:3001/healthz
```

`--client-attach-process-tree` ties spawned agent processes to the server's process tree so everything exits together — a convenience only meaningful in this mode.

**Distributed** — a central `forge server` and one or more separate `forge client` processes, sharing the same Redis (or NATS):

```bash
# Control plane
"$FORGE_REPO_DIR/forge-go/bin/forge" server --listen :3001 --db sqlite:////tmp/forge-server.db

# Separate worker node
FORGE_PYTHON_PKG="$FORGE_REPO_DIR/forge-python" \
"$FORGE_REPO_DIR/forge-go/bin/forge" client --server http://127.0.0.1:3001 --redis 127.0.0.1:6379
```

```mermaid
graph TB
    subgraph "Single-process (forge server --with-client)"
        SP[forge server process]
        SP --> SPAPI[API server + Scheduler + Reconciler]
        SP --> SPRedis[Embedded Redis]
        SP --> SPClient[In-process client / node]
        SPClient --> SPSup[Process Supervisor]
        SPSup --> SPPy[Python agent<br/>uvx + FORGE_PYTHON_PKG]
        SP --> SPDB[(SQLite metastore)]
    end

    subgraph "Distributed"
        CLI1[forge server]
        CLI1 --> API[API server]
        CLI1 --> SCHED[Scheduler + NodeRegistry]
        CLI1 --> RECON[Reconciler]
        CLI1 --> DB[(SQLite / configured DSN)]

        BROKER[(Redis or NATS<br/>forge:control:requests<br/>forge:control:node:*<br/>agent status store)]

        CLI1 <--> BROKER

        N1[forge client node A]
        N2[forge client node B]
        BROKER <--> N1
        BROKER <--> N2
        N1 --> SUP1[Process Supervisor]
        N2 --> SUP2[Process Supervisor]
        SUP1 --> PY1[Python agent]
        SUP2 --> PY2[Python agent]
    end
```

Every additional `forge client` needs the same `--redis`/`--nats` value as the server — the broker is what makes the cluster one cluster, not a shared filesystem or direct network calls between server and client.

## Data plane vs. control plane, and where things attach

Forge keeps two planes distinct even though they can share a transport:

- **Control plane**: node registration/heartbeat (HTTP), node records (lease and inventory, in the broker's store), spawn/stop dispatch (`forge:control:*` queues), placement state (the database's `placements` table, cached in the leader's `PlacementMap`, so a restart or failover loses no in-flight launch), and leader election (the database's `leader` table).
- **Data plane**: agent-to-agent `protocol.Message` traffic carried by `messaging.Backend` (Redis ZSETs/PubSub or NATS JetStream/KV/pub-sub), namespaced per guild, plus the ZMQ bridge that exposes it to Python agent subprocesses.

Attachment points across both planes:

- **Telemetry** is OpenTelemetry-first, configured on the server (`--otel-enabled`, `--otel-mode desktop_sqlite|external_otlp`, `--otel-endpoint`, `--otel-service-name`, `--otel-sqlite-*`). Spans cover queue publish/consume, scheduler placement duration, and placement errors; trace context propagates through `SpawnRequest.TraceContext`.
- **Storage** is the metastore (`--db`, default `sqlite://<forge-home>/data/forge.db`; Postgres for more than one server replica), which also holds placements and the leader lease, plus a data directory (`--data-dir`) for file storage, with an optional `--state-store` (`diskcache`, or `nats` with a NATS backend) in place of the default in-memory state.
- **Secrets** attach at the agent-registry level: each `AgentRegistryEntry` declares required `Secrets`/`OAuth` scopes, and the server exposes `--oauth-token-store memory|keychain` for where OAuth tokens live.

For the reasoning behind best-fit scoring, reconciliation timeouts, and idempotency guarantees, see [Scheduler & Placement](placement-reconciliation/). For how agent processes are launched and supervised on a node, see [Process Supervisors](../features/supervision-recovery/). To get a cluster running locally, start with the [Quickstart](../getting-started/quickstart/).
