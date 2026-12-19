package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/rustic-ai/forge/forge-go/dependencies"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"

	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/infraevents"
	"github.com/rustic-ai/forge/forge-go/lockedenv"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

type CreateGuildRequest struct {
	Spec           *protocol.GuildSpec `json:"spec"`
	OrganizationID string              `json:"org_id"`
	UserID         string              `json:"user_id"`
}

func (s *Server) HandleCreateGuild(w http.ResponseWriter, r *http.Request) {
	var req CreateGuildRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		if errors.Is(err, io.EOF) {
			ReplyError(w, http.StatusUnprocessableEntity, "request body required")
			return
		}
		ReplyError(w, http.StatusUnprocessableEntity, "invalid json payload: "+err.Error())
		return
	}

	// The caller creates the guild, in the caller's organization (identity.go);
	// the body may name only them.
	userID, orgID, ok := s.requestIdentity(w, r, req.UserID, req.OrganizationID)
	if !ok {
		return
	}
	req.UserID, req.OrganizationID = userID, orgID
	if req.Spec != nil {
		// A spec sent whole reads its sender's own defaults, never those of
		// someone it names.
		guild.SetDependencyDefaultsOf(req.Spec, userID)
	}
	if req.Spec == nil || req.OrganizationID == "" || req.UserID == "" {
		ReplyError(w, http.StatusUnprocessableEntity, "spec, organization_id, and user_id are required")
		return
	}
	// Ids beginning svc- are Forge's: nobody can create a guild another
	// person's launch would take for their default service
	// (guild-dependencies.md, "The default service").
	if reservedGuildID(req.Spec.ID) {
		ReplyError(w, http.StatusBadRequest, reservedGuildIDDetail)
		return
	}
	// Only Forge marks a service, and a shared one: a forged shared flag would
	// make a caller's guild the organization's service (service-at-install.md,
	// "Only Forge writes the service properties").
	if key := store.ForgeOnlyServiceProperty(req.Spec.Properties); key != "" {
		ReplyError(w, http.StatusUnprocessableEntity, key+" is set only by Forge")
		return
	}
	if strings.TrimSpace(req.Spec.ID) != "" {
		if err := guild.ValidateID(req.Spec.ID); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
	}

	_ = s.infraPublisher.Emit(r.Context(), infraevents.EmitParams{
		Kind:            "guild.launch.requested",
		Severity:        infraevents.SeverityInfo,
		GuildID:         req.Spec.ID,
		OrganizationID:  req.OrganizationID,
		SourceComponent: "forge-go.api",
		Message:         "guild launch requested",
	})

	// No agent with an effect the caller, who becomes the creator, hasn't
	// agreed to starts: refused before any agent spawns (effect-consent.md,
	// "Every path reaches it").
	if s.store != nil {
		reg, err := s.agentRegistry()
		if err != nil {
			replyEffectRefusal(w, nil, err)
			return
		}
		effects, err := launchEffectRequirements(s.store, reg, s.Deployment(), req.Spec, nil, nil, req.OrganizationID, effectContext{ownerID: req.UserID})
		if err != nil {
			replyEffectRefusal(w, nil, err)
			return
		}
		if unmet := unmetEffects(effects); len(unmet) > 0 {
			replyEffectRefusal(w, unmet, nil)
			return
		}
	}

	model, err := guild.Bootstrap(r.Context(), s.store, s.controlPusher, s.infraPublisher, req.Spec, req.OrganizationID, req.UserID)
	if err != nil {
		if dependencies.IsSpecError(err) {
			ReplyError(w, http.StatusUnprocessableEntity, "failed to bootstrap guild: "+err.Error())
			return
		}
		ReplyError(w, http.StatusInternalServerError, "failed to bootstrap guild: "+err.Error())
		return
	}

	ReplyJSON(w, http.StatusCreated, map[string]interface{}{
		"id": model.ID,
	})
}

func (s *Server) HandleRelaunchGuild(w http.ResponseWriter, r *http.Request) {
	guildID := r.PathValue("id")
	if guildID == "" {
		ReplyError(w, http.StatusBadRequest, "guild_id required")
		return
	}

	guildModel, err := s.store.GetGuild(guildID)
	if err != nil {
		ReplyError(w, http.StatusNotFound, "Guild not found")
		return
	}
	// A stopped service starts again; a stopped chat is final.
	if guildModel.Status == store.GuildStatusStopped && isServiceGuild(guildModel.Properties) {
		if blocked := s.blockedRequirements(guildModel, nil); blocked != nil {
			s.replyBlockedLaunch(w, blocked, s.callerID(r, guildModel.CreatedBy), guildModel.OrganizationID)
			return
		}
		if s.controlPusher == nil {
			ReplyError(w, http.StatusServiceUnavailable, "guilds can't be started here")
			return
		}
		err := s.startDependent(r.Context(), guildModel, func(ctx context.Context) error {
			return s.relaunchService(ctx, guildModel)
		})
		if errors.Is(err, errBoundServiceStopping) {
			ReplyError(w, http.StatusConflict, err.Error())
			return
		}
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to start the service")
			return
		}
		ReplyJSON(w, http.StatusOK, map[string]interface{}{"is_relaunching": true})
		return
	}
	if guildModel.Status == "stopped" || guildModel.Status == "stopping" {
		ReplyError(w, http.StatusBadRequest, "Guild is already stopped")
		return
	}

	// An update being applied starts the guild itself; a waiting update is
	// applied when none of the guild's workloads run.
	if active, err := s.store.GetActiveAppGuildUpgrade(guildID); err == nil {
		switch active.Status {
		case store.UpgradeSwitching, store.UpgradeStarting:
			ReplyJSON(w, http.StatusOK, map[string]interface{}{"is_relaunching": true})
			return
		case store.UpgradePendingRestart:
			workloads, err := s.activeGuildWorkloads(r.Context(), guildModel)
			if err == nil && len(workloads) == 0 {
				go s.applyWaitingUpgrade(active.ID, false)
				ReplyJSON(w, http.StatusOK, map[string]interface{}{"is_relaunching": true})
				return
			}
		}
	}

	state, err := s.managerState(r.Context(), guildModel)
	isRunning := state != managerDown
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to inspect guild runtime state")
		return
	}

	isRelaunching := !isRunning
	if isRelaunching {
		if blocked := s.blockedRequirements(guildModel, nil); blocked != nil {
			userID := s.callerID(r, guildModel.CreatedBy)
			s.replyBlockedLaunch(w, blocked, userID, guildModel.OrganizationID)
			return
		}
		// Its owner's own bound services start first, under their locks
		// (guild-dependencies.md, "After a restart").
		errRecord := errors.New("failed to record relaunch")
		err := s.startDependent(r.Context(), guildModel, func(ctx context.Context) error {
			if err := s.store.CreateGuildRelaunch(&store.GuildRelaunchModel{GuildID: guildID}); err != nil {
				return errRecord
			}
			spec := store.ToGuildSpec(guildModel)
			return guild.EnqueueGuildManagerSpawn(ctx, s.controlPusher, s.infraPublisher, spec, guildModel.OrganizationID, guildModel.CreatedBy)
		})
		switch {
		case errors.Is(err, errBoundServiceStopping):
			ReplyError(w, http.StatusConflict, err.Error())
			return
		case errors.Is(err, errRecord):
			ReplyError(w, http.StatusInternalServerError, errRecord.Error())
			return
		case err != nil:
			ReplyError(w, http.StatusInternalServerError, "failed to enqueue relaunch")
			return
		}
	}

	ReplyJSON(w, http.StatusOK, map[string]interface{}{
		"is_relaunching": isRelaunching,
	})
}

// guildManagerState reads the manager's state from the status store, for a server without leader
// decisions. A status that records a failed launch is not a running manager: a failed (or
// terminal) outcome, or the launch the guild's own last_error names.
func guildManagerState(ctx context.Context, statusStore supervisor.AgentStatusStore, model *store.GuildModel) (managerState, error) {
	if statusStore == nil {
		return managerDown, nil
	}
	managerID := model.ID + "#manager_agent"
	status, err := statusStore.GetStatus(ctx, model.ID, managerID)
	if err != nil {
		return managerDown, err
	}
	if status == nil || status.Terminal {
		return managerDown, nil
	}
	if status.LaunchID != "" && status.LaunchID == decodeLaunchFailure(model.LastError).LaunchID {
		return managerDown, nil
	}

	switch strings.ToLower(status.State) {
	case "running", "restarting":
		return managerLive, nil
	case "starting", "preparing":
		return managerStarting, nil
	default:
		return managerDown, nil
	}
}

// storedLaunchFailure is the part of a stored AgentLaunchFailure the API reads.
type storedLaunchFailure struct {
	LaunchID string `json:"launch_id"`
	Reason   string `json:"reason"`
	Terminal bool   `json:"terminal"`
	Message  string `json:"message"`
}

// decodeLaunchFailure decodes a stored launch failure; an empty or unreadable one is the zero value.
func decodeLaunchFailure(raw store.NullableJSON) storedLaunchFailure {
	var failure storedLaunchFailure
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &failure)
	}
	return failure
}

func (s *Server) HandleGetHistoricalMessages(w http.ResponseWriter, r *http.Request) {
	guildID := r.PathValue("id")
	userID := r.PathValue("user_id")
	if guildID == "" || userID == "" {
		ReplyError(w, http.StatusBadRequest, "guild_id and user_id required")
		return
	}

	ctx := r.Context()
	broadcastTopic := "user_message_broadcast"

	userIDs := []string{userID}
	var userMsgs []protocol.Message
	for _, historyUserID := range userIDs {
		userNotifTopic := fmt.Sprintf("user_notifications:%s", historyUserID)
		messages, err := s.msgClient.GetMessagesForTopic(ctx, guildID, userNotifTopic)
		if err != nil {
			slog.Error("failed to get user messages", "err", err, "topic", userNotifTopic)
			ReplyError(w, http.StatusInternalServerError, "failed to get user messages")
			return
		}
		userMsgs = append(userMsgs, messages...)
	}

	broadcastMsgs, err := s.msgClient.GetMessagesForTopic(ctx, guildID, broadcastTopic)
	if err != nil {
		slog.Error("failed to get broadcast messages", "err", err, "topic", broadcastTopic)
		ReplyError(w, http.StatusInternalServerError, "failed to get broadcast messages")
		return
	}

	socketAgentIDs := make(map[string]bool, len(userIDs))
	for _, historyUserID := range userIDs {
		socketAgentIDs[fmt.Sprintf("user_socket:%s", historyUserID)] = true
	}

	userMsgIDs := make(map[uint64]bool)
	for _, msg := range userMsgs {
		if msg.ForwardHeader != nil && msg.ForwardHeader.OriginMessageID != 0 {
			userMsgIDs[msg.ForwardHeader.OriginMessageID] = true
		}
	}

	var filteredBroadcastMsgs []protocol.Message
	for _, msg := range broadcastMsgs {
		if userMsgIDs[msg.ID] {
			continue
		}

		if msg.ForwardHeader == nil {
			filteredBroadcastMsgs = append(filteredBroadcastMsgs, msg)
			continue
		}

		if msg.ForwardHeader.OnBehalfOf.ID != nil && socketAgentIDs[*msg.ForwardHeader.OnBehalfOf.ID] {
			continue
		}

		filteredBroadcastMsgs = append(filteredBroadcastMsgs, msg)
	}

	allMsgs := append(userMsgs, filteredBroadcastMsgs...)
	if len(allMsgs) == 0 {
		allMsgs = []protocol.Message{}
	}

	sort.Slice(allMsgs, func(i, j int) bool {
		return allMsgs[i].ID < allMsgs[j].ID
	})

	ReplyJSON(w, http.StatusOK, allMsgs)
}

type GuildSpecResponse struct {
	*protocol.GuildSpec
	Status    store.GuildStatus `json:"status"`
	CreatedBy string            `json:"created_by"`
	// LastError is why the guild's manager could not start (core's AgentLaunchFailure), or null.
	LastError json.RawMessage `json:"last_error"`
	// Permissions are the guild permissions the caller holds that this Forge
	// accepts now (permissions.go). Studio shows a control by its permission.
	Permissions []Permission `json:"permissions"`
}

func (s *Server) HandleGetGuild(w http.ResponseWriter, r *http.Request) {
	guildID := r.PathValue("id")
	if guildID == "" {
		ReplyError(w, http.StatusBadRequest, "guild_id required")
		return
	}

	model, err := s.store.GetGuild(guildID)
	if err != nil {
		ReplyError(w, http.StatusNotFound, "guild not found")
		return
	}

	permissions, err := s.guildPermissionsFor(r, model)
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to read the caller's permissions")
		return
	}
	spec := store.ToGuildSpec(model)
	response := GuildSpecResponse{
		GuildSpec:   spec,
		Status:      model.Status,
		CreatedBy:   model.CreatedBy,
		LastError:   json.RawMessage("null"),
		Permissions: permissions,
	}
	if raw := nullableJSONValue(model.LastError); raw != nil {
		response.LastError = raw.(json.RawMessage)
	}
	ReplyJSON(w, http.StatusOK, response)
}

// HandleGuildSBOM returns a CycloneDX SBOM of what the guild's locked agents
// run. Nodes record each locked agent's environment in the status store
// when they launch it; agents without a record fall back to environments on
// this node.
func (s *Server) HandleGuildSBOM(w http.ResponseWriter, r *http.Request) {
	guildID := r.PathValue("id")
	model, err := s.store.GetGuild(guildID)
	if err != nil {
		ReplyError(w, http.StatusNotFound, "guild not found")
		return
	}
	spec := store.ToGuildSpec(model)
	var recorded func(agentID string) *lockedenv.Record
	if records, ok := s.statusStore.(supervisor.EnvironmentRecordStore); ok {
		ctx := r.Context()
		recorded = func(agentID string) *lockedenv.Record {
			record, err := records.GetEnvironment(ctx, guildID, agentID)
			if err != nil {
				slog.Warn("guild SBOM: failed to read environment record", "guild_id", guildID, "agent_id", agentID, "error", err)
				return nil
			}
			return record
		}
	}
	data, err := lockedenv.GuildSBOM(guildID, spec.Name, spec.Agents, recorded)
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/vnd.cyclonedx+json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}
