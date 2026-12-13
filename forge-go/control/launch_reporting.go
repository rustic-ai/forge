package control

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/agentlog"
	"github.com/rustic-ai/forge/forge-go/helper/envvars"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/nodestate"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/supervisor"
	"github.com/rustic-ai/forge/forge-go/uvfailure"
)

// StatePreparing is the status of a launch whose dependencies or image are being prepared.
const StatePreparing = "preparing"

// staleEpoch is the infra event reason, and the answer, for a spawn or prepare command sent before
// the node's fence or restart (agent-state-authority.md, "A spawn sent before a fence or restart
// never starts").
const staleEpoch = "stale_epoch"

const (
	// preparingAfter is how long a launch prepares before it is listed as preparing; the node's
	// status keeper then writes its "preparing" status from the inventory.
	preparingAfter = 20 * time.Second
	// preparingEventEvery throttles the preparing events that keep the guild manager's
	// launch deadline alive.
	preparingEventEvery = 60 * time.Second
)

// launchStatus is a status of the spawn's launch, under this node, with its attempt and generation.
func (h *ControlQueueHandler) launchStatus(req *protocol.SpawnRequest, state string) *supervisor.AgentStatusJSON {
	return &supervisor.AgentStatusJSON{
		State: state, NodeID: h.nodeID, Timestamp: time.Now(),
		LaunchID: req.LaunchID, Attempt: req.Attempt, Generation: req.Generation,
	}
}

// dropStaleSpawn answers a spawn a higher generation of the agent has overtaken, here or on
// another node. Nothing is launched, and no launch event is published: the launch that holds the
// agent is the current one, and it has not failed.
func (h *ControlQueueHandler) dropStaleSpawn(ctx context.Context, req *protocol.SpawnRequest, currentLaunchID string, currentGeneration int64) {
	slog.Info("handleSpawn: dropping a stale spawn", "agent_id", req.AgentSpec.ID, "launch_id", req.LaunchID,
		"generation", req.Generation, "current_launch_id", currentLaunchID, "current_generation", currentGeneration)
	_ = h.emitSpawnRejected(ctx, req, "spawn dropped: a newer generation of the agent holds it", map[string]any{
		"reason":             "stale_generation",
		"launch_id":          req.LaunchID,
		"generation":         req.Generation,
		"current_launch_id":  currentLaunchID,
		"current_generation": currentGeneration,
	})
	if !shouldSuppressSpawnResponse(req) {
		h.sendError(ctx, req.RequestID, fmt.Sprintf("stale spawn: generation %d of the agent was overtaken (current generation %d)",
			req.Generation, currentGeneration))
	}
}

// dropStaleEpochSpawn answers a spawn sent before the node's fence or restart, or taken while the
// node doesn't hold its lease. It started nothing, so nothing is reported failed: the leader resends
// it with the node's current stamp, or re-places it.
func (h *ControlQueueHandler) dropStaleEpochSpawn(ctx context.Context, req *protocol.SpawnRequest) {
	stamp := stampOf(ctx)
	slog.Info("handleSpawn: dropping a spawn of a past epoch", "agent_id", req.AgentSpec.ID, "launch_id", req.LaunchID,
		"generation", req.Generation, "node_incarnation", stamp.NodeIncarnation, "node_epoch", stamp.NodeEpoch)
	_ = h.emitSpawnRejected(ctx, req, "spawn dropped: sent before the node's fence or restart", map[string]any{
		"reason":           staleEpoch,
		"launch_id":        req.LaunchID,
		"generation":       req.Generation,
		"node_incarnation": stamp.NodeIncarnation,
		"node_epoch":       stamp.NodeEpoch,
	})
	if !shouldSuppressSpawnResponse(req) {
		h.sendError(ctx, req.RequestID, staleEpoch)
	}
}

// answerAlreadyRunning answers a spawn of the launch this node already runs or prepares.
func (h *ControlQueueHandler) answerAlreadyRunning(ctx context.Context, req *protocol.SpawnRequest) {
	if !shouldSuppressSpawnResponse(req) {
		_ = h.responder.SendResponse(ctx, req.RequestID, &protocol.SpawnResponse{
			RequestID: req.RequestID, Success: true, NodeID: h.nodeID,
			Message: "agent launch already running",
		})
	}
}

// reportLaunchFailure ends a launch that failed in the handler: its status becomes failed with
// core's reason, the guild gets a typed AgentLaunchEvent(failed), the legacy InfraEvent stays as
// detail for Studio, and the caller gets an error response.
func (h *ControlQueueHandler) reportLaunchFailure(ctx context.Context, req *protocol.SpawnRequest, reason launchevents.Reason, cause error, infraMessage, legacyReason, responseError string) {
	h.reportLaunchFailureNeeding(ctx, req, reason, cause, nil, infraMessage, legacyReason, responseError)
}

// reportLaunchFailureNeeding is reportLaunchFailure for a failure that names the credentials
// the launch could not find.
func (h *ControlQueueHandler) reportLaunchFailureNeeding(ctx context.Context, req *protocol.SpawnRequest, reason launchevents.Reason, cause error, needs []launchevents.CredentialNeed, infraMessage, legacyReason, responseError string) {
	message := responseError
	if cause != nil {
		message = failureMessage(cause)
	}
	launchCause := supervisor.LaunchFailureCause(cause)
	h.logFailure(req, reason, message, cause)
	terminal := failureIsTerminal(req, reason, launchCause)
	cut := launchevents.CutMessage(message)
	fingerprint := launchevents.Fingerprint(reason, launchCause, message)
	// Listed failed, with its reason and cause, until the node receives its stop, so the leader
	// learns the failure from the inventory too.
	h.markFailed(req, failedLaunch{
		reason: string(reason), cause: launchCause, terminal: terminal, message: cut, fingerprint: fingerprint,
	})
	if h.statusStore != nil {
		status := h.launchStatus(req, "failed")
		status.Reason = string(reason)
		status.Terminal = terminal
		status.Message = cut
		status.Cause = string(launchCause)
		status.Fingerprint = fingerprint
		status.MissingCredentials = needs
		if _, err := h.statusStore.PutStatusGuarded(ctx, req.GuildID, req.AgentSpec.ID, status, supervisor.StatusTTL); err != nil {
			slog.Warn("handleSpawn: failed to write failed status", "agent_id", req.AgentSpec.ID, "error", err)
		}
	}
	event := launchevents.FailedWith(req.GuildID, req.AgentSpec.ID, req.LaunchID, reason, launchCause, message)
	event.Terminal = terminal
	event.MissingCredentials = needs
	h.publishLaunchEvent(ctx, event)

	detail := map[string]any{
		"reason":        legacyReason,
		"launch_reason": string(reason),
		"launch_id":     req.LaunchID,
	}
	if cause != nil {
		detail["error"] = cause.Error()
	}
	_ = h.emitSpawnRejected(ctx, req, infraMessage, detail)
	if !shouldSuppressSpawnResponse(req) {
		h.sendError(ctx, req.RequestID, responseError)
	}
}

// logAnswerTTL is how long a node's answer to a log request waits to be read.
const logAnswerTTL = 10 * time.Second

// handleLog answers a log request from this node's book, when it holds lines for the launch: a node
// without them stays silent, since the asker waits on one reply per node it asked.
func (h *ControlQueueHandler) handleLog(ctx context.Context, req *protocol.LogRequest) {
	if req.RequestID == "" || req.GuildID == "" || req.AgentID == "" {
		return
	}
	// The book is keyed by guild and agent, so only this guild's agent is reachable.
	result, found := agentlog.Default.Lines(agentlog.Key{GuildID: req.GuildID, AgentID: req.AgentID, LaunchID: req.LaunchID}, req.Limit)
	if !found {
		return
	}
	lines := make([]protocol.LogLine, len(result.Lines))
	for i, l := range result.Lines {
		lines[i] = protocol.LogLine{At: l.At, Source: l.Source, Text: l.Text}
	}
	if err := h.responder.SendResponseFor(ctx, req.RequestID, &protocol.LogResponse{
		RequestID: req.RequestID, NodeID: h.nodeID, LaunchID: result.LaunchID,
		Lines: lines, Dropped: result.Dropped, Ended: result.Ended,
	}, logAnswerTTL); err != nil {
		slog.Warn("could not answer a log request", "request_id", req.RequestID, "error", err)
	}
}

// logKeyOf names a spawn's launch in the node's book of lines.
func logKeyOf(req *protocol.SpawnRequest) agentlog.Key {
	return agentlog.Key{GuildID: req.GuildID, AgentID: req.AgentSpec.ID, LaunchID: req.LaunchID}
}

// logFailure writes a failure in the handler to the launch's lines, which then end: the message,
// and for a failed install uv's whole output, since a failed install starts no process whose
// output would say why. Each launch waiting on a preparation gets its outcome this way.
func (h *ControlQueueHandler) logFailure(req *protocol.SpawnRequest, reason launchevents.Reason, message string, cause error) {
	key := logKeyOf(req)
	agentlog.Default.Append(key, agentlog.SourceForge, fmt.Sprintf("launch failed (%s): %s", reason, message))
	var uvErr *uvfailure.Error
	if errors.As(cause, &uvErr) && uvErr.Output != "" {
		agentlog.Default.Append(key, agentlog.SourceForge, "uv's output:")
		agentlog.Default.AppendText(key, agentlog.SourceForge, uvErr.Output)
	}
	agentlog.Default.End(key)
}

// failureIsTerminal reports whether a launch failure on this node ends the launch. A missing agent
// class is this node's fact only when the scheduler placed the launch (an attempt is set): another
// node may have the class, so the scheduler decides, and reports the launch terminal once no
// untried node is left.
func failureIsTerminal(req *protocol.SpawnRequest, reason launchevents.Reason, cause launchevents.Cause) bool {
	if reason == launchevents.ReasonAgentClassNotFound && req.Attempt > 0 {
		return false
	}
	return launchevents.Verdict(reason, cause)
}

// failureMessage is the message a failure is reported with: the line naming the problem when the
// error carries one (a uv failure), else the error's text.
func failureMessage(err error) string {
	var uvErr *uvfailure.Error
	if errors.As(err, &uvErr) && uvErr.FailureLine(uvfailure.StagePackages) != "" {
		return uvErr.FailureLine(uvfailure.StagePackages)
	}
	return err.Error()
}

// handleAlreadyManaged answers a spawn of an agent this node already runs. The same launch and
// generation is answered with its state: its status is written, under this node's id, before the
// answer, so a re-dispatch after the status lapsed is acknowledged at once (agent-state-authority.md,
// "Already running" answers with the state). Another launch is refused while the running one
// lives, and its status is left to the running launch.
func (h *ControlQueueHandler) handleAlreadyManaged(ctx context.Context, req *protocol.SpawnRequest, orgID string, sup supervisor.AgentSupervisor, existing *supervisor.AlreadyManagedError) {
	if existing.LaunchID != "" && existing.LaunchID == req.LaunchID && existing.Generation == req.Generation {
		slog.Info("handleSpawn: launch already running locally", "agent_id", req.AgentSpec.ID, "launch_id", req.LaunchID)
		h.writeAlreadyRunningStatus(ctx, req, sup)
		h.answerAlreadyRunning(ctx, req)
		return
	}
	slog.Warn("handleSpawn: agent already managed locally", "agent_id", req.AgentSpec.ID, "org", orgID,
		"launch_id", req.LaunchID, "running_launch_id", existing.LaunchID)
	if req.Generation > 0 {
		// The leader adopts the running launch: the refusal is listed in the node's record until
		// the node receives a stop of the refused launch, and is not reported as a failure
		// (agent-state-authority.md, "Already running" answers with the state).
		h.recordRefused(req, existing)
		if !shouldSuppressSpawnResponse(req) {
			h.sendError(ctx, req.RequestID, "agent runs under another launch: "+existing.Error())
		}
		return
	}
	message := existing.Error()
	event := launchevents.Failed(req.GuildID, req.AgentSpec.ID, req.LaunchID, launchevents.ReasonSpawnRejected,
		"another launch of this agent is running on this node")
	if existing.LaunchID != "" {
		event.Detail["running_launch_id"] = existing.LaunchID
	}
	h.publishLaunchEvent(ctx, event)
	_ = h.emitSpawnRejected(ctx, req, "spawn rejected by supervisor", map[string]any{
		"error":         message,
		"reason":        "already_managed",
		"launch_reason": string(launchevents.ReasonSpawnRejected),
		"launch_id":     req.LaunchID,
	})
	if !shouldSuppressSpawnResponse(req) {
		h.sendError(ctx, req.RequestID, "failed to launch process via supervisor: "+message)
	}
}

// writeAlreadyRunningStatus writes the status of the launch this node runs, in the state its
// supervisor reports, as the status keeper does on each renewal.
func (h *ControlQueueHandler) writeAlreadyRunningStatus(ctx context.Context, req *protocol.SpawnRequest, sup supervisor.AgentSupervisor) {
	if h.statusStore == nil || sup == nil {
		return
	}
	state, err := sup.Status(ctx, req.GuildID, req.AgentSpec.ID)
	if err != nil {
		return
	}
	switch state {
	case string(supervisor.StateRunning), string(supervisor.StateRestarting), string(supervisor.StateStarting):
	default:
		return
	}
	h.keepStatus(ctx, nodestate.RunningLaunch{
		GuildID: req.GuildID, AgentID: req.AgentSpec.ID, LaunchID: req.LaunchID, Generation: req.Generation, State: state,
	}, time.Now())
}

// clearOwnStatus removes the agent's status while it is still this launch's and generation's.
func (h *ControlQueueHandler) clearOwnStatus(ctx context.Context, req *protocol.SpawnRequest) {
	if h.statusStore == nil {
		return
	}
	if _, err := h.statusStore.DeleteStatusGuarded(ctx, req.GuildID, req.AgentSpec.ID, req.LaunchID, req.Generation); err != nil {
		slog.Warn("handleSpawn: failed to clear the launch's status", "agent_id", req.AgentSpec.ID, "launch_id", req.LaunchID, "error", err)
	}
}

func (h *ControlQueueHandler) publishLaunchEvent(ctx context.Context, event launchevents.Event) {
	if h.launchPublisher == nil {
		return
	}
	if err := h.launchPublisher.Publish(ctx, event); err != nil {
		slog.Warn("handleSpawn: failed to publish launch event", "guild_id", event.GuildID, "agent_id", event.AgentID,
			"launch_id", event.LaunchID, "phase", event.Phase, "error", err)
	}
}

// preparationWatch lists a slow preparation as preparing and publishes throttled preparing
// events until the launch's process starts or the launch fails.
type preparationWatch struct {
	once sync.Once
	quit chan struct{}
	done chan struct{}

	mu      sync.Mutex
	current string // the stage under way: launchevents.StagePackages or StageImage
	stopped bool   // stop was called: no stage is published after it
	publish func(string)
}

// enter publishes a preparing event as soon as a stage starts (launch-verdicts-and-agent-status.md,
// "Stages"), and the watcher's later events carry it. Entering the stage under way does nothing.
func (p *preparationWatch) enter(stage string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.stopped || p.current == stage {
		p.mu.Unlock()
		return
	}
	p.current = stage
	publish := p.publish
	p.mu.Unlock()
	if publish != nil {
		publish(stage)
	}
}

func (p *preparationWatch) stage() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.current
}

func (p *preparationWatch) stop() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.stopped = true
	p.mu.Unlock()
	p.once.Do(func() {
		close(p.quit)
		<-p.done
	})
}

func (h *ControlQueueHandler) watchPreparing(ctx context.Context, req *protocol.SpawnRequest) *preparationWatch {
	after, eventEvery := h.preparingTimings()
	watch := &preparationWatch{quit: make(chan struct{}), done: make(chan struct{})}
	guildID, agentID, launchID := req.GuildID, req.AgentSpec.ID, req.LaunchID
	started := time.Now()
	preparingEvent := func(now time.Time, stage string) launchevents.Event {
		event := launchevents.Progress(guildID, agentID, launchID, launchevents.PhasePreparing, preparingMessage(stage))
		event.Detail["elapsed_seconds"] = int(now.Sub(started).Seconds())
		if stage != "" {
			s := stage
			event.PreparingStage = &s
		}
		return event
	}
	watch.publish = func(stage string) { h.publishLaunchEvent(ctx, preparingEvent(time.Now(), stage)) }
	go func() {
		defer close(watch.done)
		ticker := time.NewTicker(after)
		defer ticker.Stop()
		var lastEvent time.Time
		for {
			select {
			case <-watch.quit:
				return
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				// A preparation that outlasts one period is slow enough to report. It is listed
				// as preparing, and the status keeper writes that status.
				h.markPreparing(req)
				if lastEvent.IsZero() || now.Sub(lastEvent) >= eventEvery {
					lastEvent = now
					h.publishLaunchEvent(ctx, preparingEvent(now, watch.stage()))
				}
			}
		}
	}()
	return watch
}

// preparingMessage is the message of a preparing event in a stage.
func preparingMessage(stage string) string {
	switch stage {
	case launchevents.StagePackages:
		return "installing the agent's packages"
	case launchevents.StageImage:
		return "downloading the agent's image"
	}
	return "preparing the agent's dependencies"
}

func (h *ControlQueueHandler) preparingTimings() (after, eventEvery time.Duration) {
	after, eventEvery = preparingAfter, preparingEventEvery
	if h.preparingAfter > 0 {
		after = h.preparingAfter
	}
	if h.preparingEventEvery > 0 {
		eventEvery = h.preparingEventEvery
	}
	return
}

// asAlreadyManaged recognizes a supervisor's refusal of a launch of an agent it already runs,
// typed or, from an older supervisor, by its message.
func asAlreadyManaged(err error, guildID, agentID string) (*supervisor.AlreadyManagedError, bool) {
	var typed *supervisor.AlreadyManagedError
	if errors.As(err, &typed) {
		return typed, true
	}
	if err != nil && strings.Contains(err.Error(), "already managed") {
		return &supervisor.AlreadyManagedError{GuildID: guildID, AgentID: agentID}, true
	}
	return nil, false
}

// credentialNeeds converts the credentials a launch build could not find.
func credentialNeeds(missing []envvars.MissingCredential) []launchevents.CredentialNeed {
	needs := make([]launchevents.CredentialNeed, 0, len(missing))
	for _, m := range missing {
		name := m.Name
		label := m.Label
		if label == "" {
			label = name
		}
		need := launchevents.CredentialNeed{Kind: m.Kind, Label: label}
		if m.Kind == "oauth" {
			need.Provider = &name
		} else {
			need.Key = &name
		}
		needs = append(needs, need)
	}
	return needs
}
