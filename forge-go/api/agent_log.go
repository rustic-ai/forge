package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/logstore"
	"github.com/rustic-ai/forge/forge-go/nodestate"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/scheduler"
)

// The agent log endpoint (launch-verdicts-and-agent-status.md, "Logs for one agent"): one agent's
// recent lines, read from the shared log store the nodes write, by any replica.

const (
	// agentLogDefaultLimit and agentLogMaxLimit bound the lines returned.
	agentLogDefaultLimit = 200
	agentLogMaxLimit     = 500
)

// Why an answer has no lines.
const (
	agentLogNoLaunch      = "no_launch"      // the agent has no launch in the store (a waiting row)
	agentLogNotRetained   = "not_retained"   // the launch is past the store's retention
	agentLogUnsupported   = "not_supported"  // the node running the launch writes no log store
	agentLogStoreMismatch = "store_mismatch" // the node running the launch writes another store
)

// LiveRecords reads the node records every replica keeps.
type LiveRecords interface {
	LiveRecords() []nodestate.NodeRecord
}

var _ LiveRecords = (*scheduler.Reconciler)(nil)

// WithAgentLog lets the server answer the agent log endpoint from the log store, and say from the
// node records why a running launch has no lines there.
func (s *Server) WithAgentLog(records LiveRecords, logs *logstore.Store) *Server {
	s.liveRecords = records
	s.logStore = logs
	return s
}

// AgentLogLine is one line of an agent's log.
type AgentLogLine struct {
	At     time.Time `json:"at"`
	Source string    `json:"source"`
	Text   string    `json:"text"`
	NodeID string    `json:"node_id,omitempty"`
}

// AgentLogResponse is the body of GET /api/guilds/{guild_id}/agents/{agent_id}/log.
type AgentLogResponse struct {
	LaunchID string         `json:"launch_id,omitempty"`
	Lines    []AgentLogLine `json:"lines"`
	// Dropped counts older lines not returned, of those read.
	Dropped int `json:"dropped,omitempty"`
	// Reason says why there are no lines, when there are none.
	Reason string `json:"reason,omitempty"`
}

// onlyTheCaller refuses a user socket whose path names a user other than the caller: a user agent
// is only its own user's (launch-verdicts-and-agent-status.md, "Logs for one agent"). A request
// with no authenticated caller at all (no identity mode, no front end) names no one to compare.
func (s *Server) onlyTheCaller(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if caller := s.callerID(r, ""); caller != "" && caller != r.PathValue("user_id") {
			http.Error(w, "the socket's user is not the caller", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// mayReadAgentLog is who may read an agent's lines: the guild's creator, and a user whose own
// agent is in the guild. A user agent's lines go only to its own user. Organization membership,
// and the organization admin role, open nothing here.
func mayReadAgentLog(model *store.GuildModel, callerID, agentID string) bool {
	if callerID == "" {
		return false
	}
	proxyPrefix := userProxyAgentID("")
	if strings.HasPrefix(agentID, proxyPrefix) && agentID != userProxyAgentID(callerID) {
		return false
	}
	if model.CreatedBy == callerID {
		return true
	}
	return guildHasAgent(model, userProxyAgentID(callerID))
}

func guildHasAgent(model *store.GuildModel, agentID string) bool {
	if agentID == model.ID+"#manager_agent" {
		return true
	}
	for _, a := range model.Agents {
		if a.ID == agentID {
			return true
		}
	}
	return false
}

func (s *Server) handleGetAgentLog(w http.ResponseWriter, r *http.Request) {
	guildID, agentID := r.PathValue("guild_id"), r.PathValue("agent_id")
	model, ok := s.loadGuildForAction(w, guildID)
	if !ok {
		return
	}
	if !mayReadAgentLog(model, s.callerID(r, ""), agentID) {
		ReplyError(w, http.StatusForbidden, "not allowed to read this agent's log")
		return
	}
	if !guildHasAgent(model, agentID) {
		ReplyError(w, http.StatusNotFound, "Agent not found in this guild")
		return
	}
	limit := agentLogDefaultLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			ReplyError(w, http.StatusUnprocessableEntity, "limit must be a positive number")
			return
		}
		limit = min(n, agentLogMaxLimit)
	}
	launchID := r.URL.Query().Get("launch_id")
	if launchID != "" && !logstore.ValidName(launchID) {
		ReplyError(w, http.StatusUnprocessableEntity, "invalid launch_id")
		return
	}
	if s.logStore == nil {
		ReplyError(w, http.StatusServiceUnavailable, "the log store is unavailable")
		return
	}
	resp, err := s.agentLog(r.Context(), model, agentID, launchID, limit)
	if err != nil {
		ReplyError(w, http.StatusServiceUnavailable, "the log store couldn't be read: "+err.Error())
		return
	}
	ReplyJSON(w, http.StatusOK, resp)
}

// agentLog reads a launch's newest lines from the log store, only under the path's guild and
// agent: a launch of another guild or agent is never reached. Without a launch id it answers for
// the agent's newest launch in the store.
func (s *Server) agentLog(ctx context.Context, model *store.GuildModel, agentID, launchID string, limit int) (AgentLogResponse, error) {
	orgID := model.OrganizationID
	if launchID == "" {
		latest, err := s.logStore.LatestLaunch(ctx, orgID, model.ID, agentID)
		if err != nil && !errors.Is(err, logstore.ErrInvalidName) {
			return AgentLogResponse{}, err
		}
		launchID = latest
	}
	resp := AgentLogResponse{LaunchID: launchID, Lines: []AgentLogLine{}}
	if launchID != "" {
		lines, dropped, _, found, err := s.logStore.ReadLaunch(ctx, orgID, model.ID, agentID, launchID, limit)
		if err != nil && !errors.Is(err, logstore.ErrInvalidName) {
			return AgentLogResponse{}, err
		}
		if found {
			resp.Dropped = dropped
			for _, l := range lines {
				resp.Lines = append(resp.Lines, AgentLogLine{At: l.At, Source: l.Source, Text: l.Text, NodeID: l.NodeID})
			}
			return resp, nil
		}
		if minted, ok := launchevents.LaunchIDTime(launchID); ok && time.Since(minted) > logstore.Retention {
			resp.Reason = agentLogNotRetained
			return resp, nil
		}
	}
	// No lines: say why when the node running the launch doesn't write this store.
	if reason := s.agentLogNodeReason(model.ID, agentID, launchID); reason != "" {
		resp.Reason = reason
	} else if launchID == "" {
		resp.Reason = agentLogNoLaunch
	}
	return resp, nil
}

// agentLogNodeReason looks for the node running the agent's launch in the node records: a node
// without the log_store capability writes no lines (not_supported), and one writing another store
// writes them where this server doesn't read (store_mismatch), which the server logs once per node.
func (s *Server) agentLogNodeReason(guildID, agentID, launchID string) string {
	if s.liveRecords == nil {
		return ""
	}
	for _, rec := range s.liveRecords.LiveRecords() {
		for _, e := range rec.Running {
			if e.GuildID != guildID || e.AgentID != agentID || (launchID != "" && e.LaunchID != launchID) {
				continue
			}
			if !slices.Contains(rec.Capabilities, protocol.LogStoreCapability) {
				return agentLogUnsupported
			}
			if rec.LogStore != s.logStore.Location() {
				if _, logged := s.logStoreMismatches.LoadOrStore(rec.NodeID+"\x00"+rec.LogStore, true); !logged {
					slog.Warn("A node writes another log store than this server reads; its agents' lines can't be served",
						"node_id", rec.NodeID, "node_log_store", rec.LogStore, "server_log_store", s.logStore.Location())
				}
				return agentLogStoreMismatch
			}
			return ""
		}
	}
	return ""
}

// sweepLogStore removes the launches and preparations past the log store's retention, unless the
// node records list the launch as still held. Only the leader sweeps.
func (s *Server) sweepLogStore(ctx context.Context, now time.Time) {
	if s.logStore == nil || !s.leads() {
		return
	}
	held := map[logstore.LaunchRef]bool{}
	if s.liveRecords != nil {
		for _, rec := range s.liveRecords.LiveRecords() {
			for _, e := range rec.Running {
				held[logstore.LaunchRef{GuildID: e.GuildID, AgentID: e.AgentID, LaunchID: e.LaunchID}] = true
			}
		}
	}
	removed, err := s.logStore.Sweep(ctx, now, logstore.Retention, func(ref logstore.LaunchRef) bool {
		ref.OrgID = ""
		return held[ref]
	})
	if err != nil {
		slog.Warn("Log store sweep failed", "error", err)
	}
	if removed > 0 {
		slog.Info("Removed log store objects past retention", "objects", removed)
	}
}

// StartLogStoreSweep sweeps the log store now and then every hour until ctx ends.
func (s *Server) StartLogStoreSweep(ctx context.Context) {
	if s.logStore == nil {
		return
	}
	go func() {
		s.sweepLogStore(ctx, time.Now())
		ticker := time.NewTicker(logstore.SweepEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.sweepLogStore(ctx, time.Now())
			}
		}
	}()
}
