package api

import (
	"context"
	"time"

	"github.com/rustic-ai/forge/forge-go/supervisor"
)

// testWriteStatus sets the agent's status whatever the store holds, as a test's setup needs.
func testWriteStatus(ctx context.Context, store supervisor.AgentStatusStore, guildID, agentID string, status *supervisor.AgentStatusJSON, ttl time.Duration) error {
	if err := testDeleteStatus(ctx, store, guildID, agentID); err != nil {
		return err
	}
	_, err := store.PutStatusGuarded(ctx, guildID, agentID, status, ttl)
	return err
}

// testDeleteStatus removes whatever status the agent has, through the guarded delete.
func testDeleteStatus(ctx context.Context, store supervisor.AgentStatusStore, guildID, agentID string) error {
	current, err := store.GetStatus(ctx, guildID, agentID)
	if err != nil || current == nil {
		return err
	}
	_, err = store.DeleteStatusGuarded(ctx, guildID, agentID, current.LaunchID, current.Generation)
	return err
}
