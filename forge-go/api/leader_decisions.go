package api

import (
	"context"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/scheduler"
)

// LeaderDecisions is what the leader's reconciler knows that the endpoints deciding a placement
// read: how far an agent is from running, from placements and inventories, and the stamp a
// command to a node carries (agent-state-authority.md, "Endpoints that decide a placement go to
// the leader", "Every send is stamped"). *scheduler.Reconciler is one.
type LeaderDecisions interface {
	AgentRunState(guildID, agentID string) scheduler.AgentRunState
	Stamp(nodeID string) (protocol.CommandStamp, bool)
}

var _ LeaderDecisions = (*scheduler.Reconciler)(nil)

// WithLeaderDecisions makes Relaunch and Retry decide from the leader's placements and
// inventories, and launch preparations stamp their commands.
func (s *Server) WithLeaderDecisions(d LeaderDecisions) *Server {
	s.decisions = d
	return s
}

// managerState reads how far the guild's manager is from taking requests: from the leader's
// placements and inventories when the server has them, else (a server with no reconciler, in
// tests) from the status store.
func (s *Server) managerState(ctx context.Context, model *store.GuildModel) (managerState, error) {
	if s.decisions == nil {
		return guildManagerState(ctx, s.statusStore, model)
	}
	switch s.decisions.AgentRunState(model.ID, model.ID+"#manager_agent") {
	case scheduler.AgentLive:
		return managerLive, nil
	case scheduler.AgentStarting:
		return managerStarting, nil
	}
	return managerDown, nil
}
