# Troubleshooting

Most Forge failures fall into a handful of known shapes: a broken agent-spawn sandbox, a control-plane request that never seems to run, a node whose agents are placed elsewhere, a follower answering `503`, a telemetry endpoint returning an unexpected status, or a storage backend rejecting writes. This page walks through each symptom, its root cause in the runtime, and the fix.

## uv/permission failures on agent spawn

**Symptom:** Agent processes fail to start, with errors from `uv`/`uvx` about permission denied, cache directory, or being unable to write to a `.cache`/`.local` path — usually inside a container, CI runner, or a locked-down `$HOME`.

**Root cause:** Agents run via `uvx`, and `uvx`/`uv` need a writable cache directory and a writable XDG data/cache tree. If `HOME` or the default XDG paths aren't writable (common in containers or sandboxed CI), the spawn fails before the agent process ever starts.

**Fix:** Point Forge's uv/XDG environment at writable directories before starting the server or client.

```bash
mkdir -p /tmp/forge-uv-cache /tmp/forge-xdg-cache /tmp/forge-xdg-data

FORGE_PYTHON_PKG=./forge-python \
FORGE_UV_CACHE_DIR=/tmp/forge-uv-cache \
UV_CACHE_DIR=/tmp/forge-uv-cache \
XDG_CACHE_HOME=/tmp/forge-xdg-cache \
XDG_DATA_HOME=/tmp/forge-xdg-data \
./bin/forge server --with-client
```

This is exactly the pattern Forge's own hermetic test harness uses: `e2e/main_test.go` and `testutil/e2e/main_test.go` create a temp base directory and set `HOME`, `XDG_CACHE_HOME`, `XDG_DATA_HOME`, `TMPDIR`, `FORGE_UV_CACHE_DIR`, and `UV_CACHE_DIR` into it before running anything.

!!! tip
    Set all four variables together (`FORGE_UV_CACHE_DIR`, `UV_CACHE_DIR`, `XDG_CACHE_HOME`, `XDG_DATA_HOME`). Setting only one is a common half-fix — `uv` and its transitive tooling read different combinations of them depending on version.

## Guild returns 201 but nothing runs

**Symptom:** A spawn request (or guild launch) gets a `201`/accepted response, but the agent never appears to run — no process, no logs, no state change.

**Root cause:** Spawn dispatch is asynchronous by design. Only the leader consumes the control queue, and its `OnSpawn` does not place the agent synchronously: it checks admission with `AdmitSpawn`, mints the launch's generation, writes the `accepted` placement row with `MarkAccepted`, and acks the caller with "spawn request accepted" once that row commits. Placement (`Scheduler.Schedule`), `MarkDispatched`, and the push to `forge:control:node:<nodeID>` all happen afterward in a background goroutine (`dispatchAcceptedSpawn`). A `201` only means the request was durably queued — not that an agent process exists yet. A spawn for a guild that is stopping or stopped is dropped.

**Fix:**

1. **Watch InfraEvents on syscomms**, not just the HTTP response. Spawn progress is signaled through infrastructure events as the placement moves through its state machine (`accepted -> dispatched -> acknowledged -> running`), not through the original request/response cycle.
2. **Check node health.** If there are no healthy nodes, or none with sufficient capacity, `Scheduler.Schedule` fails with `no healthy nodes available in the cluster` or `no node with sufficient capacity [...]`, and the placement stays in `accepted` — retried by the reconciler, not resolved.
3. **Confirm the client is actually registered and writing its record.** An agent can only reach `dispatched` once a node is in `ListHealthy()`, and only reaches `acknowledged` once the node's record lists the launch.
4. **Confirm a leader exists.** With several server replicas, intake stops while no replica holds the leader lease; spawns wait in the queue until one does (see [Follower answers 503](#follower-answers-503-with-retry-after)).

```bash
curl -sS http://127.0.0.1:3001/nodes | jq .
```

If the response is an empty array, there is no healthy node to schedule onto — see the next section.

!!! note
    This two-phase accept-then-dispatch design exists so the caller gets a fast, durable ack even under scheduler contention: the ack comes only after the placement row commits, so an acknowledged spawn survives a server restart. If dispatch fails (bad scheduling, push failure), the placement reverts to `accepted` with an incremented attempt count, and the [Reconciler](../concepts/placement-reconciliation/) retries it later rather than failing the original request.

## Node refused: "older than this server"

**Symptom:** `forge client` logs `Server refused this node` with `Forge node 0.10.1 is older than this server (0.11.0). Upgrade nodes before servers.`, and the node never appears in `/nodes`.

**Cause:** Nodes must run the same Forge version as the server, or a newer one. A node that sends no version (one from before this rule) is refused too.

**Fix:** Upgrade the node's `forge` binary to the server's version or newer. The node keeps retrying, so it joins once it runs the new version. The server's `forge_node_version_refusals` counter shows how many registrations it has refused.

## Node lost: agents placed elsewhere

**Symptom:** A worker node's agents are stopped and come back on another node, with launch events naming `node_lost`; the node may disappear from `/nodes`.

**Root cause:** A node's liveness is the record it writes to the broker's store every 5s (`nodestate/`): Redis key `forge:node:{node_id}`, or the NATS KV bucket `forge-nodes`. The store expires the record 50s after the last write.

| Threshold | Value | Effect |
|---|---|---|
| `IsHealthy` / `ListHealthy` (registry) | `time.Since(LastHeartbeat) < 10s` | Node is eligible for new scheduling; the record poll and the HTTP heartbeat refresh it |
| `FenceTimeout` (on the node) | 30s without a successful renewal | The node kills every launch it holds and lists them `fenced` |
| `LeaseTTL` (in the store) | 50s after the last write | The record expires; the leader re-places the node's launches as `node_lost` and every replica deregisters the node |

A node that restarts gets a new incarnation; its orphan sweep kills what its previous run left running, and the leader re-places the launches its new inventory omits, also as `node_lost`.

The HTTP heartbeat (`POST /nodes/{node_id}/heartbeat`) is separate: a `404` means that server's registry has forgotten the node (it restarted, or the node's record expired), and the client re-registers via `POST /nodes/register`.

**Fix:**

- Look in the node's logs for `node lease: renewal failed`, `node lease: not renewed within the fence timeout; fencing` or `node lease: lost; fencing`. These mean the node could not reach the broker's store; fix that connectivity rather than the node.
- If a node fenced but is otherwise healthy, it claims its lease again on its own and new launches land on it; nothing needs restarting.
- A launch that was only slow is not lost: if a node later lists a launch the leader had failed for silence (`dispatch_timeout`, `launch_timeout`, `node_lost`), the failure is withdrawn and a `recovered` launch event is published.

```bash
# Is the node visible to this replica's scheduler?
curl -sS http://127.0.0.1:3001/nodes | jq '.[] | {node_id, last_heartbeat}'

# Does the node have a live record? (Redis backend)
redis-cli GET forge:node:worker-1
```

See [Placement & Reconciliation](../concepts/placement-reconciliation/) for the full reconciliation order.

## Follower answers 503 with Retry-After

**Symptom:** With several server replicas, relaunch, retry, app upgrade or launch preparation requests fail with `503` and a `Retry-After` header.

**Root cause:** Only the replica holding the leader lease decides placements. A follower forwards those routes to the leader's `api_address`, the address written into the database's `leader` row (`api/leader_forwarding.go`). It answers `503` instead when no replica holds a live lease, when the leader cannot be reached, or when the request was already forwarded once (header `X-Forge-Forwarded-By-Follower`).

**Fix:**

- Retry after the indicated delay: during a failover, a follower acquires the lease within a second of a clean release, or about 15s after a crashed leader's last renewal.
- Start every replica with `--manager-api-base-url` set to an address the other replicas can reach. Without it, a replica derives `http://127.0.0.1:<port>` from `--listen`, and followers on other hosts cannot reach the leader.
- Run all replicas against the same Postgres database (`--db postgres://...`). Replicas on separate databases each lead their own.

## Missing FORGE_PYTHON_PKG, uvx not on PATH, or port conflicts

**Symptom:** Server/client starts but every agent spawn fails immediately, or the server refuses to bind at all.

**Root cause and fix:**

- **`FORGE_PYTHON_PKG` unset or wrong.** Every agent spawns as a Python process launched by `uvx`, and `FORGE_PYTHON_PKG` must point at the `forge-python` package so the runtime installs from source. Without it, spawns fail before any agent code runs.

    ```bash
    export FORGE_PYTHON_PKG=/absolute/path/to/forge-python
    ```

- **`uvx` not on PATH.** Prerequisites are Go 1.27+, Python 3.13, and `uv`/`uvx` on PATH (Docker is also required for some integration/e2e paths). Confirm with:

    ```bash
    command -v uvx || echo "uvx not found on PATH"
    ```

    If missing, install `uv` (which provides `uvx`), or rely on the registry's bootstrap path — `registry` resolves `uvx` in order: bundled binary next to `forge` -> PATH -> `~/.forge/bin` -> `FORGE_UVX_PATH`, downloading `astral-sh/uv` as a last resort.

- **Port conflicts on 3001 / 6379 / 3000.** The local single-process runbook binds the server to `:3001`, the embedded Redis (miniredis) to `127.0.0.1:6379` by default, and expects the Rustic UI container on `3000`. Free these ports first:

    ```bash
    lsof -iTCP:3001 -sTCP:LISTEN
    lsof -iTCP:6379 -sTCP:LISTEN
    lsof -iTCP:3000 -sTCP:LISTEN
    ```

    If 6379 is already in use by another Redis, pass `--embedded-redis-addr` to bind elsewhere, or point `--redis` at the existing instance instead of using the embedded default.

## One agent crash-loops with ModuleNotFoundError while the rest of the guild runs

**Symptom:** A single agent restarts repeatedly. Its logs show `ModuleNotFoundError: No module named '<some.plugin.module>'`, or `A class referenced by the properties of '<AgentClass>' is not importable in this environment`. Other agents in the guild are healthy.

**Root cause:** The agent's `properties` reference a plugin class by fully-qualified path — a ReAct toolset, an LLM plugin — and nothing in that path tells the launcher which pip package provides it. The agent's own package installs fine; the plugin's does not, because nobody asked for it.

**Fix:** Declare the package on that agent's spec:

```json
{
  "class_name": "rustic_ai.llm_agent.react.react_agent.ReActAgent",
  "properties": { "toolset": { "kind": "rustic_ai.pandas_analyst.react_toolset.DataAnalystReActToolset" } },
  "forge_extra_deps": ["rusticai-pandas-analyst"]
}
```

Verify it took effect by checking the spawned argv — the package should appear as a `--with` flag for that agent and no other:

```bash
ps -eo args | grep agent_runner
```

If it is missing there, confirm the value actually persisted; the guild store is authoritative, and the field is read from there rather than from the spawn payload:

```bash
sqlite3 <db> "select id, forge_extra_deps from agents;"
```

A guild-wide alternative is the `FORGE_EXTRA_DEPS` environment variable, but it installs the package into *every* agent's environment. See [Per-agent Python packages](configuration/#per-agent-python-packages-forge_extra_deps).

## Telemetry: /rustic/observe returns 501, external_otlp needs an endpoint

**Symptom 1:** `GET /rustic/observe/guilds/:guild_id/messages/:msg_id/spans` returns `501 Not Implemented`.

**Root cause:** That endpoint reads spans out of the local sqlite-otel sidecar database. It only works when telemetry mode is `desktop_sqlite`. Any other mode (including `external_otlp`, or telemetry disabled entirely) returns 501 with `"observability spans query is only available with desktop sqlite telemetry"`.

**Fix:** Enable telemetry in desktop mode if you need this endpoint:

```bash
forge server --otel-enabled \
  --otel-mode desktop_sqlite \
  --otel-sqlite-binary /usr/local/bin/sqlite-otel \
  --otel-sqlite-port 4318
# spans land in <forge-home>/telemetry/sqlite-otel.db
```

If you're running `external_otlp`, query your own OTLP backend/collector instead — Forge does not proxy span queries for external endpoints.

**Symptom 2:** Server fails to start (or telemetry silently doesn't export) with a config error mentioning an OTLP endpoint.

**Root cause:** `external_otlp` mode requires `--otel-endpoint`; `desktop_sqlite` mode requires `--otel-sqlite-binary`. Config validation is strict — missing either produces `"requires an OTLP endpoint URL"` or `"requires a sqlite-otel binary path"`, and the endpoint must parse as a valid `http`/`https` URL with a host.

**Fix:**

```bash
forge server --otel-enabled \
  --otel-mode external_otlp \
  --otel-endpoint http://otel-collector:4318 \
  --otel-service-name forge-server
```

Check the client and server metrics endpoints are actually up:

```bash
curl -sS http://127.0.0.1:9090/metrics   | head -5   # main API server
curl -sS http://127.0.0.1:9091/healthz               # client metrics server
curl -sS http://127.0.0.1:9091/readyz
```

See [Telemetry](../features/telemetry/) for the full metric catalog and export modes.

## Storage failures

### SQLite "invalid cross-device link"

**Symptom:** File uploads fail with an `invalid cross-device link` error, typically when the data directory and the system temp directory are on different mounts (common in containers with a separate `/tmp` tmpfs).

**Root cause:** `gocloud.dev/blob`'s fileblob implementation stages writes via temp files before renaming them into place. If those temp files land on a different filesystem/mount than the target bucket directory, the final `rename` fails with a cross-device link error.

**Fix:** Forge already applies this fix internally — the local file bucket URL is constructed with `no_tmp_dir=1` (`resolveFileScope` in `filesystem/resolver.go`), which forces temp files to be created inside the bucket directory itself rather than `os.TempDir()`. If you're still hitting this, confirm your `--data-dir` isn't pointed at a read-only or unusual mount, and that the resolved workspace path (`<data-dir>/workspaces`) is writable end-to-end.

### SQLite single-connection contention

**Symptom:** Slow or serialized writes under load; requests queueing up against the metastore even though the machine has spare CPU.

**Root cause:** This is by design, not a bug. The SQLite metastore is deliberately pinned to a single connection (`SetMaxOpenConns(1)`, `SetMaxIdleConns(1)`, `SetConnMaxLifetime(0)`) to avoid parallel-writer contention on the embedded desktop database. `PRAGMA busy_timeout=5000` is always set, and for real file-backed DSNs, `PRAGMA journal_mode=WAL` and `PRAGMA synchronous=NORMAL` are also applied. This tuning targets an embedded, single-writer desktop deployment — not high-concurrency multi-writer workloads.

**Fix:** If you're seeing metastore contention under real load, that's the signal to move to Postgres rather than tune SQLite further.

### Postgres schema parity

**Symptom:** A Postgres-backed metastore has unexpected table/column names, or a mixed Go/Python deployment sees schema mismatches.

**Root cause:** The Go metastore (`guild/store`, driver `postgres` via `gorm.io/driver/postgres`) and the Python side (`rustic-ai` SQLModel) must share one Postgres schema in mixed deployments. On Postgres, Forge runs `runSchemaParityMigrations` after `AutoMigrate` specifically to reconcile GORM's naming with the Python schema — renaming tables (e.g. `blueprint_shared_with_organization` -> `blueprintsharedwithorganization`, `blueprint_review` -> `blueprint_reviews`), renaming review columns, forcing a composite primary key `(id, guild_id)` on `agents`, and dropping Go-only legacy columns. These migrations only run when `db.Name() == "postgres"` — they do not apply to SQLite.

**Fix:** Point `--db` at your Postgres instance using a supported DSN form (`postgres://`, `postgresql://`, `postgresql+psycopg://`, `postgresql+psycopg2://` — the last two are normalized to plain `postgres://`), and let Forge's migrations run on startup. Don't hand-migrate the schema outside of Forge; if you're maintaining a shared Postgres database with `forge-python`, upgrade both sides together so the parity migrations stay in sync with the Python SQLModel schema.

```bash
forge server --db postgres://forge:forge@localhost:5432/forge
```

## Quick health/readiness checks

Use these as a first diagnostic pass whenever something "isn't running":

```bash
# Main API server
curl -sS http://127.0.0.1:3001/healthz   # -> {"status":"ok"}
curl -sS http://127.0.0.1:3001/readyz    # -> {"status":"ready"}

# Client / in-process node metrics server
curl -sS http://127.0.0.1:19091/healthz
curl -sS http://127.0.0.1:19091/readyz
curl -sS http://127.0.0.1:19091/metrics | head

# Node registry (scheduler view of the cluster)
curl -sS http://127.0.0.1:3001/nodes | jq .
```

!!! warning
    `/healthz` returning `ok` only means the HTTP server is up. It does not mean Redis/NATS is reachable, the metastore is writable, or any node is registered. Always cross-check `/readyz` and `/nodes` before concluding a "stuck" deployment is actually healthy.

## Related pages

- [Getting Started: Quickstart](../getting-started/quickstart/)
- [Scheduler & Reconciler](../concepts/placement-reconciliation/)
- [Telemetry](../features/telemetry/)
- [Storage](../features/storage/)
