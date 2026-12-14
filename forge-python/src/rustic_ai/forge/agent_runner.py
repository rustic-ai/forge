import json
import logging
import os
from pathlib import Path
import sys
import tempfile
from typing import Any, Optional

from rustic_ai.core.guild.agent import AgentSpec
from rustic_ai.core.guild.dsl import GuildSpec
from rustic_ai.core.messaging import MessagingConfig

from rustic_ai.forge.agent_wrapper import ForgeAgentWrapper

log_level = os.getenv("LOG_LEVEL", "INFO").upper()

logging.basicConfig(
    level=getattr(logging, log_level),
    format="[%(asctime)s] %(levelname)s [%(name)s.%(funcName)s:%(lineno)d] %(message)s",
    handlers=[logging.StreamHandler(sys.stdout)],
    force=True,
)


def quiet_httpx(level: str) -> None:
    """httpx logs every response at INFO, one line per call to Forge or an LLM API: keep its
    warnings only, unless the level is DEBUG. A logger's level outlives later basicConfig calls."""
    if level.upper() != "DEBUG":
        logging.getLogger("httpx").setLevel(logging.WARNING)


quiet_httpx(log_level)

logger = logging.getLogger("forge.runner")

SUPERVISOR_ZMQ_BACKEND_CLASS = "SupervisorZmqMessagingBackend"
SUPERVISOR_ZMQ_BACKEND_MODULE = "rustic_ai.forge.messaging.supervisor_backend"
SUPERVISOR_ZMQ_ENDPOINT_ENV = "FORGE_SUPERVISOR_ZMQ_ENDPOINT"
SUPERVISOR_ZMQ_CONFIG_ENV = "FORGE_SUPERVISOR_ZMQ_CONFIG_JSON"

# The launch manifest: a file Forge writes for each launch, holding what used to be passed in
# environment variables (Linux caps each one at 128 KiB). Credentials stay in the environment.
LAUNCH_MANIFEST_ENV = "FORGE_LAUNCH_MANIFEST"
LAUNCH_ID_ENV = "FORGE_LAUNCH_ID"
LAUNCH_MANIFEST_SCHEMA_VERSION = 1
LAUNCH_RESULT_DIR = ".forge"


class LaunchManifest:
    """What one launch of an agent needs, from Forge's manifest file or, failing that, the
    environment variables older Forge versions set."""

    def __init__(
        self,
        launch_id: Optional[str],
        guild_spec_json: str,
        agent_spec_json: str,
        messaging: dict,
    ) -> None:
        self.launch_id = launch_id
        self.guild_spec_json = guild_spec_json
        self.agent_spec_json = agent_spec_json
        self.messaging = messaging

    @classmethod
    def load(cls) -> "LaunchManifest":
        launch_id = os.getenv(LAUNCH_ID_ENV) or None
        path = os.getenv(LAUNCH_MANIFEST_ENV)
        if path:
            with open(path, "r", encoding="utf-8") as handle:
                data = json.load(handle)
            if not isinstance(data, dict):
                raise ValueError(f"{LAUNCH_MANIFEST_ENV} must hold a JSON object.")
            version = data.get("schema_version")
            if version != LAUNCH_MANIFEST_SCHEMA_VERSION:
                raise ValueError(
                    f"Unsupported launch manifest schema_version {version!r}"
                )
            for key in ("guild_spec", "agent_spec"):
                if not isinstance(data.get(key), dict):
                    raise ValueError(f"The launch manifest has no {key}.")
            messaging = data.get("messaging")
            if messaging is None:
                messaging = {}
            if not isinstance(messaging, dict):
                raise ValueError("The launch manifest's messaging must be an object.")
            return cls(
                launch_id=data.get("launch_id") or launch_id,
                guild_spec_json=json.dumps(data["guild_spec"]),
                agent_spec_json=json.dumps(data["agent_spec"]),
                messaging=messaging,
            )

        guild_spec_json = os.getenv("FORGE_GUILD_JSON")
        if not guild_spec_json:
            raise ValueError(
                f"Neither {LAUNCH_MANIFEST_ENV} nor FORGE_GUILD_JSON is set."
            )
        agent_spec_json = os.getenv("FORGE_AGENT_CONFIG_JSON")
        if not agent_spec_json:
            raise ValueError("FORGE_AGENT_CONFIG_JSON environment variable is missing.")
        return cls(launch_id, guild_spec_json, agent_spec_json, {})

    def messaging_settings(self) -> tuple[str, str, Any]:
        """The messaging client's type, module and properties.

        A client set in the environment (supervisor-zmq sets its own there) replaces the
        manifest's as a whole: a module or properties belong to their client type.
        """
        env_type = os.getenv("FORGE_CLIENT_TYPE")
        if env_type or not self.messaging:
            return (
                env_type or "InMemoryMessagingBackend",
                os.getenv("FORGE_CLIENT_MODULE", ""),
                os.getenv("FORGE_CLIENT_PROPERTIES_JSON", "{}"),
            )
        return (
            self.messaging.get("client_type") or "InMemoryMessagingBackend",
            self.messaging.get("client_module") or "",
            self.messaging.get("client_properties") or {},
        )


def write_launch_result(
    launch_id: Optional[str],
    phase: str,
    reason: Optional[str] = None,
    reported: bool = False,
    cause: Optional[str] = None,
) -> None:
    """Tell the supervisor how this launch ended, in ``.forge/launch-result-<launch_id>.json``.

    A terminal startup failure stops the supervisor's restarts; ``reported`` says whether the
    agent published the failure itself, so the supervisor publishes it only if it did not.
    ``cause`` says what went wrong; the supervisor takes the verdict from it when it is set.
    """
    if not launch_id:
        return
    try:
        directory = Path(LAUNCH_RESULT_DIR)
        directory.mkdir(mode=0o700, exist_ok=True)
        result = {"phase": phase, "reason": reason, "reported": reported}
        if cause:
            result["cause"] = cause
        payload = json.dumps(result)
        fd, tmp = tempfile.mkstemp(dir=directory, prefix=".launch-result-")
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            handle.write(payload)
        os.replace(tmp, directory / f"launch-result-{launch_id}.json")
    except Exception:
        logger.exception("Could not write the launch result for %s", launch_id)


def _load_guild_spec(guild_spec_json: str) -> GuildSpec:
    """
    Load the guild spec this agent belongs to.

    Validation is tolerant of agent classes that are not importable in *this* process:
    an agent only installs the packages it needs, so a sibling's plugin classes are
    routinely absent here. rusticai-core (>=1.3.0) keeps such specs as opaque properties
    rather than failing, and re-validates strictly when an agent is actually built.
    """
    return GuildSpec.model_validate_json(guild_spec_json)


def _load_agent_spec(agent_spec_json: str) -> AgentSpec:
    """
    Load this process's own agent spec.

    Unlike the guild spec, this one is expected to be fully resolvable here — the agent's
    own classes must be importable in its own environment. Declare any plugin packages the
    spec's properties reference via `forge_extra_deps` on the agent spec.
    """
    return AgentSpec.model_validate_json(agent_spec_json)


def _load_backend_config(client_props: dict, client_type_str: str) -> dict:
    if "backend_config" in client_props:
        raw_backend_config = client_props["backend_config"]
    else:
        raw_backend_config = {
            key: value
            for key, value in client_props.items()
            if key != "organization_id"
        }
    if not isinstance(raw_backend_config, dict):
        raise ValueError(
            "FORGE_CLIENT_PROPERTIES_JSON backend_config must be a JSON object."
        )

    backend_config = dict(raw_backend_config)

    if client_type_str == SUPERVISOR_ZMQ_BACKEND_CLASS:
        raw_supervisor_config = os.getenv(SUPERVISOR_ZMQ_CONFIG_ENV, "")
        if raw_supervisor_config:
            supervisor_config = json.loads(raw_supervisor_config)
            if not isinstance(supervisor_config, dict):
                raise ValueError(
                    f"{SUPERVISOR_ZMQ_CONFIG_ENV} must decode to a JSON object."
                )
            backend_config = supervisor_config | backend_config

        endpoint = os.getenv(SUPERVISOR_ZMQ_ENDPOINT_ENV, "")
        if endpoint and "endpoint" not in backend_config:
            backend_config["endpoint"] = endpoint

    return backend_config


def main():
    # Read first, so an unreadable manifest is still reported under its launch.
    launch_id: Optional[str] = os.getenv(LAUNCH_ID_ENV) or None
    wrapper: Optional[ForgeAgentWrapper] = None
    try:
        logger.info("Starting Forge Agent Runner...")

        manifest = LaunchManifest.load()
        launch_id = manifest.launch_id

        guild_spec = _load_guild_spec(manifest.guild_spec_json)
        logger.debug(f"Loaded GuildSpec: {guild_spec.id} ({guild_spec.name})")

        agent_spec = _load_agent_spec(manifest.agent_spec_json)
        logger.info(f"Loaded AgentSpec: {agent_spec.id} ({agent_spec.name})")

        client_type_str, client_module_str, raw_client_props = (
            manifest.messaging_settings()
        )
        client_props = (
            json.loads(raw_client_props)
            if isinstance(raw_client_props, str)
            else dict(raw_client_props)
        )
        if not isinstance(client_props, dict):
            raise ValueError(
                "FORGE_CLIENT_PROPERTIES_JSON must decode to a JSON object."
            )

        backend_config = _load_backend_config(client_props, client_type_str)

        if client_type_str == SUPERVISOR_ZMQ_BACKEND_CLASS and not client_module_str:
            client_module_str = SUPERVISOR_ZMQ_BACKEND_MODULE

        if (
            client_type_str == "RedisMessagingBackend"
            and "redis_client" not in backend_config
        ):
            backend_config["redis_client"] = {
                "host": os.getenv("REDIS_HOST", "localhost"),
                "port": int(os.getenv("REDIS_PORT", "6379")),
                "db": int(os.getenv("REDIS_DB", "0")),
            }
        elif (
            client_type_str == "NATSMessagingBackend"
            and "nats_client" not in backend_config
        ):
            nats_url = os.getenv("NATS_URL", "nats://localhost:4222")
            backend_config["nats_client"] = {"servers": [nats_url]}

        organization_id = client_props.pop("organization_id", None)

        messaging_config = MessagingConfig(
            backend_module=client_module_str,
            backend_class=client_type_str,
            backend_config=backend_config,
        )

        logger.info(f"Using Messaging Backend: {client_type_str}")

        machine_id = hash(f"{guild_spec.id}-{agent_spec.id}") % 256

        wrapper = ForgeAgentWrapper(
            guild_spec=guild_spec,
            agent_spec=agent_spec,
            messaging_config=messaging_config,
            machine_id=machine_id,
            organization_id=organization_id,
            launch_id=launch_id,
        )
        launch_id = wrapper.launch_id

        wrapper.run()

        logger.info("Forge Agent Runner exited gracefully.")
        sys.exit(0)

    except Exception as e:
        logger.critical(f"Forge Agent Runner crashed: {e}", exc_info=True)
        if wrapper is not None and wrapper.launch_failure_reason is not None:
            # An older core has no cause; the supervisor then decides from the reason.
            cause = getattr(wrapper, "launch_failure_cause", None)
            write_launch_result(
                launch_id,
                "failed",
                wrapper.launch_failure_reason.value,
                wrapper.launch_failure_reported,
                cause=cause.value if cause is not None else None,
            )
        elif wrapper is None:
            # The launch config itself is unusable: no restart will fix it.
            write_launch_result(launch_id, "failed", _config_failure_reason(e), False)
        sys.exit(1)


def _config_failure_reason(error: BaseException) -> str:
    from pydantic import ValidationError

    from rustic_ai.core.agents.system.launch import LaunchFailureReason

    if isinstance(error, (ValidationError, ValueError, OSError)):
        return LaunchFailureReason.INVALID_SPEC.value
    return LaunchFailureReason.INTERNAL_ERROR.value


if __name__ == "__main__":
    main()
