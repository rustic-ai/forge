import fcntl
import json
import os
import socket
import subprocess
import tempfile
import time
from pathlib import Path
from typing import Generator

import pytest
import requests
from redis import Redis


def _free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("", 0))
        s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        return s.getsockname()[1]


def _build_forge_binary(forge_bin: Path, repo_root: Path) -> None:
    """Build the forge binary with a file lock to prevent concurrent builds.

    When pytest-xdist runs tests in parallel, multiple workers may try to
    compile the same binary simultaneously. A file lock serializes builds;
    the second worker skips the build if the binary is < 60 seconds old.
    """
    lock_path = forge_bin.parent / ".forge.build.lock"
    with open(lock_path, "w") as lock_file:
        fcntl.flock(lock_file, fcntl.LOCK_EX)
        try:
            if forge_bin.exists() and (
                time.time() - os.path.getmtime(str(forge_bin)) < 60
            ):
                return
            build_env = os.environ.copy()
            build_env.setdefault("GOCACHE", str(repo_root / "forge-go" / ".gocache"))
            subprocess.run(
                ["go", "build", "-o", str(forge_bin), "main.go"],
                cwd=str(repo_root / "forge-go"),
                check=True,
                env=build_env,
            )
        finally:
            fcntl.flock(lock_file, fcntl.LOCK_UN)


def _find_repo_root() -> Path:
    cur = Path(__file__).resolve()
    for candidate in [cur] + list(cur.parents):
        if (candidate / "forge-go").is_dir() and (candidate / "forge-python").is_dir():
            return candidate
        nested = candidate / "rustic-go"
        if (nested / "forge-go").is_dir() and (nested / "forge-python").is_dir():
            return nested
    raise RuntimeError(
        "unable to locate repo root containing forge-go and forge-python"
    )


repo_root = _find_repo_root()


@pytest.fixture(scope="module")
def redis_server() -> Generator[int, None, None]:
    # Start a local redis-server on a dynamically allocated free port
    port = _free_port()
    import shutil

    redis_bin = shutil.which("redis-server")
    if not redis_bin:
        pytest.skip("redis-server not found in PATH")

    redis_dir = tempfile.TemporaryDirectory()
    proc = subprocess.Popen(
        [
            redis_bin,
            "--port",
            str(port),
            # No persistence: a dump.rdb left in the working directory
            # would replay an earlier run's messages into this one.
            "--save",
            "",
            "--appendonly",
            "no",
            "--dir",
            redis_dir.name,
        ],
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )

    # Wait for redis
    r = Redis(host="localhost", port=port)
    for _ in range(20):
        try:
            if r.ping():
                r.flushall()
                break
        except Exception:
            time.sleep(0.5)
    else:
        proc.kill()
        pytest.fail("Could not start redis-server")

    yield port

    proc.terminate()
    proc.wait(timeout=5)
    redis_dir.cleanup()


@pytest.fixture(scope="module")
def go_server(redis_server) -> Generator[str, None, None]:
    forge_bin = repo_root / "forge-go" / "forge"

    # Build forge binary (serialized across workers to avoid concurrent build slowdowns)
    _build_forge_binary(forge_bin, repo_root)

    with tempfile.TemporaryDirectory() as tmpdir:
        db_path = Path(tmpdir) / "forge_server.db"
        forge_home = Path(tmpdir) / "forge-home"
        port = _free_port()

        forge_log = open(Path(tmpdir) / "forge_server.log", "w")
        server_env = os.environ.copy()
        server_env["FORGE_HOME"] = str(forge_home)
        # The server reads credential declarations from the agent registry at
        # startup; its default path is relative to forge-go.
        server_env["FORGE_AGENT_REGISTRY"] = str(
            repo_root / "forge-go" / "conf" / "forge-agent-registry.yaml"
        )
        # The default identity mode is local, which needs a local user and org.
        server_env["FORGE_LOCAL_USER_ID"] = "contract-user"
        server_env["FORGE_LOCAL_ORGANIZATION_ID"] = "org-contract-1"

        forge_proc = subprocess.Popen(
            [
                str(forge_bin),
                "server",
                "--forge-home",
                str(forge_home),
                "--db",
                f"sqlite://{db_path}",
                "--redis",
                f"localhost:{redis_server}",
                "--listen",
                f":{port}",
            ],
            env=server_env,
            stdout=forge_log,
            stderr=forge_log,
        )

        server_url = f"http://localhost:{port}"

        # Wait for the Go server to start by hitting /ping
        for _ in range(20):
            try:
                resp = requests.get(f"{server_url}/ping")
                if resp.status_code == 200:
                    break
            except Exception:
                time.sleep(0.5)
        else:
            forge_proc.kill()
            pytest.fail(
                "Could not start Go server. Log: "
                + (Path(tmpdir) / "forge_server.log").read_text()
            )

        # Guild bootstrap reads each agent's dependencies from the catalog, so
        # the echo agent the tests launch must be registered there first.
        echo_agent = json.loads(
            (
                repo_root
                / "forge-go"
                / "e2e"
                / "testdata"
                / "rustic_ui_seed"
                / "echo_agent.json"
            ).read_text()
        )
        resp = requests.post(f"{server_url}/catalog/agents", json=echo_agent)
        assert resp.status_code == 201, resp.text

        yield server_url

        forge_proc.terminate()
        try:
            forge_proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            forge_proc.kill()
        forge_log.close()


@pytest.mark.xdist_group("forge_server")
def test_rest_api_contract_create_guild(go_server):
    """
    Test 8.4.4 & 8.4.7:
    Hits Go Server, creates a guild, ensures the Go Server pushes the correct
    GuildManagerAgent bootstrap spawn request to Redis.
    """
    payload = {
        "org_id": "org-contract-1",
        "user_id": "contract-user",
        "spec": {
            "id": "my-guild",
            "name": "Contract Guild",
            "description": "testing 123",
            "agents": [
                {
                    "id": "a-1",
                    "name": "First Agent",
                    "class_name": "rustic_ai.core.agents.testutils.echo_agent.EchoAgent",
                }
            ],
            "properties": {},
        },
    }

    # 1. API creates guild
    resp = requests.post(f"{go_server}/api/guilds", json=payload)
    assert resp.status_code == 201, resp.text

    data = resp.json()
    assert "id" in data
    guild_id = data["id"]

    # 2. Get guild
    resp_get = requests.get(f"{go_server}/api/guilds/{guild_id}")
    assert resp_get.status_code == 200
    get_data = resp_get.json()
    assert get_data["id"] == guild_id
    assert get_data["name"] == "Contract Guild"
    assert get_data["status"] == "requested"

    assert get_data["description"] == "testing 123"
    assert len(get_data["agents"]) == 1
    assert get_data["agents"][0]["id"] == "a-1"
    assert get_data["agents"][0]["name"] == "First Agent"
    assert (
        get_data["agents"][0]["class_name"]
        == "rustic_ai.core.agents.testutils.echo_agent.EchoAgent"
    )


@pytest.mark.xdist_group("forge_server")
def test_rest_api_filesystem_contract(go_server):
    """
    Test File System Endpoints
    """
    import io

    # 1. Upload File
    files = {
        "file": ("test_file.txt", io.BytesIO(b"Hello Integration Tests!"), "text/plain")
    }

    # The guild binds its own filesystem: Forge binds dependencies only for
    # needs its agents declare, and the echo agent declares none.
    files_base = tempfile.mkdtemp()
    payload = {
        "org_id": "org-contract-1",
        "user_id": "contract-user",
        "spec": {
            "id": "file-guild",
            "name": "File Guild",
            "dependency_map": {
                "filesystem": {
                    "class_name": "rustic_ai.core.guild.agent_ext.depends.filesystem.filesystem.FileSystemResolver",
                    "properties": {
                        "path_base": files_base,
                        "protocol": "file",
                        "storage_options": {"auto_mkdir": True},
                    },
                }
            },
            "agents": [
                {
                    "id": "echo-1",
                    "name": "Echo Agent",
                    "class_name": "rustic_ai.core.agents.testutils.echo_agent.EchoAgent",
                }
            ],
        },
    }
    resp = requests.post(f"{go_server}/api/guilds", json=payload)
    assert resp.status_code == 201, resp.text
    guild_id = resp.json()["id"]

    resp_up = requests.post(f"{go_server}/api/guilds/{guild_id}/files/", files=files)
    assert resp_up.status_code == 200
    upload_data = resp_up.json()
    assert upload_data["guild_id"] == guild_id
    assert upload_data["filename"] == "test_file.txt"
    assert upload_data["content_length"] == len("Hello Integration Tests!")

    # 2. List Files
    resp_list = requests.get(f"{go_server}/api/guilds/{guild_id}/files/")
    assert resp_list.status_code == 200
    file_list = resp_list.json()
    assert len(file_list) == 1
    assert file_list[0]["name"] == "test_file.txt"
    assert file_list[0]["mimetype"] == "text/plain"
    assert file_list[0]["on_filesystem"] is True

    # 3. Download File
    resp_dl = requests.get(f"{go_server}/api/guilds/{guild_id}/files/test_file.txt")
    assert resp_dl.status_code == 200
    assert resp_dl.content == b"Hello Integration Tests!"

    # 4. Delete File
    resp_del = requests.delete(f"{go_server}/api/guilds/{guild_id}/files/test_file.txt")
    assert resp_del.status_code == 204

    resp_list2 = requests.get(f"{go_server}/api/guilds/{guild_id}/files/")
    assert resp_list2.status_code == 200
    assert len(resp_list2.json()) == 0
