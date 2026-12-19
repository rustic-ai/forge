package api

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/rustic-ai/forge/forge-go/api/contract"
	"github.com/rustic-ai/forge/forge-go/telemetry"
)

var _ contract.ServerInterface = (*Server)(nil)

func (s *Server) dispatch(c *gin.Context, handler http.HandlerFunc, pathValues map[string]string) {
	for k, v := range pathValues {
		c.Request.SetPathValue(k, v)
	}
	handler(c.Writer, c.Request)
}

func (s *Server) HealthCheckHealthGet(c *gin.Context) {
	ReplyJSON(c.Writer, http.StatusOK, map[string]string{"message": "All is well"})
}

func (s *Server) GetForgeCapabilities(c *gin.Context) {
	s.dispatch(c, s.handleGetRusticCapabilities(), nil)
}

func (s *Server) PreflightGuildFromBlueprint(c *gin.Context, blueprintID string) {
	s.dispatch(c, s.handlePreflightGuildFromBlueprint(), map[string]string{"blueprint_id": blueprintID})
}

func (s *Server) CreateLaunchPreparation(c *gin.Context, blueprintID string) {
	s.dispatch(c, s.handleCreateLaunchPreparation(), map[string]string{"blueprint_id": blueprintID})
}

func (s *Server) CreateAppPreparation(c *gin.Context, appID string, version string) {
	s.dispatch(c, s.handleCreateAppPreparation(), map[string]string{"app_id": appID, "version": version})
}

func (s *Server) GetLaunchPreparation(c *gin.Context, preparationID string) {
	s.dispatch(c, s.handleGetLaunchPreparation(), map[string]string{"preparation_id": preparationID})
}

func (s *Server) CancelLaunchPreparation(c *gin.Context, preparationID string) {
	s.dispatch(c, s.handleCancelLaunchPreparation(), map[string]string{"preparation_id": preparationID})
}

func (s *Server) ConfigureLaunchSecret(c *gin.Context, preflightID string, requirementID string) {
	s.dispatch(c, s.handleLaunchSecretAction(), map[string]string{"preflight_id": preflightID, "requirement_id": requirementID})
}

func (s *Server) StartLaunchService(c *gin.Context, preflightID string, requirementID string) {
	s.dispatch(c, s.handleLaunchServiceAction(), map[string]string{"preflight_id": preflightID, "requirement_id": requirementID})
}

func (s *Server) AuthorizeLaunchOAuth(c *gin.Context, preflightID string, requirementID string) {
	s.dispatch(c, sameSiteOnly(s.handleLaunchOAuthAction()), map[string]string{"preflight_id": preflightID, "requirement_id": requirementID})
}

func (s *Server) GetAgentLog(c *gin.Context, guildID string, agentID string, _ contract.GetAgentLogParams) {
	s.dispatch(c, s.handleGetAgentLog, map[string]string{"guild_id": guildID, "agent_id": agentID})
}

func (s *Server) Healthz(c *gin.Context) {
	ReplyJSON(c.Writer, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) Readyz(c *gin.Context) {
	ReplyJSON(c.Writer, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *Server) GetOpenapiJson(c *gin.Context) {
	s.HandleOpenAPI(c.Writer, c.Request)
}

func (s *Server) GetOpenapiSha256(c *gin.Context) {
	s.HandleOpenAPISha(c.Writer, c.Request)
}

func (s *Server) GetMetrics(c *gin.Context) {
	telemetry.PrometheusHandler().ServeHTTP(c.Writer, c.Request)
}

func (s *Server) RegisterNode(c *gin.Context) {
	s.dispatch(c, RegisterNodeHandler, nil)
}

func (s *Server) NodeHeartbeat(c *gin.Context, nodeID string) {
	s.dispatch(c, NodeHeartbeatHandler, map[string]string{"node_id": nodeID})
}

func (s *Server) ListNodes(c *gin.Context) {
	s.dispatch(c, ListNodesHandler, nil)
}

func (s *Server) GetBoards(c *gin.Context, _ contract.GetBoardsParams) {
	s.dispatch(c, s.HandleGetBoards, nil)
}

func (s *Server) CreateBoard(c *gin.Context, _ contract.CreateBoardParams) {
	s.dispatch(c, s.HandleCreateBoard, nil)
}

func (s *Server) GetBoardMessageIds(c *gin.Context, boardID string, _ contract.GetBoardMessageIdsParams) {
	s.dispatch(c, s.boardRoute(PermissionGuildOpen, s.HandleGetBoardMessageIDs), map[string]string{"board_id": boardID})
}

func (s *Server) AddMessageToBoard(c *gin.Context, boardID string, _ contract.AddMessageToBoardParams) {
	s.dispatch(c, s.boardRoute(PermissionGuildBoardsWrite, s.HandleAddMessageToBoard), map[string]string{"board_id": boardID})
}

func (s *Server) RemoveMessageFromBoard(c *gin.Context, boardID, messageID string, _ contract.RemoveMessageFromBoardParams) {
	s.dispatch(c, s.boardRoute(PermissionGuildBoardsWrite, s.HandleRemoveMessageFromBoard), map[string]string{"board_id": boardID, "message_id": messageID})
}

func (s *Server) CreateGuild(c *gin.Context) {
	s.dispatch(c, s.HandleCreateGuild, nil)
}

func (s *Server) GetGuildDetailsById(c *gin.Context, guildID string, _ contract.GetGuildDetailsByIdParams) {
	s.dispatch(c, s.guildRoute(PermissionGuildOpen, "id", s.HandleGetGuild), map[string]string{"id": guildID})
}

func (s *Server) DeleteGuild(c *gin.Context, guildID string, _ contract.DeleteGuildParams) {
	s.dispatch(c, s.guildRoute(PermissionGuildDelete, "id", s.HandleDeleteGuild), map[string]string{"id": guildID})
}

func (s *Server) ListFilesForAgent(c *gin.Context, guildID, agentID string, _ contract.ListFilesForAgentParams) {
	s.dispatch(c, s.guildRoute(PermissionGuildOpen, "id", s.HandleAgentFileList), map[string]string{"id": guildID, "agent_id": agentID})
}

func (s *Server) UploadFileForAgent(c *gin.Context, guildID, agentID string, _ contract.UploadFileForAgentParams) {
	s.dispatch(c, s.guildRoute(PermissionGuildFilesWrite, "id", s.HandleAgentFileUpload), map[string]string{"id": guildID, "agent_id": agentID})
}

func (s *Server) DeleteAgentFile(c *gin.Context, guildID, agentID, filename string, _ contract.DeleteAgentFileParams) {
	s.dispatch(c, s.guildRoute(PermissionGuildFilesWrite, "id", s.HandleAgentFileDelete), map[string]string{"id": guildID, "agent_id": agentID, "filename": filename})
}

func (s *Server) GetFileForAgent(c *gin.Context, guildID, agentID, filename string, _ contract.GetFileForAgentParams) {
	s.dispatch(c, s.guildRoute(PermissionGuildOpen, "id", s.HandleAgentFileDownload), map[string]string{"id": guildID, "agent_id": agentID, "filename": filename})
}

func (s *Server) ListFilesForGuild(c *gin.Context, guildID string, _ contract.ListFilesForGuildParams) {
	if !s.checkGuildPermission(c.Writer, c.Request, guildID, PermissionGuildOpen) {
		return
	}
	if isRusticPath(c) {
		s.dispatchRusticGuildFiles(c, guildID)
		return
	}
	s.dispatch(c, s.HandleFileList, map[string]string{"id": guildID})
}

func (s *Server) UploadFileForGuild(c *gin.Context, guildID string, _ contract.UploadFileForGuildParams) {
	if !s.checkGuildPermission(c.Writer, c.Request, guildID, PermissionGuildFilesWrite) {
		return
	}
	if isRusticPath(c) {
		s.dispatchRusticGuildFileUpload(c, guildID)
		return
	}
	s.dispatch(c, s.HandleFileUpload, map[string]string{"id": guildID})
}

func (s *Server) DeleteGuildFile(c *gin.Context, guildID, filename string, _ contract.DeleteGuildFileParams) {
	s.dispatch(c, s.guildRoute(PermissionGuildFilesWrite, "id", s.HandleFileDelete), map[string]string{"id": guildID, "filename": filename})
}

func (s *Server) GetFileForGuild(c *gin.Context, guildID, filename string, _ contract.GetFileForGuildParams) {
	s.dispatch(c, s.guildRoute(PermissionGuildOpen, "id", s.HandleFileDownload), map[string]string{"id": guildID, "filename": filename})
}

func (s *Server) RelaunchGuild(c *gin.Context, guildID string, _ contract.RelaunchGuildParams) {
	s.dispatch(c, s.guildRoute(PermissionGuildRelaunch, "id", s.HandleRelaunchGuild), map[string]string{"id": guildID})
}

func (s *Server) RetryGuildLaunch(c *gin.Context, guildID string) {
	s.dispatch(c, s.guildRoute(PermissionGuildRetry, "id", s.HandleRetryGuild), map[string]string{"id": guildID})
}

func (s *Server) RemoveGuildAgent(c *gin.Context, guildID, agentID string) {
	s.dispatch(c, s.guildRoute(PermissionGuildAgentsManage, "id", s.HandleRemoveGuildAgent), map[string]string{"id": guildID, "agent_id": agentID})
}

func (s *Server) StopGuild(c *gin.Context, guildID string) {
	s.dispatch(c, s.guildRoute(PermissionGuildStop, "id", s.HandleStopGuild), map[string]string{"id": guildID})
}

func (s *Server) GetHistoricalUserMessages(c *gin.Context, guildID, userID string, _ contract.GetHistoricalUserMessagesParams) {
	if !s.checkGuildPermission(c.Writer, c.Request, guildID, PermissionGuildOpen) {
		return
	}
	if caller := s.callerID(c.Request, ""); caller != "" && caller != userID {
		ReplyError(c.Writer, http.StatusForbidden, "the path's user is not the caller")
		return
	}
	if isRusticPath(c) {
		s.dispatchRusticHistoricalMessages(c, guildID, userID)
		return
	}
	s.dispatch(c, s.HandleGetHistoricalMessages, map[string]string{"id": guildID, "user_id": userID})
}

func (s *Server) GetAgentsByClass(c *gin.Context, _ contract.GetAgentsByClassParams) {
	s.dispatch(c, s.HandleListAgents, nil)
}

func (s *Server) GetMessageSchemaByClass(c *gin.Context, _ contract.GetMessageSchemaByClassParams) {
	s.dispatch(c, s.HandleGetMessageSchemaByClass, nil)
}

func (s *Server) GetAgents(c *gin.Context, _ contract.GetAgentsParams) {
	s.dispatch(c, handleGetCatalogAgents(s.store), nil)
}

func (s *Server) ListConfiguredDependencies(c *gin.Context, _ contract.ListConfiguredDependenciesParams) {
	s.dispatch(c, handleListConfiguredDependencies(s.store, s.dependencyOrgID), nil)
}

func (s *Server) RegisterAgent(c *gin.Context, _ contract.RegisterAgentParams) {
	s.dispatch(c, handleRegisterCatalogAgent(s.store), nil)
}

func (s *Server) GetMessageSchemaByFormat(c *gin.Context, _ contract.GetMessageSchemaByFormatParams) {
	s.dispatch(c, handleGetMessageSchemaByFormat(s.store), nil)
}

func (s *Server) GetAgentByClassName(c *gin.Context, className string, _ contract.GetAgentByClassNameParams) {
	s.dispatch(c, handleGetCatalogAgentByClassName(s.store), map[string]string{"class_name": className})
}

func (s *Server) ListBlueprints(c *gin.Context, _ contract.ListBlueprintsParams) {
	s.dispatch(c, handleListBlueprints(s.store), nil)
}

func (s *Server) CreateBlueprint(c *gin.Context, _ contract.CreateBlueprintParams) {
	s.dispatch(c, handleCreateBlueprint(s.store), nil)
}

func (s *Server) GetBlueprintById(c *gin.Context, blueprintID string, _ contract.GetBlueprintByIdParams) {
	s.dispatch(c, handleGetBlueprint(s, s.launchBindingOrg), map[string]string{"id": blueprintID})
}

func (s *Server) LaunchGuildFromBlueprint(c *gin.Context, blueprintID string, _ contract.LaunchGuildFromBlueprintParams) {
	s.dispatch(c, handleLaunchGuildFromBlueprint(s), map[string]string{"id": blueprintID})
}

func (s *Server) GetBlueprintAgentIcons(c *gin.Context, blueprintID string, _ contract.GetBlueprintAgentIconsParams) {
	s.dispatch(c, handleGetBlueprintIcons(s.store), map[string]string{"id": blueprintID})
}

func (s *Server) AddBlueprintAgentIcons(c *gin.Context, blueprintID string, _ contract.AddBlueprintAgentIconsParams) {
	s.dispatch(c, handleAddBlueprintIcons(s.store), map[string]string{"id": blueprintID})
}

func (s *Server) GetBlueprintAgentIconByName(c *gin.Context, blueprintID, agentName string, _ contract.GetBlueprintAgentIconByNameParams) {
	s.dispatch(c, handleGetAgentIcon(s.store), map[string]string{"id": blueprintID, "agent_name": agentName})
}

func (s *Server) AddBlueprintAgentIconByName(c *gin.Context, blueprintID, agentName string, _ contract.AddBlueprintAgentIconByNameParams) {
	s.dispatch(c, handleUpsertAgentIcon(s.store), map[string]string{"id": blueprintID, "agent_name": agentName})
}

func (s *Server) GetSharedOrganizationsByBlueprintId(c *gin.Context, blueprintID string, _ contract.GetSharedOrganizationsByBlueprintIdParams) {
	s.dispatch(c, handleGetSharedOrganizationsByBlueprint(s.store), map[string]string{"id": blueprintID})
}

func (s *Server) GetReviewsByBlueprintId(c *gin.Context, blueprintID string, _ contract.GetReviewsByBlueprintIdParams) {
	s.dispatch(c, handleGetReviews(s.store), map[string]string{"id": blueprintID})
}

func (s *Server) CreateBlueprintReview(c *gin.Context, blueprintID string, _ contract.CreateBlueprintReviewParams) {
	s.dispatch(c, handleCreateReview(s.store), map[string]string{"id": blueprintID})
}

func (s *Server) GetBlueprintReview(c *gin.Context, blueprintID, reviewID string, _ contract.GetBlueprintReviewParams) {
	s.dispatch(c, handleGetReviewByID(s.store), map[string]string{"id": blueprintID, "review_id": reviewID})
}

func (s *Server) ShareBlueprintWithOrganization(c *gin.Context, blueprintID string, _ contract.ShareBlueprintWithOrganizationParams) {
	s.dispatch(c, handleShareBlueprint(s.store), map[string]string{"id": blueprintID})
}

func (s *Server) UnshareBlueprintWithOrganization(c *gin.Context, blueprintID, organizationID string, _ contract.UnshareBlueprintWithOrganizationParams) {
	s.dispatch(c, handleUnshareBlueprint(s.store), map[string]string{"id": blueprintID, "org_id": organizationID})
}

func (s *Server) ListCategories(c *gin.Context, _ contract.ListCategoriesParams) {
	s.dispatch(c, handleListCategories(s.store), nil)
}

func (s *Server) CreateCategory(c *gin.Context, _ contract.CreateCategoryParams) {
	s.dispatch(c, handleCreateCategory(s.store), nil)
}

func (s *Server) GetCategoryById(c *gin.Context, categoryID string, _ contract.GetCategoryByIdParams) {
	s.dispatch(c, handleGetCategoryByID(s.store), map[string]string{"category_id": categoryID})
}

func (s *Server) GetBlueprintsByCategoryName(c *gin.Context, categoryName string, _ contract.GetBlueprintsByCategoryNameParams) {
	s.dispatch(c, handleGetBlueprintsByCategoryName(s.store), map[string]string{"category_name": categoryName})
}

func (s *Server) GetBlueprintForGuild(c *gin.Context, guildID string, _ contract.GetBlueprintForGuildParams) {
	s.dispatch(c, s.guildRoute(PermissionGuildOpen, "guild_id", handleGetBlueprintForGuild(s, s.launchBindingOrg)), map[string]string{"guild_id": guildID})
}

func (s *Server) GetUsersAddedToGuild(c *gin.Context, guildID string, _ contract.GetUsersAddedToGuildParams) {
	s.dispatch(c, s.guildRoute(PermissionGuildOpen, "guild_id", handleGetUsersForGuild(s.store)), map[string]string{"guild_id": guildID})
}

func (s *Server) RemoveUserFromGuild(c *gin.Context, guildID, userID string, _ contract.RemoveUserFromGuildParams) {
	s.dispatch(c, s.guildRoute(PermissionGuildMembersManage, "guild_id", handleRemoveUserFromGuild(s.store)), map[string]string{"guild_id": guildID, "user_id": userID})
}

func (s *Server) AddUserToGuild(c *gin.Context, guildID, userID string, _ contract.AddUserToGuildParams) {
	s.dispatch(c, s.guildRoute(PermissionGuildMembersManage, "guild_id", handleAddUserToGuild(s.store)), map[string]string{"guild_id": guildID, "user_id": userID})
}

func (s *Server) GetOrganizationBlueprints(c *gin.Context, organizationID string, _ contract.GetOrganizationBlueprintsParams) {
	s.dispatch(c, handleGetOrganizationOwnedBlueprints(s.store), map[string]string{"org_id": organizationID})
}

func (s *Server) GetSharedBlueprintsByOrganizationId(c *gin.Context, organizationID string, _ contract.GetSharedBlueprintsByOrganizationIdParams) {
	s.dispatch(c, handleGetSharedBlueprintsByOrganization(s.store), map[string]string{"org_id": organizationID})
}

func (s *Server) GetGuildsForOrganization(c *gin.Context, organizationID string, _ contract.GetGuildsForOrganizationParams) {
	s.dispatch(c, s.handleGetOpenableOrgGuilds(), map[string]string{"org_id": organizationID})
}

func (s *Server) ListTags(c *gin.Context, _ contract.ListTagsParams) {
	s.dispatch(c, handleListTags(s.store), nil)
}

func (s *Server) GetBlueprintsByTag(c *gin.Context, tag string, _ contract.GetBlueprintsByTagParams) {
	s.dispatch(c, handleGetBlueprintsByTag(s.store), map[string]string{"tag": tag})
}

func (s *Server) GetAccessibleBlueprintsByUserId(c *gin.Context, userID string, _ contract.GetAccessibleBlueprintsByUserIdParams) {
	s.dispatch(c, handleGetAccessibleBlueprints(s.store), map[string]string{"user_id": userID})
}

func (s *Server) GetUserBlueprints(c *gin.Context, userID string, _ contract.GetUserBlueprintsParams) {
	s.dispatch(c, handleGetUserOwnedBlueprints(s.store), map[string]string{"user_id": userID})
}

func (s *Server) GetGuildsForUser(c *gin.Context, userID string, _ contract.GetGuildsForUserParams) {
	s.dispatch(c, s.handleGetCallerGuilds(), map[string]string{"user_id": userID})
}

// Secrets and OAuth are optional features: their routes are always part of the
// generated contract, but the handlers return 404 unless the corresponding
// manager has been configured (e.g. desktop mode).

func (s *Server) secretsEnabled(c *gin.Context) bool {
	if s.secretManager == nil {
		ReplyError(c.Writer, http.StatusNotFound, "secrets API is not enabled")
		return false
	}
	return true
}

func (s *Server) ListOrganizationSecrets(c *gin.Context, orgID string) {
	if !s.secretsEnabled(c) {
		return
	}
	s.dispatch(c, s.handleListSecrets(), map[string]string{"org_id": orgID})
}

func (s *Server) CreateOrganizationSecret(c *gin.Context, orgID string) {
	if !s.secretsEnabled(c) {
		return
	}
	s.dispatch(c, s.handleCreateSecret(), map[string]string{"org_id": orgID})
}

func (s *Server) UpdateOrganizationSecret(c *gin.Context, orgID, name string) {
	if !s.secretsEnabled(c) {
		return
	}
	s.dispatch(c, s.handleUpdateSecret(), map[string]string{"org_id": orgID, "name": name})
}

func (s *Server) DeleteOrganizationSecret(c *gin.Context, orgID, name string) {
	if !s.secretsEnabled(c) {
		return
	}
	s.dispatch(c, s.handleDeleteSecret(), map[string]string{"org_id": orgID, "name": name})
}

func (s *Server) oauthEnabled(c *gin.Context) bool {
	if s.oauthManager == nil {
		ReplyError(c.Writer, http.StatusNotFound, "oauth API is not enabled")
		return false
	}
	return true
}

func (s *Server) ListOAuthProviders(c *gin.Context, orgID string) {
	if !s.oauthEnabled(c) {
		return
	}
	s.dispatch(c, s.handleOAuthListProviders(), map[string]string{"org_id": orgID})
}

func (s *Server) AuthorizeOAuthProvider(c *gin.Context, orgID, providerID string) {
	if !s.oauthEnabled(c) {
		return
	}
	s.dispatch(c, sameSiteOnly(s.handleOAuthAuthorize()), map[string]string{"org_id": orgID, "provider_id": providerID})
}

func (s *Server) OauthCallback(c *gin.Context, _ contract.OauthCallbackParams) {
	if !s.oauthEnabled(c) {
		return
	}
	s.dispatch(c, s.handleOAuthCallback(), nil)
}

func (s *Server) GetOAuthProviderStatus(c *gin.Context, orgID, providerID string) {
	if !s.oauthEnabled(c) {
		return
	}
	s.dispatch(c, s.handleOAuthStatus(), map[string]string{"org_id": orgID, "provider_id": providerID})
}

func (s *Server) DisconnectOAuthProvider(c *gin.Context, orgID, providerID string) {
	if !s.oauthEnabled(c) {
		return
	}
	s.dispatch(c, sameSiteOnly(s.handleOAuthDisconnect()), map[string]string{"org_id": orgID, "provider_id": providerID})
}

// The provider routes add, check, read, edit and remove the OAuth providers an
// organization added (oauth-providers.md §5).
func (s *Server) CreateOAuthProvider(c *gin.Context, orgID string) {
	if !s.oauthEnabled(c) {
		return
	}
	s.dispatch(c, sameSiteOnly(s.handleCreateOAuthProvider()), map[string]string{"org_id": orgID})
}

func (s *Server) DiscoverOAuthProvider(c *gin.Context, orgID string) {
	if !s.oauthEnabled(c) {
		return
	}
	s.dispatch(c, sameSiteOnly(s.handleDiscoverOAuthProvider()), map[string]string{"org_id": orgID})
}

func (s *Server) GetOAuthProviderDefinition(c *gin.Context, orgID, providerID string) {
	if !s.oauthEnabled(c) {
		return
	}
	s.dispatch(c, s.handleGetOAuthProvider(), map[string]string{"org_id": orgID, "provider_id": providerID})
}

func (s *Server) UpdateOAuthProvider(c *gin.Context, orgID, providerID string) {
	if !s.oauthEnabled(c) {
		return
	}
	s.dispatch(c, sameSiteOnly(s.handleUpdateOAuthProvider()), map[string]string{"org_id": orgID, "provider_id": providerID})
}

func (s *Server) RemoveOAuthProvider(c *gin.Context, orgID, providerID string) {
	if !s.oauthEnabled(c) {
		return
	}
	s.dispatch(c, sameSiteOnly(s.handleDeleteOAuthProvider()), map[string]string{"org_id": orgID, "provider_id": providerID})
}

func (s *Server) InspectApp(c *gin.Context) {
	s.dispatch(c, sameSiteOnly(s.handleInspectApp()), nil)
}

func (s *Server) InstallApp(c *gin.Context) {
	s.dispatch(c, sameSiteOnly(s.handleInstallApp()), nil)
}

// ListApps reads organization_id from the request itself.
func (s *Server) ListApps(c *gin.Context, _ contract.ListAppsParams) {
	s.dispatch(c, s.handleListApps(), nil)
}

// UninstallApp reads organization_id from the request itself.
func (s *Server) UninstallApp(c *gin.Context, appID string, version string, _ contract.UninstallAppParams) {
	s.dispatch(c, sameSiteOnly(s.handleUninstallApp()), map[string]string{"app_id": appID, "version": version})
}

// The app store routes read organization_id and user_id from the request
// itself.
func (s *Server) ListAppStores(c *gin.Context, _ contract.ListAppStoresParams) {
	s.dispatch(c, s.handleListAppStores(), nil)
}

func (s *Server) AddAppStore(c *gin.Context, _ contract.AddAppStoreParams) {
	s.dispatch(c, sameSiteOnly(s.handleAddAppStore()), nil)
}

func (s *Server) ListAppStoreApps(c *gin.Context, _ contract.ListAppStoreAppsParams) {
	s.dispatch(c, s.handleListStoreApps(), nil)
}

func (s *Server) ListAppStoreDependencies(c *gin.Context, _ contract.ListAppStoreDependenciesParams) {
	s.dispatch(c, s.handleListStoreDependencies(), nil)
}

func (s *Server) RemoveAppStore(c *gin.Context, storeID string, _ contract.RemoveAppStoreParams) {
	s.dispatch(c, sameSiteOnly(s.handleRemoveAppStore()), map[string]string{"store_id": storeID})
}

func (s *Server) RefreshAppStore(c *gin.Context, storeID string, _ contract.RefreshAppStoreParams) {
	s.dispatch(c, sameSiteOnly(s.handleRefreshAppStore()), map[string]string{"store_id": storeID})
}

func (s *Server) GetAppStoreAppIcon(c *gin.Context, storeID, appID string, _ contract.GetAppStoreAppIconParams) {
	s.dispatch(c, s.handleStoreAppIcon(), map[string]string{"store_id": storeID, "app_id": appID})
}

func (s *Server) InspectAppStoreApp(c *gin.Context, storeID, appID, appVersion string, _ contract.InspectAppStoreAppParams) {
	s.dispatch(c, sameSiteOnly(s.handleInspectStoreApp()), map[string]string{"store_id": storeID, "app_id": appID, "version": appVersion})
}

func (s *Server) InstallAppStoreApp(c *gin.Context, storeID, appID, appVersion string, _ contract.InstallAppStoreAppParams) {
	s.dispatch(c, sameSiteOnly(s.handleInstallStoreApp()), map[string]string{"store_id": storeID, "app_id": appID, "version": appVersion})
}

func (s *Server) ExportBlueprint(c *gin.Context, blueprintID string) {
	s.dispatch(c, s.handleExportBlueprint(), map[string]string{"id": blueprintID})
}

func (s *Server) GetGuildSBOM(c *gin.Context, guildID string) {
	s.dispatch(c, s.guildRoute(PermissionGuildOpen, "id", s.HandleGuildSBOM), map[string]string{"id": guildID})
}

func (s *Server) GetGuildApp(c *gin.Context, guildID string, _ contract.GetGuildAppParams) {
	s.dispatch(c, s.guildRoute(PermissionGuildOpen, "id", s.HandleGetGuildApp), map[string]string{"id": guildID})
}

func (s *Server) PlanGuildUpgrade(c *gin.Context, guildID string, _ contract.PlanGuildUpgradeParams) {
	s.dispatch(c, s.guildRoute(PermissionGuildUpdate, "id", sameSiteOnly(s.HandlePlanGuildUpgrade)), map[string]string{"id": guildID})
}

func (s *Server) StartGuildUpgrade(c *gin.Context, guildID string, _ contract.StartGuildUpgradeParams) {
	s.dispatch(c, s.guildRoute(PermissionGuildUpdate, "id", sameSiteOnly(s.HandleStartGuildUpgrade)), map[string]string{"id": guildID})
}

func (s *Server) ListGuildUpgrades(c *gin.Context, guildID string, _ contract.ListGuildUpgradesParams) {
	s.dispatch(c, s.guildRoute(PermissionGuildOpen, "id", s.HandleListGuildUpgrades), map[string]string{"id": guildID})
}

func (s *Server) GetGuildUpgrade(c *gin.Context, guildID, upgradeID string, _ contract.GetGuildUpgradeParams) {
	s.dispatch(c, s.guildRoute(PermissionGuildOpen, "id", s.HandleGetGuildUpgrade), map[string]string{"id": guildID, "upgrade_id": upgradeID})
}

func (s *Server) CancelGuildUpgrade(c *gin.Context, guildID, upgradeID string, _ contract.CancelGuildUpgradeParams) {
	s.dispatch(c, s.guildRoute(PermissionGuildUpdate, "id", sameSiteOnly(s.HandleCancelGuildUpgrade)), map[string]string{"id": guildID, "upgrade_id": upgradeID})
}

func (s *Server) ApplyGuildUpgrade(c *gin.Context, guildID, upgradeID string, _ contract.ApplyGuildUpgradeParams) {
	s.dispatch(c, s.guildRoute(PermissionGuildUpdate, "id", sameSiteOnly(s.HandleApplyGuildUpgrade)), map[string]string{"id": guildID, "upgrade_id": upgradeID})
}

func (s *Server) ListDependencyImplementations(c *gin.Context, _ contract.ListDependencyImplementationsParams) {
	s.dispatch(c, s.handleListDependencyImplementations(), nil)
}

func (s *Server) GetDependencyProfileSchema(c *gin.Context, implementationID, version string, _ contract.GetDependencyProfileSchemaParams) {
	s.dispatch(c, s.handleGetProfileSchema(), map[string]string{"implementation_id": implementationID, "version": version})
}

func (s *Server) AddDependencyImplementation(c *gin.Context, _ contract.AddDependencyImplementationParams) {
	s.dispatch(c, sameSiteOnly(s.handleAddDependencyImplementation()), nil)
}

func (s *Server) ListDependencyProfiles(c *gin.Context, _ contract.ListDependencyProfilesParams) {
	s.dispatch(c, s.handleListDependencyProfiles(), nil)
}

func (s *Server) SaveDependencyProfile(c *gin.Context, profileID string, _ contract.SaveDependencyProfileParams) {
	s.dispatch(c, sameSiteOnly(s.handleSaveDependencyProfile()), map[string]string{"profile_id": profileID})
}

func (s *Server) GetDependencyProfileUsage(c *gin.Context, profileID string, _ contract.GetDependencyProfileUsageParams) {
	s.dispatch(c, s.handleDependencyProfileUsage(), map[string]string{"profile_id": profileID})
}

func (s *Server) DeleteDependencyProfile(c *gin.Context, profileID string, _ contract.DeleteDependencyProfileParams) {
	s.dispatch(c, sameSiteOnly(s.handleDeleteDependencyProfile()), map[string]string{"profile_id": profileID})
}

func (s *Server) UpdateDependencyProfileImplementation(c *gin.Context, profileID string, _ contract.UpdateDependencyProfileImplementationParams) {
	s.dispatch(c, sameSiteOnly(s.handleUpdateProfileImplementation()), map[string]string{"profile_id": profileID})
}

func (s *Server) ListDependencyDefaults(c *gin.Context, _ contract.ListDependencyDefaultsParams) {
	s.dispatch(c, s.handleListDependencyDefaults(), nil)
}

func (s *Server) ListDependencyBindings(c *gin.Context, _ contract.ListDependencyBindingsParams) {
	s.dispatch(c, s.handleListDependencyBindings(), nil)
}

func (s *Server) SaveDependencyBinding(c *gin.Context, _ contract.SaveDependencyBindingParams) {
	s.dispatch(c, sameSiteOnly(s.handleSaveDependencyBinding()), nil)
}

func (s *Server) DeleteDependencyBinding(c *gin.Context, _ contract.DeleteDependencyBindingParams) {
	s.dispatch(c, sameSiteOnly(s.handleDeleteDependencyBinding()), nil)
}

func (s *Server) ListAgentOverrides(c *gin.Context, _ contract.ListAgentOverridesParams) {
	s.dispatch(c, s.handleListAgentOverrides(), nil)
}

func (s *Server) SaveAgentOverride(c *gin.Context, _ contract.SaveAgentOverrideParams) {
	s.dispatch(c, sameSiteOnly(s.handleSaveAgentOverride()), nil)
}

func (s *Server) DeleteAgentOverride(c *gin.Context, _ contract.DeleteAgentOverrideParams) {
	s.dispatch(c, sameSiteOnly(s.handleDeleteAgentOverride()), nil)
}

func (s *Server) ListEffectAgreements(c *gin.Context, _ contract.ListEffectAgreementsParams) {
	s.dispatch(c, s.handleListEffectAgreements(), nil)
}

func (s *Server) RecordEffectAgreement(c *gin.Context) {
	s.dispatch(c, sameSiteOnly(s.handleRecordEffectAgreement()), nil)
}

func (s *Server) WithdrawEffectAgreement(c *gin.Context, agreementID string) {
	s.dispatch(c, sameSiteOnly(s.handleWithdrawEffectAgreement()), map[string]string{"agreement_id": agreementID})
}

func (s *Server) GetMyPermissions(c *gin.Context) {
	s.dispatch(c, s.handleGetMyPermissions, nil)
}

func (s *Server) ListMyDependencyDefaults(c *gin.Context, _ contract.ListMyDependencyDefaultsParams) {
	s.dispatch(c, s.handleListPersonalDefaults, nil)
}

func (s *Server) SaveMyDependencyDefault(c *gin.Context, _ contract.SaveMyDependencyDefaultParams) {
	s.dispatch(c, sameSiteOnly(s.handleSavePersonalDefault), nil)
}

func (s *Server) DeleteMyDependencyDefault(c *gin.Context, _ contract.DeleteMyDependencyDefaultParams) {
	s.dispatch(c, sameSiteOnly(s.handleDeletePersonalDefault), nil)
}
