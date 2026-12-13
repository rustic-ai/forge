# uv failure fixtures

Each `<kind>.txt` is uv's stderr, recorded from a real uv run by `../internal/record`:

```sh
cd forge-go
go run ./uvfailure/internal/record            # all fixtures
go run ./uvfailure/internal/record -only dns  # one
```

**uv version: 0.12.6** (`uv 0.12.6 (7938ca5d5 2026-08-25 aarch64-apple-darwin)`), the version
installed where these were recorded. Forge's CI uses uv 0.13.10; re-record with it and rerun
`go test ./uvfailure` when CI's uv changes.

Every run is local: the tool serves its own PEP 503 index on 127.0.0.1 (wheels and an sdist it
builds in memory), runs uv with `--no-cache`, a temporary `UV_CACHE_DIR`,
`UV_PYTHON_DOWNLOADS=never`, `UV_HTTP_RETRIES=0`, `UV_NO_CONFIG=1` and `NO_COLOR=1`, and uses the
Python uv finds on the machine.

| Fixture | How it was produced |
|---|---|
| `not_found` | `uv pip compile` of `nosuchpkg`; the index answers 404 for it |
| `no_matching_version` | `alpha==9.9`; the index has alpha 1.0 and 1.1 |
| `no_matching_range` | `alpha>=2`, same index |
| `conflict` | `beta` (needs `gamma==1.0`) and `delta` (needs `gamma==2.0`) |
| `build_failure` | `uv pip install brokenbuild`, an sdist whose build backend raises. The backend is in-tree (`backend-path`), not setuptools, so the build needs nothing from the internet |
| `hash_mismatch` | `uv pip install -r` of `badhash==1.0 --hash=sha256:000…` |
| `no_platform_wheel` | `uv pip install otherplat`, which has only a `win_amd64` wheel |
| `no_python_version` | `uv pip install futurepy`, which requires Python `>=3.99` |
| `disk_full` | `uv pip install bigpkg` (an 8 MiB file, `UV_LINK_MODE=copy`) into a venv on a 4 MiB HFS+ disk image the tool creates, attaches with `hdiutil -nobrowse` and detaches. macOS only |
| `connection_refused` | index URL on a closed port of 127.0.0.1 |
| `dns` | index URL `http://no-such-host.invalid/simple` (`.invalid` never resolves) |
| `timeout` | a server that accepts and never answers, `UV_HTTP_TIMEOUT=2` |
| `service_unavailable` | a server answering 503 |
| `too_many_requests` | a server answering 429 |

All fixtures were recorded; none is hand-written.

Edits made for stability, by the tool: the tool's temporary directory is replaced with `<tmp>`,
the system temporary directory (where uv's `--no-cache` cache lives) with `<systmp>`, and
ephemeral ports with `127.0.0.1:<port>`. The random `.tmpXXXX` names under them are left as
uv printed them. Nothing else is changed: uv wraps its resolver explanations at 80 columns, and
the fixtures keep that wrapping, which `Classify` joins back.

When adding a fixture, add it to the table in `../uvfailure_test.go`: a test fails for a file
that is not listed there, and for a listed file that is missing.
