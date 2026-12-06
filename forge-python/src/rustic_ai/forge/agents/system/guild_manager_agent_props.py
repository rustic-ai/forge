from typing import Optional

from rustic_ai.core.guild.dsl import BaseAgentProps, GuildSpec


class GuildManagerAgentProps(BaseAgentProps):
    """Properties for Forge GuildManagerAgent."""

    # Deprecated and ignored: the manager starts from the guild spec it runs in and the one
    # Forge stores. Carrying the spec here doubled every agent's launch config.
    guild_spec: Optional[GuildSpec] = None
    manager_api_base_url: str
    organization_id: str
    created_by: str
    manager_api_token: Optional[str] = None
