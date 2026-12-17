# Distributed Deployment

A single `forge server --with-client` process is fine for a laptop. A real cluster is one or more control-plane `server` replicas sharing a database, and one or more `client` worker nodes, all sharing one message broker — this page covers how to stand that up, size it, and keep it available.

## Topology

Forge's distributed mode splits the binary's two roles across processes:

- **`forge server`** runs the control plane: HTTP API, metastore, `NodeRegistry`, `Scheduler`, `PlacementMap`, and the leader-gated `Reconciler`.
- **`forge client`** runs a worker node daemon: it registers its capacity with the server, writes its lease and inventory to the broker's store every 5 seconds, listens on its own dispatch queue, and launches agent processes through a supervisor.

Both sides talk to each other only through the broker (Redis or NATS JetStream) and the node-registration HTTP endpoints — there is no direct RPC for placement.

### Dependency and model endpoint reachability

The control plane materializes a selected dependency profile into the agent
spec, but the spawned agent process opens the connection to an LLM provider.
Consequently, every eligible worker must be able to resolve and reach the
profile's endpoint. A URL such as `http://localhost:55262/v1` refers to the
worker or agent container where the request originates, not to the Forge
control-plane host.

Use service DNS or another routable address for shared inference services, and
provide the same dependency profile keys to the server and clients through
their `--dependency-config` options. When supervisors create a separate network
namespace, explicitly configure service routing or a host gateway. See
[Rustic UI with External Forge](rustic-ui-external-forge.md) for the hosted UI
ownership and security boundary.

```mermaid
flowchart LR
    subgraph Control Plane
        API[HTTP API<br/>/nodes/register, /heartbeat]
        DB[(Database<br/>placements, leader lease)]
        SCHED[Scheduler + NodeRegistry]
        RECON[Reconciler<br/>leader-gated]
    end
    subgraph Broker[Redis or NATS]
        GQ[forge:control:requests]
        NQ1[forge:control:node:worker-1]
        NQ2[forge:control:node:worker-2]
        NR[node records]
    end
    subgraph Worker Nodes
        W1[forge client worker-1]
        W2[forge client worker-2]
    end

    API --> SCHED
    SCHED --> GQ
    GQ --> SCHED
    SCHED --> NQ1
    SCHED --> NQ2
    NQ1 --> W1
    NQ2 --> W2
    W1 -. record every 5s .-> NR
    W2 -. record every 5s .-> NR
    NR -. polled every 5s .-> RECON
    RECON --- DB
    RECON -. stop, resend or re-place .-> NQ2
```

## Start the server and worker nodes

Run the control plane on one host, and one `client` per worker host, all pointed at the same broker.

```bash
# Control plane
./bin/forge server --listen :3001 --db sqlite:////tmp/forge-server.db

# Worker node 1 (separate host/process)
FORGE_PYTHON_PKG=/opt/forge/forge-python \
./bin/forge client \
  --server http://control-plane.internal:3001 \
  --redis redis.internal:6379 \
  --node-id worker-1 \
  --cpus 8 --memory 16384 --gpus 0

# Worker node 2
FORGE_PYTHON_PKG=/opt/forge/forge-python \
./bin/forge client \
  --server http://control-plane.internal:3001 \
  --redis redis.internal:6379 \
  --node-id worker-2 \
  --cpus 16 --memory 32768 --gpus 1
```

`--node-id` defaults to the machine hostname if omitted. `FORGE_PYTHON_PKG` must point at `forge-python` on every worker host — it's how the client resolves and launches the agent runtime via `uvx`.

Under the hood, a client node:

1. Registers itself with `POST /nodes/register` (`NodeRegistrationRequest{node_id, capacity{cpus, memory, gpus}}`), returning `201 Created`.
2. Kills whatever its previous run left running (`SweepOrphans`, and `SweepDockerOrphans` for containers labelled with its node id).
3. Writes its record — lease and inventory — to the broker's store every 5 seconds: Redis key `forge:node:{node_id}`, or the NATS KV bucket `forge-nodes`. This record, not the heartbeat, is what tells the leader the node is alive and what it runs.
4. Sends `POST /nodes/{node_id}/heartbeat` on an interval, which refreshes that server's `NodeState.LastHeartbeat` and ready dependency profiles.
5. Listens for spawn/stop commands on its own queue, `forge:control:node:<node_id>`.

!!! note "404 triggers re-registration"
    If a heartbeat gets a `404`, that server's registry has forgotten the node (after a restart, or after the node's record expired) and the client re-registers from scratch rather than retrying the stale heartbeat.

## Share the apps folder

A node reads an installed app's files (its agent classes and its package locks) from its apps folder: `FORGE_APPS_DIR`, or `apps` under the node's own Forge home when unset. Installing an app writes it to the server's apps folder only; nothing copies it to a standalone node. So the servers and every standalone node must mount the same apps folder (a shared volume or network file system) and set `FORGE_APPS_DIR` to it on each:

```bash
# On every server replica and every worker node
export FORGE_APPS_DIR=/mnt/forge-apps
```

A node that has no copy of an app, or a copy that doesn't match the installed one, can't prepare its agents. Launch preparation then tries another capable node, and when none is left it fails the agent's environment with the cause `forge_misconfigured` and a message naming the app and its version ("This machine has no copy of ai.example.echo 1.0.0") and the node's id.

Each node can also use its own package index (`UV_DEFAULT_INDEX`, `UV_INDEX`). When the index a node uses serves a package file other than the one the app is locked to, uv reports a hash mismatch, and the node fails the environment with the cause `package_mismatch`. Launch preparation tries another capable node for that cause too, since another node's index may serve the locked file, and fails the agent's environment, final, only when none is left. Give every node the same index, or mirrors that serve PyPI's files unchanged.

## Share the log store

Nodes write agents' output and preparation units' output to a log store, and any server replica reads an agent's lines from it, whichever node ran the launch and whether or not that node is still up. Set `FORGE_LOG_STORE` to the same location on every server replica and every node: a folder (a path or a `file://` URL on a shared volume, mounted at the same path everywhere) or an `s3://` bucket and prefix. Without it, each process uses `logs` under its own Forge home, which only a single-machine deployment shares.

```bash
# On every server replica and every worker node
export FORGE_LOG_STORE=s3://forge-logs/prod?region=eu-west-1
# or a shared mount
export FORGE_LOG_STORE=/mnt/forge-logs
```

S3 credentials come from the usual AWS environment, as the filesystem's do; settings such as `region` or `endpoint` go in the URL's query. A node announces the location, without its query, in its `log_store` capability; when it differs from the server's, an agent's lines read `store_mismatch` and the server logs both locations. A node that can't open the store runs without the capability (its agents' lines read `not_supported`); a server that can't open it doesn't start. The leader removes what is older than 7 days, hourly.

A node scrubs each line before it leaves the machine, and lines are stored scrubbed. It names its own folders and ids: its Forge home becomes `<forge-home>`, an environment's folder under it (`envs/<32 hex>` or `envs/platform-<32 hex>`) becomes `<env>`, and the chat's and the agent's ids become `<chat-id>` and `<agent-id>`, also inside a path. It then replaces with `<secret>` the values it injected as secrets, and strings that look like secrets: Bearer and Basic credentials, credentials in a URL, the value of a secret-named pair (`api_key=…`, `"token": "…"`, a URL's `sig=`), hex runs of 32 or more characters, and long runs of 24 or more characters that mix letters and digits. Paths and URLs are kept: in a path, and in a URL up to its `?` or `#`, each segment is judged alone, so only a long random segment is removed, while a query or fragment is judged whole. A traceback reads `File "<forge-home>/envs/<env>/lib/python3.13/site-packages/…/agent.py"`. A secret that is a short path segment, such as some webhook keys, is kept, unless a secret name or URL credentials catch it. Email addresses and paths outside the Forge home stay in the lines; Studio replaces them when it builds a report.

## Identity headers

Outside local identity mode (`FORGE_IDENTITY_MODE` other than `local`), Forge reads the caller's identity from two headers: `X-Forge-Effective-User` and `X-Forge-Effective-Org`. A request without them is refused with `403`. A body or query that names another user or organization than the headers (`user_id`, `org_id`, `organization_id`, `requested_by`) is refused with `403` too; one naming the same user and organization, as older clients send, is accepted. A hosted front end must therefore set both headers on every request it sends to Forge, from the signed-in user and the organization they act in, and strip every `X-Forge-*` header a client sent.

In local identity mode, as Studio runs Forge, every request is the local user's in the local organization, whatever headers it carries.

### The organization admin role

A front end vouches for an organization admin with `X-Forge-Effective-Role: org_admin`, sent for a user whose role in the organization named is Owner or Manager, and for no other role. Nothing but the network attests these headers, and a front end that predates the role header would pass a browser's copy through, so Forge honours it only when the server runs with:

```bash
export FORGE_TRUST_ROLE_HEADER=1
```

Set it once the front end strips every client-supplied `X-Forge-*` header. Without it, no hosted request holds the role. The role decides for the organization; it opens no one else's chat.

### Guild membership and permissions

A guild is open to its creator and its members, which the creator adds and removes with `POST` and `DELETE /catalog/guilds/{guild_id}/users/{user_id}`; the creator is never removed. Every guild-scoped route names a permission from one table in Forge, and the sockets included answer `404` to anyone who can't open the guild. Members may read the chat and write its files and boards; acting on a guild (relaunch, retry, stop, remove an agent, update the chat, add or remove members, delete) is the creator's alone: a member gets `403` with a body naming the permission, `{"detail": "…", "permission": "guild.retry"}`. The guild lists take the caller: `GET /catalog/users/{user_id}/guilds/` accepts only the caller's own id, and `GET /catalog/organizations/{organization_id}/guilds/` lists only the guilds the caller may open.

Forge tells the front end what the caller may do: `GET /api/guilds/{id}` returns `permissions` and `GET /api/me/permissions` the organization's (`org.effects.manage` for an organization admin). They list only what this Forge accepts now, so hosted Forge leaves out `guild.delete` and `guild.update`, which it answers with `501`. Each replica works them out per request from the shared database and the identity headers, so all replicas agree; a follower forwards relaunch, retry and updates to the leader with the headers intact, and the leader checks again. See [Who may open or act on a chat](../reference/http-api.md#who-may-open-or-act-on-a-chat).

These rules are stricter than earlier releases: a client that sent another user's or organization's id in a body, a user who could open a chat they weren't a member of, or one who listed another user's chats, is now refused. List them in the release notes for hosted operators.

### Effect agreements

An agent that does something outside the chat window, such as keeping a browser profile, starts only once its guild's owner, or the organization, has agreed to it (see [Effects and agreements](../reference/http-api.md#effects-and-agreements)). Agreements are rows in the shared database (`dependency_effect_agreement`), so an organization admin's agreement given through one server replica covers a launch through another, and two replicas recording the same agreement at once end with one row (a partial unique index on the active rows, which works on Postgres and SQLite). Every replica evaluates an implementation's newest declaration from the same database, so all give the same answer. Only an organization admin may agree for the organization: on hosted Forge that needs `X-Forge-Effective-Role: org_admin` and `FORGE_TRUST_ROLE_HEADER=1`.

A Forge without its built-in node is **hosted** for effects, whatever its identity mode: it lists each effect's hosted wording, and refuses a desktop-only effect (a `headless: false` browser profile, which would open a window on the server) with reason `effect_unavailable_here`. Intake checks every spawn request against the stored guild, so a node that sends its own spawn can't start an agent that isn't agreed to; a re-placement after a lost node, or a retry on another node, of a launch already accepted is not checked again.

Effects are a field of Forge 0.11.0: an app or implementation that declares them requires `forge >= 0.11.0`, and an older replica leaves such an implementation version out of its catalog. Upgrade every replica before publishing them.

### Implementation versions and releases

Each launch is bound to the stored version of a profile's implementation that fits its agents' locks (see [Dependency profiles and implementation versions](../reference/http-api.md#dependency-profiles-and-implementation-versions)), and the stored guild records it in `implementation_version`. On hosted Forge:

- **Keep every released implementation version.** A chat of an older app version may be bound to an older implementation version; removing it leaves that app version with no version that fits.
- **Upgrade the servers together, never rolling.** A replica from before this release neither chooses versions nor writes `implementation_version`; a replica from this release reads a stored spec without it as its profile's saved version.
- **Release in order.** Upgrade the servers, then add the new implementation versions alongside the old ones, then update the apps. Installing an app runs no fit check, so an app version installed before the implementation version it fits is stored shows a dependency requirement with no fitting version at launch until that version is stored and has passed its checks.
- **Where versions are checked.** The leader runs the checks for new versions; any replica answers a profile or binding change with its fit check. Every replica and node reads locks from the shared apps folder, and a lock it can't read fails the launch with the cause `forge_misconfigured`.

## Declaring node capacity

Capacity flags tell the scheduler what a node can hold, and the scheduler will never place more work on a node than its declared capacity allows:

| Flag | Meaning | Consumed as |
|---|---|---|
| `--cpus` | Node's total CPU count | `ResourceCapacity.CPUs` |
| `--memory` | Node's total memory, in MB | `ResourceCapacity.Memory` |
| `--gpus` | Node's total GPU count | `ResourceCapacity.GPUs` |

(The single-process `server --with-client` variants of the same flags are `--client-cpus`, `--client-memory`, `--client-gpus`.)

Placement is driven entirely by these numbers. `Scheduler.Schedule` reads the requested resources off the `AgentSpec` (`ResourceSpec.NumCPUs` / `NumGPUs`, plus `CustomResources["memory"]`), filters to healthy nodes with enough *remaining* capacity, and picks the node with the highest score:

```go
score := remMem + (remCPUs * 1024)
```

That's a **most-free / worst-fit** bias, not bin-packing: Forge spreads load onto the emptiest node rather than tightly filling one node first. If no node has enough headroom you get `no node with sufficient capacity [...]`; if the fleet is empty (or every node is unhealthy) you get `no healthy nodes available in the cluster`. On a successful match, capacity is immediately debited via `AllocateCapacity` and released again when the placement clears.

!!! tip "Size for burst, not steady state"
    Because scoring favors the most-idle node, a fleet of similarly-sized nodes will fan work out evenly. If you mix small and large nodes, expect the large ones to absorb a disproportionate share until they're the tightest fit too.

## Choosing a broker: Redis vs NATS

Both messaging, the control plane, and the agent status store share one transport, selected with `--backend`:

```bash
# Redis (default) — either flag works, --redis just overrides the address
./bin/forge server --backend redis --redis redis.internal:6379

# NATS
./bin/forge server --backend nats --nats nats://nats.internal:4222
```

| | Redis | NATS |
|---|---|---|
| Control queues | Redis Lists (`LPUSH`; nodes `BRPOP`, intake `BLMOVE` + `LREM`) | JetStream work-queue streams (`CTRL_<key>`, `AckSync`, 5m MaxAge) |
| Node records | `forge:node:{node_id}`, `SET ... PX` | `forge-nodes` KV bucket, per-message TTLs |
| Messaging history | Per-topic ZSET + direct-lookup string cache | JetStream stream + per-namespace KV bucket |
| Live delivery | `PUBLISH`/`PubSub` | Core NATS pub/sub |
| Selector | `--backend redis` (default) | `--backend nats`, `--nats nats://...` |
| Embedded fallback | miniredis on `--embedded-redis-addr` (default `127.0.0.1:6379`) if `--redis` omitted | embedded JetStream NATS on `--embedded-nats-addr` if `--nats` omitted |

The switch that actually matters in `agent/server.go` is whether a NATS URL is present: `natsURL != ""` selects the whole NATS stack — messaging, control-plane queues, node records and the agent status store all move to NATS together. There's no way to run messaging on NATS while control stays on Redis.

!!! warning "An external NATS server must be 2.11 or later"
    The NATS agent status store keeps statuses in the `agent-status` KV bucket with JetStream per-message TTLs: it creates or updates the bucket with `LimitMarkerTTL` (which allows per-message TTLs) and a 300s bucket TTL. That needs NATS server 2.11 or later, and the store refuses an older server with an error naming its version. Per-message TTLs are whole seconds; a shorter TTL is rounded up.

Every `forge client` must be started with the same `--backend`/`--redis`/`--nats` coordinates as the server — a worker pointed at the wrong broker will register and heartbeat, but never see its dispatch queue.

## High availability

### Leader election

Only one server replica decides placements at a time: the one holding the lease in the database's single-row `leader` table (`scheduler/leader/db_elector.go`, `guild/store/leader.go`). It alone consumes the global control queue, writes placements and runs the reconciler. The broker plays no part in election, so Redis and NATS deployments elect the same way.

| Setting | Value |
|---|---|
| Lease TTL, on the database's clock | 15s |
| Leader renews | every 5s |
| Followers try to acquire | every 1s |
| Leader stops deciding | 10s after its last successful renewal |

Each acquisition raises the lease's token, and every placement write checks the token in the same transaction, so a deposed leader cannot overwrite its successor. A leader shutting down releases the lease, so a follower takes over within a second.

Run multiple control-plane replicas against one Postgres database:

```bash
# Server replica 1
./bin/forge server --listen :3001 \
  --db postgres://forge:secret@db.internal:5432/forge \
  --redis redis.internal:6379 \
  --manager-api-base-url http://10.0.0.1:3001

# Server replica 2
./bin/forge server --listen :3001 \
  --db postgres://forge:secret@db.internal:5432/forge \
  --redis redis.internal:6379 \
  --manager-api-base-url http://10.0.0.2:3001
```

- **`--db` must be Postgres.** On SQLite a server takes the lease unconditionally, since it assumes it owns the database file. Schema migration on Postgres runs under an advisory lock, so replicas can start together.
- **`--manager-api-base-url` must be reachable from the other replicas.** It is written into the lease as the leader's `api_address`. Followers forward to it the routes that decide placements or use what only the leader holds in memory (relaunch, retry, app upgrades, launch preflights and their secret and OAuth actions, launch preparations, the launch from a blueprint, and OAuth authorization and its callback), under `/rustic` as well, and answer `503` with `Retry-After` when no leader is live. Preflights and preparations live in the leader's memory: after a leader change, polling a preparation answers `404`, launching from it or preparing again with its preflight answers `412`, and the new leader deletes the reservations of preparations it doesn't hold. Without the flag, a replica derives `http://127.0.0.1:<port>` from `--listen`. Guild managers don't call that address: each node gives the guild managers it starts its own `--server` address, so point nodes at a load balancer over the replicas, and any replica serves the managers.

There is no Raft or Redis election any more, and no CLI flag to choose one. A program embedding the server with `ServerConfig.LeaderElectionMode = "raft"` gets an error at start (`agent/server.go`).

### Placements are durable

Placements are rows in the database (`placements` table), and the leader's `PlacementMap` is a cache of them:

- A spawn is acknowledged to its caller only after its placement row commits; a crash before that leaves the request in the queue, to be taken again.
- A new leader loads every placement, returns any request the old leader took but never acknowledged to the queue, and waits until each node has written a fresh record (or 50s have passed) before judging it.
- A lost worker's launches are **placed again in their own placement rows**, with a new generation, as `node_lost` — never back through the global queue (`forge:control:requests`) — and scheduled like a brand-new spawn.
- Silence (no inventory listing within `AckTimeout`, not running within `LaunchTimeout`) is answered by resending the same launch and generation to the same node; a node that is no longer registered, or an observed failure, gets a new generation instead.

See [Reconciliation & Failure Recovery](../concepts/placement-reconciliation/) (or the reconciler internals) for the full behavior.

## Supervisors and agent transports

Each worker node chooses how it launches agent processes and how those processes reach the Go message bus:

```bash
./bin/forge client \
  --server http://control-plane.internal:3001 \
  --redis redis.internal:6379 \
  --default-supervisor docker \
  --default-agent-transport supervisor-zmq \
  --zmq-bridge-mode ipc
```

| Flag | Options | What it controls |
|---|---|---|
| `--default-supervisor` | `docker`, `bwrap` | How the agent process is sandboxed/launched on the node |
| `--default-agent-transport` | `direct`, `supervisor-zmq` | How the agent process talks to the Go `messaging.Backend` |
| `--zmq-bridge-mode` | `ipc`, `tcp` | Transport for the `supervisor-zmq` bridge socket |

With `supervisor-zmq`, the Go side runs an `AgentMessagingBridge` over a ZeroMQ PAIR socket (Unix `ipc://` by default, keyed off a sha1 digest of `workDir|guildID|agentID`, or `tcp://` if you need cross-container/cross-host bridging). The Python agent process talks to this bridge instead of hitting Redis/NATS directly — useful when supervisors like `docker` isolate the agent's network namespace and you don't want to punch a broker connection through it. `direct` skips the bridge entirely and is the simpler default when the agent process can reach the broker itself.

The server's own in-process client (`--with-client`) exposes the same choices as `--client-default-supervisor` / `--client-default-agent-transport` / `--client-zmq-bridge-mode`.

## Operational thresholds

These timers govern how quickly the cluster notices and reacts to a failing node:

| Threshold | Value | Where enforced | Effect |
|---|---|---|---|
| Record renewal | 5s | `nodestate.RenewEvery` | The node writes its lease and inventory |
| Record poll | 5s | `scheduler.RecordPollInterval`, every replica | Registers nodes with a record, deregisters those whose record expired |
| Unhealthy | 10s since the last record poll or heartbeat | `NodeRegistry.IsHealthy` / `ListHealthy` | Node stops receiving new placements |
| Fence | 30s without a renewal | `nodestate.FenceTimeout`, on the node | The node kills every launch (within 3s) and lists them `fenced` |
| Lease expiry | 50s after the last write | `nodestate.LeaseTTL`, enforced by the store | The leader re-places the node's launches as `node_lost` |

!!! note "The fence comes before the expiry"
    A node cut off from the store kills its launches at 30s, and its lease expires at 50s, so by the time the leader re-places its agents they are no longer running anywhere. The leader's own built-in node (`--with-client`) is exempt while its server leads.

Full `ReconcilerConfig` defaults, for reference:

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

## Verifying the cluster

```bash
# Confirm the server is up
curl -sS http://control-plane.internal:3001/healthz   # -> {"status":"ok"}

# List currently healthy nodes
curl -sS http://control-plane.internal:3001/nodes
```

`GET /nodes` returns the JSON array of healthy `NodeState` entries — a quick way to confirm every `forge client` you started is registered on that replica and still within the 10s health window.

## Related

- [Quickstart](../getting-started/quickstart/) for the single-process (`--with-client`) equivalent of this same topology.
- [Reconciliation & Failure Recovery](../concepts/placement-reconciliation/) for the full node-loss/stale-dispatch/stale-ack recovery flow.
- [Messaging Backends](../internals/messaging-backends/) for Redis/NATS configuration details beyond the broker choice covered here.
