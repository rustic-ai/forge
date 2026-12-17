import asyncio
import json
import logging
import os
import re
import threading
import time
import uuid
from typing import TYPE_CHECKING, Any, Dict, List, Optional, Type

import nats
import nats.errors
import nats.js.api
import nats.js.errors

from rustic_ai.core.agents.system.launch import (
    LaunchFailureError,
    LaunchFailureReason,
    new_launch_id,
)
from rustic_ai.core.agents.system.launch_tracker import DEFAULT_LAUNCH_DEADLINE
from rustic_ai.core.guild.agent import Agent, AgentSpec
from rustic_ai.core.guild.dsl import GuildSpec
from rustic_ai.core.guild.execution.execution_engine import ExecutionEngine
from rustic_ai.core.messaging import Client, MessageTrackingClient, MessagingConfig

# A core before launch failure causes: a refusal carries its reason only.
try:
    from rustic_ai.core.agents.system.launch import LaunchFailureCause
except ImportError:
    LaunchFailureCause = None  # type: ignore[assignment,misc]

if TYPE_CHECKING:
    from redis import Redis

logger = logging.getLogger(__name__)

CONTROL_QUEUE = "forge:control:requests"
# How long a caller waits for a spawn's answer: longer than a leader failover.
SPAWN_REPLY_TIMEOUT_SECONDS = 60
_CTRL_RESPONSE_STREAM = "CTRL_RESPONSES"
_AGENT_STATUS_KV = "agent-status"
_DEFAULT_ACCEPTED_WARMUP_SECONDS = 0.1
# Status states of a launch that is up or on its way up.
_RUNNING_STATES = frozenset({"starting", "running"})
# A spawn that couldn't be sent is resent after this delay, doubling up to the cap.
_RESEND_FIRST_DELAY_SECONDS = 2.0
_RESEND_MAX_DELAY_SECONDS = 15.0


def _ctrl_sanitize(name: str) -> str:
    """Matches Go ctrlSanitize: replace ':', '.', '$' with '_'."""
    return name.replace(":", "_").replace(".", "_").replace("$", "_")


def _kv_sanitize(name: str) -> str:
    """Matches Go kvSanitize: allow only [a-zA-Z0-9-_.], replace others with '_'."""
    return re.sub(r"[^a-zA-Z0-9\-_.]", "_", name)


def _redis_client(host: str, port: int, db: int) -> "Redis":
    """Connects to the Redis control plane. Redis is optional: a Forge host on
    Redis installs it (rusticai-redis) into the guild manager's environment."""
    try:
        from redis import Redis
    except ImportError as exc:
        raise RuntimeError(
            "The Redis control plane needs the redis package; install "
            "rusticai-forge[redis], or set NATS_URL to use NATS."
        ) from exc
    return Redis(host=host, port=port, db=db)


def _decode_redis(value: bytes | str) -> str:
    if isinstance(value, bytes):
        return value.decode("utf-8")
    return value


def spawn_refusal(response: Dict[str, Any]) -> RuntimeError:
    """The error for a spawn Forge refused.

    A refusal that names its ``reason`` (and optionally its ``cause``), as intake's refusal of an
    effect nobody agreed to does (``spawn_rejected``, ``consent_required``), is a
    ``LaunchFailureError`` with them, so the launch failure carries them. A reason this core
    doesn't know is still a refused spawn; a cause it doesn't know is ``unknown``. A refusal
    without a reason is a bare ``RuntimeError``, as before.
    """
    error_msg = response.get("error") or response.get("message") or "unknown error"
    message = f"Forge rejected agent spawn: {error_msg}"
    reason = response.get("reason")
    if not isinstance(reason, str) or not reason:
        return RuntimeError(message)
    try:
        failure_reason = LaunchFailureReason(reason)
    except ValueError:
        failure_reason = LaunchFailureReason.SPAWN_REJECTED
    error = LaunchFailureError(failure_reason, message)
    cause = response.get("cause")
    if isinstance(cause, str) and cause and LaunchFailureCause is not None:
        try:
            error.cause = LaunchFailureCause(cause)
        except ValueError:
            error.cause = LaunchFailureCause.UNKNOWN
    return error


class _CommandNotSent(Exception):
    """A command never reached the control queue, so Forge can't act on it."""


def _stored_status(value: Optional[bytes]) -> Optional[dict]:
    """Return the agent status a NATS entry holds, or None when it holds none.

    The store removes a status when its TTL passes, so a stored status is live;
    the reader never judges expiry by its own clock. Where a TTL removed a
    status, the store leaves a marker with no value.
    """
    if not value:
        return None
    status = json.loads(value)
    return status if isinstance(status, dict) else None


class _NATSControlClient:
    """Sync wrapper around async nats-py for control plane operations."""

    def __init__(self, url: str) -> None:
        self._loop = asyncio.new_event_loop()
        self._thread = threading.Thread(
            target=self._loop.run_forever, daemon=True, name="nats-ctrl-loop"
        )
        self._thread.start()
        self._nc = self._run(nats.connect(url))
        self._js = self._nc.jetstream()
        self._streams_lock = threading.Lock()
        self._streams: set = set()

    def _run(self, coro, timeout: int = 30):
        return asyncio.run_coroutine_threadsafe(coro, self._loop).result(
            timeout=timeout
        )

    def _ensure_stream(
        self,
        name: str,
        subjects: list,
        max_age: float,
        retention: Optional[str] = None,
    ) -> None:
        with self._streams_lock:
            if name in self._streams:
                return

        async def _create():
            try:
                await self._js.stream_info(name)
            except Exception:
                cfg = nats.js.api.StreamConfig(
                    name=name,
                    subjects=subjects,
                    max_age=max_age,
                    retention=retention,
                )
                try:
                    await self._js.add_stream(cfg)
                except Exception:
                    # Race condition: another process (Go) already created the stream
                    try:
                        await self._js.stream_info(name)
                    except Exception:
                        pass

        self._run(_create())
        with self._streams_lock:
            self._streams.add(name)

    def push_command(self, queue_key: str, payload: bytes) -> None:
        stream_name = "CTRL_" + _ctrl_sanitize(queue_key)
        subject = "ctrl." + _ctrl_sanitize(queue_key)
        self._ensure_stream(
            stream_name,
            [subject],
            300.0,
            nats.js.api.RetentionPolicy.WORK_QUEUE,
        )

        async def _publish():
            await self._js.publish(subject, payload)

        self._run(_publish())

    def wait_response(self, request_id: str, timeout: int) -> Optional[bytes]:
        self._ensure_stream(_CTRL_RESPONSE_STREAM, ["ctrl.response.*"], 60.0)
        subject = "ctrl.response." + _ctrl_sanitize(request_id)
        consumer_name = "resp-" + uuid.uuid4().hex[:12]

        async def _fetch():
            config = nats.js.api.ConsumerConfig(
                durable_name=consumer_name,
                filter_subject=subject,
                ack_policy=nats.js.api.AckPolicy.NONE,
                deliver_policy=nats.js.api.DeliverPolicy.ALL,
                max_deliver=1,
                inactive_threshold=10.0,
            )
            try:
                sub = await self._js.pull_subscribe(
                    subject,
                    durable=consumer_name,
                    stream=_CTRL_RESPONSE_STREAM,
                    config=config,
                )
            except Exception as e:
                logger.error("Failed to create pull subscriber for response: %s", e)
                return None
            try:
                msgs = await sub.fetch(1, timeout=float(timeout))
                return msgs[0].data if msgs else None
            except (nats.errors.TimeoutError, asyncio.TimeoutError):
                return None
            finally:
                try:
                    await sub.unsubscribe()
                except Exception:
                    pass
                try:
                    await self._js.delete_consumer(_CTRL_RESPONSE_STREAM, consumer_name)
                except Exception:
                    pass

        return self._run(_fetch(), timeout=timeout + 10)

    def get_status(self, guild_id: str, agent_id: str) -> Optional[dict]:
        key = _kv_sanitize(guild_id) + "." + _kv_sanitize(agent_id)

        async def _get():
            try:
                kv = await self._js.key_value(_AGENT_STATUS_KV)
            except Exception:
                return None
            try:
                entry = await kv.get(key)
                return _stored_status(entry.value)
            except nats.js.errors.KeyNotFoundError:
                return None

        try:
            return self._run(_get())
        except Exception as e:
            logger.debug("Failed to get agent status from NATS KV: %s", e)
            return None

    def close(self) -> None:
        try:
            self._run(self._nc.drain(), timeout=5)
        except Exception:
            pass
        self._loop.call_soon_threadsafe(self._loop.stop)
        self._thread.join(timeout=2)


class RemoteAgentProxy(Agent):
    """Lightweight proxy returned by ForgeExecutionEngine for remotely managed agents."""

    def __init__(self, spec: AgentSpec):
        self.agent_spec = spec

    async def run(self):
        pass


class ForgeExecutionEngine(ExecutionEngine):
    """
    Forge-specific implementation of the ExecutionEngine.
    Dispatches start/stop commands via a control queue (Redis or NATS) and reads
    agent statuses directly from the corresponding backend store.
    """

    def __init__(self, guild_id: str, organization_id: str) -> None:
        super().__init__(guild_id, organization_id)
        self._agents: Dict[str, AgentSpec] = {}
        # The launch this engine last requested for each agent; a status Forge reports for any
        # other launch of the agent is stale.
        self._launch_ids: Dict[str, str] = {}
        self._launch_ids_lock = threading.Lock()
        # Spawns that couldn't be sent, by agent: set to end their resends.
        self._resends: Dict[str, threading.Event] = {}
        self._resend_first_delay = _RESEND_FIRST_DELAY_SECONDS
        self._resend_max_delay = _RESEND_MAX_DELAY_SECONDS
        # How long resends go on when the guild names no launch deadline; None: the guild's.
        self._resend_window: Optional[float] = None
        self._accepted_warmup_seconds = float(
            os.environ.get(
                "FORGE_AGENT_ACCEPTED_WARMUP_SECONDS",
                str(_DEFAULT_ACCEPTED_WARMUP_SECONDS),
            )
        )

        nats_url = os.environ.get("NATS_URL")
        if nats_url:
            self._backend = "nats"
            self._nats = _NATSControlClient(nats_url)
        else:
            self._backend = "redis"
            host = os.environ.get("REDIS_HOST", "localhost")
            port = int(os.environ.get("REDIS_PORT", "6379"))
            db = int(os.environ.get("REDIS_DB", "0"))
            self._rdb = _redis_client(host=host, port=port, db=db)

    def _send_command(self, command: str, payload: dict) -> Optional[dict]:
        """Sends a command to the control queue and waits for a response.

        None when no answer came: the command may still be applied. Raises ``_CommandNotSent``
        when it never reached the queue.
        """
        req_id = payload["request_id"]
        wrapper = {"command": command, "payload": payload}
        # A spawn is answered once its placement is written, which a leader failover can delay:
        # 60 s outlasts the failover bound.
        timeout = SPAWN_REPLY_TIMEOUT_SECONDS if command == "spawn" else 10

        if self._backend == "nats":
            try:
                self._nats.push_command(CONTROL_QUEUE, json.dumps(wrapper).encode())
            except Exception as e:
                raise _CommandNotSent(f"Failed to push {command} to NATS: {e}") from e
            try:
                data = self._nats.wait_response(req_id, timeout)
                return json.loads(data) if data else None
            except Exception as e:
                logger.error("Failed to read %s response from NATS: %s", command, e)
                return None
        else:
            resp_key = f"forge:control:response:{req_id}"
            try:
                self._rdb.lpush(CONTROL_QUEUE, json.dumps(wrapper))
            except Exception as e:
                raise _CommandNotSent(f"Failed to push {command} to Redis: {e}") from e
            try:
                res = self._rdb.brpop(resp_key, timeout=timeout)
                if not res:
                    logger.error(
                        "Timeout waiting for %s response on %s", command, resp_key
                    )
                    return None
                return json.loads(_decode_redis(res[1]))
            except Exception as e:
                logger.error("Failed to read %s response from Redis: %s", command, e)
                return None

    def run_agent(
        self,
        guild_spec: GuildSpec,
        agent_spec: AgentSpec,
        messaging_config: MessagingConfig,
        machine_id: int,
        client_type: Type[Client] = MessageTrackingClient,
        client_properties: Dict[str, Any] = None,
        default_topic: str = "default_topic",
        launch_id: Optional[str] = None,
    ) -> Optional[Agent]:
        req_id = str(uuid.uuid4())
        launch_id = launch_id or new_launch_id()
        org_id = self.organization_id

        # Inherit Redis connection parameters for Redis backends only
        if (
            self._backend == "redis"
            and messaging_config.backend_class == "RedisMessagingBackend"
            and "redis_client" not in messaging_config.backend_config
        ):
            kwargs = self._rdb.connection_pool.connection_kwargs
            messaging_config.backend_config["redis_client"] = {
                "host": kwargs.get("host", "localhost"),
                "port": kwargs.get("port", 6379),
                "db": kwargs.get("db", 0),
            }

        merged_client_properties = dict(client_properties or {})
        if org_id and "organization_id" not in merged_client_properties:
            merged_client_properties["organization_id"] = org_id

        payload = {
            "request_id": req_id,
            "organization_id": org_id,
            "guild_id": self.guild_id,
            "agent_spec": agent_spec.model_dump(),
            "messaging_config": messaging_config.model_dump(),
            "machine_id": machine_id,
            "client_type": (
                client_type.__name__
                if hasattr(client_type, "__name__")
                else str(client_type)
            ),
            "client_properties": merged_client_properties,
            "launch_id": launch_id,
        }

        self._end_resends(agent_spec.id)
        try:
            response = self._send_command("spawn", payload)
        except _CommandNotSent as e:
            # Forge has learned nothing, so this is no failure: the launch stays tracked and the
            # same spawn is resent until a push succeeds, the agent is stopped, or the launch
            # deadline passes (agent-state-authority.md, "A spawn that can't be sent is resent
            # until its deadline").
            logger.warning("%s; resending it until it is sent", e)
            self._agents[agent_spec.id] = agent_spec
            self._launch_ids[agent_spec.id] = launch_id
            self._start_resends(
                agent_spec.id, payload, self._resend_window_of(guild_spec)
            )
            return RemoteAgentProxy(agent_spec)
        if not response:
            # No answer says nothing about the launch: it may still be accepted after a failover.
            # Its launch id stays tracked, so its status and launch events are recognised, and the
            # failure is silence, which the platform withdraws if it sees the launch running.
            self._agents[agent_spec.id] = agent_spec
            self._launch_ids[agent_spec.id] = launch_id
            raise LaunchFailureError(
                LaunchFailureReason.DISPATCH_TIMEOUT,
                f"Forge did not answer the spawn of {agent_spec.id} within {SPAWN_REPLY_TIMEOUT_SECONDS} s",
            )
        if not response.get("success", False):
            raise spawn_refusal(response)

        self._agents[agent_spec.id] = agent_spec
        # A spawn refused because the agent's launch is still live is answered with that launch:
        # the agent runs under it, so its statuses and stops are that launch's.
        self._launch_ids[agent_spec.id] = response.get("launch_id") or launch_id
        self._wait_for_initial_warmup()
        return RemoteAgentProxy(agent_spec)

    def _resend_window_of(self, guild_spec: GuildSpec) -> float:
        if self._resend_window is not None:
            return self._resend_window
        properties = getattr(guild_spec, "properties", None)
        seconds = (
            properties.get("launch_deadline_seconds")
            if isinstance(properties, dict)
            else None
        )
        if isinstance(seconds, (int, float)) and seconds > 0:
            return float(seconds)
        return DEFAULT_LAUNCH_DEADLINE.total_seconds()

    def _start_resends(
        self,
        agent_id: str,
        payload: dict,
        window: Optional[float],
        command: str = "spawn",
    ) -> None:
        """Resend a command whose push failed, in the background. One command per agent is resent
        at a time: a newer spawn or stop of the agent ends the resends of the one before."""
        stop = threading.Event()
        self._resends[agent_id] = stop
        threading.Thread(
            target=self._resend,
            args=(agent_id, command, dict(payload), window, stop),
            name=f"forge-resend-{command}-{agent_id}",
            daemon=True,
        ).start()

    def _end_resends(self, agent_id: str) -> None:
        stop = self._resends.pop(agent_id, None)
        if stop is not None:
            stop.set()

    def _resend(
        self,
        agent_id: str,
        command: str,
        payload: dict,
        window: Optional[float],
        stop: threading.Event,
    ) -> None:
        """Resend ``command`` until a push succeeds, ``stop`` is set, or ``window`` seconds pass
        (a spawn's launch deadline; a stop has none)."""
        requested = payload.get("launch_id")
        give_up_at = None if window is None else time.monotonic() + window
        delay = self._resend_first_delay
        while not stop.wait(delay):
            if give_up_at is not None and time.monotonic() >= give_up_at:
                logger.error(
                    "Gave up resending the spawn of %s: its launch deadline passed",
                    agent_id,
                )
                return
            payload["request_id"] = str(uuid.uuid4())
            try:
                response = self._send_command(command, payload)
            except _CommandNotSent as e:
                logger.warning("%s; resending it", e)
                delay = min(delay * 2, self._resend_max_delay)
                continue
            if self._resends.get(agent_id) is stop:
                del self._resends[agent_id]
            if command != "spawn":
                if response and not response.get("success", False):
                    logger.error(
                        "Agent stop failed remotely: %s",
                        response.get("error") or response.get("message"),
                    )
                return
            if response and response.get("success", False):
                live = response.get("launch_id")
                if live:
                    # The live launch the reply names, unless a stop or a newer launch came since.
                    with self._launch_ids_lock:
                        if (
                            not stop.is_set()
                            and self._launch_ids.get(agent_id) == requested
                        ):
                            self._launch_ids[agent_id] = live
            elif response:
                # Forge refused it; its own launch events report the cause, and the launch
                # deadline bounds the launch.
                logger.error(
                    "Forge rejected the resent spawn of %s: %s",
                    agent_id,
                    spawn_refusal(response),
                )
            return

    def stop_agent(self, guild_id: str, agent_id: str) -> None:
        """Stop an agent. Stopping one that is not running is not an error."""
        req_id = str(uuid.uuid4())
        payload = {
            "request_id": req_id,
            "organization_id": self.organization_id,
            "guild_id": guild_id,
            "agent_id": agent_id,
        }
        # The stop names the launch it is for; Forge fills its generation. Without one, Forge
        # stops the launch it placed for the agent before this stop, or, holding none, every
        # launch a node lists for the agent.
        # The stop ends the spawn's resends before it is sent: nothing launches after it.
        self._end_resends(agent_id)
        launch_id = self._launch_ids.get(agent_id)
        if launch_id:
            payload["launch_id"] = launch_id

        try:
            response = self._send_command("stop", payload)
        except _CommandNotSent as e:
            # Lost, the stop would leave the agent running: it is resent until it is sent, or a
            # newer spawn or stop of the agent replaces it (agent-state-authority.md, "A stop
            # that can't be sent is resent until it is").
            logger.warning("%s; resending it until it is sent", e)
            self._start_resends(agent_id, payload, None, command="stop")
            response = None
        if response and not response.get("success", False):
            logger.error(
                "Agent stop failed remotely: %s",
                response.get("error") or response.get("message"),
            )

        self._agents.pop(agent_id, None)
        self._launch_ids.pop(agent_id, None)

    def adopt_launch(
        self,
        guild_id: str,
        agent_id: str,
        launch_id: str,
        replaced_launch_id: Optional[str] = None,
    ) -> None:
        """Forge reports the agent runs under ``launch_id``: its statuses are this launch's now.

        Not when that would undo something newer: an event naming the launch it replaces applies
        only while the engine holds that launch or none, so a late one can't take over from a
        launch a retry started since.
        """
        if guild_id != self.guild_id or not launch_id:
            return
        with self._launch_ids_lock:
            held = self._launch_ids.get(agent_id)
            if replaced_launch_id and held and held != replaced_launch_id:
                return
            self._launch_ids[agent_id] = launch_id

    def current_launch_id(self, guild_id: str, agent_id: str) -> Optional[str]:
        if guild_id != self.guild_id:
            return None
        return self._launch_ids.get(agent_id)

    def _get_status(self, guild_id: str, agent_id: str) -> Optional[dict]:
        """The agent's stored status; raises when the store can't be read."""
        if self._backend == "nats":
            return self._nats.get_status(guild_id, agent_id)
        val = self._rdb.get(f"forge:agent:status:{guild_id}:{agent_id}")
        return json.loads(_decode_redis(val)) if val else None

    def _status_is_running(self, agent_id: str, status: dict) -> bool:
        expected = self._launch_ids.get(agent_id)
        reported = status.get("launch_id")
        if expected and reported and reported != expected:
            # Another launch's status: this launch has no status of its own yet.
            return agent_id in self._agents
        return status.get("state", "unknown") in _RUNNING_STATES

    def is_agent_running(self, guild_id: str, agent_id: str) -> bool:
        try:
            status = self._get_status(guild_id, agent_id)
        except Exception as e:
            logger.error("Failed to check agent status from %s: %s", self._backend, e)
            return False
        if status is not None:
            return self._status_is_running(agent_id, status)
        return guild_id == self.guild_id and agent_id in self._agents

    def is_launch_running(self, guild_id: str, agent_id: str, launch_id: str) -> bool:
        """Whether the status Forge stores for the agent is ``launch_id``'s, running or starting.

        Unlike ``is_agent_running``, no status is no answer: it says nothing about that launch.
        """
        try:
            status = self._get_status(guild_id, agent_id)
        except Exception as e:
            logger.error("Failed to check agent status from %s: %s", self._backend, e)
            return False
        return (
            status is not None
            and status.get("launch_id") == launch_id
            and status.get("state") in _RUNNING_STATES
        )

    def get_agents_in_guild(self, guild_id: str) -> Dict[str, AgentSpec]:
        return dict(self._agents)

    def find_agents_by_name(self, guild_id: str, agent_name: str) -> List[AgentSpec]:
        return [spec for spec in self._agents.values() if spec.name == agent_name]

    def shutdown(self) -> None:
        """Stops all agents tracked by this engine instance."""
        agent_ids = list(self._agents.keys())
        for aid in agent_ids:
            self.stop_agent(self.guild_id, aid)
        if self._backend == "nats":
            self._nats.close()

    def _wait_for_initial_warmup(self) -> None:
        if self._accepted_warmup_seconds <= 0:
            return
        time.sleep(self._accepted_warmup_seconds)
