from __future__ import annotations

from enum import Enum
from typing import Any, Optional
from urllib.parse import quote

import httpx
from rustic_ai.core.agents.system.launch import CredentialNeed
from rustic_ai.core.agents.system.launch_mixin import KEEP
from rustic_ai.core.guild.agent import AgentSpec
from rustic_ai.core.guild.dsl import GuildSpec
from rustic_ai.core.guild.metastore.models import AgentStatus, GuildStatus
from rustic_ai.core.messaging.core.message import RoutingRule


def parse_credential_needs(raw: Any) -> list[CredentialNeed]:
    """The credentials Forge says an agent would launch without (ensure_agent's
    ``missing_credentials``). An entry that doesn't parse is skipped."""
    needs: list[CredentialNeed] = []
    for entry in raw or []:
        try:
            needs.append(CredentialNeed.model_validate(entry))
        except Exception:
            continue
    return needs


class ManagerAPIError(RuntimeError):
    """Raised when manager metastore API calls fail."""

    def __init__(self, message: str, status_code: Optional[int] = None) -> None:
        super().__init__(message)
        self.status_code = status_code


class ManagerMetastoreClient:
    def __init__(
        self,
        base_url: str,
        token: Optional[str] = None,
        timeout_seconds: float = 10.0,
        client: Optional[httpx.Client] = None,
    ) -> None:
        headers: dict[str, str] = {}
        if token:
            headers["X-Forge-Manager-Token"] = token
            headers["Authorization"] = f"Bearer {token}"

        self._auth_headers = headers
        self._owns_client = client is None
        self._client = client or httpx.Client(
            base_url=base_url.rstrip("/"),
            timeout=timeout_seconds,
            headers=headers,
        )

    def close(self) -> None:
        if self._owns_client:
            self._client.close()

    def __enter__(self) -> "ManagerMetastoreClient":
        return self

    def __exit__(self, *_: Any) -> None:
        self.close()

    def ensure_guild(
        self, guild_spec: GuildSpec, organization_id: str, created_by: str
    ) -> dict[str, Any]:
        payload = {
            "guild_spec": guild_spec.model_dump(mode="json", exclude_none=True),
            "organization_id": organization_id,
            "created_by": created_by,
        }
        return self._request("POST", "/manager/guilds/ensure", json=payload)

    def get_guild_spec(self, guild_id: str) -> dict[str, Any]:
        gid = quote(guild_id, safe="")
        return self._request("GET", f"/manager/guilds/{gid}/spec")

    def get_catalog_agent(
        self,
        class_name: str,
        app_id: Optional[str] = None,
        app_version: Optional[str] = None,
    ) -> dict[str, Any]:
        """The catalog entry for ``class_name``. An app's own agent classes are
        catalogued per app version, so they are found only with the app's id and
        version."""
        encoded_class_name = quote(class_name, safe="")
        path = f"/catalog/agents/{encoded_class_name}"
        if app_id and app_version:
            path += f"?app_id={quote(app_id, safe='')}&app_version={quote(app_version, safe='')}"
        return self._request("GET", path)

    def update_guild_status(self, guild_id: str, status: GuildStatus) -> dict[str, Any]:
        gid = quote(guild_id, safe="")
        payload = {"status": _enum_wire_value(status)}
        return self._request("PATCH", f"/manager/guilds/{gid}/status", json=payload)

    def ensure_agent(
        self,
        guild_id: str,
        agent_spec: AgentSpec,
        dependency_profiles: list[str] | None = None,
    ) -> dict[str, Any]:
        gid = quote(guild_id, safe="")
        payload = {
            "version": "1",
            "agent_spec": agent_spec.model_dump(mode="json", exclude_none=True),
            "dependency_profiles": dependency_profiles or [],
        }
        return self._request(
            "POST", f"/manager/guilds/{gid}/agents/ensure", json=payload
        )

    def update_agent_status(
        self,
        guild_id: str,
        agent_id: str,
        status: AgentStatus,
    ) -> dict[str, Any]:
        gid = quote(guild_id, safe="")
        aid = quote(agent_id, safe="")
        payload = {"status": _enum_wire_value(status)}
        return self._request(
            "PATCH",
            f"/manager/guilds/{gid}/agents/{aid}/status",
            json=payload,
        )

    def add_routing_rule(self, guild_id: str, rule: RoutingRule) -> dict[str, Any]:
        gid = quote(guild_id, safe="")
        payload = {"routing_rule": rule.model_dump(mode="json", exclude_none=True)}
        return self._request("POST", f"/manager/guilds/{gid}/routes", json=payload)

    def remove_routing_rule(self, guild_id: str, rule_hashid: str) -> dict[str, Any]:
        gid = quote(guild_id, safe="")
        rid = quote(rule_hashid, safe="")
        return self._request("DELETE", f"/manager/guilds/{gid}/routes/{rid}")

    def process_heartbeat(
        self,
        guild_id: str,
        agent_id: str,
        agent_status: Optional[AgentStatus] = None,
        guild_status: Optional[GuildStatus] = None,
        last_error: Any = KEEP,
    ) -> dict[str, Any]:
        """Record an agent's launch status. ``None`` statuses are left as they are; so is the
        agent's last launch failure while ``last_error`` is ``KEEP``. ``None`` clears it."""
        gid = quote(guild_id, safe="")
        payload: dict[str, Any] = {"agent_id": agent_id}
        if agent_status is not None:
            payload["agent_status"] = _enum_wire_value(agent_status)
        if guild_status is not None:
            payload["guild_status"] = _enum_wire_value(guild_status)
        if last_error is None:
            payload["clear_last_error"] = True
        elif last_error is not KEEP:
            payload["last_error"] = last_error
        return self._request(
            "POST",
            f"/manager/guilds/{gid}/lifecycle/heartbeat",
            json=payload,
        )

    def _request(self, method: str, path: str, *, json: Any = None) -> dict[str, Any]:
        response = self._client.request(
            method, path, json=json, headers=self._auth_headers
        )

        if response.is_success:
            if response.status_code == 204 or not response.content:
                return {}
            return response.json()

        message = response.text
        try:
            payload = response.json()
            if isinstance(payload, dict):
                message = str(payload.get("error") or payload.get("message") or message)
        except Exception:
            pass

        raise ManagerAPIError(
            f"manager api {method} {path} failed ({response.status_code}): {message}",
            status_code=response.status_code,
        )


def _enum_wire_value(value: Any) -> Any:
    if isinstance(value, Enum):
        return value.value
    return value
