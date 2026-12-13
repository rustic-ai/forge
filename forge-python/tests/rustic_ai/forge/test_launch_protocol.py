"""Forge's side of rustic-ai's launch protocol: the manager, its storage, the runner and the engine."""

import json
from types import SimpleNamespace
from unittest.mock import MagicMock, Mock, patch

import httpx
import pytest
from redis import Redis

from rustic_ai.core.agents.system.launch import (
    AgentLaunchFailure,
    LaunchFailureError,
    LaunchFailureReason,
)
from rustic_ai.core.agents.system.launch_mixin import KEEP
from rustic_ai.core.guild.agent import AgentSpec
from rustic_ai.core.guild.agent_ext.mixins.health import HeartbeatStatus
from rustic_ai.core.guild.dsl import GuildSpec
from rustic_ai.core.guild.metastore.models import AgentStatus, GuildStatus
from rustic_ai.core.state.models import StateFetchRequest, StateOwner
from rustic_ai.forge import agent_runner
from rustic_ai.forge.agent_wrapper import ForgeAgentWrapper
from rustic_ai.forge.agents.system.guild_manager_agent import GuildManagerAgent
from rustic_ai.forge.agents.system.guild_manager_agent_props import (
    GuildManagerAgentProps,
)
from rustic_ai.forge.execution_engine import ForgeExecutionEngine
from rustic_ai.forge.metastore.manager_client import (
    ManagerAPIError,
    ManagerMetastoreClient,
)

MANAGER_ID = "guild-1#manager_agent"


def agent(agent_id: str) -> AgentSpec:
    return AgentSpec(
        id=agent_id,
        name=agent_id,
        description=agent_id,
        class_name="rustic_ai.core.agents.testutils.echo_agent.EchoAgent",
    )


def guild(*agent_ids: str) -> GuildSpec:
    return GuildSpec(
        id="guild-1",
        name="Guild",
        description="Guild",
        agents=[agent(a) for a in agent_ids],
    )


def failure(terminal: bool = True) -> dict:
    return AgentLaunchFailure(
        launch_id="L1",
        reason=LaunchFailureReason.CREDENTIAL_MISSING,
        terminal=terminal,
        message="no key",
        at="2026-01-01T00:00:00",
    ).model_dump(mode="json")


def start_manager(runtime_spec: GuildSpec, metastore: Mock) -> GuildManagerAgent:
    """Run the manager's __init__ the way the runtime does: guild spec and spec set first."""
    manager = object.__new__(GuildManagerAgent)
    manager.id = MANAGER_ID
    manager.guild_spec = runtime_spec
    manager.agent_spec = SimpleNamespace(
        props=GuildManagerAgentProps(
            manager_api_base_url="http://forge.test",
            organization_id="org-1",
            created_by="user-1",
        )
    )
    with patch(
        "rustic_ai.forge.agents.system.guild_manager_agent.ManagerMetastoreClient",
        return_value=metastore,
    ):
        GuildManagerAgent.__init__(manager)
    return manager


def health_of(manager: GuildManagerAgent) -> dict:
    return manager.state_manager.get_state(
        StateFetchRequest(
            state_owner=StateOwner.GUILD,
            guild_id="guild-1",
            agent_id=MANAGER_ID,
            state_path="agents.health",
        )
    ).state


# -- the manager starts from the runtime spec and Forge's store ---------------------------------


def test_props_no_longer_need_the_guild_spec():
    props = GuildManagerAgentProps(
        manager_api_base_url="http://forge.test",
        organization_id="org-1",
        created_by="user-1",
    )
    assert props.guild_spec is None


def test_manager_starts_from_the_stored_spec_and_its_failures():
    metastore = Mock()
    stored = guild("a", "b")
    metastore.ensure_guild.return_value = {
        "guild_spec": stored.model_dump(mode="json"),
        "status": "starting",
        "agent_failures": {"a": failure(terminal=True)},
    }

    manager = start_manager(guild("a", "b"), metastore)

    args = metastore.ensure_guild.call_args.args
    assert args[0].id == "guild-1" and args[1:] == ("org-1", "user-1")
    metastore.get_guild_spec.assert_not_called()
    health = health_of(manager)
    # A terminal failure survives the restart: the agent waits for a retry.
    assert health["a"]["checkstatus"] == HeartbeatStatus.ERROR
    assert health["a"]["failure"]["reason"] == LaunchFailureReason.CREDENTIAL_MISSING
    assert health["b"]["checkstatus"] == HeartbeatStatus.PENDING_LAUNCH
    assert manager.launch_tracker.has_failed_terminally("a")
    assert not manager.launch_tracker.has_failed_terminally("b")
    manager._stop_launching()


def test_manager_refuses_the_stub_spec_of_a_guild_forge_has_not_stored():
    metastore = Mock()
    metastore.get_guild_spec.side_effect = ManagerAPIError("not found", 404)

    with pytest.raises(LaunchFailureError) as raised:
        start_manager(guild(), metastore)

    assert raised.value.reason == LaunchFailureReason.INVALID_SPEC
    metastore.ensure_guild.assert_not_called()


def test_manager_with_a_stub_spec_starts_when_the_guild_is_stored():
    metastore = Mock()
    metastore.get_guild_spec.return_value = {"guild_spec": {}}
    metastore.ensure_guild.return_value = {
        "guild_spec": guild("a").model_dump(mode="json"),
        "status": "starting",
    }

    manager = start_manager(guild(), metastore)

    assert [a.id for a in manager.guild_spec.agents] == ["a"]
    manager._stop_launching()


def test_a_store_failure_other_than_not_found_is_raised():
    metastore = Mock()
    metastore.get_guild_spec.side_effect = ManagerAPIError("down", 503)

    with pytest.raises(ManagerAPIError):
        start_manager(guild(), metastore)


# -- storage hooks map onto the manager API ------------------------------------------------------


def stored_manager() -> GuildManagerAgent:
    manager = object.__new__(GuildManagerAgent)
    manager.guild_spec = guild()
    manager.metastore = Mock()
    return manager


def test_store_status_sends_only_what_changed():
    manager = stored_manager()

    manager._store_status("a", AgentStatus.ERROR, GuildStatus.ERROR, failure())
    manager._store_status("a", None, None, last_error=None)
    manager._store_status("a", None, GuildStatus.RUNNING)
    manager._store_status("a", None, None)

    calls = [c.kwargs for c in manager.metastore.process_heartbeat.call_args_list]
    assert calls == [
        dict(
            guild_id="guild-1",
            agent_id="a",
            agent_status=AgentStatus.ERROR,
            guild_status=GuildStatus.ERROR,
            last_error=failure(),
        ),
        dict(
            guild_id="guild-1",
            agent_id="a",
            agent_status=None,
            guild_status=None,
            last_error=None,
        ),
        dict(
            guild_id="guild-1",
            agent_id="a",
            agent_status=None,
            guild_status=GuildStatus.RUNNING,
            last_error=KEEP,
        ),
    ]


def test_a_store_failure_does_not_stop_the_manager():
    manager = stored_manager()
    manager.metastore.process_heartbeat.side_effect = ManagerAPIError("down", 503)

    manager._store_status("a", AgentStatus.RUNNING, None)


def test_a_started_agent_gets_its_saved_state_after_its_heartbeat():
    manager = stored_manager()
    manager._check_and_refresh_guild = Mock()
    heartbeat = SimpleNamespace(checkstatus=HeartbeatStatus.OK)

    manager._on_agent_heartbeat("ctx", "a", HeartbeatStatus.STARTING, heartbeat)

    manager._check_and_refresh_guild.assert_called_once_with(
        "ctx", "a", HeartbeatStatus.STARTING, AgentStatus.RUNNING
    )


# -- the manager API client ----------------------------------------------------------------------


def recording_client():
    sent = []

    def handler(request: httpx.Request) -> httpx.Response:
        sent.append(json.loads(request.content))
        return httpx.Response(200, json={"agent_status": "pending_launch"})

    client = httpx.Client(
        transport=httpx.MockTransport(handler), base_url="http://forge.test"
    )
    return ManagerMetastoreClient("http://forge.test", client=client), sent


def test_heartbeat_payloads():
    metastore, sent = recording_client()

    metastore.process_heartbeat(
        "g", "a", AgentStatus.ERROR, GuildStatus.ERROR, failure()
    )
    metastore.process_heartbeat("g", "a", last_error=None)
    metastore.process_heartbeat("g", "a", guild_status=GuildStatus.RUNNING)
    metastore.process_heartbeat("g", "a", AgentStatus.RUNNING, GuildStatus.RUNNING)

    assert sent == [
        {
            "agent_id": "a",
            "agent_status": "error",
            "guild_status": "error",
            "last_error": failure(),
        },
        {"agent_id": "a", "clear_last_error": True},
        {"agent_id": "a", "guild_status": "running"},
        {"agent_id": "a", "agent_status": "running", "guild_status": "running"},
    ]


def test_api_errors_carry_the_status_code():
    client = httpx.Client(
        transport=httpx.MockTransport(
            lambda _: httpx.Response(404, json={"error": "guild not found"})
        ),
        base_url="http://forge.test",
    )
    metastore = ManagerMetastoreClient("http://forge.test", client=client)

    with pytest.raises(ManagerAPIError) as raised:
        metastore.get_guild_spec("g")

    assert raised.value.status_code == 404
    assert "guild not found" in str(raised.value)


# -- the runner: launch manifest and launch result -----------------------------------------------


def manifest(tmp_path, **overrides) -> str:
    data = {
        "schema_version": 1,
        "launch_id": "L42",
        "guild_spec": guild("a").model_dump(mode="json"),
        "agent_spec": agent("a").model_dump(mode="json"),
        "messaging": {
            "client_type": "InMemoryMessagingBackend",
            "client_module": "rustic_ai.core.messaging.backend",
            "client_properties": {"organization_id": "org-1"},
        },
    }
    data.update(overrides)
    path = tmp_path / "launch-L42.json"
    path.write_text(json.dumps(data))
    return str(path)


@pytest.fixture
def clean_env(monkeypatch, tmp_path):
    for name in (
        "FORGE_GUILD_JSON",
        "FORGE_AGENT_CONFIG_JSON",
        "FORGE_CLIENT_TYPE",
        "FORGE_CLIENT_MODULE",
        "FORGE_CLIENT_PROPERTIES_JSON",
        "FORGE_LAUNCH_MANIFEST",
        "FORGE_LAUNCH_ID",
    ):
        monkeypatch.delenv(name, raising=False)
    monkeypatch.chdir(tmp_path)
    return monkeypatch


def run_main():
    with patch("sys.exit") as exit_:
        agent_runner.main()
    return exit_.call_args.args[0]


def test_runner_reads_the_launch_manifest(clean_env, tmp_path):
    clean_env.setenv("FORGE_LAUNCH_MANIFEST", manifest(tmp_path))

    with patch("rustic_ai.forge.agent_runner.ForgeAgentWrapper") as wrapper:
        assert run_main() == 0

    kwargs = wrapper.call_args.kwargs
    assert kwargs["launch_id"] == "L42"
    assert kwargs["guild_spec"].id == "guild-1"
    assert kwargs["agent_spec"].id == "a"
    assert kwargs["organization_id"] == "org-1"
    assert kwargs["messaging_config"].backend_class == "InMemoryMessagingBackend"


def test_the_environment_overrides_the_manifests_messaging(clean_env, tmp_path):
    clean_env.setenv("FORGE_LAUNCH_MANIFEST", manifest(tmp_path))
    clean_env.setenv("FORGE_CLIENT_TYPE", "SupervisorZmqMessagingBackend")
    clean_env.setenv("FORGE_CLIENT_PROPERTIES_JSON", '{"endpoint": "ipc:///x"}')

    with patch("rustic_ai.forge.agent_runner.ForgeAgentWrapper") as wrapper:
        assert run_main() == 0

    config = wrapper.call_args.kwargs["messaging_config"]
    assert config.backend_class == "SupervisorZmqMessagingBackend"
    assert config.backend_module == agent_runner.SUPERVISOR_ZMQ_BACKEND_MODULE
    assert config.backend_config["endpoint"] == "ipc:///x"


def test_runner_falls_back_to_the_environment(clean_env):
    clean_env.setenv("FORGE_GUILD_JSON", guild("a").model_dump_json())
    clean_env.setenv("FORGE_AGENT_CONFIG_JSON", agent("a").model_dump_json())
    clean_env.setenv("FORGE_LAUNCH_ID", "L7")

    with patch("rustic_ai.forge.agent_runner.ForgeAgentWrapper") as wrapper:
        assert run_main() == 0

    assert wrapper.call_args.kwargs["launch_id"] == "L7"


@pytest.mark.parametrize(
    "overrides",
    [{"schema_version": 99}, {"agent_spec": None}, {"messaging": []}],
)
def test_an_unusable_manifest_is_a_terminal_invalid_spec(
    clean_env, tmp_path, overrides
):
    clean_env.setenv("FORGE_LAUNCH_MANIFEST", manifest(tmp_path, **overrides))
    clean_env.setenv("FORGE_LAUNCH_ID", "L42")

    with patch("rustic_ai.forge.agent_runner.ForgeAgentWrapper") as wrapper:
        assert run_main() == 1

    wrapper.assert_not_called()
    result = json.loads((tmp_path / ".forge" / "launch-result-L42.json").read_text())
    assert result == {
        "phase": "failed",
        "reason": LaunchFailureReason.INVALID_SPEC.value,
        "reported": False,
    }


def test_an_agent_that_fails_to_start_leaves_its_reason(clean_env, tmp_path):
    clean_env.setenv("FORGE_LAUNCH_MANIFEST", manifest(tmp_path))
    failing = MagicMock()
    failing.launch_id = "L42"
    failing.launch_failure_reason = LaunchFailureReason.AGENT_INIT_FAILED
    failing.launch_failure_cause = None  # an older core has no cause
    failing.launch_failure_reported = True
    failing.run.side_effect = RuntimeError("boom")

    with patch("rustic_ai.forge.agent_runner.ForgeAgentWrapper", return_value=failing):
        assert run_main() == 1

    result = json.loads((tmp_path / ".forge" / "launch-result-L42.json").read_text())
    assert result == {
        "phase": "failed",
        "reason": "agent_init_failed",
        "reported": True,
    }


def test_an_agent_that_fails_to_start_leaves_its_cause(clean_env, tmp_path):
    """The node decides whether to restart from the result: an exception in the agent's
    constructor is final, so it is not restarted until the crash loop."""
    from rustic_ai.core.agents.system.launch import LaunchFailureCause

    clean_env.setenv("FORGE_LAUNCH_MANIFEST", manifest(tmp_path))
    failing = MagicMock()
    failing.launch_id = "L43"
    failing.launch_failure_reason = LaunchFailureReason.AGENT_INIT_FAILED
    failing.launch_failure_cause = LaunchFailureCause.AGENT_ERROR
    failing.launch_failure_reported = True
    failing.run.side_effect = RuntimeError("boom")

    with patch("rustic_ai.forge.agent_runner.ForgeAgentWrapper", return_value=failing):
        assert run_main() == 1

    result = json.loads((tmp_path / ".forge" / "launch-result-L43.json").read_text())
    assert result["cause"] == "agent_error" and result["reason"] == "agent_init_failed"


def test_no_result_is_written_without_a_launch_id(clean_env, tmp_path):
    agent_runner.write_launch_result(None, "failed", "crashed")
    assert not (tmp_path / ".forge").exists()


# -- the wrapper and the engine ------------------------------------------------------------------


def test_forge_retries_launches_so_only_terminal_reasons_are_final():
    assert ForgeAgentWrapper.launch_retried_by_runtime is True
    wrapper = ForgeAgentWrapper(
        guild_spec=guild("a"),
        agent_spec=agent("a"),
        messaging_config=MagicMock(),
        machine_id=1,
        launch_id="L5",
    )
    assert wrapper.launch_id == "L5"
    from rustic_ai.core.agents.system.launch import AgentLaunchPhase

    assert wrapper._is_terminal(
        AgentLaunchPhase.FAILED, LaunchFailureReason.INVALID_SPEC
    )
    assert not wrapper._is_terminal(
        AgentLaunchPhase.FAILED, LaunchFailureReason.AGENT_INIT_FAILED
    )


@pytest.fixture
def engine():
    redis = MagicMock(spec=Redis)
    redis.connection_pool = MagicMock()
    redis.connection_pool.connection_kwargs = {"host": "localhost"}
    redis.brpop.return_value = (b"q", json.dumps({"success": True}).encode())
    with patch("rustic_ai.forge.execution_engine._redis_client", return_value=redis):
        eng = ForgeExecutionEngine(guild_id="guild-1", organization_id="org-1")
    eng._accepted_warmup_seconds = 0
    return eng, redis


def spawn(eng, agent_id: str, launch_id=None):
    config = MagicMock()
    config.model_dump.return_value = {}
    config.backend_config = {}
    config.backend_class = "Fake"
    eng.run_agent(
        guild_spec=guild(agent_id),
        agent_spec=agent(agent_id),
        messaging_config=config,
        machine_id=1,
        launch_id=launch_id,
    )


def test_spawn_carries_the_launch_id(engine):
    eng, redis = engine
    spawn(eng, "a", launch_id="L9")
    payload = json.loads(redis.lpush.call_args.args[1])["payload"]
    assert payload["launch_id"] == "L9"

    spawn(eng, "b")
    payload = json.loads(redis.lpush.call_args.args[1])["payload"]
    assert payload["launch_id"], "a launch id is minted when none is given"


def test_another_launchs_status_is_ignored(engine):
    eng, redis = engine
    spawn(eng, "a", launch_id="L2")

    redis.get.return_value = json.dumps({"state": "failed", "launch_id": "L1"})
    assert eng.is_agent_running("guild-1", "a"), "L1's failure is not L2's"

    redis.get.return_value = json.dumps({"state": "failed", "launch_id": "L2"})
    assert not eng.is_agent_running("guild-1", "a")

    redis.get.return_value = json.dumps({"state": "running", "launch_id": "L2"})
    assert eng.is_agent_running("guild-1", "a")

    redis.get.return_value = json.dumps({"state": "running"})
    assert eng.is_agent_running("guild-1", "a"), "a status without a launch id counts"


def test_stopping_twice_is_not_an_error(engine):
    eng, redis = engine
    spawn(eng, "a", launch_id="L2")
    redis.brpop.return_value = (
        b"q",
        json.dumps({"success": False, "error": "not running"}).encode(),
    )

    eng.stop_agent("guild-1", "a")
    eng.stop_agent("guild-1", "a")

    redis.get.return_value = None
    assert not eng.is_agent_running("guild-1", "a")


def test_manager_reads_its_api_token_from_the_environment(monkeypatch):
    monkeypatch.setenv("FORGE_MANAGER_API_TOKEN", "env-token")
    metastore = Mock()
    metastore.ensure_guild.return_value = {
        "guild_spec": guild("a").model_dump(mode="json"),
        "status": "starting",
    }
    manager = object.__new__(GuildManagerAgent)
    manager.id = MANAGER_ID
    manager.guild_spec = guild("a")
    manager.agent_spec = SimpleNamespace(
        props=GuildManagerAgentProps(
            manager_api_base_url="http://forge.test",
            organization_id="org-1",
            created_by="user-1",
        )
    )
    with patch(
        "rustic_ai.forge.agents.system.guild_manager_agent.ManagerMetastoreClient",
        return_value=metastore,
    ) as client:
        GuildManagerAgent.__init__(manager)
    assert client.call_args.kwargs["token"] == "env-token"
    manager._stop_launching()
