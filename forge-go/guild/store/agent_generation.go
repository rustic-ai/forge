package store

import "gorm.io/gorm"

// AgentGeneration is an agent's generation counter (agent-state-authority.md, "One generation per
// launch"). It is its own table, so it outlives every placement of the agent, and it is deleted
// only with the guild.
type AgentGeneration struct {
	GuildID    string `gorm:"primaryKey;size:255"`
	AgentID    string `gorm:"primaryKey;size:255"`
	Generation int64  `gorm:"not null"`
}

func (AgentGeneration) TableName() string { return "agent_generations" }

// NextAgentGeneration mints the agent's next generation in one statement, so concurrent minters,
// on any server, each get their own.
func (s *gormStore) NextAgentGeneration(guildID, agentID string) (int64, error) {
	return nextAgentGeneration(s.db, guildID, agentID)
}

func nextAgentGeneration(db *gorm.DB, guildID, agentID string) (int64, error) {
	var generation int64
	err := db.Raw(`INSERT INTO agent_generations (guild_id, agent_id, generation) VALUES (?, ?, 1)
		ON CONFLICT (guild_id, agent_id) DO UPDATE SET generation = agent_generations.generation + 1
		RETURNING generation`, guildID, agentID).Scan(&generation).Error
	return generation, err
}
