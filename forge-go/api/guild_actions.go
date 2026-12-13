package api

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/helper/idgen"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

// The guild manager is a protocol member, not a user interface: users never message it, directly
// or through their proxy. A user's retry or stop comes here, and the platform sends the manager a
// typed protocol request as the fixed platform_api sender, with the user in the payload.

// systemTopic is GuildTopics.SYSTEM_TOPIC, where the guild manager takes protocol requests.
const systemTopic = "system_topic"

// Modes of GuildActionResponse.
const (
	guildActionRequested  = "requested"
	guildActionRelaunched = "relaunched"
	guildActionStopped    = "stopped"
)

// RetryGuildRequest is the body of POST /api/guilds/{id}/retry (RetryGuildReq).
type RetryGuildRequest struct {
	// RequestedBy is read only when the request carries no authenticated caller (see callerID).
	RequestedBy string `json:"requested_by"`
	// AgentIDs limits the retry. Omitted, null and [] all mean the same: every agent whose launch
	// failed, and the requester's own proxy.
	AgentIDs []string `json:"agent_ids,omitempty"`
}

// RemoveGuildAgentRequest is the body of POST /api/guilds/{id}/agents/{agent_id}/remove
// (RemoveGuildAgentReq).
type RemoveGuildAgentRequest struct {
	// RequestedBy is read only when the request carries no authenticated caller (see callerID).
	RequestedBy string `json:"requested_by"`
}

// StopGuildActionRequest is the body of POST /api/guilds/{id}/stop (StopGuildReq).
type StopGuildActionRequest struct {
	// UserID is read only when the request carries no authenticated caller (see callerID).
	UserID string `json:"user_id"`
}

// effectiveUserHeader carries the user the authenticating front end vouches for, as the launch
// preparation endpoints read it.
const effectiveUserHeader = "X-Forge-Effective-User"

// callerID returns the user a guild action is done for. The authenticated caller wins: the user
// the front end vouches for in X-Forge-Effective-User, else, in local identity mode, the local
// user. Only a request with no auth context at all (tests, a Forge run without identity) falls
// back to the user named in the body, so a body can never act for someone else.
func (s *Server) callerID(r *http.Request, fromBody string) string {
	if userID := strings.TrimSpace(r.Header.Get(effectiveUserHeader)); userID != "" {
		return userID
	}
	if s.localUI != nil && s.configurationError == nil {
		if userID := strings.TrimSpace(s.localUI.user.ID); userID != "" {
			return userID
		}
	}
	return strings.TrimSpace(fromBody)
}

// managerState is how far a guild's manager is from taking protocol requests.
type managerState int

const (
	// managerDown: no manager runs, or its launch failed.
	managerDown managerState = iota
	// managerStarting: a manager launch is under way but not yet running; it cannot take
	// requests yet, and it launches the guild's agents when it comes up.
	managerStarting
	// managerLive: a manager runs and takes requests on its system topic.
	managerLive
)

// retryTargets resolves which agents a retry with no running manager clears. An omitted or
// empty list means every agent of the guild except other users' proxies; the caller's own
// proxy is included. An explicit list drops other users' proxies too.
func retryTargets(model *store.GuildModel, agentIDs []string, callerID string) []string {
	ownProxy := userProxyAgentID(callerID)
	allowed := func(id string) bool {
		return !strings.HasPrefix(id, userProxyAgentID("")) || id == ownProxy
	}
	targets := make([]string, 0, len(model.Agents)+1)
	if len(agentIDs) == 0 {
		for _, agent := range model.Agents {
			if allowed(agent.ID) {
				targets = append(targets, agent.ID)
			}
		}
		return targets
	}
	for _, id := range agentIDs {
		if allowed(id) {
			targets = append(targets, id)
		}
	}
	return targets
}

// GuildActionResponse says how a retry or stop was carried out: sent to the running guild
// manager ("requested"), or done directly ("relaunched", "stopped").
type GuildActionResponse struct {
	Mode string `json:"mode"`
}

// HandleRetryGuild retries the guild's failed launches: through its running manager, or by
// clearing the recorded failures and relaunching the manager when none runs.
func (s *Server) HandleRetryGuild(w http.ResponseWriter, r *http.Request) {
	guildID := r.PathValue("id")
	model, ok := s.loadGuildForAction(w, guildID)
	if !ok {
		return
	}
	var req RetryGuildRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	req.RequestedBy = s.callerID(r, req.RequestedBy)
	if req.RequestedBy == "" {
		ReplyError(w, http.StatusUnprocessableEntity, "requested_by is required")
		return
	}
	// [] and an omitted list mean the same on every path. Go omits an empty list when it sends
	// the manager's request, which reads as "all"; nil makes the direct path read it that way too.
	if len(req.AgentIDs) == 0 {
		req.AgentIDs = nil
	}
	if model.Status == store.GuildStatusStopped || model.Status == store.GuildStatusStopping {
		ReplyError(w, http.StatusBadRequest, "Guild is stopped")
		return
	}

	// A retry launches agents again: check their credentials first. A retry of the whole guild
	// may relaunch its manager, which launches every agent, so it checks the whole guild.
	if blocked := s.blockedRequirements(model, req.AgentIDs); blocked != nil {
		s.replyBlockedLaunch(w, blocked, req.RequestedBy, model.OrganizationID)
		return
	}

	state, err := s.managerState(r.Context(), model)
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to inspect guild runtime state")
		return
	}
	if state == managerLive {
		request := launchevents.RetryRequest{AgentIDs: req.AgentIDs, RequestedBy: req.RequestedBy}
		if !s.sendToManager(w, r, guildID, launchevents.RetryFormat, request) {
			return
		}
		ReplyJSON(w, http.StatusAccepted, GuildActionResponse{Mode: guildActionRequested})
		return
	}

	// No manager takes requests yet: forget the agents' failures that would stop a manager from
	// launching them. One still starting launches them when it comes up; otherwise relaunch it.
	// The guild's own error is cleared by the leader in the fenced write that accepts the new
	// manager launch.
	if state == managerDown && s.controlPusher == nil {
		ReplyError(w, http.StatusServiceUnavailable, "forge control plane is unavailable")
		return
	}
	if err := s.store.ClearAgentLaunchFailures(guildID, retryTargets(model, req.AgentIDs, req.RequestedBy)); err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to clear launch failures")
		return
	}
	if state == managerStarting {
		ReplyJSON(w, http.StatusAccepted, GuildActionResponse{Mode: guildActionRelaunched})
		return
	}
	if err := s.store.CreateGuildRelaunch(&store.GuildRelaunchModel{GuildID: guildID}); err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to record relaunch")
		return
	}
	if reloaded, err := s.store.GetGuild(guildID); err == nil {
		model = reloaded
	}
	spec := store.ToGuildSpec(model)
	if err := guild.EnqueueGuildManagerSpawn(r.Context(), s.controlPusher, s.infraPublisher, spec, model.OrganizationID, model.CreatedBy); err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to enqueue relaunch")
		return
	}
	ReplyJSON(w, http.StatusAccepted, GuildActionResponse{Mode: guildActionRelaunched})
}

// HandleRemoveGuildAgent removes an agent from a running guild, through its manager. Only the
// manager removes members: with none running there is nothing to remove the agent from, and the
// next launch of the guild would launch it again, so the request is refused.
func (s *Server) HandleRemoveGuildAgent(w http.ResponseWriter, r *http.Request) {
	guildID := r.PathValue("id")
	agentID := strings.TrimSpace(r.PathValue("agent_id"))
	model, ok := s.loadGuildForAction(w, guildID)
	if !ok {
		return
	}
	var req RemoveGuildAgentRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	req.RequestedBy = s.callerID(r, req.RequestedBy)
	if req.RequestedBy == "" {
		ReplyError(w, http.StatusUnprocessableEntity, "requested_by is required")
		return
	}
	if model.Status == store.GuildStatusStopped || model.Status == store.GuildStatusStopping {
		ReplyError(w, http.StatusBadRequest, "Guild is stopped")
		return
	}
	if agentID == guildID+"#manager_agent" || strings.HasPrefix(agentID, userProxyAgentID("")) {
		ReplyError(w, http.StatusBadRequest, "the guild manager and user proxies cannot be removed")
		return
	}
	found := false
	for _, agent := range model.Agents {
		if agent.ID == agentID {
			found = true
			break
		}
	}
	if !found {
		ReplyError(w, http.StatusNotFound, "Agent not found")
		return
	}
	state, err := s.managerState(r.Context(), model)
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to inspect guild runtime state")
		return
	}
	if state != managerLive {
		ReplyError(w, http.StatusConflict, "the guild manager is not running")
		return
	}
	if !s.sendToManager(w, r, guildID, launchevents.RemoveAgentFormat, map[string]string{"agent_id": agentID}) {
		return
	}
	ReplyJSON(w, http.StatusAccepted, GuildActionResponse{Mode: guildActionRequested})
}

// HandleStopGuild stops the guild: through its running manager, or, when none runs, by stopping
// the guild's workloads directly and recording the guild as stopped.
func (s *Server) HandleStopGuild(w http.ResponseWriter, r *http.Request) {
	guildID := r.PathValue("id")
	model, ok := s.loadGuildForAction(w, guildID)
	if !ok {
		return
	}
	var req StopGuildActionRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	req.UserID = s.callerID(r, req.UserID)
	if req.UserID == "" {
		ReplyError(w, http.StatusUnprocessableEntity, "user_id is required")
		return
	}

	state, err := s.managerState(r.Context(), model)
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to inspect guild runtime state")
		return
	}
	if state == managerLive {
		// The row records the user's intent before the request is forwarded: the manager may be
		// cut off from the store, or killed by its node's fence, before it gets it, and the leader
		// then ends the guild's launches instead of placing them again (agent-state-authority.md,
		// "A stop marks the guild stopping at once").
		if err := s.store.UpdateGuildStatus(guildID, store.GuildStatusStopping); err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to update guild status")
			return
		}
		request := launchevents.StopGuildRequest{GuildID: guildID, UserID: req.UserID}
		if !s.sendToManager(w, r, guildID, launchevents.StopGuildFormat, request) {
			// Not sent, and answered with an error: the guild runs as before.
			_ = s.store.UpdateGuildStatus(guildID, model.Status)
			return
		}
		ReplyJSON(w, http.StatusAccepted, GuildActionResponse{Mode: guildActionRequested})
		return
	}

	// No manager takes requests (none runs, or one is still starting). Stop whatever of the guild
	// is placed (the starting manager, a failing agent the scheduler retries, a proxy) and record
	// the guild as stopped.
	if s.controlPusher != nil {
		for _, agentID := range guildWorkloadIDs(model) {
			stop := protocol.StopRequest{
				RequestID:      "stop-" + idgen.NewShortUUID(),
				OrganizationID: model.OrganizationID,
				GuildID:        model.ID,
				AgentID:        agentID,
			}
			if err := protocol.PushStopRequest(r.Context(), s.controlPusher, stop); err != nil {
				ReplyError(w, http.StatusServiceUnavailable, "failed to stop agent "+agentID)
				return
			}
		}
	} else if s.statusStore != nil {
		active, err := s.activeGuildWorkloads(r.Context(), model)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to inspect guild runtime state")
			return
		}
		if len(active) > 0 {
			ReplyError(w, http.StatusServiceUnavailable, "forge control plane is unavailable")
			return
		}
	}
	if err := s.store.UpdateGuildStatus(guildID, store.GuildStatusStopped); err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to update guild status")
		return
	}
	ReplyJSON(w, http.StatusAccepted, GuildActionResponse{Mode: guildActionStopped})
}

func (s *Server) loadGuildForAction(w http.ResponseWriter, guildID string) (*store.GuildModel, bool) {
	if strings.TrimSpace(guildID) == "" {
		ReplyError(w, http.StatusBadRequest, "guild_id required")
		return nil, false
	}
	model, err := s.store.GetGuild(guildID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			ReplyError(w, http.StatusNotFound, "Guild not found")
		} else {
			ReplyError(w, http.StatusInternalServerError, "failed to fetch guild")
		}
		return nil, false
	}
	return model, true
}

// sendToManager sends a typed protocol request to the guild's manager on its system topic, as
// the platform_api sender. It replies with an error and returns false when it cannot.
func (s *Server) sendToManager(w http.ResponseWriter, r *http.Request, guildID, format string, payload any) bool {
	if s.launchPublisher == nil {
		ReplyError(w, http.StatusServiceUnavailable, "messaging backend is unavailable")
		return false
	}
	err := s.launchPublisher.Send(r.Context(), guildID, systemTopic, launchevents.SenderPlatformAPI, format, payload)
	if err != nil {
		slog.Error("failed to send a protocol request to the guild manager", "guild_id", guildID, "format", format, "error", err)
		ReplyError(w, http.StatusServiceUnavailable, "failed to reach the guild manager")
		return false
	}
	return true
}
