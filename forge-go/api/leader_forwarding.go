package api

import (
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"

	"github.com/rustic-ai/forge/forge-go/telemetry"
)

// forwardedByFollowerHeader marks a request a follower forwarded, so it is never forwarded twice.
const forwardedByFollowerHeader = "X-Forge-Forwarded-By-Follower"

// Leadership is what a replica knows of the leader lease.
type Leadership interface {
	// IsLeader reports whether this replica decides now.
	IsLeader() bool
	// LeaderAddress reads the lease row: the leader's API address and whether its lease is live.
	LeaderAddress() (addr string, live bool, err error)
}

// leaderRoutes are the endpoints that decide a placement, hold a reservation, or use what only the
// leader holds in memory: launch preflights and their secret and OAuth actions, launch
// preparations (an app's install run included) and the launch that consumes one, OAuth flows, app upgrade plans and runs, Relaunch and Retry.
var leaderRoutes = []struct {
	method string
	path   *regexp.Regexp
}{
	{http.MethodPost, regexp.MustCompile(`^/api/guilds/[^/]+/relaunch$`)},
	{http.MethodPost, regexp.MustCompile(`^/api/guilds/[^/]+/retry$`)},
	// Stop and delete check a service's dependents under its lock, which
	// launches and relaunches of its dependents take on the leader too
	// (guild-dependencies.md, "Hosted Forge").
	{http.MethodPost, regexp.MustCompile(`^/api/guilds/[^/]+/stop$`)},
	{http.MethodDelete, regexp.MustCompile(`^/api/guilds/[^/]+$`)},
	// An update's plan is held in the memory of the node that made it, for the
	// start to use; making it also stores the system-default profiles it binds.
	{http.MethodPost, regexp.MustCompile(`^/api/guilds/[^/]+/upgrade/plan$`)},
	{http.MethodPost, regexp.MustCompile(`^/api/guilds/[^/]+/upgrade$`)},
	{http.MethodPost, regexp.MustCompile(`^/api/guilds/[^/]+/upgrades/[^/]+/apply$`)},
	{http.MethodDelete, regexp.MustCompile(`^/api/guilds/[^/]+/upgrades/[^/]+$`)},
	{http.MethodPost, regexp.MustCompile(`^/catalog/blueprints/[^/]+/guilds/preflight$`)},
	{http.MethodPost, regexp.MustCompile(`^/catalog/launch-preflights/[^/]+/requirements/[^/]+/(secret|oauth|service)$`)},
	{http.MethodPost, regexp.MustCompile(`^/catalog/blueprints/[^/]+/guilds/preparations$`)},
	// An app's install run is a launch preparation's run, held in the leader's memory.
	{http.MethodPost, regexp.MustCompile(`^/catalog/apps/[^/]+/[^/]+/preparations$`)},
	{http.MethodGet, regexp.MustCompile(`^/catalog/launch-preparations/[^/]+$`)},
	{http.MethodDelete, regexp.MustCompile(`^/catalog/launch-preparations/[^/]+$`)},
	{http.MethodPost, regexp.MustCompile(`^/catalog/blueprints/[^/]+/guilds$`)},
	// A pending OAuth flow lives where it was started, so the flow's start and its callback both
	// go to the leader.
	{http.MethodPost, regexp.MustCompile(`^/oauth/organizations/[^/]+/providers/[^/]+/authorize$`)},
	{http.MethodGet, regexp.MustCompile(`^/oauth/callback$`)},
	// Install and uninstall check the organization's app dependencies and
	// write in one step (guild-dependencies.md): on one node, so two replicas
	// can't both pass their checks.
	{http.MethodPost, regexp.MustCompile(`^/catalog/apps$`)},
	{http.MethodDelete, regexp.MustCompile(`^/catalog/apps/[^/]+/[^/]+$`)},
	{http.MethodPost, regexp.MustCompile(`^/catalog/app-stores/[^/]+/apps/[^/]+/[^/]+/install$`)},
}

// contractMountPrefix is where the contract's routes are also mounted for Rustic UI (buildRouter).
const contractMountPrefix = "/rustic"

// WithLeadership makes the server forward what only the leader decides, and run app upgrade
// recovery only while it leads.
func (s *Server) WithLeadership(l Leadership) *Server {
	s.leadership = l
	return s
}

// leads reports whether this replica decides now; a server with no lease (tests) always does.
func (s *Server) leads() bool { return s.leadership == nil || s.leadership.IsLeader() }

func isLeaderRoute(r *http.Request) bool {
	path := strings.TrimSuffix(r.URL.Path, "/")
	if strings.HasPrefix(path, contractMountPrefix+"/") {
		path = strings.TrimPrefix(path, contractMountPrefix)
	}
	for _, route := range leaderRoutes {
		if r.Method == route.method && route.path.MatchString(path) {
			return true
		}
	}
	return false
}

// WithLeaderForwarding sends the endpoints that decide a placement to the leader (agent-state-
// authority.md, "Endpoints that decide a placement go to the leader"). A follower forwards them to
// the address in the lease row; while the lease has expired, or the leader doesn't answer, it
// answers 503 with Retry-After rather than forwarding to a leader that is gone.
func WithLeaderForwarding(leadership Leadership, next http.Handler) http.Handler {
	if leadership == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLeaderRoute(r) || leadership.IsLeader() {
			next.ServeHTTP(w, r)
			return
		}
		noLeader := func() {
			w.Header().Set("Retry-After", "5")
			ReplyError(w, http.StatusServiceUnavailable, "no leader is deciding placements now; retry shortly")
		}
		if r.Header.Get(forwardedByFollowerHeader) != "" {
			noLeader()
			return
		}
		addr, live, err := leadership.LeaderAddress()
		if err != nil || !live || addr == "" {
			noLeader()
			return
		}
		target, err := url.Parse(addr)
		if err != nil {
			noLeader()
			return
		}
		proxy := httputil.NewSingleHostReverseProxy(target)
		proxy.ErrorHandler = func(http.ResponseWriter, *http.Request, error) { noLeader() }
		r.Header.Set(forwardedByFollowerHeader, "1")
		telemetry.AddLeaderForward()
		proxy.ServeHTTP(w, r)
	})
}
