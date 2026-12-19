package api

import (
	"net/http"
	"slices"

	"github.com/rustic-ai/forge/forge-go/guild/store"
)

// Permissions: Forge says what the caller may do (effect-consent.md,
// "Permissions: Forge says what the caller may do").
//
// This file is the only place a role meets an action. Routes name the
// permission they need (guildRoute, boardRoute, checkGuildPermission,
// orgPermission), and Forge tells Studio which permissions the caller holds:
// GET /api/guilds/{id} returns the guild's, GET /api/me/permissions the
// organization's. Studio shows a control when the caller holds its permission
// and decides nothing else.
//
// A permission means "Forge would accept it here now": the lists Studio reads
// leave out what this Forge refuses for everyone (guild.delete and
// guild.update outside local identity mode, where their routes answer 501).
// Routes still check the role alone, so a hosted creator reaches the route's
// 501 and a participant gets 403 naming the permission.
//
// Permissions are worked out per request from the shared database (the
// guild's CreatedBy and its UserGuild members) and the front end's headers,
// so every replica of a hosted Forge gives the same answer.

// Permission is something a caller may do, by the name Studio reads.
type Permission string

const (
	// PermissionGuildOpen opens a guild: its spec, history, files and agent
	// files, SBOM, app, upgrades, spans, logs, members and sockets.
	PermissionGuildOpen Permission = "guild.open"
	// PermissionGuildFilesWrite uploads and deletes guild files and agent
	// files, any member's included.
	PermissionGuildFilesWrite Permission = "guild.files.write"
	// PermissionGuildBoardsWrite creates a board and adds and removes its
	// messages.
	PermissionGuildBoardsWrite Permission = "guild.boards.write"
	// PermissionGuildRelaunch relaunches (and restarts) a guild.
	PermissionGuildRelaunch Permission = "guild.relaunch"
	// PermissionGuildRetry retries a guild's launch.
	PermissionGuildRetry Permission = "guild.retry"
	// PermissionGuildStop stops a guild.
	PermissionGuildStop Permission = "guild.stop"
	// PermissionGuildAgentsManage removes an agent from a guild.
	PermissionGuildAgentsManage Permission = "guild.agents.manage"
	// PermissionGuildUpdate updates a chat to a new app version: plan, start,
	// cancel and apply.
	PermissionGuildUpdate Permission = "guild.update"
	// PermissionGuildMembersManage adds and removes a guild's members.
	PermissionGuildMembersManage Permission = "guild.members.manage"
	// PermissionGuildDelete deletes a guild.
	PermissionGuildDelete Permission = "guild.delete"
	// PermissionOrgEffectsManage agrees to an effect for the organization, or
	// withdraws the organization's agreement.
	PermissionOrgEffectsManage Permission = "org.effects.manage"
	// PermissionOrgDependenciesManage sets the defaults the organization's
	// needs resolve to: its key and type defaults, for every app or one
	// (dependency-defaults.md, "Who writes defaults").
	PermissionOrgDependenciesManage Permission = "org.dependencies.manage"
	// PermissionOrgIntegrationsManage adds (including the URL check), edits
	// and removes the organization's OAuth providers, and connects and
	// disconnects an organization sign-in (oauth-providers.md §5, "Who may do
	// it"). A per-person sign-in needs no permission.
	PermissionOrgIntegrationsManage Permission = "org.integrations.manage"
	// PermissionOrgServicesShare shares a service with the whole organization
	// (share_with_org on a launch), and installs apps, so the person who
	// installs a service app can set up the organization's service
	// (service-at-install.md, "Who may share").
	PermissionOrgServicesShare Permission = "org.services.share"
)

// Role is who the caller is to a guild or the organization
// (effect-consent.md, "Roles: who may act or read").
type Role string

const (
	// RoleCreator is the guild's CreatedBy.
	RoleCreator Role = "creator"
	// RoleParticipant is a UserGuild member of the guild other than its
	// creator.
	RoleParticipant Role = "participant"
	// RoleOrgAdmin is an organization admin (isOrgAdmin).
	RoleOrgAdmin Role = "org_admin"
)

// rolePermissions is the table: what each role holds. A new role is a row
// here (and, for a guild role beyond creator and participant, a role column
// on UserGuild); Studio needs no change for one that reuses these names.
var rolePermissions = map[Role][]Permission{
	RoleCreator: {
		PermissionGuildOpen,
		PermissionGuildFilesWrite,
		PermissionGuildBoardsWrite,
		PermissionGuildRelaunch,
		PermissionGuildRetry,
		PermissionGuildStop,
		PermissionGuildAgentsManage,
		PermissionGuildUpdate,
		PermissionGuildMembersManage,
		PermissionGuildDelete,
	},
	RoleParticipant: {
		PermissionGuildOpen,
		PermissionGuildFilesWrite,
		PermissionGuildBoardsWrite,
	},
	RoleOrgAdmin: {
		PermissionOrgEffectsManage,
		PermissionOrgDependenciesManage,
		PermissionOrgIntegrationsManage,
		PermissionOrgServicesShare,
	},
}

// roleHolds reports whether role holds permission in the table.
func roleHolds(role Role, permission Permission) bool {
	return slices.Contains(rolePermissions[role], permission)
}

// guildDeletionAvailable reports whether this Forge deletes guilds: only in
// local identity mode, until hosted token validation exists. The capability
// guild_deletion_v1, the delete route and guild.delete all follow it.
func guildDeletionAvailable() bool {
	return envString("FORGE_IDENTITY_MODE", "local") == "local"
}

// appUpgradesAvailable reports whether this Forge updates chats to a new app
// version: only in local identity mode, as for deletion. The capability
// app_upgrades_v1, the upgrade routes and guild.update all follow it.
func appUpgradesAvailable() bool {
	return envString("FORGE_IDENTITY_MODE", "local") == "local"
}

// permissionAccepted reports whether this Forge accepts permission from
// anyone now.
func permissionAccepted(permission Permission) bool {
	switch permission {
	case PermissionGuildDelete:
		return guildDeletionAvailable()
	case PermissionGuildUpdate:
		return appUpgradesAvailable()
	default:
		return true
	}
}

// acceptedPermissions is what role holds that this Forge accepts now, in the
// table's order. It is never nil, so it serialises as [].
func acceptedPermissions(role Role) []Permission {
	out := []Permission{}
	for _, permission := range rolePermissions[role] {
		if permissionAccepted(permission) {
			out = append(out, permission)
		}
	}
	return out
}

// guildPermissionsFor returns the guild permissions a request's caller holds
// for a guild that this Forge accepts now, without refusing the request. In
// local identity mode the local user is every guild's creator. A caller who
// can't open the guild, or a request with no caller outside local identity
// mode, holds none.
func (s *Server) guildPermissionsFor(r *http.Request, model *store.GuildModel) ([]Permission, error) {
	if s.localIdentityMode() || s.store == nil {
		return acceptedPermissions(RoleCreator), nil
	}
	role, err := s.roleIn(model, s.callerID(r, ""))
	if err != nil {
		return nil, err
	}
	return acceptedPermissions(role), nil
}

// orgPermissions returns the organization permissions a request's caller
// holds that this Forge accepts now.
func (s *Server) orgPermissions(r *http.Request) []Permission {
	if s.isOrgAdmin(r) {
		return acceptedPermissions(RoleOrgAdmin)
	}
	return []Permission{}
}

// holdsOrgPermission reports whether a request's caller holds an
// organization permission.
func (s *Server) holdsOrgPermission(r *http.Request, permission Permission) bool {
	return slices.Contains(s.orgPermissions(r), permission)
}

// PermissionRefused is the body of a 403 for a permission the caller lacks.
type PermissionRefused struct {
	Detail     string     `json:"detail"`
	Permission Permission `json:"permission"`
}

// replyPermissionRefused answers 403 naming the permission the caller lacks,
// so Studio can fetch the caller's permissions again (a member removed, or a
// role changed, mid-session).
func replyPermissionRefused(w http.ResponseWriter, permission Permission, detail string) {
	ReplyJSON(w, http.StatusForbidden, PermissionRefused{Detail: detail, Permission: permission})
}

// orgPermission refuses, with 403 naming it, a request whose caller lacks an
// organization permission. It answers the request when it refuses.
func (s *Server) orgPermission(w http.ResponseWriter, r *http.Request, permission Permission, detail string) bool {
	if s.holdsOrgPermission(r, permission) {
		return true
	}
	replyPermissionRefused(w, permission, detail)
	return false
}

// PermissionsResponse is GET /api/me/permissions: the organization
// permissions the caller holds.
type PermissionsResponse struct {
	Permissions []Permission `json:"permissions"`
}

// handleGetMyPermissions is GET /api/me/permissions. It takes the identity
// rule: outside local identity mode a request the front end vouches for no
// user and organization in is refused.
func (s *Server) handleGetMyPermissions(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.requestIdentity(w, r, "", ""); !ok {
		return
	}
	ReplyJSON(w, http.StatusOK, PermissionsResponse{Permissions: s.orgPermissions(r)})
}
