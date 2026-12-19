package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

func (s *Server) authorizeManagerRequest(w http.ResponseWriter, r *http.Request) bool {
	required := strings.TrimSpace(os.Getenv("FORGE_MANAGER_API_TOKEN"))
	if required == "" {
		return true
	}

	if provided := strings.TrimSpace(r.Header.Get("X-Forge-Manager-Token")); provided == required {
		return true
	}

	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(auth, "Bearer ") && strings.TrimSpace(strings.TrimPrefix(auth, "Bearer ")) == required {
		return true
	}

	ReplyError(w, http.StatusUnauthorized, "unauthorized manager request")
	return false
}

func normalizeManagerSpecIDs(spec *protocol.GuildSpec) {
	if spec == nil {
		return
	}
	spec.Normalize()
	if spec.ID == "" {
		return
	}
	for i := range spec.Agents {
		if spec.Agents[i].ID == "" || spec.Agents[i].ID == "a-"+strconv.Itoa(i) {
			spec.Agents[i].ID = spec.ID + "#a-" + strconv.Itoa(i)
		}
	}
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, out interface{}) bool {
	if err := json.NewDecoder(r.Body).Decode(out); err != nil {
		if errors.Is(err, io.EOF) {
			ReplyError(w, http.StatusUnprocessableEntity, "request body required")
			return false
		}
		ReplyError(w, http.StatusUnprocessableEntity, "invalid json payload: "+err.Error())
		return false
	}
	return true
}

func (s *Server) HandleManagerEnsureGuild(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeManagerRequest(w, r) {
		return
	}

	var req EnsureGuildRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.GuildSpec == nil || strings.TrimSpace(req.OrganizationID) == "" || strings.TrimSpace(req.CreatedBy) == "" {
		ReplyError(w, http.StatusUnprocessableEntity, "guild_spec, organization_id, and created_by are required")
		return
	}
	if strings.TrimSpace(req.GuildSpec.ID) == "" {
		ReplyError(w, http.StatusUnprocessableEntity, "guild_spec.id is required")
		return
	}
	if err := guild.ValidateID(req.GuildSpec.ID); err != nil {
		ReplyError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	guildID := req.GuildSpec.ID
	_, err := s.store.GetGuild(guildID)
	if err == nil {
		// A manager that starts clears the failure that kept the guild in error (its own
		// failed launch); the agents' failures stay, and it reads them below.
		if err := s.store.ClearLaunchFailures(guildID, []string{}); err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to update guild status")
			return
		}
		if err := s.store.UpdateGuildStatus(guildID, store.GuildStatusStarting); err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to update guild status")
			return
		}
		model, err := s.store.GetGuild(guildID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to fetch guild")
			return
		}
		ReplyJSON(w, http.StatusOK, EnsureGuildResponse{
			GuildSpec:     managerGuildSpec(model),
			WasCreated:    false,
			Status:        model.Status,
			AgentFailures: agentFailures(model),
		})
		return
	}
	if !errors.Is(err, store.ErrNotFound) {
		ReplyError(w, http.StatusInternalServerError, "failed to fetch guild")
		return
	}

	spec := req.GuildSpec
	normalizeManagerSpecIDs(spec)
	if err := guild.ApplyFilesystemGlobalRoot(spec, strings.TrimSpace(os.Getenv("FORGE_FILESYSTEM_GLOBAL_ROOT"))); err != nil {
		ReplyError(w, http.StatusUnprocessableEntity, "invalid filesystem dependency: "+err.Error())
		return
	}

	// Its agents read its creator's own defaults, as a stored chat's do
	// (guild.DependencyDefaultsOfProperty), whatever the spec it was sent says.
	guild.SetDependencyDefaultsOf(spec, req.CreatedBy)
	// Only Forge marks a service, and a shared one, at launch: a spec sent
	// here doesn't (service-at-install.md, "Only Forge writes the service
	// properties").
	store.StripForgeOnlyServiceProperties(spec.Properties)
	guildModel := store.FromGuildSpec(spec, req.OrganizationID, req.CreatedBy)
	guildModel.Status = store.GuildStatusPendingLaunch
	agents := append([]store.AgentModel{}, guildModel.Agents...)
	guildModel.Agents = nil
	if err := s.store.CreateGuildWithAgents(guildModel, agents); err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to create guild")
		return
	}
	created, err := s.store.GetGuild(guildID)
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to fetch created guild")
		return
	}
	ReplyJSON(w, http.StatusOK, EnsureGuildResponse{
		GuildSpec:  store.ToGuildSpec(created),
		WasCreated: true,
		Status:     created.Status,
	})
}

func (s *Server) HandleManagerGetGuildSpec(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeManagerRequest(w, r) {
		return
	}
	guildID := strings.TrimSpace(r.PathValue("guild_id"))
	if guildID == "" {
		ReplyError(w, http.StatusBadRequest, "guild_id required")
		return
	}
	model, err := s.store.GetGuild(guildID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			ReplyError(w, http.StatusNotFound, "guild not found")
			return
		}
		ReplyError(w, http.StatusInternalServerError, "failed to fetch guild")
		return
	}
	ReplyJSON(w, http.StatusOK, GuildSpecWithStatusResponse{
		GuildSpec: managerGuildSpec(model),
		Status:    model.Status,
		CreatedBy: model.CreatedBy,
		LastError: json.RawMessage(model.LastError),
	})
}

func (s *Server) HandleManagerUpdateGuildStatus(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeManagerRequest(w, r) {
		return
	}
	guildID := strings.TrimSpace(r.PathValue("guild_id"))
	if guildID == "" {
		ReplyError(w, http.StatusBadRequest, "guild_id required")
		return
	}
	var req UpdateGuildStatusRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.Status == "" {
		ReplyError(w, http.StatusUnprocessableEntity, "status is required")
		return
	}
	if err := s.store.UpdateGuildStatus(guildID, req.Status); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			ReplyError(w, http.StatusNotFound, "guild not found")
			return
		}
		ReplyError(w, http.StatusInternalServerError, "failed to update guild status")
		return
	}
	ReplyJSON(w, http.StatusOK, UpdateGuildStatusResponse{
		GuildID: guildID,
		Status:  req.Status,
	})
}

func (s *Server) HandleManagerEnsureAgent(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeManagerRequest(w, r) {
		return
	}
	guildID := strings.TrimSpace(r.PathValue("guild_id"))
	if guildID == "" {
		ReplyError(w, http.StatusBadRequest, "guild_id required")
		return
	}
	guildModel, err := s.store.GetGuild(guildID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			ReplyError(w, http.StatusNotFound, "guild not found")
			return
		}
		ReplyError(w, http.StatusInternalServerError, "failed to fetch guild")
		return
	}

	var req EnsureAgentRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.Version != "1" || req.AgentSpec == nil {
		ReplyError(w, http.StatusUnprocessableEntity, "version 1 and agent_spec are required")
		return
	}
	spec := *req.AgentSpec
	spec.Normalize()
	if strings.TrimSpace(spec.ID) == "" {
		ReplyError(w, http.StatusUnprocessableEntity, "agent id is required")
		return
	}
	profiles, err := newProfileSource(s.store, guildModel.OrganizationID).load()
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to load dependency profiles")
		return
	}
	seenProfiles := map[string]struct{}{}
	validatedProfiles := []string{}
	for _, profileKey := range req.DependencyProfiles {
		profileKey = strings.TrimSpace(profileKey)
		if profileKey == "" {
			ReplyError(w, http.StatusUnprocessableEntity, "dependency profile keys must not be empty")
			return
		}
		if _, duplicate := seenProfiles[profileKey]; duplicate {
			ReplyError(w, http.StatusUnprocessableEntity, "dependency profile keys must be unique")
			return
		}
		if _, exists := profiles[profileKey]; !exists {
			ReplyError(w, http.StatusUnprocessableEntity, "unknown dependency profile")
			return
		}
		seenProfiles[profileKey] = struct{}{}
		validatedProfiles = appendUniqueProfileKey(validatedProfiles, profileKey)
	}

	isManager := isGuildManagerAgent(guildID, &spec)
	if isManager {
		spec.Properties = withoutManagerSpecCopy(withoutManagerCredentials(spec.Properties))
	}
	missing := []launchevents.CredentialNeed{}
	if !isManager {
		boundProfiles, status, err := s.prepareAddedAgent(guildModel, &spec, validatedProfiles)
		if err != nil {
			var refused *effectRefusalError
			if errors.As(err, &refused) {
				replyEffectRefusal(w, refused.unmet, refused.checkErr)
				return
			}
			ReplyError(w, status, err.Error())
			return
		}
		for _, profileID := range boundProfiles {
			validatedProfiles = appendUniqueProfileKey(validatedProfiles, profileID)
		}
		missing = s.missingAgentCredentials(guildModel, &spec, validatedProfiles)
	}

	if existing, err := s.store.GetAgent(guildID, spec.ID); err == nil {
		if isManager {
			// The guild manager's spec carries this run's manager API address,
			// so it changes on every relaunch. Forge owns that row: keep it
			// current instead of rejecting the manager, keeping its place,
			// status and last failure. Rewriting it also heals a row an older
			// manager stored with a copy of the guild spec (properties and
			// spec data both come from the stripped spec).
			model := store.FromAgentSpec(&spec, guildID)
			model.Position = existing.Position
			model.Status = existing.Status
			model.LastError = existing.LastError
			model.DependencyProfiles = append(store.JSONBStringList(nil), validatedProfiles...)
			if err := s.store.UpdateAgent(model); err != nil {
				ReplyError(w, http.StatusInternalServerError, "failed to update agent")
				return
			}
			ReplyJSON(w, http.StatusOK, EnsureAgentResponse{
				AgentID:            spec.ID,
				Created:            false,
				MissingCredentials: missing,
				AgentSpec:          &spec,
			})
			return
		}
		if !agentSpecsEquivalent(store.ToAgentSpec(existing), &spec) ||
			!slices.Equal(existing.LaunchDependencyProfiles(), validatedProfiles) {
			ReplyError(w, http.StatusConflict, "agent id already exists with a different specification")
			return
		}
		if len(existing.DependencyProfiles) == 0 && len(validatedProfiles) > 0 {
			// Stored by Forge 0.8.1 or earlier, with the profiles in its
			// properties: move them to the column.
			model := store.FromAgentSpec(&spec, guildID)
			model.Position = existing.Position
			model.Status = existing.Status
			model.DependencyProfiles = append(store.JSONBStringList(nil), validatedProfiles...)
			if err := s.store.UpdateAgent(model); err != nil {
				ReplyError(w, http.StatusInternalServerError, "failed to update agent")
				return
			}
		}
		ReplyJSON(w, http.StatusOK, EnsureAgentResponse{
			AgentID:            spec.ID,
			Created:            false,
			MissingCredentials: missing,
			AgentSpec:          &spec,
		})
		return
	} else if !errors.Is(err, store.ErrNotFound) {
		ReplyError(w, http.StatusInternalServerError, "failed to fetch agent")
		return
	}

	agentModel := store.FromAgentSpec(&spec, guildID)
	agentModel.DependencyProfiles = append(store.JSONBStringList(nil), validatedProfiles...)
	if err := s.store.CreateAgent(agentModel); err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to create agent")
		return
	}
	ReplyJSON(w, http.StatusCreated, EnsureAgentResponse{
		AgentID:            spec.ID,
		Created:            true,
		MissingCredentials: missing,
		AgentSpec:          &spec,
	})
}

// missingAgentCredentials returns the mandatory credentials an agent would launch without,
// with the labels the user knows them by. A requirement that cannot be resolved is not
// reported here: the launch reports it.
func (s *Server) missingAgentCredentials(guildModel *store.GuildModel, spec *protocol.AgentSpec, profiles []string) []launchevents.CredentialNeed {
	needs := []launchevents.CredentialNeed{}
	guildSpec := store.ToGuildSpec(guildModel)
	guildSpec.Agents = []protocol.AgentSpec{*spec}
	response, err := s.evaluateAgentRequirements(guildSpec, map[string][]string{spec.ID: profiles}, []string{spec.ID}, guildModel.OrganizationID, storedEffectContext(guildModel))
	if err != nil {
		slog.Warn("could not check an added agent's credentials", "guild_id", guildModel.ID, "agent_id", spec.ID, "error", err)
		return needs
	}
	return requirementNeeds(response.Requirements)
}

// requirementNeeds lists the mandatory requirements that are not configured as credential needs.
func requirementNeeds(requirements []LaunchRequirement) []launchevents.CredentialNeed {
	needs := []launchevents.CredentialNeed{}
	for _, requirement := range requirements {
		// Only credentials: an added agent's effects refuse it before
		// (prepareAddedAgent), and its needs are bound.
		if requirement.Kind != "secret" && requirement.Kind != "oauth" {
			continue
		}
		if requirement.Optional || requirement.Status == "configured" {
			continue
		}
		need := launchevents.CredentialNeed{Kind: requirement.Kind, Label: requirement.Label}
		if requirement.Kind == "oauth" {
			provider := requirement.provider
			need.Provider = &provider
		} else {
			key := requirement.secretKey
			need.Key = &key
		}
		needs = append(needs, need)
	}
	return needs
}

// isGuildManagerAgent reports whether spec is the guild's own manager agent.
func isGuildManagerAgent(guildID string, spec *protocol.AgentSpec) bool {
	return spec.ID == guildID+"#manager_agent" && spec.ClassName == guild.GuildManagerClassName
}

// withoutManagerCredentials returns the manager agent's properties without
// its manager API token. The stored row is readable through the guild API,
// and every spawn passes the token from Forge's environment, so it is never
// stored.
func withoutManagerCredentials(properties map[string]interface{}) map[string]interface{} {
	if _, ok := properties["manager_api_token"]; !ok {
		return properties
	}
	stored := make(map[string]interface{}, len(properties)-1)
	for key, value := range properties {
		if key != "manager_api_token" {
			stored[key] = value
		}
	}
	return stored
}

// withoutManagerSpecCopy returns the manager agent's properties without the
// copy of the guild spec older managers carried. The manager's row is part of
// its guild, so a copy would be fed back into every agent's spec, and nested
// one level deeper on every relaunch.
func withoutManagerSpecCopy(properties map[string]interface{}) map[string]interface{} {
	if _, ok := properties["guild_spec"]; !ok {
		return properties
	}
	stored := make(map[string]interface{}, len(properties)-1)
	for key, value := range properties {
		if key != "guild_spec" {
			stored[key] = value
		}
	}
	return stored
}

// managerGuildSpec is the stored guild as its manager reads it, with the state
// manager defaults a new guild gets at bootstrap, so a guild stored before a
// default was configured still gets it (the manager no longer receives a copy
// of the spec in its spawn request).
func managerGuildSpec(model *store.GuildModel) *protocol.GuildSpec {
	spec := store.ToGuildSpec(model)
	guild.ApplyStateManagerDefaults(spec, model.OrganizationID)
	return spec
}

func agentSpecsEquivalent(left, right *protocol.AgentSpec) bool {
	return reflect.DeepEqual(canonicalJSONValue(left), canonicalJSONValue(right))
}

func canonicalJSONValue(value interface{}) interface{} {
	data, err := json.Marshal(value)
	if err != nil {
		return value
	}

	var decoded interface{}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return value
	}
	return removeNullObjectFields(decoded)
}

func removeNullObjectFields(value interface{}) interface{} {
	switch typed := value.(type) {
	case map[string]interface{}:
		cleaned := make(map[string]interface{}, len(typed))
		for key, child := range typed {
			if child != nil {
				cleaned[key] = removeNullObjectFields(child)
			}
		}
		return cleaned
	case []interface{}:
		cleaned := make([]interface{}, len(typed))
		for i, child := range typed {
			cleaned[i] = removeNullObjectFields(child)
		}
		return cleaned
	default:
		return value
	}
}

func (s *Server) HandleManagerUpdateAgentStatus(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeManagerRequest(w, r) {
		return
	}
	guildID := strings.TrimSpace(r.PathValue("guild_id"))
	agentID := strings.TrimSpace(r.PathValue("agent_id"))
	if guildID == "" || agentID == "" {
		ReplyError(w, http.StatusBadRequest, "guild_id and agent_id required")
		return
	}
	var req UpdateAgentStatusRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.Status == "" {
		ReplyError(w, http.StatusUnprocessableEntity, "status is required")
		return
	}

	err := s.store.UpdateAgentStatus(guildID, agentID, req.Status)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			ReplyJSON(w, http.StatusOK, UpdateAgentStatusResponse{
				AgentID: agentID,
				Status:  req.Status,
				Found:   false,
			})
			return
		}
		ReplyError(w, http.StatusInternalServerError, "failed to update agent status")
		return
	}

	ReplyJSON(w, http.StatusOK, UpdateAgentStatusResponse{
		AgentID: agentID,
		Status:  req.Status,
		Found:   true,
	})
}

func (s *Server) HandleManagerAddRoutingRule(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeManagerRequest(w, r) {
		return
	}
	guildID := strings.TrimSpace(r.PathValue("guild_id"))
	if guildID == "" {
		ReplyError(w, http.StatusBadRequest, "guild_id required")
		return
	}
	if _, err := s.store.GetGuild(guildID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			ReplyError(w, http.StatusNotFound, "guild not found")
			return
		}
		ReplyError(w, http.StatusInternalServerError, "failed to fetch guild")
		return
	}

	var req AddRouteRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.RoutingRule == nil {
		ReplyError(w, http.StatusUnprocessableEntity, "routing_rule is required")
		return
	}
	req.RoutingRule.Normalize()

	model := store.FromRoutingRule(guildID, req.RoutingRule)
	model.Status = store.RouteStatusActive
	if err := s.store.CreateGuildRoute(model); err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to create route")
		return
	}

	hashID, err := store.RoutingRuleHash(req.RoutingRule)
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to hash routing rule")
		return
	}
	ReplyJSON(w, http.StatusCreated, AddRouteResponse{RuleHashID: hashID})
}

func (s *Server) HandleManagerRemoveRoutingRule(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeManagerRequest(w, r) {
		return
	}
	guildID := strings.TrimSpace(r.PathValue("guild_id"))
	ruleHashID := strings.TrimSpace(r.PathValue("rule_hashid"))
	if guildID == "" || ruleHashID == "" {
		ReplyError(w, http.StatusBadRequest, "guild_id and rule_hashid required")
		return
	}

	model, err := s.store.GetGuild(guildID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			ReplyJSON(w, http.StatusOK, RemoveRouteResponse{Deleted: false})
			return
		}
		ReplyError(w, http.StatusInternalServerError, "failed to fetch guild")
		return
	}

	for i := range model.Routes {
		route := &model.Routes[i]
		if route.Status == store.RouteStatusDeleted {
			continue
		}
		rule := store.ToRoutingRule(route)
		hashID, err := store.RoutingRuleHash(rule)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to hash persisted route")
			return
		}
		if hashID != ruleHashID {
			continue
		}
		if err := s.store.UpdateGuildRouteStatus(guildID, route.ID, store.RouteStatusDeleted); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				ReplyJSON(w, http.StatusOK, RemoveRouteResponse{Deleted: false})
				return
			}
			ReplyError(w, http.StatusInternalServerError, "failed to delete route")
			return
		}
		ReplyJSON(w, http.StatusOK, RemoveRouteResponse{Deleted: true})
		return
	}

	ReplyJSON(w, http.StatusOK, RemoveRouteResponse{Deleted: false})
}

func (s *Server) HandleManagerProcessHeartbeat(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeManagerRequest(w, r) {
		return
	}
	guildID := strings.TrimSpace(r.PathValue("guild_id"))
	if guildID == "" {
		ReplyError(w, http.StatusBadRequest, "guild_id required")
		return
	}
	var req HeartbeatStatusUpdateRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	lastError := req.LastError
	if string(bytes.TrimSpace(lastError)) == "null" {
		lastError = nil
	}
	if req.AgentID == "" {
		ReplyError(w, http.StatusUnprocessableEntity, "agent_id is required")
		return
	}
	if req.AgentStatus == "" && req.GuildStatus == "" && len(lastError) == 0 && !req.ClearLastError {
		ReplyError(w, http.StatusUnprocessableEntity, "agent_status, guild_status, last_error or clear_last_error is required")
		return
	}
	if len(lastError) > 0 && req.ClearLastError {
		ReplyError(w, http.StatusUnprocessableEntity, "last_error and clear_last_error are exclusive")
		return
	}
	if len(lastError) > 0 && !json.Valid(lastError) {
		ReplyError(w, http.StatusUnprocessableEntity, "last_error must be JSON")
		return
	}

	if len(lastError) > 0 {
		lastError = s.withCredentialNeeds(guildID, req.AgentID, lastError)
	}
	update := store.LaunchStatusUpdate{
		LastError:    store.NullableJSON(lastError),
		SetLastError: len(lastError) > 0 || req.ClearLastError,
	}
	if req.AgentStatus != "" {
		agentStatus := req.AgentStatus
		update.AgentStatus = &agentStatus
	}
	if req.GuildStatus != "" {
		guildStatus := req.GuildStatus
		update.GuildStatus = &guildStatus
	}
	effective, found, err := s.store.RecordLaunchStatus(guildID, req.AgentID, update)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			ReplyError(w, http.StatusNotFound, "guild not found")
			return
		}
		ReplyError(w, http.StatusInternalServerError, "failed to process heartbeat")
		return
	}

	ReplyJSON(w, http.StatusOK, HeartbeatStatusUpdateResponse{
		AgentID:     req.AgentID,
		AgentStatus: effective,
		GuildStatus: req.GuildStatus,
		AgentFound:  found,
	})
}

// agentFailures maps each of the guild's agents that has a stored launch failure to it.
func agentFailures(model *store.GuildModel) map[string]json.RawMessage {
	failures := map[string]json.RawMessage{}
	for _, agent := range model.Agents {
		if !agent.LastError.IsNull() {
			failures[agent.ID] = json.RawMessage(agent.LastError)
		}
	}
	if len(failures) == 0 {
		return nil
	}
	return failures
}

// withCredentialNeeds names the credentials of a stored failure that says an agent's credentials
// were rejected or expired. The agent that reported it knows only its dependency, not the key
// behind it; Forge knows which credentials the agent was launched with, so the user is asked
// for those. A failure that already names its credentials, or of another reason, is unchanged.
func (s *Server) withCredentialNeeds(guildID, agentID string, lastError json.RawMessage) json.RawMessage {
	var failure map[string]json.RawMessage
	if err := json.Unmarshal(lastError, &failure); err != nil {
		return lastError
	}
	var reason string
	_ = json.Unmarshal(failure["reason"], &reason)
	if reason != string(launchevents.ReasonCredentialRejected) && reason != string(launchevents.ReasonCredentialExpired) {
		return lastError
	}
	var existing []launchevents.CredentialNeed
	_ = json.Unmarshal(failure["missing_credentials"], &existing)
	if len(existing) > 0 {
		return lastError
	}
	model, err := s.store.GetGuild(guildID)
	if err != nil {
		return lastError
	}
	var agentModel *store.AgentModel
	for index := range model.Agents {
		if model.Agents[index].ID == agentID {
			agentModel = &model.Agents[index]
		}
	}
	if agentModel == nil {
		return lastError
	}
	guildSpec := store.ToGuildSpec(model)
	response, err := s.evaluateAgentRequirements(guildSpec, map[string][]string{agentID: agentModel.LaunchDependencyProfiles()}, []string{agentID}, model.OrganizationID, storedEffectContext(model))
	if err != nil {
		return lastError
	}
	needs := []launchevents.CredentialNeed{}
	for _, requirement := range response.Requirements {
		if requirement.Optional {
			continue
		}
		if reason == string(launchevents.ReasonCredentialExpired) && requirement.Kind != "oauth" {
			continue
		}
		requirement.Status = "rejected"
		needs = append(needs, requirementNeeds([]LaunchRequirement{requirement})...)
	}
	if len(needs) == 0 {
		return lastError
	}
	raw, err := json.Marshal(needs)
	if err != nil {
		return lastError
	}
	failure["missing_credentials"] = raw
	enriched, err := json.Marshal(failure)
	if err != nil {
		return lastError
	}
	return enriched
}
