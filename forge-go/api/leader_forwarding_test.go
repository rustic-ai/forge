package api

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeLeadership struct {
	leader bool
	addr   string
	live   bool
}

func (f fakeLeadership) IsLeader() bool { return f.leader }
func (f fakeLeadership) LeaderAddress() (string, bool, error) {
	return f.addr, f.live, nil
}

// Endpoints that decide a placement go to the leader (agent-state-authority.md, "Endpoints that
// decide a placement go to the leader").
func TestLeaderForwarding(t *testing.T) {
	var leaderHits atomic.Int32
	leaderSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaderHits.Add(1)
		assert.NotEmpty(t, r.Header.Get(forwardedByFollowerHeader))
		w.WriteHeader(http.StatusAccepted)
	}))
	defer leaderSrv.Close()
	local := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })

	do := func(l fakeLeadership, method, path string, header http.Header) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, nil)
		for k, v := range header {
			req.Header[k] = v
		}
		WithLeaderForwarding(l, local).ServeHTTP(rec, req)
		return rec
	}

	t.Run("the leader serves them itself", func(t *testing.T) {
		assert.Equal(t, http.StatusTeapot, do(fakeLeadership{leader: true}, http.MethodPost, "/api/guilds/g1/retry", nil).Code)
	})
	t.Run("other endpoints are served by any replica", func(t *testing.T) {
		assert.Equal(t, http.StatusTeapot, do(fakeLeadership{}, http.MethodGet, "/api/guilds/g1", nil).Code)
	})
	t.Run("a follower forwards to the leader's address, under the contract's mount too", func(t *testing.T) {
		follower := fakeLeadership{addr: leaderSrv.URL, live: true}
		routes := [][2]string{
			{http.MethodPost, "/api/guilds/g1/relaunch"},
			{http.MethodPost, "/api/guilds/g1/retry"},
			{http.MethodPost, "/api/guilds/g1/upgrade"},
			{http.MethodPost, "/api/guilds/g1/upgrades/u1/apply"},
			{http.MethodDelete, "/api/guilds/g1/upgrades/u1"},
			{http.MethodPost, "/catalog/blueprints/b1/guilds/preflight"},
			{http.MethodPost, "/catalog/launch-preflights/f1/requirements/r1/secret"},
			{http.MethodPost, "/catalog/launch-preflights/f1/requirements/r1/oauth"},
			{http.MethodPost, "/catalog/blueprints/b1/guilds/preparations"},
			{http.MethodPost, "/catalog/apps/com.example.app/1.0.0/preparations"},
			{http.MethodGet, "/catalog/launch-preparations/p1"},
			{http.MethodDelete, "/catalog/launch-preparations/p1"},
			{http.MethodPost, "/catalog/blueprints/b1/guilds"},
			{http.MethodPost, "/oauth/organizations/o1/providers/github/authorize"},
			{http.MethodGet, "/oauth/callback"},
			{http.MethodPost, "/catalog/apps"},
			{http.MethodPost, "/api/guilds/g1/stop"},
			{http.MethodDelete, "/api/guilds/g1"},
			{http.MethodDelete, "/catalog/apps/com.example.app/1.0.0"},
			{http.MethodPost, "/catalog/app-stores/s1/apps/com.example.app/1.0.0/install"},
		}
		before := leaderHits.Load()
		for _, route := range routes {
			assert.Equal(t, http.StatusAccepted, do(follower, route[0], route[1], nil).Code, route)
			assert.Equal(t, http.StatusAccepted, do(follower, route[0], "/rustic"+route[1], nil).Code, route)
		}
		assert.Equal(t, before+int32(2*len(routes)), leaderHits.Load())
	})
	t.Run("a follower serves the rest itself", func(t *testing.T) {
		follower := fakeLeadership{addr: leaderSrv.URL, live: true}
		for _, route := range [][2]string{
			{http.MethodGet, "/catalog/blueprints/b1/guilds"},
			{http.MethodGet, "/rustic/api/guilds/g1"},
			{http.MethodGet, "/oauth/organizations/o1/providers"},
			{http.MethodGet, "/rusticcatalog/launch-preparations/p1"},
		} {
			assert.Equal(t, http.StatusTeapot, do(follower, route[0], route[1], nil).Code, route)
		}
	})
	t.Run("503 while there is no leader", func(t *testing.T) {
		rec := do(fakeLeadership{addr: leaderSrv.URL, live: false}, http.MethodPost, "/api/guilds/g1/retry", nil)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		assert.NotEmpty(t, rec.Header().Get("Retry-After"))
	})
	t.Run("503 when the leader doesn't answer", func(t *testing.T) {
		rec := do(fakeLeadership{addr: "http://127.0.0.1:1", live: true}, http.MethodPost, "/api/guilds/g1/retry", nil)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		assert.NotEmpty(t, rec.Header().Get("Retry-After"))
	})
	t.Run("a forwarded request is never forwarded again", func(t *testing.T) {
		before := leaderHits.Load()
		rec := do(fakeLeadership{addr: leaderSrv.URL, live: true}, http.MethodPost, "/api/guilds/g1/retry",
			http.Header{forwardedByFollowerHeader: []string{"r2"}})
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
		assert.Equal(t, before, leaderHits.Load())
	})
}
