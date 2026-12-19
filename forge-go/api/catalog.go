package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/rustic-ai/forge/forge-go/dependencies"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/helper/launchschema"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

func RegisterCatalogRoutes(mux *http.ServeMux, s store.Store) *Server {
	return registerCatalogRoutes(mux, s, nil)
}

func RegisterCatalogRoutesWithRuntime(mux *http.ServeMux, s store.Store, pusher protocol.ControlPusher) *Server {
	return registerCatalogRoutes(mux, s, pusher)
}

func registerCatalogRoutes(mux *http.ServeMux, s store.Store, pusher protocol.ControlPusher) *Server {
	authority := &Server{store: s, controlPusher: pusher, launchPreflights: newLaunchPreflightCache()}
	mux.HandleFunc("POST /catalog/blueprints", handleCreateBlueprint(s))
	mux.HandleFunc("GET /catalog/blueprints", handleListBlueprints(s))
	mux.HandleFunc("GET /catalog/blueprints/{id}", handleGetBlueprint(authority, requestBindingOrg))
	mux.HandleFunc("GET /catalog/blueprints/{blueprint_id}/dependencies", handleGetBlueprintDependencies(s))
	mux.HandleFunc("GET /catalog/dependencies", handleListConfiguredDependencies(s, requestOrgID))
	mux.HandleFunc("GET /catalog/users/{user_id}/blueprints/accessible", handleGetAccessibleBlueprints(s))
	mux.HandleFunc("GET /catalog/organizations/{org_id}/blueprints/owned", handleGetOrganizationOwnedBlueprints(s))
	mux.HandleFunc("GET /catalog/users/{user_id}/blueprints/owned", handleGetUserOwnedBlueprints(s))
	mux.HandleFunc("GET /catalog/organizations/{org_id}/blueprints/shared", handleGetSharedBlueprintsByOrganization(s))
	mux.HandleFunc("GET /catalog/blueprints/{id}/organizations/shared", handleGetSharedOrganizationsByBlueprint(s))
	mux.HandleFunc("GET /catalog/guilds/{guild_id}/blueprints", handleGetBlueprintForGuild(authority, requestBindingOrg))

	mux.HandleFunc("POST /catalog/categories", handleCreateCategory(s))
	mux.HandleFunc("GET /catalog/categories", handleListCategories(s))
	mux.HandleFunc("GET /catalog/categories/{category_id}", handleGetCategoryByID(s))
	mux.HandleFunc("GET /catalog/categories/{category_name}/blueprints", handleGetBlueprintsByCategoryName(s))

	mux.HandleFunc("POST /catalog/blueprints/{id}/share", handleShareBlueprint(s))
	mux.HandleFunc("DELETE /catalog/blueprints/{id}/share/{org_id}", handleUnshareBlueprint(s))

	mux.HandleFunc("POST /catalog/blueprints/{id}/reviews", handleCreateReview(s))
	mux.HandleFunc("GET /catalog/blueprints/{id}/reviews", handleGetReviews(s))
	mux.HandleFunc("GET /catalog/blueprints/{id}/reviews/{review_id}", handleGetReviewByID(s))
	mux.HandleFunc("POST /catalog/blueprints/{id}/icons", handleAddBlueprintIcons(s))
	mux.HandleFunc("GET /catalog/blueprints/{id}/icons", handleGetBlueprintIcons(s))
	mux.HandleFunc("POST /catalog/blueprints/{id}/icons/{agent_name}", handleUpsertAgentIcon(s))
	mux.HandleFunc("GET /catalog/blueprints/{id}/icons/{agent_name}", handleGetAgentIcon(s))

	mux.HandleFunc("GET /catalog/tags", handleListTags(s))
	mux.HandleFunc("GET /catalog/tags/{tag}/blueprints", handleGetBlueprintsByTag(s))

	mux.HandleFunc("POST /catalog/agents", handleRegisterCatalogAgent(s))
	mux.HandleFunc("GET /catalog/agents", handleGetCatalogAgents(s))
	mux.HandleFunc("GET /catalog/agents/{class_name}", handleGetCatalogAgentByClassName(s))
	mux.HandleFunc("GET /catalog/agents/{class_name}/dependencies", handleGetCatalogAgentDependenciesByClassName(s))
	mux.HandleFunc("GET /catalog/agents/message_schema", handleGetMessageSchemaByFormat(s))

	mux.HandleFunc("POST /catalog/guilds/{guild_id}/users/{user_id}", handleAddUserToGuild(s))
	mux.HandleFunc("DELETE /catalog/guilds/{guild_id}/users/{user_id}", handleRemoveUserFromGuild(s))
	mux.HandleFunc("GET /catalog/guilds/{guild_id}/users", handleGetUsersForGuild(s))
	mux.HandleFunc("GET /catalog/users/{user_id}/guilds", handleGetGuildsForUser(s, nil))
	mux.HandleFunc("GET /catalog/organizations/{org_id}/guilds", handleGetGuildsForOrg(s, nil))

	mux.HandleFunc("POST /catalog/blueprints/{blueprint_id}/guilds/preflight", authority.handlePreflightGuildFromBlueprint())
	mux.HandleFunc("POST /catalog/blueprints/{id}/guilds", handleLaunchGuildFromBlueprint(authority))
	authority.registerAppRoutes(mux)
	authority.registerAppStoreRoutes(mux)
	return authority
}

func handleListBlueprints(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		bps, err := s.ListBlueprints()
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}

		resp := make([]BlueprintInfoResponse, 0, len(bps))
		bps = withoutSupersededBlueprints(s, bps)
		for i := range bps {
			resp = append(resp, convertBlueprintToInfo(&bps[i]))
		}

		ReplyJSON(w, http.StatusOK, resp)
	}
}

func handleCreateBlueprint(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req BlueprintCreateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, "invalid json: "+err.Error())
			return
		}
		if req.Spec == nil {
			ReplyError(w, http.StatusUnprocessableEntity, "spec is required")
			return
		}

		if err := validateBlueprintSpecForCreate(req.Spec, s, nil); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}

		tags, err := s.CreateOrGetTags(req.Tags)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to process tags: "+err.Error())
			return
		}

		var commands []store.BlueprintCommand
		for _, cmdStr := range req.Commands {
			commands = append(commands, store.BlueprintCommand{Command: cmdStr})
		}

		var prompts []store.BlueprintStarterPrompt
		for _, promptStr := range req.StarterPrompts {
			prompts = append(prompts, store.BlueprintStarterPrompt{Prompt: promptStr})
		}

		name := req.Name
		if name == "" {
			name, _ = req.Spec["name"].(string)
		}
		description := req.Description
		if description == "" {
			description, _ = req.Spec["description"].(string)
		}
		exposure := req.Exposure
		if exposure == "" {
			exposure = store.ExposurePrivate
		}

		bp := &store.Blueprint{
			Name:           name,
			Description:    description,
			Exposure:       exposure,
			AuthorID:       req.AuthorID,
			OrganizationID: req.OrganizationID,
			CategoryID:     req.CategoryID,
			Version:        req.Version,
			Icon:           req.Icon,
			IntroMsg:       req.IntroMsg,
			Spec:           req.Spec,
			Tags:           tags,
			Commands:       commands,
			StarterPrompts: prompts,
		}

		created, err := s.CreateBlueprint(bp)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to create blueprint: "+err.Error())
			return
		}

		ReplyJSON(w, http.StatusCreated, map[string]string{"id": created.ID})
	}
}

// validateBlueprintSpecForCreate checks a blueprint before it is stored.
// appRef is the installed app version it comes from, whose own agent
// classes it may use; nil for a blueprint made in the host.
func validateBlueprintSpecForCreate(spec map[string]interface{}, s store.Store, appRef *protocol.AppRef) error {
	_, hasCfgSchema := spec["configuration_schema"]
	_, hasCfg := spec["configuration"]
	if hasCfgSchema && !hasCfg {
		return errors.New("configuration is required")
	}
	if hasCfg && !hasCfgSchema {
		return errors.New("configuration_schema is required")
	}
	if hasCfgSchema {
		schema, ok := spec["configuration_schema"].(map[string]interface{})
		if !ok {
			return errors.New("configuration_schema must be an object")
		}
		cfg, ok := spec["configuration"].(map[string]interface{})
		if !ok {
			return errors.New("configuration must be an object")
		}
		if err := validateAgainstSchema(withoutRequiredFields(schema), cfg); err != nil {
			return fmt.Errorf("configuration and/or schema invalid. %w", err)
		}
	}

	if depMap, ok := spec["dependency_map"].(map[string]interface{}); ok {
		for _, rawDep := range depMap {
			if dep, ok := rawDep.(map[string]interface{}); ok {
				if props, exists := dep["properties"]; exists {
					if _, ok := props.(map[string]interface{}); !ok {
						return errors.New("invalid dependency_map.properties in spec")
					}
				}
			}
		}
	}

	rawAgents, ok := spec["agents"]
	if !ok {
		return nil
	}
	agents, ok := rawAgents.([]interface{})
	if !ok {
		return errors.New("spec.agents must be an array")
	}
	for _, raw := range agents {
		agent, ok := raw.(map[string]interface{})
		if !ok {
			return errors.New("spec.agents entries must be objects")
		}
		className, _ := agent["class_name"].(string)
		if className == "" {
			return errors.New("agent class_name is required")
		}
		if _, err := catalogAgentFor(s, appRef, className); err != nil {
			return fmt.Errorf("agent not found for class_name: %s", className)
		}
		if depMap, ok := agent["dependency_map"].(map[string]interface{}); ok {
			for _, rawDep := range depMap {
				if dep, ok := rawDep.(map[string]interface{}); ok {
					if props, exists := dep["properties"]; exists {
						if _, ok := props.(map[string]interface{}); !ok {
							return errors.New("invalid agent dependency_map.properties in spec")
						}
					}
				}
			}
		}
	}

	if err := validateBlueprintDependencyAnnotationsFor(
		s,
		&store.Blueprint{Spec: store.JSONB(spec)},
		appRef,
	); err != nil {
		return fmt.Errorf("invalid blueprint dependency input: %w", err)
	}

	// Validate spec via GuildBuilder (matches Python's GuildBuilder.from_spec())
	specCopy := make(map[string]interface{}, len(spec))
	for k, v := range spec {
		specCopy[k] = v
	}
	delete(specCopy, "id")
	specBytes, err := json.Marshal(specCopy)
	if err != nil {
		return fmt.Errorf("invalid guild spec: %w", err)
	}
	var guildSpec protocol.GuildSpec
	if err := json.Unmarshal(specBytes, &guildSpec); err != nil {
		return fmt.Errorf("invalid guild spec: %w", err)
	}
	if _, err := guild.GuildBuilderFromSpec(&guildSpec).BuildSpec(); err != nil {
		return fmt.Errorf("invalid guild spec: %w", err)
	}

	return nil
}

// withoutRequiredFields is a launch schema whose top-level fields are all
// optional. A blueprint's configuration holds the launch form's defaults, and
// a field the person must fill in at launch (a cloud project, say) has none:
// the launch checks the filled-in form against the whole schema.
func withoutRequiredFields(schema map[string]interface{}) map[string]interface{} {
	return launchschema.WithoutRequired(schema)
}

func validateAgainstSchema(schema map[string]interface{}, data map[string]interface{}) error {
	return launchschema.Validate(schema, data)
}

// orgOf names the organization a request acts for, whose dependency
// bindings decide each dependency field's default profile; "" leaves them out.
func handleGetBlueprint(srv *Server, orgOf func(*http.Request) string) http.HandlerFunc {
	s := srv.store
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if id == "" {
			ReplyError(w, http.StatusBadRequest, "blueprint id is required")
			return
		}

		bp, err := s.GetBlueprint(id)
		if err != nil {
			if err == store.ErrNotFound {
				ReplyError(w, http.StatusNotFound, "blueprint not found")
			} else {
				ReplyError(w, http.StatusInternalServerError, err.Error())
			}
			return
		}

		ReplyJSON(w, http.StatusOK, blueprintDetails(srv, bp, orgOf(r), srv.callerID(r, "")))
	}
}

// requestBindingOrg is the organization a request acts for: the front end's
// effective organization, else the one it names.
func requestBindingOrg(r *http.Request) string {
	if effective := strings.TrimSpace(r.Header.Get(effectiveOrgHeader)); effective != "" {
		return effective
	}
	return requestOrgID(r)
}

func handleGetBlueprintDependencies(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		blueprintID := r.PathValue("blueprint_id")
		bp, err := s.GetBlueprint(blueprintID)
		if err != nil {
			if err == store.ErrNotFound {
				ReplyError(w, http.StatusNotFound, "blueprint not found")
				return
			}
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}

		summaries, err := resolveBlueprintDependencies(s, bp, newProfileSource(s, requestOrgID(r)))
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to resolve blueprint dependencies: "+err.Error())
			return
		}

		ReplyJSON(w, http.StatusOK, summaries)
	}
}

func handleGetAccessibleBlueprints(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID := r.PathValue("user_id")
		orgIDParam := r.URL.Query().Get("org_id")
		var orgIDPtr *string
		if orgIDParam != "" {
			orgIDPtr = &orgIDParam
		}

		bps, err := s.GetAccessibleBlueprints(userID, orgIDPtr)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}

		results := make([]AccessibleBlueprintResponse, 0, len(bps))
		bps = withoutSupersededBlueprints(s, bps)
		for i := range bps {
			results = append(results, convertBlueprintToAccessible(&bps[i], orgIDPtr))
		}

		ReplyJSON(w, http.StatusOK, results)
	}
}

func handleGetOrganizationOwnedBlueprints(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID := r.PathValue("org_id")
		bps, err := s.GetBlueprintsByOrganization(orgID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		resp := make([]BlueprintInfoResponse, 0, len(bps))
		bps = withoutSupersededBlueprints(s, bps)
		for i := range bps {
			resp = append(resp, convertBlueprintToInfo(&bps[i]))
		}
		ReplyJSON(w, http.StatusOK, resp)
	}
}

func handleGetUserOwnedBlueprints(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID := r.PathValue("user_id")
		bps, err := s.GetBlueprintsByAuthor(userID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		resp := make([]BlueprintInfoResponse, 0, len(bps))
		bps = withoutSupersededBlueprints(s, bps)
		for i := range bps {
			resp = append(resp, convertBlueprintToInfo(&bps[i]))
		}
		ReplyJSON(w, http.StatusOK, resp)
	}
}

func handleGetSharedBlueprintsByOrganization(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID := r.PathValue("org_id")
		bps, err := s.GetBlueprintsSharedWithOrganization(orgID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		resp := make([]BlueprintInfoResponse, 0, len(bps))
		bps = withoutSupersededBlueprints(s, bps)
		for i := range bps {
			resp = append(resp, convertBlueprintToInfo(&bps[i]))
		}
		ReplyJSON(w, http.StatusOK, resp)
	}
}

func handleGetSharedOrganizationsByBlueprint(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		bpID := r.PathValue("id")
		orgIDs, err := s.GetOrganizationsWithSharedBlueprint(bpID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if len(orgIDs) == 0 {
			orgIDs = []string{}
		}
		ReplyJSON(w, http.StatusOK, orgIDs)
	}
}

func handleGetBlueprintForGuild(srv *Server, orgOf func(*http.Request) string) http.HandlerFunc {
	s := srv.store
	return func(w http.ResponseWriter, r *http.Request) {
		guildID := r.PathValue("guild_id")
		bp, err := s.GetBlueprintForGuild(guildID)
		if err != nil {
			if err == store.ErrNotFound {
				ReplyError(w, http.StatusNotFound, "blueprint not found")
				return
			}
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		ReplyJSON(w, http.StatusOK, blueprintDetails(srv, bp, orgOf(r), srv.callerID(r, "")))
	}
}

func handleCreateCategory(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req BlueprintCategoryCreateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, "invalid json")
			return
		}
		if req.Name == "" || req.Description == "" {
			ReplyError(w, http.StatusUnprocessableEntity, "name and description are required")
			return
		}

		cat := &store.BlueprintCategory{
			Name:        req.Name,
			Description: req.Description,
		}

		created, err := s.CreateCategory(cat)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}

		ReplyJSON(w, http.StatusCreated, map[string]string{"id": created.ID})
	}
}

func handleListCategories(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		categories, err := s.ListCategories()
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}

		responses := make([]BlueprintCategoryResponse, 0, len(categories))
		for _, c := range categories {
			responses = append(responses, BlueprintCategoryResponse{
				ID:          c.ID,
				Name:        c.Name,
				Description: c.Description,
				CreatedAt:   c.CreatedAt,
				UpdatedAt:   c.UpdatedAt,
			})
		}

		ReplyJSON(w, http.StatusOK, responses)
	}
}

func handleGetCategoryByID(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		categoryID := r.PathValue("category_id")
		cat, err := s.GetCategory(categoryID)
		if err != nil {
			if err == store.ErrNotFound {
				ReplyError(w, http.StatusNotFound, "category not found")
				return
			}
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		ReplyJSON(w, http.StatusOK, BlueprintCategoryResponse{
			ID:          cat.ID,
			Name:        cat.Name,
			Description: cat.Description,
			CreatedAt:   cat.CreatedAt,
			UpdatedAt:   cat.UpdatedAt,
		})
	}
}

func handleGetBlueprintsByCategoryName(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		categoryName := r.PathValue("category_name")
		bps, err := s.GetBlueprintsByCategoryName(categoryName)
		if err != nil {
			if err == store.ErrNotFound {
				ReplyError(w, http.StatusNotFound, "category not found")
				return
			}
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}

		resp := make([]BlueprintInfoResponse, 0, len(bps))
		bps = withoutSupersededBlueprints(s, bps)
		for i := range bps {
			resp = append(resp, convertBlueprintToInfo(&bps[i]))
		}

		ReplyJSON(w, http.StatusOK, resp)
	}
}

func handleShareBlueprint(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		bpID := r.PathValue("id")

		var req struct {
			OrganizationID string `json:"organization_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, "invalid json")
			return
		}
		if req.OrganizationID == "" {
			ReplyError(w, http.StatusUnprocessableEntity, "organization_id required")
			return
		}

		if err := s.ShareBlueprint(bpID, req.OrganizationID); err != nil {
			if err == store.ErrNotFound {
				ReplyError(w, http.StatusNotFound, "blueprint not found")
				return
			}
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}

		w.WriteHeader(http.StatusNoContent)
	}
}

func handleUnshareBlueprint(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		bpID := r.PathValue("id")
		orgID := r.PathValue("org_id")

		if err := s.UnshareBlueprint(bpID, orgID); err != nil {
			if err == store.ErrNotFound {
				ReplyError(w, http.StatusNotFound, "share not found")
				return
			}
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}

		w.WriteHeader(http.StatusNoContent)
	}
}

func handleCreateReview(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		bpID := r.PathValue("id")
		var req BlueprintReviewCreateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, "invalid json")
			return
		}
		if _, err := s.GetBlueprint(bpID); err != nil {
			ReplyError(w, http.StatusNotFound, "blueprint not found")
			return
		}

		rev := &store.BlueprintReview{
			BlueprintID: bpID,
			UserID:      req.UserID,
			Rating:      req.Rating,
			Review:      req.Review,
		}

		created, err := s.CreateBlueprintReview(rev)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}

		ReplyJSON(w, http.StatusCreated, BlueprintReviewResponse{
			ID:          created.ID,
			BlueprintID: created.BlueprintID,
			UserID:      created.UserID,
			Rating:      created.Rating,
			Review:      created.Review,
			CreatedAt:   created.CreatedAt,
			UpdatedAt:   created.UpdatedAt,
		})
	}
}

func handleGetReviews(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		bpID := r.PathValue("id")
		if _, err := s.GetBlueprint(bpID); err != nil {
			ReplyError(w, http.StatusNotFound, "blueprint not found")
			return
		}
		reviews, err := s.GetBlueprintReviews(bpID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}

		res := make([]BlueprintReviewResponse, 0, len(reviews))
		var totalRating int
		for _, rev := range reviews {
			res = append(res, BlueprintReviewResponse{
				ID:          rev.ID,
				BlueprintID: rev.BlueprintID,
				UserID:      rev.UserID,
				Rating:      rev.Rating,
				Review:      rev.Review,
				CreatedAt:   rev.CreatedAt,
				UpdatedAt:   rev.UpdatedAt,
			})
			totalRating += rev.Rating
		}

		var avgRating float64
		if len(reviews) > 0 {
			avgRating = float64(totalRating) / float64(len(reviews))
		}

		ReplyJSON(w, http.StatusOK, BlueprintReviewsResponse{
			Reviews:       res,
			AverageRating: avgRating,
			TotalReviews:  len(reviews),
		})
	}
}

func handleGetReviewByID(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		bpID := r.PathValue("id")
		reviewID := r.PathValue("review_id")
		review, err := s.GetBlueprintReview(reviewID)
		if err != nil {
			if err == store.ErrNotFound {
				ReplyError(w, http.StatusNotFound, "review not found")
				return
			}
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if review.BlueprintID != bpID {
			ReplyError(w, http.StatusNotFound, "review not found")
			return
		}
		ReplyJSON(w, http.StatusOK, BlueprintReviewResponse{
			ID:          review.ID,
			BlueprintID: review.BlueprintID,
			UserID:      review.UserID,
			Rating:      review.Rating,
			Review:      review.Review,
			CreatedAt:   review.CreatedAt,
			UpdatedAt:   review.UpdatedAt,
		})
	}
}

func handleAddBlueprintIcons(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		blueprintID := r.PathValue("id")
		var req BlueprintAgentsIconReqRes
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, "invalid json")
			return
		}
		if len(req.AgentIcons) == 0 {
			ReplyJSON(w, http.StatusUnprocessableEntity, map[string]string{"detail": "No agent icons provided"})
			return
		}
		bp, err := s.GetBlueprint(blueprintID)
		if err != nil {
			ReplyError(w, http.StatusNotFound, "blueprint not found")
			return
		}
		validNames := map[string]bool{}
		if agents, ok := bp.Spec["agents"].([]interface{}); ok {
			for _, raw := range agents {
				agentMap, ok := raw.(map[string]interface{})
				if !ok {
					continue
				}
				if name, _ := agentMap["name"].(string); name != "" {
					validNames[name] = true
				}
			}
		}
		var icons []store.BlueprintAgentIcon
		for _, icon := range req.AgentIcons {
			if !validNames[icon.AgentName] {
				ReplyJSON(w, http.StatusBadRequest, map[string]string{
					"detail": "Provided agent names are not a subset of the agent names in the blueprint",
				})
				return
			}
			icons = append(icons, store.BlueprintAgentIcon{
				BlueprintID: blueprintID,
				AgentName:   icon.AgentName,
				Icon:        icon.Icon,
			})
		}
		if err := s.UpsertBlueprintAgentIcons(blueprintID, icons); err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleUpsertAgentIcon(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		blueprintID := r.PathValue("id")
		agentName := r.PathValue("agent_name")
		var req struct {
			AgentIcon string `json:"agent_icon"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, "invalid json")
			return
		}
		if req.AgentIcon == "" {
			ReplyError(w, http.StatusUnprocessableEntity, "agent_icon required")
			return
		}
		bp, err := s.GetBlueprint(blueprintID)
		if err != nil {
			ReplyError(w, http.StatusNotFound, "blueprint not found")
			return
		}
		if !blueprintHasAgent(bp, agentName) {
			ReplyError(w, http.StatusBadRequest, "agent not in blueprint")
			return
		}
		icon := &store.BlueprintAgentIcon{
			BlueprintID: blueprintID,
			AgentName:   agentName,
			Icon:        req.AgentIcon,
		}
		if err := s.UpsertBlueprintAgentIcon(icon); err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleGetAgentIcon(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		blueprintID := r.PathValue("id")
		agentName := r.PathValue("agent_name")
		icon, err := s.GetBlueprintAgentIcon(blueprintID, agentName)
		if err != nil {
			if err == store.ErrNotFound {
				ReplyError(w, http.StatusNotFound, "agent icon not found")
				return
			}
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		ReplyJSON(w, http.StatusOK, AgentNameWithIcon{AgentName: icon.AgentName, Icon: icon.Icon})
	}
}

func handleGetBlueprintIcons(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		blueprintID := r.PathValue("id")
		if _, err := s.GetBlueprint(blueprintID); err != nil {
			ReplyError(w, http.StatusNotFound, "blueprint not found")
			return
		}
		icons, err := s.GetBlueprintAgentIcons(blueprintID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		agentIcons := make([]AgentNameWithIcon, 0, len(icons))
		for _, icon := range icons {
			agentIcons = append(agentIcons, AgentNameWithIcon{
				AgentName: icon.AgentName,
				Icon:      icon.Icon,
			})
		}
		ReplyJSON(w, http.StatusOK, BlueprintAgentsIconReqRes{AgentIcons: agentIcons})
	}
}

func handleListTags(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tags, err := s.GetTags()
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if len(tags) == 0 {
			tags = []string{}
		}
		ReplyJSON(w, http.StatusOK, tags)
	}
}

func handleGetBlueprintsByTag(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tag := r.PathValue("tag")
		bps, err := s.GetBlueprintsByTag(tag)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		resp := make([]BlueprintInfoResponse, 0, len(bps))
		bps = withoutSupersededBlueprints(s, bps)
		for i := range bps {
			resp = append(resp, convertBlueprintToInfo(&bps[i]))
		}
		ReplyJSON(w, http.StatusOK, resp)
	}
}

func handleRegisterCatalogAgent(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			QualifiedClassName string                 `json:"qualified_class_name"`
			AgentName          string                 `json:"agent_name"`
			AgentDoc           *string                `json:"agent_doc"`
			AgentPropsSchema   map[string]interface{} `json:"agent_props_schema"`
			MessageHandlers    map[string]interface{} `json:"message_handlers"`
			AgentDependencies  []AgentDependencyEntry `json:"agent_dependencies"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, "invalid json")
			return
		}
		if req.QualifiedClassName == "" {
			ReplyError(w, http.StatusUnprocessableEntity, "qualified_class_name required")
			return
		}
		if req.AgentName == "" {
			ReplyError(w, http.StatusUnprocessableEntity, "agent_name required")
			return
		}
		// The global catalog holds platform classes only: an app's classes
		// come with its package, catalogued per app version.
		if !registry.IsPlatformClass(req.QualifiedClassName) {
			ReplyError(w, http.StatusUnprocessableEntity, fmt.Sprintf("%s is not a platform class; an app's agents come with its package", req.QualifiedClassName))
			return
		}
		if req.AgentPropsSchema == nil {
			ReplyError(w, http.StatusUnprocessableEntity, "agent_props_schema required")
			return
		}
		if req.MessageHandlers == nil {
			ReplyError(w, http.StatusUnprocessableEntity, "message_handlers required")
			return
		}

		agentDeps := map[string]interface{}{}
		for _, dep := range req.AgentDependencies {
			if dep.DependencyKey == "" {
				ReplyError(w, http.StatusUnprocessableEntity, "agent_dependencies[].dependency_key required")
				return
			}
			agentDeps[dep.DependencyKey] = dep
		}

		entry := &store.CatalogAgentEntry{
			QualifiedClassName: req.QualifiedClassName,
			AgentName:          req.AgentName,
			AgentDoc:           req.AgentDoc,
			AgentPropsSchema:   req.AgentPropsSchema,
			MessageHandlers:    req.MessageHandlers,
			AgentDependencies:  agentDeps,
		}
		if err := s.RegisterAgent(entry); err != nil {
			ReplyError(w, http.StatusConflict, "agent already exists")
			return
		}
		w.WriteHeader(http.StatusCreated)
	}
}

var hiddenAgents = map[string]bool{
	"rustic_ai.forge.agents.system.guild_manager_agent.GuildManagerAgent": true,
	"rustic_ai.agents.utils.probe_agent.ProbeAgent":                       true,
	"rustic_ai.agents.utils.probe_agent.EssentialProbeAgent":              true,
}

func handleGetCatalogAgents(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		classNames := r.URL.Query()["class_names"]
		agents, err := s.GetAgents()
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}

		include := map[string]bool{}
		for _, c := range classNames {
			include[c] = true
		}
		resp := map[string]AgentEntryResponse{}
		for _, a := range agents {
			if len(include) > 0 && !include[a.QualifiedClassName] {
				continue
			}
			if hiddenAgents[a.QualifiedClassName] {
				continue
			}
			resp[a.QualifiedClassName] = catalogAgentToResponse(&a)
		}
		ReplyJSON(w, http.StatusOK, resp)
	}
}

func handleGetCatalogAgentByClassName(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		className := r.PathValue("class_name")
		var appRef *protocol.AppRef
		if appID := strings.TrimSpace(r.URL.Query().Get("app_id")); appID != "" {
			appRef = &protocol.AppRef{ID: appID, Version: strings.TrimSpace(r.URL.Query().Get("app_version"))}
		}
		agent, err := catalogAgentFor(s, appRef, className)
		if err != nil {
			ReplyError(w, http.StatusNotFound, "agent not found")
			return
		}
		ReplyJSON(w, http.StatusOK, catalogAgentToResponse(agent))
	}
}

func handleGetCatalogAgentDependenciesByClassName(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		className := r.PathValue("class_name")
		agent, err := s.GetAgentByClassName(className)
		if err != nil {
			ReplyError(w, http.StatusNotFound, "agent not found")
			return
		}

		resp := catalogAgentToResponse(agent)
		ReplyJSON(w, http.StatusOK, resp.AgentDependencies)
	}
}

// handleListConfiguredDependencies lists an organization's profiles; orgOf
// says which organization a request is for.
func handleListConfiguredDependencies(s store.Store, orgOf func(*http.Request) string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		providedType := strings.TrimSpace(r.PathValue("provided_type"))
		if providedType == "" {
			providedType = strings.TrimSpace(r.URL.Query().Get("provided_type"))
		}

		includeUnavailable := false
		if raw := strings.TrimSpace(r.URL.Query().Get("include_unavailable")); raw != "" {
			parsed, err := strconv.ParseBool(raw)
			if err != nil {
				ReplyError(w, http.StatusBadRequest, "include_unavailable must be a boolean")
				return
			}
			includeUnavailable = parsed
		}

		deps, err := safeConfiguredDependencyEntries(
			newProfileSource(s, orgOf(r)), providedType, strings.TrimSpace(r.URL.Query().Get("capability")), includeUnavailable,
		)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to load configured dependencies: "+err.Error())
			return
		}

		ReplyJSON(w, http.StatusOK, deps)
	}
}

func resolveBlueprintDependencies(s store.Store, bp *store.Blueprint, source profileSource) ([]BlueprintAgentDependencySummary, error) {
	specBytes, err := json.Marshal(bp.Spec)
	if err != nil {
		return nil, fmt.Errorf("marshal blueprint spec: %w", err)
	}

	var guildSpec protocol.GuildSpec
	if err := json.Unmarshal(specBytes, &guildSpec); err != nil {
		return nil, fmt.Errorf("parse blueprint spec: %w", err)
	}

	configuredDeps, err := loadConfiguredDependencyEntries(source, "")
	if err != nil {
		return nil, err
	}

	byProvidedType := map[string][]ConfiguredDependencyEntry{}
	for _, dep := range configuredDeps {
		if dep.ProvidedType == "" {
			continue
		}
		byProvidedType[dep.ProvidedType] = append(byProvidedType[dep.ProvidedType], dep)
	}

	out := make([]BlueprintAgentDependencySummary, 0, len(guildSpec.Agents))
	for _, agent := range guildSpec.Agents {
		summary := BlueprintAgentDependencySummary{
			AgentName:          agent.Name,
			QualifiedClassName: agent.ClassName,
			Dependencies:       []BlueprintAgentDependencyEntry{},
		}

		entry, err := catalogAgentFor(s, blueprintAppRef(s, bp), agent.ClassName)
		catalogDependencyKeys := map[string]bool{}
		if err == nil {
			resp := catalogAgentToResponse(entry)
			for _, dep := range resp.AgentDependencies {
				catalogDependencyKeys[dep.DependencyKey] = true
				providers := []ConfiguredDependencyEntry{}
				requiredType := dep.RequiredType
				if requiredType != nil {
					providers = append(providers, byProvidedType[*requiredType]...)
				}
				summary.Dependencies = append(summary.Dependencies, BlueprintAgentDependencyEntry{
					BindingKey:    blueprintDependencyBindingKey(agent.ID, dep),
					DependencyKey: dep.DependencyKey,
					DependencyVar: dep.DependencyVar,
					GuildLevel:    dep.GuildLevel,
					OrgLevel:      dep.OrgLevel,
					AgentLevel:    dep.AgentLevel,
					VariableName:  dep.VariableName,
					RequiredType:  requiredType,
					Providers:     providers,
				})
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}

		nestedDependencies, err := nestedPluginDependencyAnnotations(bp, agent.ID)
		if err != nil {
			return nil, err
		}
		for _, annotation := range nestedDependencies {
			dependencyKey := annotation.Target.DependencyKey
			if catalogDependencyKeys[dependencyKey] {
				continue
			}
			requiredType := annotation.RequiredType
			agentLevel := true
			variableName := dependencyKey
			summary.Dependencies = append(summary.Dependencies, BlueprintAgentDependencyEntry{
				BindingKey:    "agent:" + agent.ID + ":" + dependencyKey,
				DependencyKey: dependencyKey,
				AgentLevel:    &agentLevel,
				VariableName:  &variableName,
				RequiredType:  &requiredType,
				Providers:     append([]ConfiguredDependencyEntry{}, byProvidedType[requiredType]...),
			})
		}

		out = append(out, summary)
	}

	return out, nil
}

func blueprintDependencyBindingKey(agentID string, dep AgentDependencyEntry) string {
	if dep.OrgLevel != nil && *dep.OrgLevel {
		return "shared:" + dep.DependencyKey
	}
	if dep.GuildLevel != nil && *dep.GuildLevel {
		return "shared:" + dep.DependencyKey
	}
	return "agent:" + agentID + ":" + dep.DependencyKey
}

func loadConfiguredDependencyEntries(source profileSource, providedType string) ([]ConfiguredDependencyEntry, error) {
	return safeConfiguredDependencyEntries(source, providedType, "", false)
}

func catalogAgentToResponse(a *store.CatalogAgentEntry) AgentEntryResponse {
	// Convert AgentDependencies map to list of values (matching Python's list(map.values()))
	var deps []AgentDependencyEntry
	if a.AgentDependencies != nil {
		deps = make([]AgentDependencyEntry, 0, len(a.AgentDependencies))
		for _, v := range a.AgentDependencies {
			raw, err := json.Marshal(v)
			if err != nil {
				continue
			}
			var dep AgentDependencyEntry
			if err := json.Unmarshal(raw, &dep); err != nil {
				continue
			}
			deps = append(deps, dep)
		}
	}
	if deps == nil {
		deps = []AgentDependencyEntry{}
	}
	return AgentEntryResponse{
		QualifiedClassName: a.QualifiedClassName,
		AgentName:          a.AgentName,
		AgentDoc:           a.AgentDoc,
		AgentPropsSchema:   a.AgentPropsSchema,
		MessageHandlers:    a.MessageHandlers,
		AgentDependencies:  deps,
	}
}

func handleGetMessageSchemaByFormat(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		msgFormat := r.URL.Query().Get("message_format")
		if msgFormat == "" {
			ReplyJSON(w, http.StatusUnprocessableEntity, map[string]interface{}{
				"detail": []map[string]interface{}{
					{
						"msg":   "Field required",
						"type":  "missing",
						"loc":   []string{"query", "message_format"},
						"input": nil,
					},
				},
			})
			return
		}
		schema, err := s.GetAgentMessageSchema(msgFormat)
		if err != nil {
			ReplyError(w, http.StatusNotFound, "message format not found")
			return
		}
		ReplyJSON(w, http.StatusOK, schema)
	}
}

func handleAddUserToGuild(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		guildID := r.PathValue("guild_id")
		userID := r.PathValue("user_id")
		if err := s.AddUserToGuild(guildID, userID); err != nil {
			if err == store.ErrNotFound {
				ReplyError(w, http.StatusNotFound, err.Error())
				return
			}
			ReplyError(w, http.StatusConflict, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleRemoveUserFromGuild(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		guildID := r.PathValue("guild_id")
		userID := r.PathValue("user_id")
		// The creator is never removed (effect-consent.md, "Roles").
		if model, err := s.GetGuild(guildID); err == nil && model.CreatedBy == userID {
			ReplyError(w, http.StatusConflict, "the chat's creator can't be removed from it")
			return
		}
		if err := s.RemoveUserFromGuild(guildID, userID); err != nil {
			if err == store.ErrNotFound {
				ReplyError(w, http.StatusNotFound, err.Error())
				return
			}
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleGetUsersForGuild(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		guildID := r.PathValue("guild_id")
		userIDs, err := s.GetUsersForGuild(guildID)
		if err != nil {
			if err == store.ErrNotFound {
				ReplyError(w, http.StatusNotFound, err.Error())
				return
			}
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		ReplyJSON(w, http.StatusOK, userIDs)
	}
}

func handleGetGuildsForUser(s store.Store, statusStore supervisor.AgentStatusStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID := r.PathValue("user_id")
		orgIDParam := r.URL.Query().Get("org_id")
		var orgID *string
		if orgIDParam != "" {
			orgID = &orgIDParam
		}
		statuses, err := parseStatuses(r)
		if err != nil {
			ReplyError(w, http.StatusBadRequest, err.Error())
			return
		}
		guilds, err := s.GetGuildsForUser(userID, orgID, statuses)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		ReplyJSON(w, http.StatusOK, buildGuildListWithBlueprints(r.Context(), s, statusStore, guilds, userID))
	}
}

func handleGetGuildsForOrg(s store.Store, statusStore supervisor.AgentStatusStore) http.HandlerFunc {
	return listGuildsForOrg(s, statusStore, nil)
}

// guildFilter narrows a guild list to what a request's caller may see.
type guildFilter func(r *http.Request, guilds []store.GuildModel) ([]store.GuildModel, error)

// listGuildsForOrg lists the organization's guilds, narrowed by visible when
// it is set.
func listGuildsForOrg(s store.Store, statusStore supervisor.AgentStatusStore, visible guildFilter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID := r.PathValue("org_id")
		statuses, err := parseStatuses(r)
		if err != nil {
			ReplyError(w, http.StatusBadRequest, err.Error())
			return
		}
		guilds, err := s.GetGuildsForOrg(orgID, statuses)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if visible != nil {
			if guilds, err = visible(r, guilds); err != nil {
				ReplyError(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
		ReplyJSON(w, http.StatusOK, buildGuildListWithBlueprints(r.Context(), s, statusStore, guilds, ""))
	}
}

func handleLaunchGuildFromBlueprint(server *Server) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		blueprintID := r.PathValue("id")
		var req LaunchGuildFromBlueprintRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, "invalid json")
			return
		}
		// The caller launches, in the caller's organization (identity.go); the
		// body may name only them.
		userID, orgID, ok := server.requestIdentity(w, r, req.UserID, req.OrgID)
		if !ok {
			return
		}
		req.UserID, req.OrgID = userID, orgID
		if req.GuildName == "" || req.UserID == "" || req.OrgID == "" {
			ReplyError(w, http.StatusUnprocessableEntity, "guild_name, user_id and org_id are required")
			return
		}
		if strings.TrimSpace(req.PreflightID) == "" || strings.TrimSpace(req.Fingerprint) == "" || strings.TrimSpace(req.PreparationID) == "" {
			ReplyError(w, http.StatusUnprocessableEntity, "preflight_id, fingerprint and preparation_id are required")
			return
		}
		if req.GuildID != nil && reservedGuildID(*req.GuildID) {
			ReplyError(w, http.StatusBadRequest, reservedGuildIDDetail)
			return
		}
		if !server.checkShareWithOrg(w, r, req) {
			return
		}

		blueprint, err := server.store.GetBlueprint(blueprintID)
		if err != nil {
			if err == store.ErrNotFound {
				ReplyError(w, http.StatusNotFound, "Blueprint not found")
				return
			}
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}

		allowed, err := canLaunchBlueprint(server.store, blueprint, req.UserID, req.OrgID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !allowed {
			ReplyJSON(w, http.StatusForbidden, map[string]string{"detail": "Insufficient permissions to launch"})
			return
		}
		if replySupersededBlueprint(w, server.store, blueprint.ID) {
			return
		}

		launch, err := materializeBlueprintLaunch(server.store, blueprint, req)
		if err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		if err := guild.ValidateID(launch.Spec.ID); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		// The commit checks the requirements again under the bound
		// services' locks: a service can be stopped or deleted between the
		// preflight and the launch (guild-dependencies.md, "Hosted Forge").
		lockedCtx, unlock := server.lockServices(r.Context(), boundIDs(launch.Bindings))
		defer unlock()
		current, err := server.evaluateRequirements(launch.Spec, launch.DependencyProfiles, req.OrgID, effectContext{ownerID: req.UserID, service: req.AsService}.withBindings(launch.Bindings))
		if err != nil {
			replyRequirementsError(w, err)
			return
		}
		if !server.validateLaunchPreflight(req.PreflightID, req.Fingerprint, req.UserID, req.OrgID, blueprintID, current.Fingerprint, current.Ready) {
			server.rememberLaunchPreflight(&current, req.UserID, req.OrgID, blueprintID)
			ReplyJSON(w, http.StatusPreconditionFailed, current)
			return
		}
		preparation, preparationCode := server.validateLaunchPreparation(req.PreparationID, req, blueprintID, current.Fingerprint)
		if preparation == nil {
			replyPreparationPrecondition(w, preparationCode, "launch preparation is missing, stale, or no longer ready")
			return
		}

		bootstrap := func(ctx context.Context) (*store.GuildModel, error) {
			if server.controlPusher != nil {
				return guild.BootstrapWithDependencyProfiles(
					ctx, server.store, server.controlPusher, nil, launch.Spec,
					req.OrgID, req.UserID, launch.DependencyProfiles,
				)
			}
			model := store.FromGuildSpec(launch.Spec, req.OrgID, req.UserID)
			for index := range model.Agents {
				model.Agents[index].DependencyProfiles = append(
					store.JSONBStringList(nil),
					launch.DependencyProfiles[model.Agents[index].ID]...,
				)
			}
			if err := server.store.CreateGuild(model); err != nil {
				return nil, err
			}
			return model, nil
		}
		// Under the bound services' locks: they start first, as opening the
		// guild starts them, and the guild's bindings are recorded once it
		// exists (guild-dependencies.md, "Keeping the binding").
		model, err := server.commitFirstLaunch(lockedCtx, launch.Spec.ID, launch.Bindings, req.OrgID, req.UserID, bootstrap)
		if model == nil {
			switch {
			case errors.Is(err, errBoundServiceStopping):
				ReplyError(w, http.StatusConflict, err.Error())
			case dependencies.IsSpecError(err):
				ReplyError(w, http.StatusUnprocessableEntity, "failed to create guild: "+err.Error())
			default:
				ReplyError(w, http.StatusInternalServerError, "failed to create guild: "+err.Error())
			}
			return
		}
		if err != nil {
			slog.Warn("launch: record the guild's services", "guild_id", model.ID, "error", err)
		}
		if err := server.store.AddUserToGuild(model.ID, req.UserID); err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to add user to guild: "+err.Error())
			return
		}
		if err := server.store.AddGuildToBlueprint(blueprint.ID, model.ID); err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to associate blueprint with guild: "+err.Error())
			return
		}
		server.consumeLaunchPreparation(preparation)
		if req.AsService {
			server.markServiceStarted(model)
		}

		ReplyJSON(w, http.StatusCreated, map[string]string{"id": model.ID})
	}
}

func canLaunchBlueprint(s store.Store, bp *store.Blueprint, userID string, orgID string) (bool, error) {
	switch bp.Exposure {
	case store.ExposurePublic:
		return true, nil
	case store.ExposurePrivate:
		return bp.AuthorID == userID, nil
	case store.ExposureOrganization:
		return bp.OrganizationID != nil && *bp.OrganizationID == orgID, nil
	case store.ExposureShared:
		return s.IsBlueprintSharedWithOrg(bp.ID, orgID)
	default:
		return false, nil
	}
}

// blueprintHasAgent checks whether a blueprint's spec contains an agent with the given name.
func blueprintHasAgent(bp *store.Blueprint, agentName string) bool {
	agents, ok := bp.Spec["agents"].([]interface{})
	if !ok {
		return false
	}
	for _, raw := range agents {
		agentMap, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		if name, _ := agentMap["name"].(string); name == agentName {
			return true
		}
	}
	return false
}

var validGuildStatuses = map[string]bool{
	string(store.GuildStatusRequested):     true,
	string(store.GuildStatusStarting):      true,
	string(store.GuildStatusRunning):       true,
	string(store.GuildStatusStopped):       true,
	string(store.GuildStatusStopping):      true,
	string(store.GuildStatusUnknown):       true,
	string(store.GuildStatusWarning):       true,
	string(store.GuildStatusBacklogged):    true,
	string(store.GuildStatusError):         true,
	string(store.GuildStatusPendingLaunch): true,
}

func parseStatuses(r *http.Request) ([]string, error) {
	param := r.URL.Query().Get("statuses")
	if param == "" {
		return nil, nil
	}
	parts := strings.Split(param, ",")
	statuses := make([]string, 0, len(parts))
	for _, s := range parts {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if !validGuildStatuses[s] {
			return nil, fmt.Errorf("invalid status: %s", s)
		}
		statuses = append(statuses, s)
	}
	return statuses, nil
}

// buildGuildListWithBlueprints enriches a list of guild models with their
// blueprint, the failure that put a guild in error (last_error) and, when
// listing a user's guilds, the status of that user's own proxy agent
// (user_agent_status), so a client can tell a guild that cannot start, or a
// chat whose proxy cannot, from one still launching. With a status store it
// also says whether the guild's manager is up or starting (is_live): a guild
// whose status is running but whose workloads are gone, after a restart of
// Forge, starts again when it is opened (relaunch), not before.
func buildGuildListWithBlueprints(ctx context.Context, s store.Store, statusStore supervisor.AgentStatusStore, guilds []store.GuildModel, userID string) []map[string]interface{} {
	resp := make([]map[string]interface{}, 0, len(guilds))
	for _, g := range guilds {
		entry := map[string]interface{}{
			"id":                g.ID,
			"name":              g.Name,
			"icon":              nil,
			"status":            g.Status,
			"created_by":        g.CreatedBy,
			"last_error":        nullableJSONValue(g.LastError),
			"user_agent_status": nil,
			"is_live":           nil,
			"service":           isServiceGuild(g.Properties),
			"shared":            serviceSharedWithOrg(&g),
			"app_id":            nil,
		}
		if appID := guildAppID(g.Properties); appID != "" {
			entry["app_id"] = appID
		}
		// A service lists the asking person's own guilds that need it,
		// through others of theirs, running and stopped, in the order they
		// must stop, each saying whether it is bound to the service itself;
		// and a count of other people's guilds bound to it
		// (guild-dependencies.md, "Stopping and deleting").
		if isServiceGuild(g.Properties) {
			person := firstNonBlank(userID, g.CreatedBy)
			if dependents, err := listedRequiredBy(s, &g, person); err == nil {
				entry["required_by"] = dependents.Guilds
				if dependents.Others > 0 {
					entry["required_by_others"] = dependents.Others
				}
			} else {
				slog.Warn("guild list: list a service's dependents", "guild_id", g.ID, "error", err)
			}
		}
		if statusStore != nil {
			if state, err := guildManagerState(ctx, statusStore, &g); err == nil {
				entry["is_live"] = state != managerDown
			}
		}
		if bp, err := s.GetBlueprintForGuild(g.ID); err == nil {
			entry["blueprint_id"] = bp.ID
			entry["icon"] = bp.Icon
		} else {
			entry["blueprint_id"] = nil
		}
		if userID != "" {
			if proxy, err := s.GetAgent(g.ID, userProxyAgentID(userID)); err == nil {
				entry["user_agent_status"] = proxy.Status
			}
		}
		resp = append(resp, entry)
	}
	return resp
}

// userProxyAgentID is the id of a user's proxy agent in a guild
// (UserProxyAgent.get_user_agent_id in rustic-ai core).
func userProxyAgentID(userID string) string {
	return "upa-" + userID
}

// nullableJSONValue returns a stored JSON value as raw JSON, or nil when unset.
func nullableJSONValue(value store.NullableJSON) interface{} {
	if len(value) == 0 || string(value) == "null" {
		return nil
	}
	return json.RawMessage(value)
}

func convertBlueprintToInfo(bp *store.Blueprint) BlueprintInfoResponse {
	var catName *string
	if bp.Category != nil {
		catName = &bp.Category.Name
	}
	return BlueprintInfoResponse{
		ID:             bp.ID,
		Name:           bp.Name,
		Description:    bp.Description,
		Version:        bp.Version,
		Exposure:       bp.Exposure,
		AuthorID:       bp.AuthorID,
		CreatedAt:      bp.CreatedAt,
		UpdatedAt:      bp.UpdatedAt,
		Icon:           bp.Icon,
		OrganizationID: bp.OrganizationID,
		CategoryID:     bp.CategoryID,
		CategoryName:   catName,
	}
}

func convertBlueprintToAccessible(bp *store.Blueprint, orgID *string) AccessibleBlueprintResponse {
	var accessOrgID *string
	if orgID != nil && (bp.Exposure == store.ExposureOrganization || bp.Exposure == store.ExposureShared) {
		accessOrgID = orgID
	}
	return AccessibleBlueprintResponse{
		BlueprintInfoResponse: convertBlueprintToInfo(bp),
		AccessOrganizationID:  accessOrgID,
	}
}

func convertBlueprintToDetails(bp *store.Blueprint) BlueprintDetailsResponse {
	tags := make([]string, 0, len(bp.Tags))
	for _, t := range bp.Tags {
		tags = append(tags, t.Tag)
	}

	commands := make([]string, 0, len(bp.Commands))
	for _, c := range bp.Commands {
		commands = append(commands, c.Command)
	}

	prompts := make([]string, 0, len(bp.StarterPrompts))
	for _, p := range bp.StarterPrompts {
		prompts = append(prompts, p.Prompt)
	}

	return BlueprintDetailsResponse{
		BlueprintInfoResponse: convertBlueprintToInfo(bp),
		Spec:                  bp.Spec,
		Tags:                  tags,
		Commands:              commands,
		StarterPrompts:        prompts,
		IntroMsg:              bp.IntroMsg,
	}
}
