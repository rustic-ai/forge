package guild

const (
	GuildManagerClassName = "rustic_ai.forge.agents.system.guild_manager_agent.GuildManagerAgent"

	// DiskCacheStateManagerClass keeps guild state in files under the Forge home.
	DiskCacheStateManagerClass = "rustic_ai.core.state.manager.diskcache_state_manager.DiskCacheStateManager"
	// NATSStateManagerClass keeps guild state in a NATS JetStream bucket.
	NATSStateManagerClass = "rustic_ai.nats.state.manager.NATSStateManager"
	// NATSStateManagerPackage provides NATSStateManagerClass. One specifier
	// only: Forge splits package lists on commas.
	NATSStateManagerPackage = "rusticai-nats>=1.5.1"

	// StateManagerConfigEnv holds the state manager configuration (JSON) for
	// guilds whose spec gives none. rusticai-core reads it when it builds a
	// guild's state manager.
	StateManagerConfigEnv = "RUSTIC_AI_STATE_MANAGER_CONFIG"
)
