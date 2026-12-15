# Local Desktop Runtime

Forge runs a full guild runtime on a laptop with zero external services. One binary, one process, no Docker Compose file, no managed Redis, no Postgres — just `forge server --with-client` and a workspace directory on disk.

This page describes generic Forge single-process mode. Rustic Studio's Electron
distribution adds a desktop owner around that topology: Studio packages Forge
and llama.cpp, supervises only the child processes it starts, and presents
Forge's `/rustic/*` API to its renderer. Those Studio lifecycle rules do not
apply to a hosted Rustic UI connected to an external Forge. See
[Rustic UI with External Forge](../guides/rustic-ui-external-forge.md) for that
deployment boundary.

This page covers the single-process mode, how Forge picks a local LLM that actually fits your hardware, and how secrets, telemetry, and workspace files stay entirely on-device.

## Why single-process mode exists

Distributed mode (`forge server` plus separate `forge client` nodes sharing Redis or NATS) is built for fleets. Local development doesn't need a fleet — it needs a fast, disposable loop: write a guild spec, launch it, talk to the agents, look at what happened, iterate.

`forge server --with-client` collapses the whole control plane into one OS process:

- **HTTP API** — the same Gin router used in distributed mode, including `/healthz`, `/readyz`, and the `/rustic/*` and `/manager/*` surfaces.
- **Embedded message broker** — an in-process miniredis instance (default `127.0.0.1:6379`) stands in for a real Redis when `--redis` is omitted, so `forge:control:requests` and the per-node `forge:control:node:<node_id>` queues work exactly as they would against a real broker.
- **SQLite metastore** — the control plane's database DSN defaults to `sqlite://<forge-home>/data/forge.db`; the quick-start example below overrides it to an explicit path.
- **In-process compute node** — `--with-client` starts a Forge client (the same Process Supervisor that runs in distributed mode) inside the server's own process tree, so agent processes are children of `forge server` itself.

```mermaid
flowchart TB
    subgraph proc["forge server --with-client (single OS process)"]
        api["HTTP API<br/>/healthz /rustic/* /manager/*"]
        sched["Scheduler + Reconciler"]
        redis["Embedded Redis<br/>(miniredis)"]
        db["SQLite metastore<br/>~/.forge/data/forge.db"]
        node["In-process client node<br/>Process Supervisor"]
        agents["Agent processes (uvx + forge-python)"]
    end
    ui["Rustic UI / WebSocket client"] -->|HTTP + WS| api
    api --> sched
    sched <--> redis
    node <--> redis
    sched --> db
    node --> agents
```

!!! note "This is not a toy mode"
    Single-process mode uses the same scheduler, reconciler, and Process Supervisor code paths as a distributed cluster. The only thing that changes is where the broker and the client node live — everything else in the control plane behaves identically.

## Quick start

```bash
FORGE_PYTHON_PKG="$FORGE_REPO_DIR/forge-python" \
"$FORGE_REPO_DIR/forge-go/bin/forge" server \
  --listen :3001 \
  --db sqlite:////tmp/forge-local.db \
  --with-client \
  --client-node-id local-single-node \
  --client-metrics-addr 127.0.0.1:19091

curl -sS http://127.0.0.1:3001/healthz   # -> {"status":"ok"}
curl -sS http://127.0.0.1:3001/readyz    # -> {"status":"ready"}
```

`FORGE_PYTHON_PKG` must point at a local checkout of `forge-python` — agent processes are spawned via `uvx`, and the runtime installs `forge-python` from that path rather than from a registry. `uv`/`uvx` must be on `PATH`.

!!! tip "Compiled defaults vs. this example"
    The binary's compiled defaults are `--listen :9090` and client metrics `:9091`. The quick start above deliberately overrides both (`:3001` / `127.0.0.1:19091`) to match the local dev runbook — don't assume 3001 unless you pass it.

Persistent flags apply here too: `--log-level` (default `info`), `--log-format` (`text`|`json`), and `--forge-home` (defaults to `FORGE_HOME` env or `~/.forge`).

## Local trust and observability

Desktop mode still needs a story for secrets and traces, without standing up a vault or an OTLP collector.

**Secrets and OAuth in the OS keychain.** The server's `--oauth-token-store` flag accepts `memory` or `keychain`; on a desktop, `keychain` backs OAuth tokens with the native OS credential store rather than a plaintext file or an in-memory map that disappears on restart. `FORGE_KEYCHAIN_SERVICE` and `FORGE_OAUTH_PROVIDERS_CONFIG` control the service name and provider config used against it, and `FORGE_SECRET_PROVIDERS` governs which secret providers the runtime will consult.

**Telemetry without a collector.** `--otel-mode desktop_sqlite` runs Forge's OpenTelemetry pipeline against a local `sqlite-otel` binary instead of an external OTLP endpoint — spans land in a SQLite file you can query directly, no collector or backend to run. Relevant flags:

| Flag | Purpose |
|---|---|
| `--otel-enabled` | turn on telemetry |
| `--otel-mode` | `desktop_sqlite` (local file) or `external_otlp` (ship to a collector) |
| `--otel-sqlite-binary` | path to the `sqlite-otel` binary |
| `--otel-sqlite-db-path` | where spans are written |
| `--otel-sqlite-port` | local ingest port (default `4318`) |
| `--otel-service-name` | service name tag (default `forge-server`) |
| `--otel-endpoint` | OTLP endpoint, used only in `external_otlp` mode |

Together, `keychain` + `desktop_sqlite` mean a desktop install never has to phone home for either credentials or traces — both live under your Forge home directory.

## Where files live: `~/.forge`

`forgepath` resolves the Forge home directory with a fixed precedence: `--forge-home` flag > `FORGE_HOME` env var > `~/.forge` (falling back to a temp dir if none of those are writable). Every default path in single-process mode derives from it:

- **Metastore**: `sqlite://<forge-home>/data/forge.db`
- **Workspaces**: agent working directories and per-guild state live under `<forge-home>/data/workspaces`
- **Config**: `conf/agent-dependencies.yaml`, `conf/oauth-providers.yaml` (or the `FORGE_DEPENDENCY_CONFIG` override)
- **Runtime caches**: the OTel SQLite database

Because everything resolves under one directory, wiping `~/.forge` (or pointing `FORGE_HOME` at a fresh path) gives you a clean-room Forge install with no leftover state — useful when you want to reproduce a bug from an empty metastore.

## Typical dev loop

1. **Author a guild spec.** Write the guild/agent spec you want to run — the same spec format used in distributed mode.
2. **Launch single-process mode.** Run `forge server --with-client` as shown above. It brings up the API, embedded broker, SQLite metastore, and in-process node in one call.
3. **Converse over WebSockets.** Connect a client to the server's WebSocket surface and exchange messages with the guild's agents interactively, the same way the Rustic UI does.
4. **Inspect spans.** With `--otel-mode desktop_sqlite`, query the local SQLite telemetry database directly to see the span-level trace of what each agent did, without needing a collector.

This loop never leaves the machine: no shared Redis, no remote database, no cloud LLM call, no external telemetry backend. It's the same runtime you'd deploy distributed — just folded into one process for the length of the edit-run-inspect cycle.

## See also

- [Quickstart](../getting-started/quickstart/) for the minimal first run.
- [Distributed Runtime](distributed-cluster/) for scaling the same control plane across worker nodes.
- [Observability](../guides/observability/) for the full OTel configuration surface.
