"""Forge's Go launch protocol values validate as rustic-ai core's models."""

import json
import re
import subprocess

import pytest

from rustic_ai.core.agents.system.launch import (
    SILENCE_REASONS,
    TERMINAL_REASONS,
    AgentLaunchEvent,
    AgentLaunchPhase,
    LaunchFailureReason,
    PlatformSenders,
    RetryAgentLaunchRequest,
)
from rustic_ai.core.agents.system.models import RemoveAgentRequest, StopGuildRequest
from rustic_ai.core.guild.agent_ext.mixins.health import (
    AgentsHealthReport,
    HeartbeatStatus,
)
from rustic_ai.core.utils.basic_class_utils import get_qualified_class_name


@pytest.fixture(scope="module")
def samples(helper_bin):
    result = subprocess.run(
        [str(helper_bin), "launch-protocol-samples"], input=b"", capture_output=True
    )
    if result.returncode != 0:
        pytest.fail(f"Go binary failed: {result.stderr.decode('utf-8')}")
    return json.loads(result.stdout)


def test_go_reason_codes_equal_cores(samples):
    assert samples["reasons"] == [r.value for r in LaunchFailureReason]
    assert set(samples["terminal_reasons"]) == {r.value for r in TERMINAL_REASONS}


def test_go_silence_reasons_equal_cores(samples):
    assert set(samples["silence_reasons"]) == {r.value for r in SILENCE_REASONS}


def test_go_evidence_events_validate_as_core_events(samples):
    recovered, adopted = [
        AgentLaunchEvent.model_validate(e) for e in samples["evidence_events"]
    ]
    assert recovered.phase == AgentLaunchPhase.RECOVERED
    assert recovered.detail["withdrawn_reason"] == "dispatch_timeout"
    assert adopted.phase == AgentLaunchPhase.ADOPTED
    assert adopted.detail["generation"] == 5
    assert isinstance(adopted.detail["replaced_launch_id"], str)


def test_go_launch_events_validate_as_core_events(samples):
    events = [AgentLaunchEvent.model_validate(e) for e in samples["events"]]
    failed, retrying, preparing = events

    assert failed.phase == AgentLaunchPhase.FAILED
    assert failed.reason == LaunchFailureReason.CREDENTIAL_MISSING
    assert failed.terminal is True
    assert failed.source == "forge"
    assert [(n.kind, n.key, n.label) for n in failed.missing_credentials] == [
        ("secret", "OPENAI_API_KEY", "OpenAI API key")
    ]
    assert retrying.reason == LaunchFailureReason.DEPENDENCY_INSTALL_FAILED
    assert (retrying.attempt, retrying.max_attempts) == (2, 4)
    assert retrying.next_retry_at is not None
    assert retrying.detail == {"exit_code": 1}
    assert preparing.reason is None and preparing.terminal is False
    # Round trip: core reads what Go wrote, and writes it back the same.
    for raw, event in zip(samples["events"], events):
        again = event.model_dump(mode="json")
        assert {k: again[k] for k in raw if k not in ("at", "next_retry_at")} == {
            k: raw[k] for k in raw if k not in ("at", "next_retry_at")
        }


def test_go_health_report_validates_with_guild_health(samples):
    raw = samples["health_report"]
    report = AgentsHealthReport.model_validate(raw)
    manager = report.agents["g-1#manager_agent"]
    assert manager.checkstatus == HeartbeatStatus.ERROR
    assert manager.failure.reason == LaunchFailureReason.CREDENTIAL_MISSING
    assert manager.launch_id == manager.failure.launch_id
    assert [n.key for n in manager.failure.missing_credentials] == ["OPENAI_API_KEY"]
    # Go sends guild_health, which core computes the same way.
    assert raw["guild_health"] == report.guild_health.value


def test_go_platform_requests_validate(samples):
    retry = RetryAgentLaunchRequest.model_validate(samples["retry_request"])
    assert retry.requested_by == "u1" and retry.agent_ids == ["a"]
    stop = StopGuildRequest.model_validate(samples["stop_request"])
    assert (stop.guild_id, stop.user_id) == ("g-1", "u1")
    assert set(samples["senders"]) == set(PlatformSenders.ALL)


def test_go_formats_name_core_classes(samples):
    from rustic_ai.core.agents.system.launch import RetryAgentLaunchRequest as Retry

    assert samples["formats"] == {
        "event": get_qualified_class_name(AgentLaunchEvent),
        "health": get_qualified_class_name(AgentsHealthReport),
        "retry": get_qualified_class_name(Retry),
        "stop": get_qualified_class_name(StopGuildRequest),
        "remove": get_qualified_class_name(RemoveAgentRequest),
    }


def test_go_launch_ids_are_ulids(samples):
    ids = samples["launch_ids"]
    assert all(re.fullmatch(r"[0-9A-HJKMNP-TV-Z]{26}", i) for i in ids)
    assert ids[0] != ids[1]
