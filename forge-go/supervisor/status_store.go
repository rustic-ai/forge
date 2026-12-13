package supervisor

import (
	"context"
	"time"
)

// AgentStatusStore defines the interface for persisting and querying agent run-time status.
type AgentStatusStore interface {
	// GetStatus returns the agent's stored status, or (nil, nil) when there is none. A stored
	// status is live: the store removes it when its TTL passes, and readers never judge expiry
	// by their own clock.
	GetStatus(ctx context.Context, guildID, agentID string) (*AgentStatusJSON, error)

	// PutStatusGuarded writes the status when StatusWriteAllowed lets it replace the stored one,
	// and reports whether it wrote. The store removes the status ttl after the write.
	PutStatusGuarded(ctx context.Context, guildID, agentID string, status *AgentStatusJSON, ttl time.Duration) (bool, error)
	// DeleteStatusGuarded removes the status only when it belongs to that launch and generation,
	// and reports whether it removed one.
	DeleteStatusGuarded(ctx context.Context, guildID, agentID, launchID string, generation int64) (bool, error)
}
