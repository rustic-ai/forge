import json
import os
import time
from unittest.mock import MagicMock, patch

import pytest
from redis import Redis

from rustic_ai.core.agents.system.launch import (
    LaunchFailureCause,
    LaunchFailureError,
    LaunchFailureReason,
    failure_is_terminal,
)
from rustic_ai.core.guild.agent import AgentSpec
from rustic_ai.core.guild.dsl import GuildSpec
from rustic_ai.core.guild.execution.agent_wrapper import classify_launch_error
from rustic_ai.core.messaging import MessagingConfig
from rustic_ai.forge.execution_engine import ForgeExecutionEngine


@pytest.fixture
def mock_redis():
    mock = MagicMock(spec=Redis)
    mock.connection_pool = MagicMock()
    mock.connection_pool.connection_kwargs = {"host": "localhost"}
    return mock


@pytest.fixture
def engine(mock_redis):
    with patch(
        "rustic_ai.forge.execution_engine._redis_client", return_value=mock_redis
    ):
        eng = ForgeExecutionEngine(guild_id="guild-1", organization_id="org-1")
        return eng


def test_run_agent_success(engine, mock_redis):
    mock_redis.brpop.return_value = (
        b"queue_name",
        json.dumps(
            {
                "request_id": "test-req-1",
                "success": True,
                "node_id": "node-mock",
                "pid": 1234,
            }
        ).encode("utf-8"),
    )

    agent_spec = MagicMock(spec=AgentSpec)
    agent_spec.id = "agent-1"
    agent_spec.model_dump.return_value = {"id": "agent-1", "class_name": "test"}
    guild_spec = MagicMock(spec=GuildSpec)
    guild_spec.id = "guild-1"
    messaging_config = MagicMock(spec=MessagingConfig)
    messaging_config.model_dump.return_value = {
        "backend_module": "fake",
        "backend_class": "Fake",
        "backend_config": {},
    }
    messaging_config.backend_config = {}
    messaging_config.backend_class = "Fake"

    with patch(
        "rustic_ai.forge.execution_engine.uuid.uuid4", return_value="test-req-1"
    ):
        agent = engine.run_agent(
            guild_spec=guild_spec,
            agent_spec=agent_spec,
            messaging_config=messaging_config,
            machine_id=1,
            client_properties={"host": "localhost"},
        )

    mock_redis.lpush.assert_called_once()
    args, _ = mock_redis.lpush.call_args
    assert args[0] == "forge:control:requests"

    wrapper = json.loads(args[1])
    assert wrapper["command"] == "spawn"

    payload = wrapper["payload"]
    assert payload["request_id"] == "test-req-1"
    assert payload["organization_id"] == "org-1"
    assert payload["guild_id"] == "guild-1"
    assert payload["agent_spec"]["id"] == "agent-1"
    assert payload["client_properties"]["organization_id"] == "org-1"

    assert agent is not None
    assert agent.agent_spec.id == "agent-1"
    assert "agent-1" in engine._agents


def test_stop_agent_success(engine, mock_redis):
    mock_spec = MagicMock(spec=AgentSpec)
    mock_spec.id = "agent-2"
    engine._agents["agent-2"] = mock_spec

    mock_redis.brpop.return_value = (
        b"queue_name",
        json.dumps({"request_id": "test-req-stop", "success": True}).encode("utf-8"),
    )

    with patch(
        "rustic_ai.forge.execution_engine.uuid.uuid4", return_value="test-req-stop"
    ):
        engine.stop_agent(guild_id="guild-1", agent_id="agent-2")

    mock_redis.lpush.assert_called_once()
    args, _ = mock_redis.lpush.call_args
    wrapper = json.loads(args[1])
    assert wrapper["command"] == "stop"
    assert wrapper["payload"]["organization_id"] == "org-1"
    assert wrapper["payload"]["agent_id"] == "agent-2"

    assert "agent-2" not in engine._agents


def test_is_agent_running(engine, mock_redis):
    mock_redis.get.return_value = json.dumps({"state": "running"}).encode("utf-8")
    assert engine.is_agent_running("guild-1", "agent-3") is True

    mock_redis.get.return_value = json.dumps({"state": "restarting"}).encode("utf-8")
    assert engine.is_agent_running("guild-1", "agent-3") is False

    mock_redis.get.return_value = None
    assert engine.is_agent_running("guild-1", "agent-3") is False

    mock_redis.get.return_value = json.dumps({"state": "failed"}).encode("utf-8")
    assert engine.is_agent_running("guild-1", "agent-3") is False


def test_shutdown(engine, mock_redis):
    mock_a1 = MagicMock(spec=AgentSpec)
    mock_a1.id = "a1"
    engine._agents["a1"] = mock_a1

    mock_a2 = MagicMock(spec=AgentSpec)
    mock_a2.id = "a2"
    engine._agents["a2"] = mock_a2

    mock_redis.brpop.return_value = (
        b"q",
        json.dumps({"success": True}).encode("utf-8"),
    )

    engine.shutdown()

    assert mock_redis.lpush.call_count == 2
    assert len(engine._agents) == 0


def test_run_agent_preserves_explicit_client_org(engine, mock_redis):
    mock_redis.brpop.return_value = (
        b"queue_name",
        json.dumps(
            {
                "request_id": "test-req-2",
                "success": True,
                "node_id": "node-mock",
                "pid": 5678,
            }
        ).encode("utf-8"),
    )

    agent_spec = MagicMock(spec=AgentSpec)
    agent_spec.id = "agent-9"
    agent_spec.model_dump.return_value = {"id": "agent-9", "class_name": "test"}
    guild_spec = MagicMock(spec=GuildSpec)
    guild_spec.id = "guild-1"
    messaging_config = MagicMock(spec=MessagingConfig)
    messaging_config.model_dump.return_value = {
        "backend_module": "fake",
        "backend_class": "Fake",
        "backend_config": {},
    }
    messaging_config.backend_config = {}
    messaging_config.backend_class = "Fake"

    with patch(
        "rustic_ai.forge.execution_engine.uuid.uuid4", return_value="test-req-2"
    ):
        _ = engine.run_agent(
            guild_spec=guild_spec,
            agent_spec=agent_spec,
            messaging_config=messaging_config,
            machine_id=1,
            client_properties={"organization_id": "org-explicit"},
        )

    args, _ = mock_redis.lpush.call_args
    wrapper = json.loads(args[1])
    payload = wrapper["payload"]
    assert payload["organization_id"] == "org-1"
    assert payload["client_properties"]["organization_id"] == "org-explicit"


def test_run_agent_raises_when_spawn_is_rejected(engine, mock_redis):
    mock_redis.brpop.return_value = (
        b"queue_name",
        json.dumps(
            {
                "request_id": "test-req-rejected",
                "success": False,
                "error": "persisted agent is unavailable",
            }
        ).encode("utf-8"),
    )

    with patch(
        "rustic_ai.forge.execution_engine.uuid.uuid4",
        return_value="test-req-rejected",
    ):
        with pytest.raises(
            RuntimeError,
            match="Forge rejected agent spawn: persisted agent is unavailable",
        ):
            engine.run_agent(
                guild_spec=MagicMock(spec=GuildSpec),
                agent_spec=_make_agent_spec("agent-rejected"),
                messaging_config=_make_messaging_config(),
                machine_id=1,
            )

    assert "agent-rejected" not in engine._agents


# ---------------------------------------------------------------------------
# NATS backend tests — ForgeExecutionEngine routes through _NATSControlClient
# when NATS_URL is set.  _NATSControlClient is mocked to avoid a real server.
# ---------------------------------------------------------------------------


def _make_agent_spec(agent_id="agent-nats-1"):
    spec = MagicMock(spec=AgentSpec)
    spec.id = agent_id
    spec.model_dump.return_value = {"id": agent_id, "class_name": "test.Agent"}
    return spec


def _make_messaging_config():
    cfg = MagicMock(spec=MessagingConfig)
    cfg.model_dump.return_value = {
        "backend_module": "m",
        "backend_class": "NATSMessagingBackend",
        "backend_config": {},
    }
    cfg.backend_config = {}
    cfg.backend_class = "NATSMessagingBackend"
    return cfg


@pytest.fixture
def nats_engine():
    """ForgeExecutionEngine using the NATS backend (mocked _NATSControlClient)."""
    env = {**os.environ, "NATS_URL": "nats://localhost:4222"}
    # Unset REDIS_HOST/PORT/DB to ensure Redis() is never called
    env.pop("REDIS_HOST", None)
    with patch.dict(os.environ, env, clear=True):
        with patch("rustic_ai.forge.execution_engine._NATSControlClient") as MockNATS:
            mock_nats = MockNATS.return_value
            eng = ForgeExecutionEngine(guild_id="guild-1", organization_id="org-1")
            assert eng._backend == "nats"
            eng._mock_nats = mock_nats
            yield eng


def test_nats_run_agent_success(nats_engine):
    mock_nats = nats_engine._mock_nats
    mock_nats.wait_response.return_value = json.dumps(
        {"success": True, "node_id": "node-1", "pid": 42}
    ).encode()

    agent = nats_engine.run_agent(
        guild_spec=MagicMock(spec=GuildSpec),
        agent_spec=_make_agent_spec("agent-nats-1"),
        messaging_config=_make_messaging_config(),
        machine_id=1,
    )

    assert agent is not None
    assert agent.agent_spec.id == "agent-nats-1"
    assert "agent-nats-1" in nats_engine._agents

    # push_command must be called with the control queue and JSON payload
    mock_nats.push_command.assert_called_once()
    queue_key, raw_payload = mock_nats.push_command.call_args[0]
    assert queue_key == "forge:control:requests"
    wrapper = json.loads(raw_payload)
    assert wrapper["command"] == "spawn"
    assert wrapper["payload"]["guild_id"] == "guild-1"
    assert wrapper["payload"]["organization_id"] == "org-1"

    mock_nats.wait_response.assert_called_once()


def test_nats_run_agent_spawn_failure(nats_engine):
    """Engine raises and does not track an agent when spawn reports failure."""
    nats_engine._mock_nats.wait_response.return_value = json.dumps(
        {"success": False, "error": "no node available"}
    ).encode()

    with pytest.raises(RuntimeError, match="Forge rejected agent spawn"):
        nats_engine.run_agent(
            guild_spec=MagicMock(spec=GuildSpec),
            agent_spec=_make_agent_spec("agent-fail"),
            messaging_config=_make_messaging_config(),
            machine_id=1,
        )

    assert "agent-fail" not in nats_engine._agents


def _refused_spawn(nats_engine, refusal, agent_id="agent-refused"):
    nats_engine._mock_nats.wait_response.return_value = json.dumps(
        {"request_id": "r", "success": False, **refusal}
    ).encode()
    with pytest.raises(RuntimeError) as raised:
        nats_engine.run_agent(
            guild_spec=MagicMock(spec=GuildSpec),
            agent_spec=_make_agent_spec(agent_id),
            messaging_config=_make_messaging_config(),
            machine_id=1,
        )
    assert agent_id not in nats_engine._agents
    return raised.value


def test_a_refusal_for_consent_carries_its_reason_and_cause(nats_engine):
    error = _refused_spawn(
        nats_engine,
        {
            "error": "Web Reader would keep its own browser, which nobody has allowed",
            "reason": "spawn_rejected",
            "cause": "consent_required",
        },
    )
    assert isinstance(error, LaunchFailureError)
    assert error.reason == LaunchFailureReason.SPAWN_REJECTED
    assert error.cause == LaunchFailureCause.CONSENT_REQUIRED
    assert "Web Reader would keep its own browser" in str(error)
    assert classify_launch_error(error) == (
        LaunchFailureReason.SPAWN_REJECTED,
        LaunchFailureCause.CONSENT_REQUIRED,
    )
    assert failure_is_terminal(error.reason, error.cause)


def test_a_refusal_with_unknown_values_is_still_a_refused_spawn(nats_engine):
    error = _refused_spawn(
        nats_engine, {"error": "no", "reason": "moon_phase", "cause": "solar_flare"}
    )
    assert isinstance(error, LaunchFailureError)
    assert error.reason == LaunchFailureReason.SPAWN_REJECTED
    assert error.cause == LaunchFailureCause.UNKNOWN


def test_a_refusal_with_a_reason_and_no_cause(nats_engine):
    error = _refused_spawn(nats_engine, {"error": "no", "reason": "spawn_rejected"})
    assert isinstance(error, LaunchFailureError)
    assert error.reason == LaunchFailureReason.SPAWN_REJECTED
    assert error.cause is None


def test_a_refusal_without_a_reason_is_as_before(nats_engine):
    error = _refused_spawn(nats_engine, {"error": "guild g1 is stopped"})
    assert type(error) is RuntimeError
    assert str(error) == "Forge rejected agent spawn: guild g1 is stopped"


def test_nats_run_agent_timeout(nats_engine):
    """No answer within 60 s is silence: dispatch_timeout, and the launch stays tracked, since it
    may still be accepted after a failover."""
    nats_engine._mock_nats.wait_response.return_value = None

    with pytest.raises(LaunchFailureError) as raised:
        nats_engine.run_agent(
            guild_spec=MagicMock(spec=GuildSpec),
            agent_spec=_make_agent_spec("agent-timeout"),
            messaging_config=_make_messaging_config(),
            machine_id=1,
            launch_id="L1",
        )

    assert raised.value.reason == LaunchFailureReason.DISPATCH_TIMEOUT
    assert nats_engine._mock_nats.wait_response.call_args[0][1] == 60
    assert nats_engine._launch_ids["agent-timeout"] == "L1"


def test_nats_stop_names_its_launch(nats_engine):
    mock_nats = nats_engine._mock_nats
    mock_nats.wait_response.return_value = json.dumps({"success": True}).encode()
    nats_engine._agents["agent-stop"] = _make_agent_spec("agent-stop")
    nats_engine._launch_ids["agent-stop"] = "L7"

    nats_engine.stop_agent("guild-1", "agent-stop")

    wrapper = json.loads(mock_nats.push_command.call_args[0][1])
    assert wrapper["command"] == "stop"
    assert wrapper["payload"]["launch_id"] == "L7"


def test_adopted_launch_becomes_the_agents(nats_engine):
    nats_engine._agents["a1"] = _make_agent_spec("a1")
    nats_engine._launch_ids["a1"] = "retried"
    nats_engine.adopt_launch("guild-1", "a1", "running")
    assert nats_engine._launch_ids["a1"] == "running"
    nats_engine._mock_nats.get_status.return_value = {
        "state": "running",
        "launch_id": "running",
    }
    assert nats_engine.is_agent_running("guild-1", "a1") is True


def test_adopted_launch_does_not_undo_a_newer_one(nats_engine):
    nats_engine._launch_ids["a1"] = "retried-since"
    # A late adopted event naming a launch it replaces that the engine no longer holds.
    nats_engine.adopt_launch("guild-1", "a1", "running", replaced_launch_id="refused")
    assert nats_engine._launch_ids["a1"] == "retried-since"
    nats_engine.adopt_launch(
        "guild-1", "a1", "running", replaced_launch_id="retried-since"
    )
    assert nats_engine._launch_ids["a1"] == "running"
    # With no launch held, it applies.
    nats_engine.adopt_launch("guild-1", "a2", "live", replaced_launch_id="refused")
    assert nats_engine._launch_ids["a2"] == "live"


def test_a_spawn_answered_with_the_live_launch_adopts_it(nats_engine):
    nats_engine._mock_nats.wait_response.return_value = json.dumps(
        {"success": True, "launch_id": "live"}
    ).encode()

    nats_engine.run_agent(
        guild_spec=MagicMock(spec=GuildSpec),
        agent_spec=_make_agent_spec("a1"),
        messaging_config=_make_messaging_config(),
        machine_id=1,
        launch_id="requested",
    )

    assert nats_engine._launch_ids["a1"] == "live"
    assert nats_engine.current_launch_id("guild-1", "a1") == "live"


def test_a_spawn_answered_without_a_launch_keeps_the_requested_one(nats_engine):
    nats_engine._mock_nats.wait_response.return_value = json.dumps(
        {"success": True}
    ).encode()

    nats_engine.run_agent(
        guild_spec=MagicMock(spec=GuildSpec),
        agent_spec=_make_agent_spec("a1"),
        messaging_config=_make_messaging_config(),
        machine_id=1,
        launch_id="requested",
    )

    assert nats_engine.current_launch_id("guild-1", "a1") == "requested"


def _fast_resends(eng):
    eng._resend_first_delay = 0.01
    eng._resend_max_delay = 0.02


def _wait_until(check, timeout=2.0):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if check():
            return True
        time.sleep(0.01)
    return check()


def test_a_spawn_that_could_not_be_sent_is_resent_until_it_is(nats_engine):
    """A push that failed taught Forge nothing: no failure; the same spawn, same launch id, is
    resent until a push succeeds."""
    _fast_resends(nats_engine)
    mock_nats = nats_engine._mock_nats
    mock_nats.push_command.side_effect = [RuntimeError("no connection")] * 3 + [None]
    mock_nats.wait_response.return_value = json.dumps({"success": True}).encode()

    agent = nats_engine.run_agent(
        guild_spec=MagicMock(spec=GuildSpec),
        agent_spec=_make_agent_spec("a1"),
        messaging_config=_make_messaging_config(),
        machine_id=1,
        launch_id="L1",
    )

    assert agent is not None
    assert nats_engine.current_launch_id("guild-1", "a1") == "L1"
    assert _wait_until(lambda: mock_nats.wait_response.call_count == 1)
    assert mock_nats.push_command.call_count == 4
    launch_ids = {
        json.loads(c[0][1])["payload"]["launch_id"]
        for c in mock_nats.push_command.call_args_list
    }
    assert launch_ids == {"L1"}


def test_a_resent_spawn_answered_with_the_live_launch_adopts_it(engine, mock_redis):
    _fast_resends(engine)
    mock_redis.lpush.side_effect = [ConnectionError("no connection"), 1]
    mock_redis.brpop.return_value = (
        b"k",
        json.dumps({"success": True, "launch_id": "live"}).encode(),
    )

    engine.run_agent(
        guild_spec=MagicMock(spec=GuildSpec),
        agent_spec=_make_agent_spec("a1"),
        messaging_config=_make_messaging_config(),
        machine_id=1,
        launch_id="requested",
    )

    assert _wait_until(lambda: engine.current_launch_id("guild-1", "a1") == "live")


def test_a_stop_ends_the_resends_before_it_is_sent(nats_engine):
    _fast_resends(nats_engine)
    mock_nats = nats_engine._mock_nats
    spawns = []

    def push(queue, raw):
        wrapper = json.loads(raw)
        if wrapper["command"] == "spawn":
            spawns.append(wrapper)
            raise RuntimeError("no connection")

    mock_nats.push_command.side_effect = push
    mock_nats.wait_response.return_value = json.dumps({"success": True}).encode()
    nats_engine.run_agent(
        guild_spec=MagicMock(spec=GuildSpec),
        agent_spec=_make_agent_spec("a1"),
        messaging_config=_make_messaging_config(),
        machine_id=1,
        launch_id="L1",
    )
    assert _wait_until(lambda: len(spawns) >= 2)

    nats_engine.stop_agent("guild-1", "a1")
    sent = len(spawns)
    time.sleep(0.1)

    assert len(spawns) == sent, "no spawn is sent after the stop"


def test_resends_end_at_the_launch_deadline(nats_engine):
    _fast_resends(nats_engine)
    nats_engine._resend_window = 0.05
    mock_nats = nats_engine._mock_nats
    mock_nats.push_command.side_effect = RuntimeError("no connection")

    nats_engine.run_agent(
        guild_spec=MagicMock(spec=GuildSpec),
        agent_spec=_make_agent_spec("a1"),
        messaging_config=_make_messaging_config(),
        machine_id=1,
        launch_id="L1",
    )
    time.sleep(0.2)
    pushes = mock_nats.push_command.call_count
    time.sleep(0.1)

    assert mock_nats.push_command.call_count == pushes


def test_is_launch_running_answers_for_that_launch_only(nats_engine):
    get_status = nats_engine._mock_nats.get_status
    nats_engine._agents["a1"] = _make_agent_spec("a1")
    nats_engine._launch_ids["a1"] = "L2"

    for state in ("running", "starting"):
        get_status.return_value = {"state": state, "launch_id": "L1"}
        assert nats_engine.is_launch_running("guild-1", "a1", "L1") is True
    get_status.return_value = {"state": "running", "launch_id": "L2"}
    assert nats_engine.is_launch_running("guild-1", "a1", "L1") is False
    get_status.return_value = {"state": "failed", "launch_id": "L1"}
    assert nats_engine.is_launch_running("guild-1", "a1", "L1") is False
    # No status says nothing about the launch, though the engine lists the agent.
    get_status.return_value = None
    assert nats_engine.is_launch_running("guild-1", "a1", "L1") is False
    get_status.return_value = {"state": "running"}
    assert nats_engine.is_launch_running("guild-1", "a1", "L1") is False


def test_redis_is_launch_running(engine, mock_redis):
    mock_redis.get.return_value = json.dumps(
        {"state": "running", "launch_id": "L1"}
    ).encode("utf-8")
    assert engine.is_launch_running("guild-1", "a1", "L1") is True
    assert engine.is_launch_running("guild-1", "a1", "L0") is False
    mock_redis.get.return_value = None
    engine._agents["a1"] = _make_agent_spec("a1")
    assert engine.is_launch_running("guild-1", "a1", "L1") is False


def test_nats_stop_agent(nats_engine):
    mock_nats = nats_engine._mock_nats
    mock_nats.wait_response.return_value = json.dumps({"success": True}).encode()

    spec = _make_agent_spec("agent-stop")
    nats_engine._agents["agent-stop"] = spec

    nats_engine.stop_agent("guild-1", "agent-stop")

    mock_nats.push_command.assert_called_once()
    queue_key, raw_payload = mock_nats.push_command.call_args[0]
    assert queue_key == "forge:control:requests"
    wrapper = json.loads(raw_payload)
    assert wrapper["command"] == "stop"
    assert wrapper["payload"]["agent_id"] == "agent-stop"
    assert "agent-stop" not in nats_engine._agents


def test_nats_is_agent_running_true(nats_engine):
    nats_engine._mock_nats.get_status.return_value = {"state": "running", "pid": 123}
    assert nats_engine.is_agent_running("guild-1", "agent-1") is True
    nats_engine._mock_nats.get_status.assert_called_once_with("guild-1", "agent-1")


def test_nats_is_agent_running_non_running_states(nats_engine):
    """Only 'running' state reports the agent as running."""
    for state in ("restarting", "failed", "stopped", "pending"):
        nats_engine._mock_nats.get_status.return_value = {"state": state}
        assert nats_engine.is_agent_running("guild-1", "agent-1") is False, (
            f"state={state!r} should not be considered running"
        )


def test_nats_is_agent_running_not_found(nats_engine):
    """get_status returning None means agent is not running."""
    nats_engine._mock_nats.get_status.return_value = None
    assert nats_engine.is_agent_running("guild-1", "agent-1") is False


def test_nats_shutdown_stops_all_agents_and_closes_client(nats_engine):
    mock_nats = nats_engine._mock_nats
    mock_nats.wait_response.return_value = json.dumps({"success": True}).encode()

    for aid in ("a1", "a2", "a3"):
        spec = _make_agent_spec(aid)
        nats_engine._agents[aid] = spec

    nats_engine.shutdown()

    assert mock_nats.push_command.call_count == 3
    assert len(nats_engine._agents) == 0
    mock_nats.close.assert_called_once()


def test_nats_backend_does_not_inherit_redis_config(nats_engine):
    """NATS backend must not inject redis_client into NATS messaging config."""
    mock_nats = nats_engine._mock_nats
    mock_nats.wait_response.return_value = json.dumps({"success": True}).encode()

    cfg = _make_messaging_config()
    nats_engine.run_agent(
        guild_spec=MagicMock(spec=GuildSpec),
        agent_spec=_make_agent_spec("agent-cfg"),
        messaging_config=cfg,
        machine_id=1,
    )

    # redis_client must NOT have been injected into the NATS messaging config
    assert "redis_client" not in cfg.backend_config


@pytest.mark.parametrize("override, expected", [(None, 0.1), ("0.25", 0.25), ("0", 0)])
def test_accepted_warmup_default_and_override(
    mock_redis, monkeypatch, override, expected
):
    monkeypatch.delenv("FORGE_AGENT_ACCEPTED_WARMUP_SECONDS", raising=False)
    if override is not None:
        monkeypatch.setenv("FORGE_AGENT_ACCEPTED_WARMUP_SECONDS", override)
    with patch(
        "rustic_ai.forge.execution_engine._redis_client", return_value=mock_redis
    ):
        engine = ForgeExecutionEngine(guild_id="guild-1", organization_id="org-1")
    with patch("rustic_ai.forge.execution_engine.time.sleep") as sleep:
        engine._wait_for_initial_warmup()
        if expected:
            sleep.assert_called_once_with(expected)
        else:
            sleep.assert_not_called()


def test_nats_status_is_live_while_the_store_keeps_it():
    """The store removes a status when its TTL passes; a reader never judges expiry."""
    from datetime import datetime, timedelta, timezone

    from rustic_ai.forge.execution_engine import _stored_status

    past = (datetime.now(timezone.utc) - timedelta(seconds=1)).isoformat()
    # A value an older Forge wrote, with its own lease, is still the stored status.
    assert _stored_status(
        b'{"state": "running", "expires_at": "%s"}' % past.encode()
    ) == {
        "state": "running",
        "expires_at": past,
    }
    assert _stored_status(b'{"state": "running", "generation": 3}') == {
        "state": "running",
        "generation": 3,
    }
    # The marker the store leaves where a TTL removed a status carries no value.
    assert _stored_status(b"") is None
    assert _stored_status(None) is None
    assert _stored_status(b"[]") is None


def test_nats_control_plane_does_not_need_redis(monkeypatch):
    # rusticai-forge leaves Redis out; a guild manager on NATS must start without it.
    monkeypatch.setitem(__import__("sys").modules, "redis", None)
    monkeypatch.setenv("NATS_URL", "nats://localhost:4222")
    with patch("rustic_ai.forge.execution_engine._NATSControlClient") as nats_client:
        eng = ForgeExecutionEngine(guild_id="guild-1", organization_id="org-1")
    assert eng._backend == "nats"
    nats_client.assert_called_once_with("nats://localhost:4222")


def test_redis_control_plane_without_redis_says_what_to_install(monkeypatch):
    monkeypatch.setitem(__import__("sys").modules, "redis", None)
    monkeypatch.delenv("NATS_URL", raising=False)
    with pytest.raises(RuntimeError, match=r"rusticai-forge\[redis\]"):
        ForgeExecutionEngine(guild_id="guild-1", organization_id="org-1")


def _stop_pushes(mock_nats):
    return [
        json.loads(c[0][1])
        for c in mock_nats.push_command.call_args_list
        if json.loads(c[0][1])["command"] == "stop"
    ]


def test_a_stop_that_could_not_be_sent_is_resent_until_it_is(nats_engine):
    _fast_resends(nats_engine)
    mock_nats = nats_engine._mock_nats
    attempts = []

    def push(queue, raw):
        attempts.append(raw)
        if len(attempts) <= 2:
            raise RuntimeError("no connection")

    mock_nats.push_command.side_effect = push
    mock_nats.wait_response.return_value = json.dumps({"success": True}).encode()
    nats_engine._agents["a1"] = _make_agent_spec("a1")
    nats_engine._launch_ids["a1"] = "L1"

    nats_engine.stop_agent("guild-1", "a1")

    assert _wait_until(lambda: len(attempts) == 3)
    time.sleep(0.05)
    stops = _stop_pushes(mock_nats)
    assert len(stops) == 3
    assert {s["payload"]["launch_id"] for s in stops} == {"L1"}


def test_a_newer_spawn_ends_the_stops_resends(nats_engine):
    _fast_resends(nats_engine)
    mock_nats = nats_engine._mock_nats
    store_up = {"up": False}

    def push(queue, raw):
        if not store_up["up"] and json.loads(raw)["command"] == "stop":
            raise RuntimeError("no connection")

    mock_nats.push_command.side_effect = push
    mock_nats.wait_response.return_value = json.dumps({"success": True}).encode()
    nats_engine._agents["a1"] = _make_agent_spec("a1")
    nats_engine._launch_ids["a1"] = "L1"
    nats_engine.stop_agent("guild-1", "a1")
    assert _wait_until(lambda: len(_stop_pushes(mock_nats)) >= 2)

    nats_engine.run_agent(
        guild_spec=MagicMock(spec=GuildSpec),
        agent_spec=_make_agent_spec("a1"),
        messaging_config=_make_messaging_config(),
        machine_id=1,
        launch_id="L2",
    )
    sent = len(_stop_pushes(mock_nats))
    store_up["up"] = True
    time.sleep(0.1)

    assert len(_stop_pushes(mock_nats)) == sent, "no stop is sent after the newer spawn"
