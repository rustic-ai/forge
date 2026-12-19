package store

import "errors"

var (
	ErrNotFound = errors.New("record not found")
	ErrConflict = errors.New("record already exists")
)

type Store interface {
	CatalogStore
	AppStore
	AppUpgradeStore
	AppStoreSourceStore
	DependencyStore
	EffectAgreementStore
	LeaderStore
	PlacementStore
	BindingStore
	OAuthProviderStore

	CreateGuild(guild *GuildModel) error
	CreateGuildWithAgents(guild *GuildModel, agents []AgentModel) error
	GetGuild(id string) (*GuildModel, error)
	GetGuildByName(name string) (*GuildModel, error)
	ListGuilds() ([]GuildModel, error)
	// ListServiceGuilds lists the guilds launched as a service (Properties.forge_service), in every
	// organization, with their agents and routes.
	ListServiceGuilds() ([]GuildModel, error)
	// ListSharedServiceGuilds lists an organization's services of an app whose owners shared them
	// with the organization (Properties.forge_service_shared), without their agents and routes.
	ListSharedServiceGuilds(orgID, appID string) ([]GuildModel, error)
	UpdateGuildStatus(id string, status GuildStatus) error
	UpdateGuild(guild *GuildModel) error
	DeleteGuild(id string) error
	PurgeGuild(guild *GuildModel) error
	CreateGuildRelaunch(entry *GuildRelaunchModel) error

	CreateAgent(agent *AgentModel) error
	GetAgent(guildID, id string) (*AgentModel, error)
	ListAgentsByGuild(guildID string) ([]AgentModel, error)
	UpdateAgentStatus(guildID, id string, status AgentStatus) error
	UpdateAgent(agent *AgentModel) error
	DeleteAgent(guildID, id string) error
	CreateGuildRoute(route *GuildRoutes) error
	UpdateGuildRouteStatus(guildID, routeID string, status RouteStatus) error
	ProcessHeartbeatStatus(
		guildID, agentID string,
		agentStatus AgentStatus,
		guildStatus GuildStatus,
	) (effectiveAgentStatus AgentStatus, agentFound bool, err error)
	// RecordLaunchStatus applies a guild manager's status update: any of the agent's status, its
	// last launch failure and the guild's status.
	RecordLaunchStatus(guildID, agentID string, update LaunchStatusUpdate) (effectiveAgentStatus AgentStatus, agentFound bool, err error)
	// SetGuildError puts a guild in error with the failure that caused it.
	SetGuildError(guildID string, lastError NullableJSON) error
	// ClearLaunchFailures forgets recorded launch failures before a retry: the guild's, and those
	// of the given agents (all of them when agentIDs is nil). Agents in error go back to pending.
	ClearLaunchFailures(guildID string, agentIDs []string) error
	// ClearAgentLaunchFailures forgets the recorded launch failures of the guild's agents (nil:
	// all, empty: none) before a retry with no manager running. The guild's error and its
	// manager's row are left to the leader, which clears them in the fenced write that accepts the
	// manager's new launch.
	ClearAgentLaunchFailures(guildID string, agentIDs []string) error

	CreateBoard(board *Board) error
	GetBoard(id string) (*Board, error)
	GetBoardsByGuild(guildID string) ([]Board, error)
	AddMessageToBoard(boardID, messageID string) error
	GetBoardMessageIDs(boardID string) ([]string, error)
	RemoveMessageFromBoard(boardID, messageID string) error

	Close() error

	// NextAgentGeneration mints the agent's next generation: one more than any it minted before.
	// Generations order an agent's placements (agent-state-authority.md, "One generation per
	// launch"); the counter is deleted only with the guild (PurgeGuild).
	NextAgentGeneration(guildID, agentID string) (int64, error)
	// SetGuildLaunchError puts a guild and its manager's row in error with the failure of one
	// launch of its guild manager, only when the manager's live placement, or its latest one when
	// none is live, holds that launch (applied false otherwise).
	SetGuildLaunchError(token int64, guildID, managerID, launchID string, lastError NullableJSON) (applied bool, err error)
	ClearGuildLaunchError(token int64, guildID, managerID, launchID string) (cleared bool, err error)
	// ListStoppingGuildIDs lists the guilds whose row says stopping.
	ListStoppingGuildIDs() ([]string, error)
	// MarkGuildStopped records a stopping guild stopped, under the leader's token; a guild whose
	// row no longer says stopping keeps its status and applied is false.
	MarkGuildStopped(token int64, guildID string) (applied bool, err error)
}

// LaunchStatusUpdate is one status update from a guild manager. Nil fields are left as they are.
type LaunchStatusUpdate struct {
	AgentStatus *AgentStatus
	GuildStatus *GuildStatus
	// LastError replaces the agent's last launch failure when SetLastError is true; an empty
	// value clears it, and clearing it moves an agent in error back to pending launch.
	LastError    NullableJSON
	SetLastError bool
}
