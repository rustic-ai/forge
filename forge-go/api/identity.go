package api

import (
	"net/http"
	"os"
	"strings"
)

// Who is asking (effect-consent.md, "How Forge knows who is asking").
//
// There is one identity rule, used by every route:
//   - the user is callerID(r), the organization requestOrg(r);
//   - a body or query that names another user or organization is refused with
//     403. A body may still name them, for older clients, but only the same ones.
//
// Under local identity mode (FORGE_IDENTITY_MODE=local, as Studio runs Forge)
// every request is the local user's, in the local organization, whatever
// headers it carries. Outside it the authenticating front end vouches for the
// user (X-Forge-Effective-User) and the organization (X-Forge-Effective-Org),
// and a request without them is refused.
//
// A Forge in local identity mode whose local identity isn't configured can't
// serve (ValidateConfiguration refuses to start it); only tests build one. For
// it the headers, else what the body names, are taken as given.

// Deployment is how Forge is deployed (agent-state-authority.md, "Deployments").
type Deployment string

const (
	// DeploymentDesktop is local identity mode with the built-in node: Studio.
	DeploymentDesktop Deployment = "desktop"
	// DeploymentHosted is anything else: several servers, standalone nodes, a
	// front end that vouches for users.
	DeploymentHosted Deployment = "hosted"
)

// Deployment reports whether this Forge is desktop or hosted. The API and
// intake both use it.
func (s *Server) Deployment() Deployment {
	return DeploymentFor(s.builtInNode)
}

// DeploymentFor is Deployment for a process that does or doesn't run a
// built-in node, for intake, which runs beside the API without a Server.
func DeploymentFor(builtInNode bool) Deployment {
	if envString("FORGE_IDENTITY_MODE", "local") == "local" && builtInNode {
		return DeploymentDesktop
	}
	return DeploymentHosted
}

// WithBuiltInNode records that this server runs a built-in node
// (--with-client), which with local identity mode makes it desktop.
func (s *Server) WithBuiltInNode(builtIn bool) *Server {
	s.builtInNode = builtIn
	return s
}

const (
	// effectiveRoleHeader carries the role the front end vouches for the user
	// holding in the organization it names. Only "org_admin" is read.
	effectiveRoleHeader = "X-Forge-Effective-Role"
	// roleOrgAdmin is the organization admin role: Studio's Owner and Manager.
	roleOrgAdmin = "org_admin"
	// trustRoleHeaderEnv makes Forge honour effectiveRoleHeader. An operator
	// sets it once the front end strips every client-supplied X-Forge-* header.
	trustRoleHeaderEnv = "FORGE_TRUST_ROLE_HEADER"
)

// configuredLocalIdentity returns the local user and organization when Forge
// runs in local identity mode with its local identity configured.
func (s *Server) configuredLocalIdentity() (userID, orgID string, ok bool) {
	if !s.localIdentityMode() || s.localUI == nil || s.configurationError != nil {
		return "", "", false
	}
	userID, orgID = strings.TrimSpace(s.localUI.user.ID), strings.TrimSpace(s.localUI.org.ID)
	return userID, orgID, userID != "" && orgID != ""
}

// callerID returns the user a request is for, without refusing: the local
// user in local identity mode, else the user the front end vouches for. Only a
// Forge without a configured identity (tests) falls back to fromBody. Use
// requestUser where a request must be refused.
func (s *Server) callerID(r *http.Request, fromBody string) string {
	if userID, _, ok := s.configuredLocalIdentity(); ok {
		return userID
	}
	if userID := strings.TrimSpace(r.Header.Get(effectiveUserHeader)); userID != "" {
		return userID
	}
	if !s.localIdentityMode() {
		return ""
	}
	return strings.TrimSpace(fromBody)
}

// requestUser applies the identity rule to the user: it returns the caller,
// refusing with 403 a request whose body or query names another user, and,
// outside local identity mode, one the front end vouches for no one in. It
// answers the request when it refuses.
func (s *Server) requestUser(w http.ResponseWriter, r *http.Request, named string) (string, bool) {
	named = strings.TrimSpace(named)
	caller := ""
	if userID, _, ok := s.configuredLocalIdentity(); ok {
		caller = userID
	} else if effective := strings.TrimSpace(r.Header.Get(effectiveUserHeader)); effective != "" {
		caller = effective
	} else if !s.localIdentityMode() {
		ReplyError(w, http.StatusForbidden, "outside local identity mode this request needs the X-Forge-Effective-User header from the front end")
		return "", false
	} else {
		return named, true
	}
	if named != "" && named != caller {
		ReplyError(w, http.StatusForbidden, "the request names another user")
		return "", false
	}
	return caller, true
}

// requestOrg applies the identity rule to the organization: the local
// organization in local identity mode, else the one the front end vouches for
// (X-Forge-Effective-Org). A request naming another organization, in its
// query (organization_id or org_id) or its body (fromBody), is refused with
// 403, and outside local identity mode so is one without the header. It
// answers the request when it refuses.
func (s *Server) requestOrg(w http.ResponseWriter, r *http.Request, fromBody string) (string, bool) {
	return s.orgFor(w, r, fromBody, true)
}

// orgFor is requestOrg; required refuses, with 422, a request to a Forge
// without a configured identity (tests) that names no organization.
func (s *Server) orgFor(w http.ResponseWriter, r *http.Request, fromBody string, required bool) (string, bool) {
	named := requestOrgID(r)
	body := strings.TrimSpace(fromBody)
	if named != "" && body != "" && named != body {
		ReplyError(w, http.StatusForbidden, "the request names another organization")
		return "", false
	}
	if named == "" {
		named = body
	}
	caller := ""
	if _, orgID, ok := s.configuredLocalIdentity(); ok {
		caller = orgID
	} else if effective := strings.TrimSpace(r.Header.Get(effectiveOrgHeader)); effective != "" {
		caller = effective
	} else if !s.localIdentityMode() {
		ReplyError(w, http.StatusForbidden, "outside local identity mode this request needs the X-Forge-Effective-Org header from the front end")
		return "", false
	} else {
		if named == "" && required {
			ReplyError(w, http.StatusUnprocessableEntity, "organization_id is required")
			return "", false
		}
		return named, true
	}
	if named != "" && named != caller {
		ReplyError(w, http.StatusForbidden, "the request names another organization")
		return "", false
	}
	return caller, true
}

// requestIdentity applies the identity rule to both the user and the
// organization a request names (namedUser, namedOrg, from its body or query).
func (s *Server) requestIdentity(w http.ResponseWriter, r *http.Request, namedUser, namedOrg string) (userID, orgID string, ok bool) {
	userID, ok = s.requestUser(w, r, namedUser)
	if !ok {
		return "", "", false
	}
	orgID, ok = s.orgFor(w, r, namedOrg, false)
	if !ok {
		return "", "", false
	}
	return userID, orgID, true
}

// isOrgAdmin reports whether the caller is an organization admin of the
// organization the request is for (effect-consent.md, "Roles"). In local
// identity mode the local user is. Otherwise only a request whose front end
// vouches for the user, the organization and X-Forge-Effective-Role: org_admin
// is, and only while FORGE_TRUST_ROLE_HEADER=1: nothing but the network
// attests the headers, and a front end that predates the role header would
// pass a browser's copy through. The role opens no one else's chat.
func (s *Server) isOrgAdmin(r *http.Request) bool {
	if s.localIdentityMode() {
		return true
	}
	if strings.TrimSpace(os.Getenv(trustRoleHeaderEnv)) != "1" {
		return false
	}
	if strings.TrimSpace(r.Header.Get(effectiveUserHeader)) == "" || strings.TrimSpace(r.Header.Get(effectiveOrgHeader)) == "" {
		return false
	}
	return strings.TrimSpace(r.Header.Get(effectiveRoleHeader)) == roleOrgAdmin
}
