from __future__ import annotations

import logging
import os
from typing import Any, List, Optional

from rustic_ai.core.agents.commons.message_formats import ErrorMessage
from rustic_ai.core.agents.system.launch import LaunchFailureError, LaunchFailureReason
from rustic_ai.core.agents.system.launch_mixin import KEEP, GuildLaunchMixin
from rustic_ai.core.agents.system.models import (
    AddRoutingRuleRequest,
    AgentGetRequest,
    AgentInfoResponse,
    AgentLaunchRequest,
    AgentLaunchResponse,
    AgentListRequest,
    AgentListResponse,
    AgentRemovalResponse,
    BadInputResponse,
    ConflictResponse,
    GuildUpdatedAnnouncement,
    RemoveAgentRequest,
    RemoveRoutingRuleRequest,
    RoutingRuleUpdateResponse,
    RunningAgentListRequest,
    StopGuildRequest,
    StopGuildResponse,
    UserAgentCreationRequest,
    UserAgentGetRequest,
)
from rustic_ai.core.agents.utils.user_proxy_agent import UserProxyAgent
from rustic_ai.core.guild import Agent, AgentSpec, GuildTopics, agent
from rustic_ai.core.guild.agent import ProcessContext, SelfReadyNotification, processor
from rustic_ai.core.guild.agent_ext.mixins.health import (
    HealthCheckRequest,
    HealthConstants,
    Heartbeat,
    HeartbeatStatus,
)
from rustic_ai.core.guild.builders import GuildHelper
from rustic_ai.core.guild.dsl import GuildSpec
from rustic_ai.core.guild.guild import Guild
from rustic_ai.core.guild.metastore.models import AgentStatus, GuildStatus
from rustic_ai.core.state.manager.state_manager import StateManager
from rustic_ai.core.state.models import (
    StateFetchError,
    StateFetchRequest,
    StateFetchResponse,
    StateOwner,
    StateUpdateError,
    StateUpdateRequest,
    StateUpdateResponse,
)
from rustic_ai.core.utils.basic_class_utils import get_qualified_class_name
from rustic_ai.core.utils.utc_time import to_utc, utc_now
from rustic_ai.core.utils.class_utils import get_state_manager
from rustic_ai.core.utils.priority import Priority

from rustic_ai.forge.agents.system.guild_manager_agent_props import (
    GuildManagerAgentProps,
)
from rustic_ai.forge.metastore.manager_client import (
    ManagerAPIError,
    ManagerMetastoreClient,
    parse_credential_needs,
)


class GuildManagerAgent(Agent[GuildManagerAgentProps], GuildLaunchMixin):
    """The guild's protocol member in Forge: launches its agents and keeps their launch status.

    Launching, launch events, deadlines, retries and proxy relaunches are rustic-ai core's
    (``GuildLaunchMixin``), shared with core's manager; this class stores them through Forge's
    manager API. Users reach it only through the platform, never through their proxy.
    """

    def __init__(self):
        props = self.agent_spec.props
        if props.guild_spec is not None:
            logging.warning(
                "GuildManagerAgentProps.guild_spec is deprecated and ignored; "
                "the manager starts from its runtime guild spec and Forge's store"
            )
        self.organization_id = props.organization_id
        self.created_by = props.created_by

        self.metastore = ManagerMetastoreClient(
            base_url=props.manager_api_base_url,
            # Forge passes the token in the environment, never in the launch file.
            token=props.manager_api_token
            or os.getenv("FORGE_MANAGER_API_TOKEN")
            or None,
        )

        # The runtime sets the guild spec this manager runs in before __init__.
        runtime_spec: GuildSpec = self.guild_spec
        guild_id = runtime_spec.id
        if not runtime_spec.agents:
            # Forge spawns an agent of a guild it has no record of with a stub spec. Storing
            # that stub would replace the guild with an empty one.
            self._require_stored_guild(guild_id)

        logging.info("Guild Manager initializing guild %s", guild_id)
        ensure_resp = self.metastore.ensure_guild(
            runtime_spec, self.organization_id, self.created_by
        )
        self.guild_spec = GuildSpec.model_validate(ensure_resp["guild_spec"])
        self.original_guild_spec = self.guild_spec
        stored_failures = ensure_resp.get("agent_failures") or {}

        self.state_manager: StateManager = get_state_manager(
            GuildHelper.get_state_manager(self.guild_spec),
            GuildHelper.get_state_mgr_config(self.guild_spec),
        )
        self._init_launch_state(self.guild_spec)

        self.agent_health: dict = self._initial_health(self.guild_spec, stored_failures)
        self.state_manager.update_state(
            StateUpdateRequest(
                state_owner=StateOwner.GUILD,
                guild_id=guild_id,
                agent_id=self.id,
                update_path="agents.health",
                state_update=self.agent_health,
            )
        )

        self.guild: Optional[Guild] = None

    def _require_stored_guild(self, guild_id: str) -> None:
        try:
            self.metastore.get_guild_spec(guild_id)
        except ManagerAPIError as err:
            if err.status_code == 404:
                raise LaunchFailureError(
                    LaunchFailureReason.INVALID_SPEC,
                    f"Guild {guild_id} is not stored; it must be stored before its manager starts",
                ) from err
            raise

    def on_shutdown(self) -> None:
        # Forge's agents outlive this process: a restarted manager adopts them, so they are
        # left running. Only this manager's launches and deadline checks stop.
        self._stop_launching()
        self._is_shutdown = True

    # -- storage (Forge's manager API) ----------------------------------------------------------

    def _ensure_agent_row(self, agent_spec: AgentSpec) -> None:
        self.metastore.ensure_agent(self.guild_id, agent_spec)

    def _add_agent(
        self, agent_spec: AgentSpec, ctx: Optional[ProcessContext] = None
    ) -> bool:
        """Store the agent in Forge first, then register and launch the spec
        Forge stored: Forge pins it to the guild's app and lock and binds its
        dependencies, so that spec, not the requested one, is what runs."""
        if self.guild is None:
            raise RuntimeError("Guild is not initialized")
        response = self.metastore.ensure_agent(self.guild_id, agent_spec)
        stored = self._stored_agent_spec(
            response if isinstance(response, dict) else {}, agent_spec
        )
        self.guild.register_agent(stored)
        return self._launch_unless_running(ctx, stored)

    def _store_status(
        self,
        agent_id: str,
        agent_status: Optional[str],
        guild_status: Optional[str],
        last_error: Any = KEEP,
    ) -> None:
        if agent_status is None and guild_status is None and last_error is KEEP:
            return
        try:
            self.metastore.process_heartbeat(
                guild_id=self.guild_id,
                agent_id=agent_id,
                agent_status=agent_status,
                guild_status=guild_status,
                last_error=last_error,
            )
        except ManagerAPIError as err:
            logging.error("Could not store the status of %s: %s", agent_id, err)

    def _on_agent_heartbeat(
        self,
        ctx: ProcessContext,
        agent_id: str,
        previous: Optional[HeartbeatStatus],
        heartbeat: Heartbeat,
    ) -> None:
        self._check_and_refresh_guild(
            ctx, agent_id, previous, self._row_status(heartbeat.checkstatus)
        )

    def _announce_guild_refresh(self, ctx: ProcessContext) -> None:
        try:
            guild_resp = self.metastore.get_guild_spec(self.guild_id)
        except ManagerAPIError as err:
            logging.error("Failed to fetch guild for refresh: %s", err)
            ctx.send_error(
                ErrorMessage(
                    agent_type=self.get_qualified_class_name(),
                    error_type="GUILD_UPDATE_ANNOUNCEMENT_FAILED",
                    error_message=str(err),
                )
            )
            return

        guild_spec = GuildSpec.model_validate(guild_resp["guild_spec"])
        self.guild_spec = guild_spec

        guild_updated_announcement = GuildUpdatedAnnouncement(
            guild_id=self.guild_id,
            guild_spec=guild_spec,
        )
        ctx._direct_send(
            priority=Priority.NORMAL,
            format=get_qualified_class_name(GuildUpdatedAnnouncement),
            payload=guild_updated_announcement.model_dump(),
            topics=[GuildTopics.GUILD_STATUS_TOPIC],
        )

        guild_state = self.state_manager.get_state(
            StateFetchRequest(state_owner=StateOwner.GUILD, guild_id=self.guild_id)
        )

        ctx._direct_send(
            priority=Priority.NORMAL,
            format=get_qualified_class_name(StateFetchResponse),
            payload=guild_state.model_dump(),
            topics=[GuildTopics.GUILD_STATUS_TOPIC],
        )

    def _launch_guild_agents(self, ctx: ProcessContext) -> None:
        if self.launch_triggered:
            return
        self.launch_triggered = True

        logging.info("Guild Manager launching guild %s", self.guild_id)
        # Bootstrap normally persists the manager first, but alternate launch paths
        # must establish the same metastore invariant before advancing guild status.
        manager_ensure = self.metastore.ensure_agent(self.guild_id, self.get_spec())
        if manager_ensure.get("agent_id") != self.id:
            raise RuntimeError(
                f"Forge did not confirm persisted Guild Manager row {self.id!r}"
            )
        self._mark_self_running()
        if not self._launch_agents(ctx, self.guild_spec, self.organization_id):
            return
        self._publish_health(ctx)

        # Agents already running answer with a heartbeat.
        ctx._direct_send(
            priority=Priority.NORMAL,
            format=get_qualified_class_name(HealthCheckRequest),
            payload=HealthCheckRequest().model_dump(),
            topics=[HealthConstants.HEARTBEAT_TOPIC],
        )

    @processor(
        SelfReadyNotification,
        predicate=lambda self, msg: (
            msg.sender == self.get_agent_tag()
            and msg.topic_published_to == self._self_inbox
        ),
        handle_essential=True,
    )
    def launch_guild_agents(self, ctx: ProcessContext[SelfReadyNotification]) -> None:
        self._launch_guild_agents(ctx)

    @processor(AgentLaunchRequest)
    def launch_agent(self, ctx: ProcessContext[AgentLaunchRequest]) -> None:
        """Adds a member to the guild.

        Sent by guild members, and along guild routes such as ``/add-agent`` from a user's proxy.
        """
        if self.guild is None:
            raise RuntimeError("Guild is not initialized")

        aar = ctx.payload
        agent_spec, profile_keys = self._materialize_dependency_selections(aar)
        conflicting_agent = self._find_agent_name_conflict(
            self.guild.list_agents(), agent_spec
        )
        if conflicting_agent is not None:
            ctx.send(
                ConflictResponse(
                    error_field="name",
                    message=f"Agent name already exists: {agent_spec.name}",
                )
            )
            return

        try:
            ensure_response = self.metastore.ensure_agent(
                self.guild_id, agent_spec, profile_keys
            )
        except ManagerAPIError as err:
            if err.status_code != 422:
                raise
            # Forge refused the agent: its class isn't one the guild's app defines,
            # or a dependency it needs has no binding. Say why rather than crash.
            ctx.send_error(
                ErrorMessage(
                    agent_type=self.get_qualified_class_name(),
                    error_type="AGENT_REFUSED",
                    error_message=str(err),
                )
            )
            return
        created = ensure_response.get("created", True)
        agent_spec = self._stored_agent_spec(ensure_response, agent_spec)
        self.guild.register_agent(agent_spec)
        # The requester hears the outcome (ready or failed) as an AgentLaunchResult, along this
        # request's routes, once it is known.
        self._remember_launch_request(agent_spec.id, ctx.message)

        missing = parse_credential_needs(ensure_response.get("missing_credentials"))
        if missing:
            # Never launch an agent without its credentials: it would start, then fail on its
            # first call. The failure names them, so whoever added it can set them and retry.
            labels = ", ".join(need.label for need in missing)
            self._fail_launch(
                ctx,
                agent_spec,
                LaunchFailureReason.CREDENTIAL_MISSING,
                f"{agent_spec.name} needs credentials that are not set: {labels}",
                missing,
            )
            self._announce_guild_refresh(ctx)
            return

        already_running = self.guild.is_agent_running(agent_spec.id)
        launched = self._launch_unless_running(ctx, agent_spec)
        if launched:
            ctx.send(
                AgentLaunchResponse(
                    agent_id=agent_spec.id,
                    agent_name=agent_spec.name,
                    status_code=201 if created else 200,
                    status=(
                        "Agent launch requested"
                        if created
                        else "Agent already exists"
                    ),
                )
            )
            if already_running:
                self._on_launch_outcome(agent_spec.id, None)
        # A launch that failed to start has its failure recorded; the outcome reply says so.
        self._announce_guild_refresh(ctx)

    @staticmethod
    def _stored_agent_spec(
        ensure_response: dict[str, Any], requested: AgentSpec
    ) -> AgentSpec:
        """The agent as Forge stored it (pinned to the guild's app and lock,
        with Forge's dependency bindings), which is what runs. A Forge that
        doesn't return it leaves the requested spec."""
        stored = ensure_response.get("agent_spec")
        if not isinstance(stored, dict):
            return requested
        spec = AgentSpec.model_validate(stored)
        if spec.id != requested.id:
            raise RuntimeError(
                f"Forge stored agent {spec.id!r} for a request to add {requested.id!r}"
            )
        return spec

    @staticmethod
    def _find_agent_name_conflict(
        existing_agents: List[AgentSpec], requested_agent: AgentSpec
    ) -> Optional[AgentSpec]:
        return next(
            (
                existing
                for existing in existing_agents
                if existing.name == requested_agent.name
                and existing.id != requested_agent.id
            ),
            None,
        )

    def _app_ref(self) -> tuple[Optional[str], Optional[str]]:
        """The app (id, version) the guild runs, from its ``forge_app``
        record. An added agent is always an agent of the guild's app: what
        the requester says about its app is not trusted."""
        record = self.guild_spec.properties.get("forge_app")
        if isinstance(record, dict):
            app_id, app_version = record.get("id"), record.get("version")
            if isinstance(app_id, str) and isinstance(app_version, str):
                return app_id, app_version
        return None, None

    def _materialize_dependency_selections(
        self, request: AgentLaunchRequest
    ) -> tuple[AgentSpec, list[str]]:
        if not request.dependency_selections:
            return request.agent_spec, []

        agent_spec = request.agent_spec.model_copy(deep=True)
        catalogs = self.guild_spec.properties.get("dependency_selections", {})
        resolved_profile_keys: list[str] = []

        app_id, app_version = self._app_ref()
        catalog_agent = self.metastore.get_catalog_agent(
            agent_spec.class_name, app_id=app_id, app_version=app_version
        )
        if catalog_agent.get("qualified_class_name") != agent_spec.class_name:
            raise ValueError(
                f"Catalog metadata does not match agent class {agent_spec.class_name!r}"
            )
        agent_dependencies = catalog_agent.get("agent_dependencies")
        if not isinstance(agent_dependencies, list):
            raise ValueError(
                f"Catalog metadata for agent class {agent_spec.class_name!r} is invalid"
            )

        declared_dependencies: dict[str, Optional[str]] = {}
        for dependency in agent_dependencies:
            if not isinstance(dependency, dict):
                raise ValueError(
                    f"Catalog metadata for agent class {agent_spec.class_name!r} is invalid"
                )
            dependency_key = dependency.get("dependency_key")
            required_type = dependency.get("required_type")
            if not isinstance(dependency_key, str) or not dependency_key:
                raise ValueError(
                    f"Catalog metadata for agent class {agent_spec.class_name!r} is invalid"
                )
            if required_type is not None and not isinstance(required_type, str):
                raise ValueError(
                    f"Catalog metadata for agent class {agent_spec.class_name!r} is invalid"
                )
            declared_dependencies[dependency_key] = required_type

        for dependency_key in sorted(request.dependency_selections):
            selection = request.dependency_selections[dependency_key]
            catalog = catalogs.get(selection.catalog_key)
            if not isinstance(catalog, dict):
                raise ValueError(
                    f"Unknown dependency catalog {selection.catalog_key!r}"
                )
            if catalog.get("dependency_key") != dependency_key:
                raise ValueError(
                    f"Catalog {selection.catalog_key!r} cannot provide dependency {dependency_key!r}"
                )

            required_type = catalog.get("required_type")
            if (
                dependency_key not in declared_dependencies
                or declared_dependencies[dependency_key] != required_type
            ):
                raise ValueError(
                    f"Dependency {dependency_key!r} does not match the requested agent type"
                )

            matches = self._match_catalog_profiles(
                catalog.get("profiles", {}), selection.selector
            )
            if len(matches) != 1:
                qualifier = "Unknown" if not matches else "Ambiguous"
                raise ValueError(
                    f"{qualifier} selector {selection.selector!r} in catalog "
                    f"{selection.catalog_key!r}"
                )

            profile_key, profile = matches[0]
            snapshot_key = profile.get("dependency_key")
            dependency_spec = self.guild_spec.dependency_map.get(snapshot_key)
            if dependency_spec is None:
                raise ValueError(f"Dependency snapshot {snapshot_key!r} is missing")
            agent_spec.dependency_map[dependency_key] = dependency_spec
            resolved_profile_keys.append(profile_key)

        return agent_spec, resolved_profile_keys

    @staticmethod
    def _match_catalog_profiles(
        profiles: dict, selector: str
    ) -> list[tuple[str, dict]]:
        normalized = selector.strip().casefold()
        matches: list[tuple[str, dict]] = []
        for profile_key, profile in profiles.items():
            names = [profile_key, profile.get("display_name", "")]
            names.extend(profile.get("aliases", []))
            if normalized in {str(name).strip().casefold() for name in names}:
                matches.append((profile_key, profile))
        return matches

    @processor(RemoveAgentRequest)
    def remove_agent(self, ctx: ProcessContext[RemoveAgentRequest]) -> None:
        if self.guild is None:
            raise RuntimeError("Guild is not initialized")

        rar = ctx.payload
        try:
            self.guild.remove_agent(rar.agent_id)
        except ValueError:
            logging.warning(
                "Agent %s was not running when remove was requested", rar.agent_id
            )
        self.launch_tracker.forget(rar.agent_id)
        self._cancel_deadline(rar.agent_id)
        self._forget_agent_health(ctx, rar.agent_id)

        status_resp = self.metastore.update_agent_status(
            self.guild_id,
            rar.agent_id,
            AgentStatus.DELETED,
        )
        if not status_resp.get("found", False):
            ctx.send_error(
                ErrorMessage(
                    agent_type=self.get_qualified_class_name(),
                    error_type="AGENT_NOT_FOUND",
                    error_message=f"Agent {rar.agent_id} not found in guild {self.guild_id}",
                )
            )
            return

        ctx.send(
            AgentRemovalResponse(
                agent_id=rar.agent_id,
                status_code=200,
                status="Agent removed successfully",
            )
        )
        self._announce_guild_refresh(ctx)

    @processor(AddRoutingRuleRequest)
    def add_routing_rule(self, ctx: ProcessContext[AddRoutingRuleRequest]) -> None:
        if self.guild is None:
            raise RuntimeError("Guild is not initialized")

        rule = ctx.payload.routing_rule
        add_resp = self.metastore.add_routing_rule(self.guild_id, rule)
        self.guild.routes.add_step(rule)

        ctx.send(
            RoutingRuleUpdateResponse(
                rule_hashid=add_resp["rule_hashid"],
                status_code=201,
                status="Routing rule added successfully",
            )
        )
        self._announce_guild_refresh(ctx)

    @processor(RemoveRoutingRuleRequest)
    def remove_routing_rule(
        self, ctx: ProcessContext[RemoveRoutingRuleRequest]
    ) -> None:
        if self.guild is None:
            raise RuntimeError("Guild is not initialized")

        target_hashid = ctx.payload.rule_hashid
        remove_resp = self.metastore.remove_routing_rule(self.guild_id, target_hashid)
        if not remove_resp.get("deleted", False):
            ctx.send_error(
                ErrorMessage(
                    agent_type=self.get_qualified_class_name(),
                    error_type="RULE_NOT_FOUND",
                    error_message=f"Routing rule with hashid {target_hashid} not found",
                )
            )
            return

        self.guild.routes.steps = [
            step for step in self.guild.routes.steps if step.hashid != target_hashid
        ]

        ctx.send(
            RoutingRuleUpdateResponse(
                rule_hashid=target_hashid,
                status_code=200,
                status="Routing rule removed successfully",
            )
        )
        self._announce_guild_refresh(ctx)

    @processor(AgentListRequest)
    def list_agents(self, ctx: ProcessContext[AgentListRequest]) -> None:
        if self.guild is None:
            raise RuntimeError("Guild is not initialized")

        alr = ctx.payload
        if alr.guild_id != self.guild_id:
            ctx.send(
                BadInputResponse(
                    error_field="guild_id", message=f"Invalid guild id: {alr.guild_id}"
                )
            )
            return

        agents: List[AgentInfoResponse] = [
            AgentInfoResponse(
                id=guild_agent.id,
                name=guild_agent.name,
                description=guild_agent.description,
                class_name=guild_agent.class_name,
            )
            for guild_agent in self.guild.list_agents()
        ]
        ctx.send(AgentListResponse(agents=agents))

    # Kept for callers of the earlier names; the mapping is the mixin's.
    _guild_status_from_health = staticmethod(GuildLaunchMixin._guild_status)
    _heartbeat_to_agent_status = staticmethod(GuildLaunchMixin._row_status)

    def _check_and_refresh_guild(
        self,
        ctx: ProcessContext,
        sender_id: str,
        prev_status: Optional[HeartbeatStatus],
        new_agent_status: AgentStatus,
    ) -> None:
        should_refresh = (
            sender_id != self.id
            and new_agent_status == AgentStatus.RUNNING
            and (
                prev_status is None
                or prev_status == HeartbeatStatus.STARTING
                or prev_status == HeartbeatStatus.PENDING_LAUNCH
            )
        )
        if should_refresh:
            self._announce_guild_refresh(ctx)
            self._send_saved_state(ctx, sender_id)

    def _send_saved_state(self, ctx: ProcessContext, agent_id: str) -> None:
        """Give an agent that has just started the state saved for it.

        An agent starts with an empty local copy of its own state and of the
        guild state, and only fills it from state responses. After a relaunch,
        nothing else would send it what the state manager kept, so it is sent
        here once the agent is running. Nothing is sent for state that was
        never saved (version 0).
        """
        requests = [
            StateFetchRequest(
                state_owner=StateOwner.AGENT,
                guild_id=self.guild_id,
                agent_id=agent_id,
            ),
            StateFetchRequest(state_owner=StateOwner.GUILD, guild_id=self.guild_id),
        ]
        for request in requests:
            try:
                saved = self.state_manager.get_state(request)
            except Exception as err:
                logging.error(
                    "Failed to load saved %s state for %s: %s",
                    request.state_owner,
                    agent_id,
                    err,
                )
                ctx.send_error(
                    StateFetchError(state_fetch_request=request, error=str(err))
                )
                continue
            if saved.version <= 0:
                continue
            ctx._direct_send(
                priority=Priority.NORMAL,
                format=get_qualified_class_name(StateFetchResponse),
                payload=saved.model_dump(),
                topics=[GuildTopics.STATE_TOPIC],
            )

    @processor(RunningAgentListRequest)
    def list_running_agents(self, ctx: ProcessContext[RunningAgentListRequest]) -> None:
        if self.guild is None:
            raise RuntimeError("Guild is not initialized")

        alr = ctx.payload
        if alr.guild_id != self.guild_id:
            ctx.send(
                BadInputResponse(
                    error_field="guild_id", message=f"Invalid guild id: {alr.guild_id}"
                )
            )
            return

        agents: List[AgentInfoResponse] = [
            AgentInfoResponse(
                id=guild_agent.id,
                name=guild_agent.name,
                description=guild_agent.description,
                class_name=guild_agent.class_name,
            )
            for guild_agent in self.guild.list_all_running_agents()
        ]
        ctx.send(AgentListResponse(agents=agents))

    @processor(AgentGetRequest)
    def get_agent(self, ctx: ProcessContext[AgentGetRequest]) -> None:
        if self.guild is None:
            raise RuntimeError("Guild is not initialized")

        agr = ctx.payload
        if agr.guild_id != self.guild_id:
            ctx.send(
                BadInputResponse(
                    error_field="guild_id", message=f"Invalid guild id: {agr.guild_id}"
                )
            )
            return

        guild_agent = self.guild.get_agent(agr.agent_id)
        if not guild_agent:
            ctx.send(
                BadInputResponse(
                    error_field="agent_id", message=f"Invalid agent id: {agr.agent_id}"
                )
            )
            return

        ctx.send(
            AgentInfoResponse(
                id=guild_agent.id,
                name=guild_agent.name,
                description=guild_agent.description,
                class_name=guild_agent.class_name,
            )
        )

    @processor(UserAgentCreationRequest)
    def create_user_agent(
        self, ctx: agent.ProcessContext[UserAgentCreationRequest]
    ) -> None:
        """Creates a user's proxy agent, or relaunches it if it isn't running."""
        if self._create_or_relaunch_user_agent(ctx):
            self._announce_guild_refresh(ctx)

    @processor(UserAgentGetRequest)
    def get_user_agent(self, ctx: ProcessContext[UserAgentGetRequest]) -> None:
        if self.guild is None:
            raise RuntimeError("Guild is not initialized")

        user_id = ctx.payload.user_id
        user_agent = self.guild.get_agent(UserProxyAgent.get_user_agent_id(user_id))
        if not user_agent:
            ctx.send(
                BadInputResponse(
                    error_field="user_id", message=f"Invalid user id: {user_id}"
                )
            )
            return

        ctx.send(
            AgentInfoResponse(
                id=user_agent.id,
                name=user_agent.name,
                description=user_agent.description,
                class_name=user_agent.class_name,
            )
        )

    @processor(StateFetchRequest, handle_essential=True)
    def get_state_handler(self, ctx: ProcessContext[StateFetchRequest]) -> None:
        if self.guild is None:
            raise RuntimeError("Guild is not initialized")

        try:
            state = self.state_manager.get_state(ctx.payload)
            ctx._direct_send(
                priority=Priority.NORMAL,
                format=get_qualified_class_name(StateFetchResponse),
                payload=state.model_dump(),
                topics=[GuildTopics.STATE_TOPIC],
            )
        except Exception as err:
            ctx.send_error(
                StateFetchError(state_fetch_request=ctx.payload, error=str(err))
            )

    @processor(StateUpdateRequest, handle_essential=True)
    def update_state_handler(self, ctx: ProcessContext[StateUpdateRequest]) -> None:
        if getattr(self, "_shutting_down", False) and getattr(
            self, "_is_shutdown", False
        ):
            return

        if self.guild is None:
            raise RuntimeError("Guild is not initialized")

        try:
            state_update = self.state_manager.update_state(ctx.payload)
            ctx._direct_send(
                priority=Priority.NORMAL,
                format=get_qualified_class_name(StateUpdateResponse),
                payload=state_update.model_dump(),
                topics=[GuildTopics.STATE_TOPIC],
            )
        except Exception as err:
            ctx.send_error(
                StateUpdateError(state_update_request=ctx.payload, error=str(err))
            )

    @processor(StopGuildRequest, handle_essential=True)
    def stop_guild(self, ctx: ProcessContext[StopGuildRequest]) -> None:
        ctx._direct_send(
            priority=Priority.NORMAL,
            format=get_qualified_class_name(StopGuildResponse),
            payload=StopGuildResponse(user_id=ctx.payload.user_id).model_dump(),
            topics=[GuildTopics.GUILD_STATUS_TOPIC],
        )

        self._stop_launching()

        if self.guild is None:
            raise RuntimeError("Guild is not initialized")

        if ctx.payload.guild_id == self.guild_id:
            self.metastore.update_guild_status(self.guild_id, GuildStatus.STOPPING)

            for agent_spec in self.guild.list_agents():
                if agent_spec.id != self.id:
                    self.guild.remove_agent(agent_spec.id)

            self.metastore.update_guild_status(self.guild_id, GuildStatus.STOPPED)
            self.guild.remove_agent(self.id)

        self._is_shutdown = True

    @processor(HealthCheckRequest, handle_essential=True)
    def send_heartbeat(self, ctx: ProcessContext[HealthCheckRequest]):
        if getattr(self, "_shutting_down", False) and getattr(
            self, "_is_shutdown", False
        ):
            return

        status = HeartbeatStatus.OK
        checkmeta: dict = {}
        qos_latency = self.agent_spec.qos.latency
        time_now = utc_now()
        checktime = to_utc(ctx.payload.checktime)
        msg_latency = (time_now - checktime).total_seconds() * 1000
        if qos_latency and msg_latency > qos_latency:
            status = HeartbeatStatus.BACKLOGGED

        checkmeta["qos_latency"] = qos_latency
        checkmeta["observed_latency"] = msg_latency

        ctx.send(
            Heartbeat(
                checktime=checktime,
                checkstatus=status,
                checkmeta=checkmeta,
                launch_id=getattr(self, "_launch_id", None),
            )
        )

        if not self.launch_triggered:
            self._launch_guild_agents(ctx)
