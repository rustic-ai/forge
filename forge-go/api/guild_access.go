package api

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/rustic-ai/forge/forge-go/guild/store"
)

// Who may open or act on a chat (effect-consent.md, "Who may open or act on a
// chat", and "Permissions: Forge says what the caller may do").
//
// Every guild-scoped route names the permission it needs (permissions.go).
// The caller's role comes from the guild: its creator (CreatedBy) or a
// participant (a UserGuild member). Anyone else gets 404, so a guild's
// existence isn't disclosed; a member whose role lacks the permission gets 403
// naming it. The organization admin role opens no one else's chat.
//
// In local identity mode every request is the local user's, and the local user
// is the creator of every guild, so the check passes. Routes the manager agent
// and Forge's own components call (/manager/..., /internal/...) are outside it.

// guildCaller returns the user a guild route is for, refusing with 403 a
// request outside local identity mode that the front end vouches for no one
// in. local reports local identity mode, where every check passes.
func (s *Server) guildCaller(w http.ResponseWriter, r *http.Request) (caller string, local bool, ok bool) {
	if s.localIdentityMode() {
		return s.callerID(r, ""), true, true
	}
	caller = strings.TrimSpace(r.Header.Get(effectiveUserHeader))
	if caller == "" {
		ReplyError(w, http.StatusForbidden, "outside local identity mode this request needs the X-Forge-Effective-User header from the front end")
		return "", false, false
	}
	return caller, false, true
}

// guildRole returns the caller's role in a guild: RoleCreator, RoleParticipant,
// or "" for anyone else. A guild that doesn't exist is store.ErrNotFound.
func (s *Server) guildRole(guildID, caller string) (Role, error) {
	model, err := s.store.GetGuild(guildID)
	if err != nil {
		return "", err
	}
	return s.roleIn(model, caller)
}

// roleIn is guildRole for a loaded guild.
func (s *Server) roleIn(model *store.GuildModel, caller string) (Role, error) {
	if caller == "" {
		return "", nil
	}
	if model.CreatedBy == caller {
		return RoleCreator, nil
	}
	members, err := s.store.GetUsersForGuild(model.ID)
	if err != nil {
		return "", err
	}
	if slices.Contains(members, caller) {
		return RoleParticipant, nil
	}
	return "", nil
}

// checkGuildPermission applies the table to guildID for the route's
// permission. It answers the request when it refuses: 404 to a caller who
// can't open the guild, 403 naming the permission to a member whose role
// lacks it. It checks the role alone: a route Forge refuses for everyone
// (deletion and updates on hosted Forge) answers 501 itself.
func (s *Server) checkGuildPermission(w http.ResponseWriter, r *http.Request, guildID string, permission Permission) bool {
	caller, local, ok := s.guildCaller(w, r)
	if !ok {
		return false
	}
	if local || s.store == nil {
		return true
	}
	role, err := s.guildRole(guildID, caller)
	if errors.Is(err, store.ErrNotFound) {
		ReplyError(w, http.StatusNotFound, "guild not found")
		return false
	}
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to read the guild's members")
		return false
	}
	if !roleHolds(role, PermissionGuildOpen) {
		ReplyError(w, http.StatusNotFound, "guild not found")
		return false
	}
	if !roleHolds(role, permission) {
		replyPermissionRefused(w, permission, "only the chat's creator can do this")
		return false
	}
	return true
}

// guildRoute wraps a guild-scoped handler with the permission it needs,
// reading the guild id from the path value param.
func (s *Server) guildRoute(permission Permission, param string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.checkGuildPermission(w, r, r.PathValue(param), permission) {
			return
		}
		next(w, r)
	}
}

// onlyTheCaller refuses a route whose path names a user other than the caller
// (the direct user socket, syscomms, a user's message history): a user's
// agent, inbox and history are only its own user's
// (launch-verdicts-and-agent-status.md, "Logs for one agent"). A request to a
// Forge without a configured identity, carrying no caller (tests), names no
// one to compare.
func (s *Server) onlyTheCaller(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if caller := s.callerID(r, ""); caller != "" && caller != r.PathValue("user_id") {
			http.Error(w, "the path's user is not the caller", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// boardRoute wraps a board route with the permission it needs for the board's
// guild. A board of a guild the caller can't open is not found.
func (s *Server) boardRoute(permission Permission, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.localIdentityMode() && s.store != nil {
			board, err := s.store.GetBoard(r.PathValue("board_id"))
			if errors.Is(err, store.ErrNotFound) {
				ReplyError(w, http.StatusNotFound, "Board not found")
				return
			}
			if err != nil {
				ReplyError(w, http.StatusInternalServerError, "failed to load board")
				return
			}
			if !s.checkGuildPermission(w, r, board.GuildID, permission) {
				return
			}
		}
		next(w, r)
	}
}

// Guild lists take the caller (effect-consent.md, "Permissions: Forge says
// what the caller may do"): on hosted Forge one user could otherwise list
// another's chats, which the 404 rule hides.

// handleGetCallerGuilds is GET /catalog/users/{user_id}/guilds: the path may
// name only the caller (in local identity mode, the local user), and the
// org_id query only the caller's organization.
func (s *Server) handleGetCallerGuilds() http.HandlerFunc {
	list := handleGetGuildsForUser(s.store, s.statusStore)
	return func(w http.ResponseWriter, r *http.Request) {
		caller, _, ok := s.requestIdentity(w, r, r.PathValue("user_id"), "")
		if !ok {
			return
		}
		if caller != "" {
			r.SetPathValue("user_id", caller)
		}
		list(w, r)
	}
}

// handleGetOpenableOrgGuilds is GET /catalog/organizations/{org_id}/guilds:
// the path may name only the caller's organization, and the list holds only
// the guilds the caller may open (guild.open).
func (s *Server) handleGetOpenableOrgGuilds() http.HandlerFunc {
	list := listGuildsForOrg(s.store, s.statusStore, s.openableGuilds)
	return func(w http.ResponseWriter, r *http.Request) {
		_, orgID, ok := s.requestIdentity(w, r, "", r.PathValue("org_id"))
		if !ok {
			return
		}
		if orgID != "" {
			r.SetPathValue("org_id", orgID)
		}
		list(w, r)
	}
}

// openableGuilds keeps the guilds a request's caller may open: those they
// created and those they are a member of. In local identity mode the local
// user opens every guild.
func (s *Server) openableGuilds(r *http.Request, guilds []store.GuildModel) ([]store.GuildModel, error) {
	if s.localIdentityMode() || s.store == nil {
		return guilds, nil
	}
	caller := s.callerID(r, "")
	if caller == "" {
		return []store.GuildModel{}, nil
	}
	memberOf, err := s.store.GetGuildsForUser(caller, nil, nil)
	if err != nil {
		return nil, err
	}
	member := make(map[string]bool, len(memberOf))
	for _, g := range memberOf {
		member[g.ID] = true
	}
	out := make([]store.GuildModel, 0, len(guilds))
	for _, g := range guilds {
		if g.CreatedBy == caller || member[g.ID] {
			out = append(out, g)
		}
	}
	return out, nil
}
