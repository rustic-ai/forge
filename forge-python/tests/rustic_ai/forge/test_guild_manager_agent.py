from datetime import datetime, timezone
from types import SimpleNamespace
from unittest.mock import Mock

import pytest

from rustic_ai.core.agents.system.models import AgentLaunchRequest, ConflictResponse
from rustic_ai.core.guild import AgentSpec, GuildTopics
from rustic_ai.core.guild.agent_ext.mixins.health import (
    HealthCheckRequest,
    HeartbeatStatus,
)
from rustic_ai.core.guild.agent_ext.depends.dependency_resolver import DependencySpec
from rustic_ai.core.guild.metastore.models import AgentStatus, GuildStatus
from rustic_ai.core.state.models import (
    StateFetchError,
    StateFetchRequest,
    StateFetchResponse,
    StateOwner,
)
from rustic_ai.core.utils.basic_class_utils import get_qualified_class_name
from rustic_ai.forge.agents.system.guild_manager_agent import GuildManagerAgent
from rustic_ai.forge.metastore.manager_client import ManagerAPIError


def dynamic_manager() -> GuildManagerAgent:
    manager = object.__new__(GuildManagerAgent)
    manager.guild_spec = SimpleNamespace(
        properties={
            "dependency_selections": {
                "models": {
                    "dependency_key": "llm",
                    "required_type": "example.LLM",
                    "profiles": {
                        "llm_qwen": {
                            "display_name": "Qwen",
                            "dependency_key": "snapshot_llm",
                        }
                    },
                },
                "filesystems": {
                    "dependency_key": "filesystem",
                    "required_type": "example.Filesystem",
                    "profiles": {
                        "filesystem_local": {
                            "display_name": "Local Filesystem",
                            "dependency_key": "snapshot_filesystem",
                        }
                    },
                },
            }
        },
        dependency_map={
            "snapshot_llm": DependencySpec(class_name="example.Qwen"),
            "snapshot_filesystem": DependencySpec(class_name="example.LocalFilesystem"),
        },
    )
    manager.metastore = Mock()
    manager.metastore.get_catalog_agent.return_value = {
        "qualified_class_name": "example.Agent",
        "agent_dependencies": [
            {"dependency_key": "llm", "required_type": "example.LLM"},
            {
                "dependency_key": "filesystem",
                "required_type": "example.Filesystem",
            },
        ],
    }
    return manager


def requested_agent() -> AgentSpec:
    return AgentSpec(
        id="reviewer-a",
        name="Strict Reviewer",
        description="Reviews an answer",
        class_name="example.Agent",
        properties={},
    )


def launching_manager(running: bool = False):
    """A manager with launch state, a guild double and recorded calls."""
    manager = dynamic_manager()
    manager.guild_spec.id = "guild-1"
    manager.guild_spec.agents = []
    manager.id = "guild-1#manager_agent"
    manager.state_manager = Mock()
    # The manager restores open waits from guild state when it starts.
    manager.state_manager.get_state.return_value = SimpleNamespace(state={})
    manager._init_launch_state(manager.guild_spec)
    calls = []
    manager.guild = SimpleNamespace(
        register_agent=Mock(side_effect=lambda _: calls.append("register")),
        is_agent_running=Mock(return_value=running),
        launch_agent=Mock(side_effect=lambda *_, **__: calls.append("spawn")),
        execution_engine=SimpleNamespace(current_launch_id=lambda *_: None),
    )
    manager.metastore.ensure_agent.side_effect = lambda *_: (
        calls.append("persist") or {"created": True}
    )
    return manager, calls


def test_add_agent_persists_before_spawn():
    manager, calls = launching_manager()
    agent = requested_agent()

    try:
        assert manager._add_agent(agent) is True
    finally:
        manager._stop_launching()

    manager.metastore.ensure_agent.assert_called_once_with("guild-1", agent)
    assert calls == ["persist", "register", "spawn"]
    launch_id = manager.guild.launch_agent.call_args.kwargs["launch_id"]
    assert launch_id == manager.launch_tracker.current_launch(agent.id)
    # The new launch clears the agent's earlier failure.
    manager.metastore.process_heartbeat.assert_any_call(
        guild_id="guild-1",
        agent_id=agent.id,
        agent_status=None,
        guild_status=None,
        last_error=None,
    )


def test_add_agent_does_not_respawn_a_running_agent():
    manager, calls = launching_manager(running=True)
    agent = requested_agent()

    assert manager._add_agent(agent) is True

    # Its row exists and it is running: a second launch would only start a duplicate.
    manager.guild.launch_agent.assert_not_called()
    assert calls == ["persist", "register"]


def test_add_agent_launches_the_spec_forge_stored():
    manager, calls = launching_manager()
    agent = requested_agent()
    stored = agent.model_copy(
        update={"dependency_map": {"llm": DependencySpec(class_name="bound.LLM")}}
    )
    manager.metastore.ensure_agent.side_effect = lambda *_: (
        calls.append("persist")
        or {"created": True, "agent_spec": stored.model_dump(mode="json")}
    )

    try:
        assert manager._add_agent(agent) is True
    finally:
        manager._stop_launching()

    launched = manager.guild.launch_agent.call_args.args[0]
    assert launched.dependency_map["llm"].class_name == "bound.LLM"
    registered = manager.guild.register_agent.call_args.args[0]
    assert registered.dependency_map["llm"].class_name == "bound.LLM"


def test_stored_agent_spec_must_be_the_requested_agent():
    agent = requested_agent()
    other = agent.model_copy(update={"id": "someone-else"})

    with pytest.raises(RuntimeError):
        GuildManagerAgent._stored_agent_spec(
            {"agent_spec": other.model_dump(mode="json")}, agent
        )
    assert GuildManagerAgent._stored_agent_spec({}, agent) is agent


def test_app_ref_is_the_guilds_app_only():
    manager = dynamic_manager()
    assert manager._app_ref() == (None, None)
    manager.guild_spec.properties["forge_app"] = {
        "id": "com.example.app",
        "version": "1.2.0",
    }
    assert manager._app_ref() == ("com.example.app", "1.2.0")


def launch_request(
    agent_spec: AgentSpec, dependency_selections: dict
) -> AgentLaunchRequest:
    return AgentLaunchRequest(
        agent_spec=agent_spec,
        dependency_selections=dependency_selections,
    )


def test_dynamic_catalog_selector_matches_key_display_name_and_alias():
    profiles = {
        "llm_openai": {
            "display_name": "OpenAI GPT-5.4",
            "aliases": ["gpt-5.4", "gpt"],
        }
    }

    for selector in ("llm_openai", "openai gpt-5.4", "GPT"):
        matches = GuildManagerAgent._match_catalog_profiles(profiles, selector)
        assert matches == [("llm_openai", profiles["llm_openai"])]


def test_dynamic_catalog_selector_reports_ambiguity_to_caller():
    profiles = {
        "first": {"display_name": "First", "aliases": ["gpt"]},
        "second": {"display_name": "Second", "aliases": ["GPT"]},
    }

    assert len(GuildManagerAgent._match_catalog_profiles(profiles, "gpt")) == 2


def test_dependency_materialization_preserves_requested_agent_identity():
    manager = dynamic_manager()
    requested = requested_agent()

    materialized, profile_keys = manager._materialize_dependency_selections(
        launch_request(
            requested,
            {"llm": {"catalog_key": "models", "selector": "Qwen"}},
        )
    )

    assert materialized.id == "reviewer-a"
    assert materialized.name == "Strict Reviewer"
    assert materialized is not requested
    assert materialized.dependency_map["llm"].class_name == "example.Qwen"
    assert profile_keys == ["llm_qwen"]
    manager.metastore.get_catalog_agent.assert_called_once_with(
        "example.Agent", app_id=None, app_version=None
    )


def test_dependency_materialization_looks_up_the_guilds_app_version():
    manager = dynamic_manager()
    manager.guild_spec.properties["forge_app"] = {
        "id": "com.example.app",
        "version": "1.2.0",
    }

    manager._materialize_dependency_selections(
        launch_request(
            requested_agent(),
            {"llm": {"catalog_key": "models", "selector": "Qwen"}},
        )
    )

    manager.metastore.get_catalog_agent.assert_called_once_with(
        "example.Agent", app_id="com.example.app", app_version="1.2.0"
    )


def test_dependency_materialization_preserves_generated_agent_id():
    manager = dynamic_manager()
    requested = AgentSpec(
        name="Generated Reviewer",
        description="Reviews an answer",
        class_name="example.Agent",
        properties={},
    )

    materialized, _ = manager._materialize_dependency_selections(
        launch_request(
            requested,
            {"llm": {"catalog_key": "models", "selector": "llm_qwen"}},
        )
    )

    assert requested.id
    assert materialized.id == requested.id


def test_multiple_profiles_are_order_independent_and_do_not_define_identity():
    manager = dynamic_manager()
    agent = AgentSpec(
        id="reviewer",
        name="Reviewer",
        description="Reviews an answer",
        class_name="example.Agent",
        properties={},
    )
    selections = {
        "llm": {"catalog_key": "models", "selector": "llm_qwen"},
        "filesystem": {
            "catalog_key": "filesystems",
            "selector": "filesystem_local",
        },
    }

    first, first_profiles = manager._materialize_dependency_selections(
        launch_request(agent, selections)
    )
    second, second_profiles = manager._materialize_dependency_selections(
        launch_request(agent, dict(reversed(list(selections.items()))))
    )

    assert first.id == second.id == "reviewer"
    assert first.name == second.name == "Reviewer"
    assert first.dependency_map == second.dependency_map
    assert first_profiles == second_profiles == ["filesystem_local", "llm_qwen"]


def test_distinct_agents_can_share_the_same_profile():
    manager = dynamic_manager()
    selection = {"llm": {"catalog_key": "models", "selector": "llm_qwen"}}

    first, _ = manager._materialize_dependency_selections(
        launch_request(
            AgentSpec(
                id="reviewer-a",
                name="Reviewer A",
                description="First reviewer",
                class_name="example.Agent",
                properties={"prompt": "Be strict"},
            ),
            selection,
        )
    )
    second, _ = manager._materialize_dependency_selections(
        launch_request(
            AgentSpec(
                id="reviewer-b",
                name="Reviewer B",
                description="Second reviewer",
                class_name="example.Agent",
                properties={"prompt": "Be creative"},
            ),
            selection,
        )
    )

    assert first.id == "reviewer-a"
    assert second.id == "reviewer-b"
    assert first.dependency_map == second.dependency_map


def test_dynamic_launch_rejects_a_duplicate_agent_name():
    manager = dynamic_manager()
    existing = AgentSpec(
        id="reviewer-a",
        name="Reviewer",
        description="Existing reviewer",
        class_name="example.Agent",
        properties={},
    )
    requested = AgentSpec(
        id="reviewer-b",
        name="Reviewer",
        description="New reviewer",
        class_name="example.Agent",
        properties={},
    )
    manager.guild = SimpleNamespace(
        list_agents=lambda: [existing], get_agent=lambda _: None
    )
    ctx = SimpleNamespace(
        payload=launch_request(
            requested,
            {"llm": {"catalog_key": "models", "selector": "llm_qwen"}},
        ),
        # A guild member asks, as /add-agent does.
        message=SimpleNamespace(sender=SimpleNamespace(id="blueprint-agent")),
        send=Mock(),
    )

    GuildManagerAgent.launch_agent.__wfn__(manager, ctx)

    response = ctx.send.call_args.args[0]
    assert isinstance(response, ConflictResponse)
    assert response.error_field == "name"
    assert response.message == "Agent name already exists: Reviewer"
    manager.metastore.ensure_agent.assert_not_called()


def test_dependency_materialization_rejects_mismatched_catalog_class():
    manager = dynamic_manager()
    manager.metastore.get_catalog_agent.return_value["qualified_class_name"] = (
        "example.OtherAgent"
    )

    with pytest.raises(ValueError, match="does not match agent class"):
        manager._materialize_dependency_selections(
            launch_request(
                requested_agent(),
                {"llm": {"catalog_key": "models", "selector": "Qwen"}},
            )
        )


@pytest.mark.parametrize(
    "agent_dependencies",
    [None, {}, [None], [{}], [{"dependency_key": "llm", "required_type": 1}]],
)
def test_dependency_materialization_rejects_malformed_catalog_metadata(
    agent_dependencies,
):
    manager = dynamic_manager()
    manager.metastore.get_catalog_agent.return_value["agent_dependencies"] = (
        agent_dependencies
    )

    with pytest.raises(ValueError, match="Catalog metadata .* is invalid"):
        manager._materialize_dependency_selections(
            launch_request(
                requested_agent(),
                {"llm": {"catalog_key": "models", "selector": "Qwen"}},
            )
        )


def test_dependency_materialization_rejects_missing_or_mismatched_declaration():
    manager = dynamic_manager()
    selection = {"llm": {"catalog_key": "models", "selector": "Qwen"}}

    manager.metastore.get_catalog_agent.return_value["agent_dependencies"] = []
    with pytest.raises(ValueError, match="does not match the requested agent type"):
        manager._materialize_dependency_selections(
            launch_request(requested_agent(), selection)
        )

    manager.metastore.get_catalog_agent.return_value["agent_dependencies"] = [
        {"dependency_key": "llm", "required_type": "example.OtherLLM"}
    ]
    with pytest.raises(ValueError, match="does not match the requested agent type"):
        manager._materialize_dependency_selections(
            launch_request(requested_agent(), selection)
        )


def test_dependency_materialization_propagates_catalog_api_failure():
    manager = dynamic_manager()
    manager.metastore.get_catalog_agent.side_effect = ManagerAPIError("not found")

    with pytest.raises(ManagerAPIError, match="not found"):
        manager._materialize_dependency_selections(
            launch_request(
                requested_agent(),
                {"llm": {"catalog_key": "models", "selector": "Qwen"}},
            )
        )


def test_existing_agent_id_is_not_a_name_conflict():
    existing = AgentSpec(
        id="reviewer-a",
        name="Reviewer",
        description="Existing reviewer",
        class_name="example.Agent",
        properties={},
    )
    requested = existing.model_copy(deep=True)

    assert GuildManagerAgent._find_agent_name_conflict([existing], requested) is None


def test_guild_status_from_health_mapping():
    assert (
        GuildManagerAgent._guild_status_from_health(HeartbeatStatus.OK)
        == GuildStatus.RUNNING
    )
    assert (
        GuildManagerAgent._guild_status_from_health(HeartbeatStatus.WARNING)
        == GuildStatus.WARNING
    )
    assert (
        GuildManagerAgent._guild_status_from_health(HeartbeatStatus.BACKLOGGED)
        == GuildStatus.BACKLOGGED
    )
    assert (
        GuildManagerAgent._guild_status_from_health(HeartbeatStatus.ERROR)
        == GuildStatus.ERROR
    )
    assert (
        GuildManagerAgent._guild_status_from_health(HeartbeatStatus.UNKNOWN)
        == GuildStatus.UNKNOWN
    )


def test_agent_status_from_heartbeat_mapping():
    assert (
        GuildManagerAgent._heartbeat_to_agent_status(HeartbeatStatus.OK)
        == AgentStatus.RUNNING
    )
    assert (
        GuildManagerAgent._heartbeat_to_agent_status(HeartbeatStatus.WARNING)
        == AgentStatus.RUNNING
    )
    assert (
        GuildManagerAgent._heartbeat_to_agent_status(HeartbeatStatus.BACKLOGGED)
        == AgentStatus.RUNNING
    )
    assert (
        GuildManagerAgent._heartbeat_to_agent_status(HeartbeatStatus.STARTING)
        == AgentStatus.STARTING
    )
    assert (
        GuildManagerAgent._heartbeat_to_agent_status(HeartbeatStatus.PENDING_LAUNCH)
        == AgentStatus.PENDING_LAUNCH
    )
    assert (
        GuildManagerAgent._heartbeat_to_agent_status(HeartbeatStatus.ERROR)
        == AgentStatus.ERROR
    )


def state_manager_with(saved: dict) -> Mock:
    """A state manager that returns the given (owner, agent_id) -> (state, version)."""

    def get_state(request: StateFetchRequest) -> StateFetchResponse:
        key = (
            request.state_owner,
            request.agent_id if request.state_owner == StateOwner.AGENT else None,
        )
        value = saved.get(key)
        if isinstance(value, Exception):
            raise value
        state, version = value or ({}, 0)
        return StateFetchResponse(
            state_owner=request.state_owner,
            guild_id=request.guild_id,
            agent_id=request.agent_id,
            state=state,
            version=version,
            timestamp=0,
            fetch_timestamp=0,
            is_latest=True,
        )

    manager = Mock()
    manager.get_state.side_effect = get_state
    return manager


def restarting_manager(saved: dict) -> GuildManagerAgent:
    manager = object.__new__(GuildManagerAgent)
    manager.id = "guild-1#manager_agent"
    manager.guild_spec = SimpleNamespace(id="guild-1")
    manager.state_manager = state_manager_with(saved)
    manager._announce_guild_refresh = Mock()
    return manager


def sent_states(ctx: Mock) -> list:
    sent = []
    for call in ctx._direct_send.call_args_list:
        assert call.kwargs["format"] == get_qualified_class_name(StateFetchResponse)
        assert call.kwargs["topics"] == [GuildTopics.STATE_TOPIC]
        payload = call.kwargs["payload"]
        sent.append(
            (
                payload["state_owner"],
                payload["agent_id"],
                payload["state"],
                payload["version"],
            )
        )
    return sent


@pytest.mark.parametrize(
    "prev_status",
    [None, HeartbeatStatus.STARTING, HeartbeatStatus.PENDING_LAUNCH],
)
def test_started_agent_receives_its_saved_state_and_the_guild_state(prev_status):
    manager = restarting_manager(
        {
            (StateOwner.AGENT, "todo_agent"): ({"tasks": [{"id": "t1"}]}, 3),
            (StateOwner.GUILD, None): ({"agents": {}}, 7),
        }
    )
    ctx = Mock()

    manager._check_and_refresh_guild(
        ctx, "todo_agent", prev_status, AgentStatus.RUNNING
    )

    manager._announce_guild_refresh.assert_called_once_with(ctx)
    assert sent_states(ctx) == [
        (StateOwner.AGENT, "todo_agent", {"tasks": [{"id": "t1"}]}, 3),
        (StateOwner.GUILD, None, {"agents": {}}, 7),
    ]


def test_agent_with_nothing_saved_gets_no_agent_state():
    manager = restarting_manager({(StateOwner.GUILD, None): ({"agents": {}}, 2)})
    ctx = Mock()

    manager._check_and_refresh_guild(ctx, "new_agent", None, AgentStatus.RUNNING)

    assert sent_states(ctx) == [(StateOwner.GUILD, None, {"agents": {}}, 2)]


@pytest.mark.parametrize(
    ("sender", "prev_status", "new_status"),
    [
        ("todo_agent", HeartbeatStatus.OK, AgentStatus.RUNNING),
        ("todo_agent", HeartbeatStatus.STARTING, AgentStatus.STARTING),
        ("guild-1#manager_agent", None, AgentStatus.RUNNING),
    ],
)
def test_no_state_is_sent_unless_an_agent_has_just_started(
    sender, prev_status, new_status
):
    manager = restarting_manager(
        {
            (StateOwner.AGENT, sender): ({"tasks": []}, 1),
            (StateOwner.GUILD, None): ({}, 1),
        }
    )
    ctx = Mock()

    manager._check_and_refresh_guild(ctx, sender, prev_status, new_status)

    manager.state_manager.get_state.assert_not_called()
    ctx._direct_send.assert_not_called()


def test_a_failed_state_load_is_reported_and_the_guild_state_still_sent():
    manager = restarting_manager(
        {
            (StateOwner.AGENT, "todo_agent"): RuntimeError("disk unavailable"),
            (StateOwner.GUILD, None): ({"agents": {}}, 4),
        }
    )
    ctx = Mock()

    manager._check_and_refresh_guild(ctx, "todo_agent", None, AgentStatus.RUNNING)

    ctx.send_error.assert_called_once()
    error = ctx.send_error.call_args.args[0]
    assert isinstance(error, StateFetchError)
    assert error.state_fetch_request.agent_id == "todo_agent"
    assert error.error == "disk unavailable"
    assert sent_states(ctx) == [(StateOwner.GUILD, None, {"agents": {}}, 4)]


def _handler(name: str):
    """The undecorated processor method: the @processor wrapper keeps it in its closure."""
    for cell in getattr(GuildManagerAgent, name).__closure__ or ():
        value = cell.cell_contents
        if callable(value) and getattr(value, "__name__", None) == name:
            return value
    raise AssertionError(f"no handler {name}")


def _ctx_from(sender_id: str, payload) -> Mock:
    ctx = Mock()
    ctx.payload = payload
    ctx.message.sender.id = sender_id
    ctx.message.format = get_qualified_class_name(type(payload))
    return ctx


def test_a_launch_routed_from_a_user_proxy_is_accepted():
    """``/add-agent``: the guild routes a user's proxy's message to ``system_topic``."""
    manager, calls = launching_manager()
    manager.guild.list_agents = Mock(return_value=[])
    manager.guild.get_agent = Mock(return_value=None)
    manager._announce_guild_refresh = Mock()
    ctx = _ctx_from("upa-u1", launch_request(requested_agent(), {}))

    try:
        _handler("launch_agent")(manager, ctx)
    finally:
        manager._stop_launching()

    assert "spawn" in calls
    ctx.send_error.assert_not_called()


def test_a_launch_forge_refuses_is_reported_not_spawned():
    """Forge answers 422 when the class isn't the app's or a need is unbound."""
    manager, calls = launching_manager()
    manager.guild.list_agents = Mock(return_value=[])
    manager._announce_guild_refresh = Mock()
    manager.metastore.ensure_agent.side_effect = ManagerAPIError(
        "dependency llm has no binding", status_code=422
    )
    ctx = _ctx_from("upa-u1", launch_request(requested_agent(), {}))

    try:
        _handler("launch_agent")(manager, ctx)
    finally:
        manager._stop_launching()

    assert "spawn" not in calls and "register" not in calls
    error = ctx.send_error.call_args.args[0]
    assert error.error_type == "AGENT_REFUSED"
    assert "no binding" in error.error_message


def test_the_manager_marks_its_own_row_running_before_launching_agents():
    manager, calls = launching_manager()
    manager.launch_triggered = False
    manager.organization_id = "org-1"
    manager_spec = Mock()
    manager.get_spec = Mock(return_value=manager_spec)
    manager.metastore.ensure_agent.side_effect = lambda *_: (
        calls.append("persist") or {"agent_id": manager.id}
    )
    manager.metastore.process_heartbeat.side_effect = lambda **kw: calls.append(
        ("status", kw["agent_id"], kw["agent_status"])
    )
    manager._launch_agents = Mock(
        side_effect=lambda *_: calls.append("launch") or False
    )

    try:
        manager._launch_guild_agents(Mock())
    finally:
        manager._stop_launching()

    manager.metastore.ensure_agent.assert_called_once_with("guild-1", manager_spec)
    manager.metastore.process_heartbeat.assert_called_once_with(
        guild_id="guild-1",
        agent_id=manager.id,
        agent_status=AgentStatus.RUNNING,
        guild_status=None,
        last_error=None,
    )
    assert calls == ["persist", ("status", manager.id, AgentStatus.RUNNING), "launch"]


def _added_agent_manager(ensure_response: dict):
    manager, calls = launching_manager()
    manager.guild.list_agents = Mock(return_value=[])
    manager.guild.get_agent = Mock(return_value=requested_agent())
    manager._announce_guild_refresh = Mock()
    manager.state_manager.get_state.return_value = SimpleNamespace(state={})
    manager.metastore.ensure_agent.side_effect = lambda *_: (
        calls.append("persist") or ensure_response
    )
    replies = []
    reply_ctx = Mock()
    reply_ctx.send.side_effect = replies.append
    manager._make_process_context = Mock(return_value=reply_ctx)
    return manager, calls, replies


def test_an_added_agent_without_its_keys_is_not_launched_and_the_requester_hears_why():
    from rustic_ai.core.agents.system.launch import (
        AgentLaunchResult,
        LaunchFailureReason,
    )
    from rustic_ai.core.agents.system.models import AgentLaunchResponse

    manager, calls, replies = _added_agent_manager(
        {
            "created": True,
            "missing_credentials": [
                {"kind": "secret", "key": "ANTHROPIC_API_KEY", "label": "Anthropic API key"}
            ],
        }
    )
    ctx = _ctx_from("upa-u1", launch_request(requested_agent(), {}))

    try:
        _handler("launch_agent")(manager, ctx)
    finally:
        manager._stop_launching()

    assert "spawn" not in calls, "an agent never launches without its credentials"
    ctx.send_error.assert_not_called()
    assert not [
        c.args[0] for c in ctx.send.call_args_list if isinstance(c.args[0], AgentLaunchResponse)
    ], "nothing says it is starting"
    failure = manager.launch_tracker.failure("reviewer-a")
    assert failure.reason == LaunchFailureReason.CREDENTIAL_MISSING
    assert [n.key for n in failure.missing_credentials] == ["ANTHROPIC_API_KEY"]
    assert "Anthropic API key" in failure.message
    # The outcome goes back along the request's own routes.
    assert manager._make_process_context.call_args.args[0] is ctx.message
    [result] = replies
    assert isinstance(result, AgentLaunchResult)
    assert (result.agent_id, result.agent_name, result.outcome) == (
        "reviewer-a",
        "Strict Reviewer",
        "failed",
    )
    assert [n.label for n in result.failure.missing_credentials] == ["Anthropic API key"]


def test_an_added_agent_with_its_keys_launches_and_is_named():
    from rustic_ai.core.agents.system.models import AgentLaunchResponse

    manager, calls, replies = _added_agent_manager(
        {"created": True, "missing_credentials": []}
    )
    ctx = _ctx_from("upa-u1", launch_request(requested_agent(), {}))

    try:
        _handler("launch_agent")(manager, ctx)
    finally:
        manager._stop_launching()

    assert calls == ["persist", "register", "spawn"]
    [response] = [
        c.args[0] for c in ctx.send.call_args_list if isinstance(c.args[0], AgentLaunchResponse)
    ]
    assert (response.agent_name, response.status) == (
        "Strict Reviewer",
        "Agent launch requested",
    )
    assert replies == [], "the outcome comes once the agent is running"
    assert manager._pending_launch_replies["reviewer-a"] is ctx.message


def test_removing_an_agent_drops_its_health():
    from rustic_ai.core.agents.system.models import RemoveAgentRequest

    manager, _ = launching_manager()
    manager.guild.remove_agent = Mock()
    manager._forget_agent_health = Mock()
    manager._announce_guild_refresh = Mock()
    manager.metastore.update_agent_status.return_value = {"found": True}
    ctx = _ctx_from("platform_api", RemoveAgentRequest(agent_id="reviewer-a"))

    try:
        _handler("remove_agent")(manager, ctx)
    finally:
        manager._stop_launching()

    manager._forget_agent_health.assert_called_once_with(ctx, "reviewer-a")


@pytest.mark.parametrize(
    "checktime",
    [
        pytest.param(lambda: datetime.now().isoformat(), id="naive-local"),
        pytest.param(lambda: datetime.now(timezone.utc).isoformat(), id="aware-utc"),
    ],
)
def test_health_check_answers_a_naive_or_an_aware_time(checktime):
    """A health check from an older gateway carries a naive local time; from this release, aware
    UTC. Either one is answered with an aware time and a real latency (rustic-studio
    agent-state-authority.md, "Times"; I-54)."""
    manager = object.__new__(GuildManagerAgent)
    manager.agent_spec = SimpleNamespace(qos=SimpleNamespace(latency=None))
    manager.launch_triggered = True
    sent = []
    ctx = SimpleNamespace(
        payload=HealthCheckRequest.model_validate({"checktime": checktime()}),
        send=sent.append,
    )

    # The processor's own method, without the message dispatch around it.
    GuildManagerAgent.send_heartbeat.__wfn__(manager, ctx)

    assert len(sent) == 1
    heartbeat = sent[0]
    assert heartbeat.checktime.utcoffset() is not None
    assert 0 <= heartbeat.checkmeta["observed_latency"] < 5000
