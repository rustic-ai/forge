package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/control"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/nodestate"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/scheduler"
)

// The agent log endpoint (launch-verdicts-and-agent-status.md, "Logs for one agent"): one agent's
// recent lines, served by the nodes that ran its launch, through any replica.

const (
	// agentLogWait is how long the replica waits for the nodes it asked.
	agentLogWait = 3 * time.Second
	// agentLogDefaultLimit and agentLogMaxLimit bound the lines returned.
	agentLogDefaultLimit = 200
	agentLogMaxLimit     = 500
)

// Why an answer has no lines.
const (
	agentLogNoLaunch    = "no_launch"     // the agent has no launch yet (a waiting row)
	agentLogNodeGone    = "node_gone"     // the launch's nodes no longer hold a lease
	agentLogNotRetained = "not_retained"  // no node still holds the launch's lines
	agentLogUnsupported = "not_supported" // no node that may hold them serves logs
)

// LiveRecords reads the node records every replica keeps.
type LiveRecords interface {
	LiveRecords() []nodestate.NodeRecord
}

var _ LiveRecords = (*scheduler.Reconciler)(nil)

// WithAgentLog lets the server answer the agent log endpoint from the node records; it asks the
// nodes over the launch preparation control plane.
func (s *Server) WithAgentLog(records LiveRecords) *Server {
	s.liveRecords = records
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
	// Dropped counts older lines not returned.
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
	if s.preparationControl == nil || s.liveRecords == nil {
		ReplyError(w, http.StatusServiceUnavailable, "the control plane is unavailable")
		return
	}
	ReplyJSON(w, http.StatusOK, s.agentLog(r.Context(), guildID, agentID, r.URL.Query().Get("launch_id"), limit))
}

// agentLog asks the nodes that may hold the launch's lines and merges their answers.
func (s *Server) agentLog(ctx context.Context, guildID, agentID, launchID string, limit int) AgentLogResponse {
	records := s.liveRecords.LiveRecords()
	live := map[string]nodestate.NodeRecord{}
	for _, rec := range records {
		live[rec.NodeID] = rec
	}
	nodes, launchID, known := s.agentLogNodes(guildID, agentID, launchID, records)
	if launchID == "" && !known {
		return AgentLogResponse{Lines: []AgentLogLine{}, Reason: agentLogNoLaunch}
	}
	var asked []string
	for _, id := range nodes {
		if rec, ok := live[id]; ok && slices.Contains(rec.Capabilities, protocol.AgentLogCapability) {
			asked = append(asked, id)
		}
	}
	if len(asked) == 0 {
		reason := agentLogNodeGone
		if len(nodes) > 0 && len(live) > 0 {
			for _, id := range nodes {
				if _, ok := live[id]; ok {
					reason = agentLogUnsupported
				}
			}
		}
		return AgentLogResponse{LaunchID: launchID, Lines: []AgentLogLine{}, Reason: reason}
	}
	answers := s.askNodesForLog(ctx, asked, guildID, agentID, launchID, limit)
	resp := AgentLogResponse{LaunchID: launchID, Lines: []AgentLogLine{}}
	for _, a := range answers {
		if resp.LaunchID == "" {
			resp.LaunchID = a.LaunchID
		}
		resp.Dropped += a.Dropped
		for _, l := range a.Lines {
			resp.Lines = append(resp.Lines, AgentLogLine{At: l.At, Source: l.Source, Text: l.Text, NodeID: a.NodeID})
		}
	}
	sort.SliceStable(resp.Lines, func(i, j int) bool { return resp.Lines[i].At.Before(resp.Lines[j].At) })
	if over := len(resp.Lines) - limit; over > 0 {
		resp.Lines = resp.Lines[over:]
		resp.Dropped += over
	}
	if len(answers) == 0 {
		resp.Reason = agentLogNotRetained
	}
	return resp
}

// agentLogNodes names the nodes that may hold a launch's lines: the nodes of its attempts, from
// its placement row; else the nodes whose inventory lists it; else, for an ended launch neither
// names, every node with a live record. Without a launch id it resolves the agent's current
// launch. known is false when the agent has no launch anywhere.
func (s *Server) agentLogNodes(guildID, agentID, launchID string, records []nodestate.NodeRecord) (nodes []string, launch string, known bool) {
	add := func(id string) {
		if id != "" && !slices.Contains(nodes, id) {
			nodes = append(nodes, id)
		}
	}
	if s.store != nil {
		if row, ok, err := s.store.GetPlacement(guildID, agentID, launchID); err == nil && ok {
			launchID, known = row.LaunchID, true
			for _, id := range strings.Split(row.AttemptNodes, ",") {
				add(id)
			}
			add(row.NodeID)
		}
	}
	for _, rec := range records {
		for _, e := range rec.Running {
			if e.GuildID == guildID && e.AgentID == agentID && (launchID == "" || e.LaunchID == launchID) {
				if launchID == "" {
					launchID = e.LaunchID
				}
				known = true
				add(rec.NodeID)
			}
		}
	}
	if len(nodes) == 0 && launchID != "" {
		for _, rec := range records {
			add(rec.NodeID)
		}
	}
	return nodes, launchID, known
}

// askNodesForLog sends a log request to each node, with a reply id of its own, and waits up to
// agentLogWait for all of them. A node without the lines stays silent; the request expires with
// the wait, so a gone node never answers it later.
func (s *Server) askNodesForLog(ctx context.Context, nodes []string, guildID, agentID, launchID string, limit int) []protocol.LogResponse {
	ctx, cancel := context.WithTimeout(ctx, agentLogWait)
	defer cancel()
	deadline, _ := ctx.Deadline()
	var mu sync.Mutex
	var answers []protocol.LogResponse
	var wg sync.WaitGroup
	for _, nodeID := range nodes {
		wg.Add(1)
		go func(nodeID string) {
			defer wg.Done()
			requestID := "log-" + newLaunchPreparationID()
			payload, _ := json.Marshal(protocol.LogRequest{
				RequestID: requestID, GuildID: guildID, AgentID: agentID, LaunchID: launchID,
				Limit: limit, ExpiresAt: deadline,
			})
			wrapper, _ := json.Marshal(control.ControlMessageWrapper{Command: "log", Payload: payload})
			if err := s.preparationControl.Push(ctx, scheduler.NodeControlTopic(nodeID), wrapper); err != nil {
				return
			}
			raw, err := s.preparationControl.WaitResponse(ctx, requestID, time.Until(deadline))
			if err != nil || len(raw) == 0 {
				return
			}
			var answer protocol.LogResponse
			if json.Unmarshal(raw, &answer) != nil {
				return
			}
			if answer.NodeID == "" {
				answer.NodeID = nodeID
			}
			mu.Lock()
			answers = append(answers, answer)
			mu.Unlock()
		}(nodeID)
	}
	wg.Wait()
	return answers
}
