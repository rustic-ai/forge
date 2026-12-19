package api

import (
	"net/http"
	"sort"

	"github.com/rustic-ai/forge/forge-go/version"
)

const (
	LaunchRequirementsV2Capability = "launch_requirements_v2"
	DependencyProfilesV1Capability = "dependency_profiles_v1"
	GuildDeletionV1Capability      = "guild_deletion_v1"
	LaunchPreparationV1Capability  = "launch_preparation_v1"
	// AppUpgradesV1Capability: chats are pinned to their app version and
	// can be updated (GET /api/guilds/{id}/app and the upgrade routes).
	AppUpgradesV1Capability = "app_upgrades_v1"
	// AppStoresV1Capability: organizations can add app stores and install
	// from them (the /catalog/app-stores routes).
	AppStoresV1Capability = "app_stores_v1"
	// EffectAgreementsV1Capability: launch requirements carry effect rows
	// whose Allow action records an agreement, and the
	// /api/effect-agreements routes exist (effect-consent.md, "Endpoints").
	EffectAgreementsV1Capability = "effect_agreements_v1"
	// PermissionsV1Capability: GET /api/guilds/{id} returns the guild
	// permissions the caller holds, GET /api/me/permissions the
	// organization's, and a 403 for a permission the caller lacks names it
	// (effect-consent.md, "Permissions: Forge says what the caller may do").
	PermissionsV1Capability = "permissions_v1"
	// AgentActivityV1Capability: the syscomms socket subscribes to
	// guild_activity_topic and passes the manager's AgentActivityUpdate on,
	// as agentActivity on the proxy-compat socket
	// (launch-verdicts-and-agent-status.md, "How the manager publishes it").
	AgentActivityV1Capability = "agent_activity_v1"
	// DependencyDefaultsV1Capability: org.dependencies.manage guards the
	// organization's defaults and profiles, a person keeps their own
	// defaults (/api/me/dependency-defaults), and bindings may be agent
	// defaults (dependency-defaults.md, agent-and-personal-defaults.md).
	DependencyDefaultsV1Capability = "dependency_defaults_v1"
	// ServiceRestartsV1Capability: the leader starts services again by itself after a restart
	// (org-services.md, "After a restart"), so a service whose manager is down is starting, not
	// waiting to be opened.
	ServiceRestartsV1Capability = "service_restarts_v1"
	// GuildDependenciesV1Capability: a launch's required services are app_dependency
	// requirements with a Start action, a service lists the guilds that need it (required_by),
	// and its stop and delete are refused while they would leave one without it
	// (guild-dependencies.md).
	GuildDependenciesV1Capability = "guild_dependencies_v1"
	// OAuthProvidersV1Capability: organization admins add OAuth providers by
	// their URL (the /oauth/organizations/{org_id}/providers routes and
	// .../providers/discover), ProviderStatus carries requiresClientSecret
	// and a launch's OAuth action requires_client_secret, and
	// org.integrations.manage guards providers and organization sign-ins
	// (oauth-providers.md).
	OAuthProvidersV1Capability = "oauth-providers-v1"
	// ServiceSharingV1Capability: a launch, preflight or preparation may ask for its service to be
	// shared with the organization (share_with_org, guarded by org.services.share), dependents see
	// the organization's shared services, install replies carry offer_service, and the guild list
	// says whether a service is shared (service-at-install.md).
	ServiceSharingV1Capability = "service_sharing_v1"
)

var rusticV1Capabilities = []string{
	LaunchRequirementsV2Capability,
	DependencyProfilesV1Capability,
	LaunchPreparationV1Capability,
	AppStoresV1Capability,
	EffectAgreementsV1Capability,
	PermissionsV1Capability,
	AgentActivityV1Capability,
	DependencyDefaultsV1Capability,
	ServiceRestartsV1Capability,
	GuildDependenciesV1Capability,
	OAuthProvidersV1Capability,
	ServiceSharingV1Capability,
}

type RusticCapabilitiesResponse struct {
	Version      string   `json:"version"`
	Capabilities []string `json:"capabilities"`
	// ForgeVersion and Nodes are the versions a report names (launch-verdicts-and-agent-status.md,
	// "Reports with logs"): a browser has no other way to read them.
	ForgeVersion string        `json:"forge_version,omitempty"`
	Nodes        []NodeVersion `json:"nodes,omitempty"`
}

// NodeVersion is a node's Forge and uv versions, from its record.
type NodeVersion struct {
	NodeID       string `json:"node_id"`
	ForgeVersion string `json:"forge_version"`
	UVVersion    string `json:"uv_version,omitempty"`
}

func (s *Server) handleGetRusticCapabilities() http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		capabilities := append([]string(nil), rusticV1Capabilities...)
		if guildDeletionAvailable() {
			capabilities = append(capabilities, GuildDeletionV1Capability)
		}
		if appUpgradesAvailable() {
			capabilities = append(capabilities, AppUpgradesV1Capability)
		}
		response := RusticCapabilitiesResponse{
			Version:      "1",
			Capabilities: capabilities,
			ForgeVersion: version.Version,
		}
		if s.liveRecords != nil {
			for _, rec := range s.liveRecords.LiveRecords() {
				response.Nodes = append(response.Nodes, NodeVersion{NodeID: rec.NodeID, ForgeVersion: rec.ForgeVersion, UVVersion: rec.UVVersion})
			}
			sort.Slice(response.Nodes, func(i, j int) bool { return response.Nodes[i].NodeID < response.Nodes[j].NodeID })
		}
		ReplyJSON(w, http.StatusOK, response)
	}
}
