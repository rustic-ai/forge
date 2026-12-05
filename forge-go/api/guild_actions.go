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

	state, err := guildManagerState(r.Context(), s.statusStore, model)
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

	// No manager takes requests yet: forget the failures that would stop a manager from launching
	// the agents. One still starting launches them when it comes up; otherwise relaunch it.
	if state == managerDown && s.controlPusher == nil {
		ReplyError(w, http.StatusServiceUnavailable, "forge control plane is unavailable")
		return
	}
	if err := s.store.ClearLaunchFailures(guildID, retryTargets(model, req.AgentIDs, req.RequestedBy)); err != nil {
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

	state, err := guildManagerState(r.Context(), s.statusStore, model)
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to inspect guild runtime state")
		return
	}
	if state == managerLive {
		request := launchevents.StopGuildRequest{GuildID: guildID, UserID: req.UserID}
		if !s.sendToManager(w, r, guildID, launchevents.StopGuildFormat, request) {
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
