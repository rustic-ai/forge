package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/agentlog"
	"github.com/rustic-ai/forge/forge-go/control"
	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/lockedenv"
	"github.com/rustic-ai/forge/forge-go/logstore"
	"github.com/rustic-ai/forge/forge-go/nodestate"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/scheduler"
)

const (
	// launchPreparationTTL is how long a preparation lives past its last finished unit, and how
	// long a ready one holds its reservations.
	launchPreparationTTL = 30 * time.Minute
	// launchPreparationMaxAge bounds a preparation however its units progress.
	launchPreparationMaxAge = 2 * time.Hour
	// preparationAttemptTimeout bounds one attempt at a unit: a node that doesn't answer fails the
	// attempt rather than holding the run.
	preparationAttemptTimeout = 10 * time.Minute
	// preparationMaxAttempts is the launch schedule's attempts, for a temporary cause.
	preparationMaxAttempts = 5
	// maxPreparationResponseBytes bounds a preparation's response; past it, the oldest lines of
	// the largest units go first.
	maxPreparationResponseBytes = 512 * 1024
	maxLaunchPreparationRecords = 2048
	// staleEpochAnswer is a node's answer to a command stamped from a record it has since moved
	// past: nothing ran, and the command is sent again with a fresh stamp.
	staleEpochAnswer = "stale_epoch"
)

// Kinds of preparation run (launch-verdicts-and-agent-status.md, "Preparation at install"): a
// launch's reserves its placements for the launch that consumes it; an install's and an update's
// reserve nothing, need no preflight, and prepare under a guild id that is never created.
const (
	preparationKindLaunch  = "launch"
	preparationKindInstall = "install"
	preparationKindUpdate  = "update"
)

// errPreparationExpired ends a preparation's run when its deadline passes.
var errPreparationExpired = errors.New("launch preparation expired")

type LaunchPreparationRequest struct {
	LaunchGuildFromBlueprintRequest
}

// LaunchPreparationError is why a preparation failed. A failure of its units lists them: Message
// is the first failed unit's, and Terminal is true when every failed unit's cause is final.
type LaunchPreparationError struct {
	Code     string                   `json:"code"`
	Message  string                   `json:"message"`
	Terminal *bool                    `json:"terminal,omitempty"`
	Units    []PreparationUnitFailure `json:"units,omitempty"`
}

// PreparationUnitAgent is an agent a unit prepares for.
type PreparationUnitAgent struct {
	AgentID   string `json:"agent_id"`
	AgentName string `json:"agent_name"`
}

// PreparationUnitFailure is a failed unit of a preparation: Python on a node, or an agent
// environment shared by every agent with its key (launch-preparation-failures.md, "What fails:
// units"). Lines are the tool's output, sent once the run has failed.
type PreparationUnitFailure struct {
	Kind     string                 `json:"kind"`
	NodeID   string                 `json:"node_id"`
	EnvKey   string                 `json:"env_key,omitempty"`
	Agents   []PreparationUnitAgent `json:"agents"`
	Reason   string                 `json:"reason"`
	Cause    string                 `json:"cause,omitempty"`
	Terminal bool                   `json:"terminal"`
	Message  string                 `json:"message"`
	Lines    []string               `json:"lines,omitempty"`
	// Blocked is a unit not tried: its node's Python failed.
	Blocked bool `json:"blocked,omitempty"`
}

// PreparationRetrying is a unit waiting to be tried again. RetryInS counts from the response's
// generated_at, so a client's clock doesn't matter.
type PreparationRetrying struct {
	Kind        string                 `json:"kind"`
	Agents      []PreparationUnitAgent `json:"agents"`
	Reason      string                 `json:"reason"`
	Cause       string                 `json:"cause,omitempty"`
	Attempt     int                    `json:"attempt"`
	MaxAttempts int                    `json:"max_attempts"`
	RetryInS    int                    `json:"retry_in_s"`
}

type launchPreparationSetupError struct {
	code string
	err  error
}

func (e *launchPreparationSetupError) Error() string { return e.err.Error() }
func (e *launchPreparationSetupError) Unwrap() error { return e.err }

type LaunchPreparationResponse struct {
	ID string `json:"id"`
	// Kind is launch, install or update.
	Kind           string                  `json:"kind"`
	Fingerprint    string                  `json:"fingerprint"`
	Status         string                  `json:"status"`
	Phase          string                  `json:"phase"`
	CompletedUnits int                     `json:"completed_units"`
	FailedUnits    int                     `json:"failed_units"`
	TotalUnits     int                     `json:"total_units"`
	CachedUnits    int                     `json:"cached_units"`
	ExpiresAt      time.Time               `json:"expires_at"`
	GeneratedAt    time.Time               `json:"generated_at"`
	Retrying       *PreparationRetrying    `json:"retrying,omitempty"`
	Error          *LaunchPreparationError `json:"error,omitempty"`
}

type preparedAgent struct {
	spec     protocol.AgentSpec
	nodeID   string
	key      string
	profiles []string
}

// preparationRetry is the unit a run waits to try again.
type preparationRetry struct {
	kind        string
	agents      []PreparationUnitAgent
	reason      string
	cause       string
	attempt     int
	maxAttempts int
	at          time.Time
}

// isLaunch reports whether a run prepares a launch (a record without a kind is one).
func (r *launchPreparationRecord) isLaunch() bool {
	return r.kind == "" || r.kind == preparationKindLaunch
}

type launchPreparationRecord struct {
	kind string
	// response holds the counters and a failure that isn't a unit's (canceled, expired, a refused
	// reservation); the units' failures are in failures, with their lines.
	response    LaunchPreparationResponse
	userID      string
	orgID       string
	blueprintID string
	guildID     string
	preflightID string
	agents      []preparedAgent
	cancel      context.CancelFunc
	consumed    bool
	released    bool
	createdAt   time.Time
	expiry      *time.Timer
	failures    []PreparationUnitFailure
	// doomed is set at the first final failure: the launch can't start, so the run only fills
	// the cache, and a new request starts a new run.
	doomed   bool
	retrying *preparationRetry
	// done is closed when the run ends.
	done chan struct{}
}

// launchPreparationStore holds the preparations this replica runs. Its timings are fields so tests
// can shorten them.
type launchPreparationStore struct {
	mu       sync.Mutex
	createMu sync.Mutex
	records  map[string]*launchPreparationRecord
	// runs counts the runs still going.
	runs sync.WaitGroup

	retryWaits     []time.Duration
	attemptTimeout time.Duration
	idleTTL        time.Duration
	maxAge         time.Duration
	staleEpochWait time.Duration
}

func newLaunchPreparationStore() *launchPreparationStore {
	return &launchPreparationStore{
		records:        map[string]*launchPreparationRecord{},
		retryWaits:     append([]time.Duration(nil), scheduler.DefaultRetryBackoff...),
		attemptTimeout: preparationAttemptTimeout,
		idleTTL:        launchPreparationTTL,
		maxAge:         launchPreparationMaxAge,
		staleEpochWait: time.Second,
	}
}

func newLaunchPreparationID() string {
	data := make([]byte, 16)
	if _, err := rand.Read(data); err != nil {
		panic("crypto/rand unavailable: " + err.Error())
	}
	return "prep_" + hex.EncodeToString(data)
}

func (s *Server) preparationStore() *launchPreparationStore {
	if s.launchPreparations == nil {
		s.launchPreparations = newLaunchPreparationStore()
	}
	return s.launchPreparations
}

// HoldsLaunchPreparation reports whether this replica holds the preparation in memory.
func (s *Server) HoldsLaunchPreparation(id string) bool {
	cache := s.preparationStore()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	_, ok := cache.records[id]
	return ok
}

func (s *Server) handleCreateLaunchPreparation() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.preparationControl == nil {
			ReplyError(w, http.StatusServiceUnavailable, "runtime preparation is unavailable")
			return
		}
		blueprintID := r.PathValue("blueprint_id")
		var request LaunchPreparationRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, "invalid json")
			return
		}
		req := request.LaunchGuildFromBlueprintRequest
		userID, orgID, ok := s.requestIdentity(w, r, req.UserID, req.OrgID)
		if !ok {
			return
		}
		req.UserID, req.OrgID = userID, orgID
		if req.GuildID == nil || strings.TrimSpace(*req.GuildID) == "" || req.GuildName == "" || req.UserID == "" || req.OrgID == "" || req.PreflightID == "" || req.Fingerprint == "" {
			ReplyError(w, http.StatusUnprocessableEntity, "guild_id, guild_name, user_id, org_id, preflight_id and fingerprint are required")
			return
		}
		if !s.checkShareWithOrg(w, r, req) {
			return
		}
		blueprint, err := s.store.GetBlueprint(blueprintID)
		if err != nil {
			if err == store.ErrNotFound {
				ReplyError(w, http.StatusNotFound, "Blueprint not found")
			} else {
				ReplyError(w, http.StatusInternalServerError, err.Error())
			}
			return
		}
		if replySupersededBlueprint(w, s.store, blueprint.ID) {
			return
		}
		allowed, err := canLaunchBlueprint(s.store, blueprint, req.UserID, req.OrgID)
		if err != nil || !allowed {
			ReplyError(w, http.StatusForbidden, "Insufficient permissions to prepare launch")
			return
		}
		launch, err := materializeBlueprintLaunch(s.store, blueprint, req)
		if err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		current, err := s.evaluateRequirements(launch.Spec, launch.DependencyProfiles, req.OrgID, effectContext{ownerID: req.UserID, service: req.AsService}.withBindings(launch.Bindings))
		if err != nil {
			replyRequirementsError(w, err)
			return
		}
		if !s.validateLaunchPreflight(req.PreflightID, req.Fingerprint, req.UserID, req.OrgID, blueprintID, current.Fingerprint, current.Ready) {
			s.rememberLaunchPreflight(&current, req.UserID, req.OrgID, blueprintID)
			ReplyJSON(w, http.StatusPreconditionFailed, current)
			return
		}

		record, created, err := s.createPreparationRecord(blueprintID, req, launch.Spec, launch.DependencyProfiles)
		if err != nil {
			// No Retry-After: a failed setup isn't a leader's absence, which Studio waits out.
			code := preparationFailureCode(err, "dependency_prepare_failed")
			ReplyJSON(w, http.StatusServiceUnavailable, LaunchPreparationResponse{
				Fingerprint: req.Fingerprint, Status: "failed", Phase: "complete", GeneratedAt: time.Now().UTC(),
				Error: &LaunchPreparationError{Code: code, Message: preparationFailureMessage(code)},
			})
			return
		}
		status := http.StatusAccepted
		response := s.launchPreparationSnapshot(record)
		if !created || response.Status == "ready" {
			status = http.StatusOK
		}
		ReplyJSON(w, status, response)
	}
}

func (s *Server) createPreparationRecord(blueprintID string, req LaunchGuildFromBlueprintRequest, spec *protocol.GuildSpec, dependencyProfiles map[string][]string) (*launchPreparationRecord, bool, error) {
	return s.startPreparationRun(preparationStart{
		kind: preparationKindLaunch, blueprintID: blueprintID, userID: req.UserID, orgID: req.OrgID,
		guildID: *req.GuildID, preflightID: req.PreflightID, fingerprint: req.Fingerprint,
		spec: spec, dependencyProfiles: dependencyProfiles,
	})
}

// preparationStart is what a run is started from.
type preparationStart struct {
	kind                                string
	blueprintID, userID, orgID, guildID string
	preflightID, fingerprint            string
	spec                                *protocol.GuildSpec
	dependencyProfiles                  map[string][]string
}

// reuses reports whether a running record serves a new request: the same kind, organization,
// blueprint and fingerprint, and for a launch the same user and guild. A doomed run is never
// reused.
func (p preparationStart) reuses(existing *launchPreparationRecord) bool {
	if existing.consumed || existing.doomed || existing.response.Status == "failed" || existing.response.Status == "canceled" {
		return false
	}
	if existing.kind != p.kind || existing.orgID != p.orgID || existing.blueprintID != p.blueprintID || existing.response.Fingerprint != p.fingerprint {
		return false
	}
	return p.kind != preparationKindLaunch || (existing.userID == p.userID && existing.guildID == p.guildID)
}

// startPreparationRun schedules every agent of the spec, its guild manager included, and starts the
// run. A launch's run holds the scheduled capacity until it is reserved or released; an install's
// or an update's holds none.
func (s *Server) startPreparationRun(start preparationStart) (*launchPreparationRecord, bool, error) {
	cache := s.preparationStore()
	cache.createMu.Lock()
	defer cache.createMu.Unlock()
	now := time.Now().UTC()
	s.pruneLaunchPreparations(now)
	cache.mu.Lock()
	for _, existing := range cache.records {
		if start.reuses(existing) {
			cache.mu.Unlock()
			return existing, false, nil
		}
	}
	cache.mu.Unlock()

	holds := start.kind == preparationKindLaunch
	release := func(agents []preparedAgent) {
		if !holds {
			return
		}
		for _, value := range agents {
			scheduler.GlobalNodeRegistry.DeallocateCapacity(value.nodeID, scheduler.RequestedCapacity(value.spec))
		}
	}
	managerRequest, err := guild.BuildGuildManagerSpawnRequest(start.spec, start.orgID, start.userID)
	if err != nil {
		return nil, false, err
	}
	agentSpecs := []protocol.AgentSpec{managerRequest.AgentSpec}
	agentSpecs = append(agentSpecs, start.spec.Agents...)
	agents := make([]preparedAgent, 0, len(agentSpecs))
	reg, err := registry.Load("", nil)
	if err != nil {
		return nil, false, err
	}
	for _, agentSpec := range agentSpecs {
		profiles := start.dependencyProfiles[agentSpec.ID]
		nodeID, scheduleErr := scheduler.GlobalScheduler.ScheduleForCapabilityWithDependencyProfiles(
			agentSpec,
			profiles,
			protocol.RuntimePreparationV1Capability,
		)
		if scheduleErr != nil {
			release(agents)
			return nil, false, &launchPreparationSetupError{code: "prepared_node_unavailable", err: scheduleErr}
		}
		if !holds {
			// Nothing will consume an install's or an update's run: the node is only chosen.
			scheduler.GlobalNodeRegistry.DeallocateCapacity(nodeID, scheduler.RequestedCapacity(agentSpec))
		}
		entry, lookupErr := reg.LookupFor(agentSpec.ClassName, agentSpec.AppFor(start.orgID))
		if lookupErr != nil {
			release(append(agents, preparedAgent{spec: agentSpec, nodeID: nodeID}))
			return nil, false, lookupErr
		}
		key := ""
		if entry.Runtime == registry.RuntimeUVX && agentSpec.ForgeLock != nil {
			// Locked agents share an environment per lock, not per requirement list.
			key = nodeID + ":locked:" + lockedenv.Key(agentSpec.ForgeLock, registry.AgentRequirements(entry, agentSpec.ForgeExtraDeps)...)
		} else if entry.Runtime == registry.RuntimeUVX {
			requirements := registry.DependencyRequirements(entry, agentSpec.ForgeExtraDeps)
			sort.Strings(requirements)
			sum := sha256.Sum256([]byte(strings.Join(requirements, "\x00")))
			key = nodeID + ":" + hex.EncodeToString(sum[:])
		}
		agents = append(agents, preparedAgent{spec: agentSpec, nodeID: nodeID, key: key, profiles: profiles})
	}

	ctx, cancelCause := context.WithCancelCause(context.Background())
	record := &launchPreparationRecord{
		kind: start.kind,
		response: LaunchPreparationResponse{
			ID: newLaunchPreparationID(), Kind: start.kind, Fingerprint: start.fingerprint, Status: "queued",
			Phase: "python_runtime", ExpiresAt: now.Add(cache.idleTTL),
		},
		userID: start.userID, orgID: start.orgID, blueprintID: start.blueprintID, guildID: start.guildID,
		preflightID: start.preflightID, agents: agents, createdAt: now,
		cancel: func() { cancelCause(context.Canceled) },
		// A run that holds no capacity has none to release.
		released: !holds,
		done:     make(chan struct{}),
	}
	// The deadline moves while units finish (extendPreparationDeadline), so it is a timer rather
	// than the context's own deadline.
	record.expiry = time.AfterFunc(cache.idleTTL, func() { cancelCause(errPreparationExpired) })
	uniqueNodes := map[string]struct{}{}
	uniqueEnvironments := map[string]struct{}{}
	for _, agent := range agents {
		uniqueNodes[agent.nodeID] = struct{}{}
		if agent.key != "" {
			uniqueEnvironments[agent.key] = struct{}{}
		}
	}
	record.response.TotalUnits = len(uniqueNodes) + len(uniqueEnvironments)

	cache.mu.Lock()
	if len(cache.records) >= maxLaunchPreparationRecords {
		cache.mu.Unlock()
		record.expiry.Stop()
		record.cancel()
		release(agents)
		return nil, false, errors.New("launch preparation capacity is exhausted")
	}
	cache.records[record.response.ID] = record
	cache.runs.Add(1)
	cache.mu.Unlock()
	go func() {
		defer cache.runs.Done()
		s.runLaunchPreparation(ctx, record)
	}()
	return record, true, nil
}

func (s *Server) pruneLaunchPreparations(now time.Time) {
	cache := s.preparationStore()
	cache.mu.Lock()
	expired := make([]*launchPreparationRecord, 0)
	for id, record := range cache.records {
		if !record.response.ExpiresAt.After(now) {
			if record.cancel != nil {
				record.cancel()
			}
			delete(cache.records, id)
			expired = append(expired, record)
		}
	}
	cache.mu.Unlock()
	for _, record := range expired {
		s.releasePreparationPlacements(record)
	}
}

// preparationUnit is one unit of a run: Python on a node, or the environment of the agents
// (indexes into the record's agents) sharing a key.
type preparationUnit struct {
	kind   string
	nodeID string
	key    string
	agents []int
}

// preparationRun is a run's progress per node.
type preparationRun struct {
	record       *launchPreparationRecord
	nodes        map[string]bool
	pythonDone   map[string]bool
	pythonFailed map[string]*PreparationUnitFailure
}

// runLaunchPreparation prepares every unit, carrying on past failures so every broken agent is
// listed at once, and the work that succeeded stays cached (launch-preparation-failures.md, "The
// run"). The status stays preparing until the end: any other value ends a client's poll.
func (s *Server) runLaunchPreparation(ctx context.Context, record *launchPreparationRecord) {
	if record.done != nil {
		defer close(record.done)
	}
	defer s.endLaunchPreparation(ctx, record)
	s.updatePreparation(record, func(response *LaunchPreparationResponse) { response.Status = "preparing" })
	run := &preparationRun{
		record: record, nodes: map[string]bool{}, pythonDone: map[string]bool{},
		pythonFailed: map[string]*PreparationUnitFailure{},
	}
	agents := s.preparationAgents(record)
	var order []string
	for _, agent := range agents {
		if !run.nodes[agent.nodeID] {
			run.nodes[agent.nodeID] = true
			order = append(order, agent.nodeID)
		}
	}
	for _, nodeID := range order {
		s.preparePython(ctx, run, nodeID)
		if ctx.Err() != nil {
			return
		}
	}
	s.updatePreparation(record, func(response *LaunchPreparationResponse) { response.Phase = "agent_environments" })
	for _, unit := range environmentUnits(agents) {
		s.prepareEnvironment(ctx, run, unit)
		if ctx.Err() != nil {
			return
		}
	}
	s.finalizeLaunchPreparation(record)
}

// endLaunchPreparation stops the run's deadline, and fails a run its deadline ended.
func (s *Server) endLaunchPreparation(ctx context.Context, record *launchPreparationRecord) {
	cache := s.preparationStore()
	cache.mu.Lock()
	if record.expiry != nil {
		record.expiry.Stop()
	}
	record.retrying = nil
	expired := errors.Is(context.Cause(ctx), errPreparationExpired) &&
		(record.response.Status == "queued" || record.response.Status == "preparing")
	if expired {
		record.response.Status = "failed"
		record.response.Phase = "complete"
		record.response.Error = &LaunchPreparationError{Code: "preparation_expired", Message: preparationFailureMessage("preparation_expired")}
	}
	cache.mu.Unlock()
	if expired {
		s.releasePreparationPlacements(record)
	}
}

func (s *Server) preparationAgents(record *launchPreparationRecord) []preparedAgent {
	cache := s.preparationStore()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return append([]preparedAgent(nil), record.agents...)
}

// environmentUnits groups the agents by environment key, in the order they come.
func environmentUnits(agents []preparedAgent) []preparationUnit {
	var units []preparationUnit
	index := map[string]int{}
	for i, agent := range agents {
		if agent.key == "" {
			continue
		}
		if at, ok := index[agent.key]; ok {
			units[at].agents = append(units[at].agents, i)
			continue
		}
		index[agent.key] = len(units)
		units = append(units, preparationUnit{
			kind: protocol.PrepareRuntimeAgentEnvironment, nodeID: agent.nodeID, key: agent.key, agents: []int{i},
		})
	}
	return units
}

// preparePython prepares Python on a node once; a node first seen after a reschedule adds a unit.
func (s *Server) preparePython(ctx context.Context, run *preparationRun, nodeID string) {
	if !run.nodes[nodeID] {
		run.nodes[nodeID] = true
		s.updatePreparation(run.record, func(response *LaunchPreparationResponse) { response.TotalUnits++ })
	}
	unit := preparationUnit{kind: protocol.PrepareRuntimePython, nodeID: nodeID}
	cached, failure := s.prepareUnit(ctx, run.record, unit)
	if ctx.Err() != nil {
		return
	}
	if failure != nil {
		slog.Warn("Launch preparation could not prepare Python", "preparation", run.record.response.ID, "node", nodeID,
			"cause", failure.Cause, "message", failure.Message)
		run.pythonFailed[nodeID] = failure
		s.recordUnitFailure(run.record, *failure)
		return
	}
	run.pythonDone[nodeID] = true
	s.completePreparationUnit(run.record, cached)
}

// nodeSpecificFailure says why a failure with this cause may not repeat on another node, or ""
// when it would. A node may lack the app's files, and each node may use its own package index (the
// index is part of the environment key), so a package that doesn't match its lock on one node may
// match on another.
func nodeSpecificFailure(cause string) string {
	switch launchevents.Cause(cause) {
	case launchevents.CauseForgeMisconfigured:
		return "a node has no copy of the app"
	case launchevents.CausePackageMismatch:
		return "a node's package index served a package that doesn't match the lock"
	}
	return ""
}

// prepareEnvironment prepares one environment. A node without the app's files, or whose package
// index served a package that doesn't match the lock, is skipped for another capable node, as a
// launch skips a node without the agent's class; the unit fails only when no node is left.
func (s *Server) prepareEnvironment(ctx context.Context, run *preparationRun, unit preparationUnit) {
	tried := []string{}
	for {
		if failed := run.pythonFailed[unit.nodeID]; failed != nil {
			s.recordUnitFailure(run.record, PreparationUnitFailure{
				Kind: unit.kind, NodeID: unit.nodeID, EnvKey: envKeyOf(unit), Agents: s.unitAgents(run.record, unit),
				Reason: failed.Reason, Cause: failed.Cause, Terminal: failed.Terminal,
				Message: "Not tried: Python failed on this machine", Blocked: true,
			})
			return
		}
		if !run.pythonDone[unit.nodeID] {
			s.preparePython(ctx, run, unit.nodeID)
			if ctx.Err() != nil {
				return
			}
			continue
		}
		cached, failure := s.prepareUnit(ctx, run.record, unit)
		if ctx.Err() != nil {
			return
		}
		if failure == nil {
			s.completePreparationUnit(run.record, cached)
			return
		}
		if why := nodeSpecificFailure(failure.Cause); why != "" {
			tried = append(tried, unit.nodeID)
			if next, ok := s.rescheduleUnit(run.record, unit, tried); ok {
				slog.Info("Launch preparation: "+why+"; trying another",
					"preparation", run.record.response.ID, "node", unit.nodeID, "next", next.nodeID)
				unit = next
				continue
			}
		}
		slog.Warn("Launch preparation could not prepare an agent environment", "preparation", run.record.response.ID,
			"node", unit.nodeID, "cause", failure.Cause, "message", failure.Message)
		s.recordUnitFailure(run.record, *failure)
		return
	}
}

// rescheduleUnit moves a unit's agents to a capable node outside tried. The first agent is
// scheduled; the others share its environment, so they go to the same node.
func (s *Server) rescheduleUnit(record *launchPreparationRecord, unit preparationUnit, tried []string) (preparationUnit, bool) {
	cache := s.preparationStore()
	cache.mu.Lock()
	first := record.agents[unit.agents[0]]
	cache.mu.Unlock()
	nodeID, err := scheduler.GlobalScheduler.ScheduleForCapabilityExcluding(
		first.spec, first.profiles, protocol.RuntimePreparationV1Capability, tried)
	if err != nil {
		return unit, false
	}
	suffix := strings.TrimPrefix(unit.key, unit.nodeID)
	next := preparationUnit{kind: unit.kind, nodeID: nodeID, key: nodeID + suffix, agents: unit.agents}
	cache.mu.Lock()
	released := record.released
	for n, i := range unit.agents {
		agent := &record.agents[i]
		capacity := scheduler.RequestedCapacity(agent.spec)
		if !released {
			scheduler.GlobalNodeRegistry.DeallocateCapacity(agent.nodeID, capacity)
			if n > 0 {
				scheduler.GlobalNodeRegistry.AllocateCapacity(nodeID, capacity)
			}
		} else if n == 0 {
			// The launch can't start: the node is only wanted for the cache.
			scheduler.GlobalNodeRegistry.DeallocateCapacity(nodeID, capacity)
		}
		agent.nodeID, agent.key = nodeID, next.key
	}
	cache.mu.Unlock()
	return next, true
}

// prepareUnit tries a unit until it succeeds or fails for good: a temporary cause gets the launch
// schedule's attempts and waits, an unknown failure one more attempt, and a final cause none.
func (s *Server) prepareUnit(ctx context.Context, record *launchPreparationRecord, unit preparationUnit) (bool, *PreparationUnitFailure) {
	cache := s.preparationStore()
	previousUnknown := ""
	for attempt := 1; ; attempt++ {
		cached, failure := s.prepareAttempt(ctx, record, unit)
		if ctx.Err() != nil {
			return false, nil
		}
		if failure == nil {
			s.setRetrying(record, nil)
			return cached, nil
		}
		cause := launchevents.Cause(failure.Cause)
		maxAttempts, retry := 1, false
		switch {
		case launchevents.IsTemporaryCause(cause):
			maxAttempts = preparationMaxAttempts
			retry = attempt < maxAttempts
			failure.Terminal = false
		case cause == "" || cause == launchevents.CauseUnknown:
			// Retried once; the same failure twice is final, as for a launch.
			maxAttempts = 2
			normalized := launchevents.NormalizeMessage(failure.Message)
			if attempt == 1 {
				retry, previousUnknown = true, normalized
			} else {
				failure.Terminal = normalized == previousUnknown
			}
		default:
			failure.Terminal = launchevents.Verdict(launchevents.Reason(failure.Reason), cause)
		}
		if !retry {
			s.setRetrying(record, nil)
			return false, failure
		}
		wait := cache.retryWaits[min(attempt-1, len(cache.retryWaits)-1)]
		s.setRetrying(record, &preparationRetry{
			kind: unit.kind, agents: failure.Agents, reason: failure.Reason, cause: failure.Cause,
			attempt: attempt + 1, maxAttempts: maxAttempts, at: time.Now().Add(wait),
		})
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, nil
		case <-timer.C:
		}
	}
}

// prepareAttempt sends a unit to its node once, within the attempt's deadline. A stale-epoch
// refusal ran nothing and is sent again with a fresh stamp.
func (s *Server) prepareAttempt(ctx context.Context, record *launchPreparationRecord, unit preparationUnit) (bool, *PreparationUnitFailure) {
	cache := s.preparationStore()
	attemptCtx, cancel := context.WithTimeout(ctx, cache.attemptTimeout)
	defer cancel()
	agentSpec := protocol.AgentSpec{}
	if unit.kind == protocol.PrepareRuntimeAgentEnvironment {
		cache.mu.Lock()
		agentSpec = record.agents[unit.agents[0]].spec
		cache.mu.Unlock()
	}
	fail := func(reason launchevents.Reason, cause launchevents.Cause, message string) *PreparationUnitFailure {
		return s.unitFailure(record, unit, &protocol.PrepareFailure{Reason: string(reason), Cause: string(cause), Message: message})
	}
	for {
		cached, err := s.prepareOnNodeFor(attemptCtx, record, unit.nodeID, unit.kind, unitName(unit), agentSpec, cache.attemptTimeout)
		if err == nil {
			return cached, nil
		}
		if ctx.Err() != nil {
			return false, nil
		}
		var nodeErr *nodePrepareError
		switch {
		case errors.As(err, &nodeErr) && nodeErr.failure == nil && nodeErr.text == staleEpochAnswer:
			timer := time.NewTimer(cache.staleEpochWait)
			select {
			case <-attemptCtx.Done():
				timer.Stop()
			case <-timer.C:
				continue
			}
			if ctx.Err() != nil {
				return false, nil
			}
			return false, fail(launchevents.ReasonNodeUnavailable, launchevents.CauseTimeout,
				"The machine didn't take the preparation in time")
		case errors.As(err, &nodeErr):
			failure := s.unitFailure(record, unit, nodeErr.classified())
			if lines, ok := s.storedUnitLines(ctx, record, unit); ok {
				failure.Lines = lines
			}
			return false, failure
		case errors.Is(err, errPrepareNoAnswer) || attemptCtx.Err() != nil:
			return false, fail(launchevents.ReasonNodeUnavailable, launchevents.CauseTimeout,
				fmt.Sprintf("The machine didn't answer within %s", cache.attemptTimeout))
		default:
			return false, fail(launchevents.ReasonNodeUnavailable, launchevents.CauseRuntimeUnreachable,
				launchevents.CutMessage(agentlog.Scrub(err.Error())))
		}
	}
}

// unitFailure is a node's failure as its unit's.
func (s *Server) unitFailure(record *launchPreparationRecord, unit preparationUnit, failure *protocol.PrepareFailure) *PreparationUnitFailure {
	agents := []PreparationUnitAgent{}
	if unit.kind == protocol.PrepareRuntimeAgentEnvironment {
		agents = s.unitAgents(record, unit)
	}
	return &PreparationUnitFailure{
		Kind: unit.kind, NodeID: unit.nodeID, EnvKey: envKeyOf(unit), Agents: agents,
		Reason: failure.Reason, Cause: failure.Cause, Terminal: failure.Terminal,
		Message: launchevents.CutMessage(failure.Message),
		Lines:   protocol.CapLines(failure.Lines, protocol.MaxPrepareLines, protocol.MaxPrepareLineBytes),
	}
}

func (s *Server) unitAgents(record *launchPreparationRecord, unit preparationUnit) []PreparationUnitAgent {
	cache := s.preparationStore()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	agents := make([]PreparationUnitAgent, 0, len(unit.agents))
	for _, i := range unit.agents {
		spec := record.agents[i].spec
		agents = append(agents, PreparationUnitAgent{AgentID: spec.ID, AgentName: spec.Name})
	}
	return agents
}

// unitName names a unit's file in the log store: python_runtime, or its environment key.
func unitName(unit preparationUnit) string {
	if key := envKeyOf(unit); key != "" {
		return key
	}
	return unit.kind
}

// storedUnitLines reads the lines of a unit's last attempt from the file its node wrote to the log
// store, capped as a node's answer is. A node without the store, or writing another one, wrote none
// here, and the node's answer stands.
func (s *Server) storedUnitLines(ctx context.Context, record *launchPreparationRecord, unit preparationUnit) ([]string, bool) {
	if s.logStore == nil {
		return nil, false
	}
	key, err := logstore.PreparationKey(record.response.ID, unit.nodeID, unitName(unit))
	if err != nil {
		return nil, false
	}
	lines, found, err := s.logStore.ReadText(ctx, key)
	if err != nil || !found {
		if err != nil {
			slog.Warn("Could not read a preparation unit's lines from the log store", "key", key, "error", err)
		}
		return nil, false
	}
	return protocol.CapLines(lines, protocol.MaxPrepareLines, protocol.MaxPrepareLineBytes), true
}

// envKeyOf is a unit's environment key without its node.
func envKeyOf(unit preparationUnit) string {
	if unit.key == "" {
		return ""
	}
	return strings.TrimPrefix(strings.TrimPrefix(unit.key, unit.nodeID), ":")
}

// recordUnitFailure lists a failed unit. The first final failure releases the placements, since
// the launch can't start; the run carries on for the cache.
func (s *Server) recordUnitFailure(record *launchPreparationRecord, failure PreparationUnitFailure) {
	cache := s.preparationStore()
	cache.mu.Lock()
	if record.response.Status != "queued" && record.response.Status != "preparing" {
		cache.mu.Unlock()
		return
	}
	record.failures = append(record.failures, failure)
	record.response.FailedUnits++
	s.extendPreparationDeadlineLocked(record)
	release := failure.Terminal && !record.doomed
	if failure.Terminal {
		record.doomed = true
	}
	cache.mu.Unlock()
	if release {
		s.releasePreparationPlacements(record)
	}
}

func (s *Server) setRetrying(record *launchPreparationRecord, retry *preparationRetry) {
	cache := s.preparationStore()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	record.retrying = retry
}

// extendPreparationDeadlineLocked moves a running preparation's deadline to the TTL from now, up
// to its maximum age: a build may itself take 30 minutes, which a deadline fixed at creation
// can't fit with retries.
func (s *Server) extendPreparationDeadlineLocked(record *launchPreparationRecord) {
	cache := s.preparationStore()
	if record.response.Status != "queued" && record.response.Status != "preparing" {
		return
	}
	deadline := time.Now().UTC().Add(cache.idleTTL)
	if limit := record.createdAt.Add(cache.maxAge); deadline.After(limit) {
		deadline = limit
	}
	if !deadline.After(record.response.ExpiresAt) {
		return
	}
	record.response.ExpiresAt = deadline
	if record.expiry != nil {
		record.expiry.Reset(time.Until(deadline))
	}
}

func (s *Server) finalizeLaunchPreparation(record *launchPreparationRecord) {
	cache := s.preparationStore()
	cache.mu.Lock()
	if record.response.Status != "preparing" {
		cache.mu.Unlock()
		return
	}
	if len(record.failures) > 0 {
		record.response.Status = "failed"
		record.response.Phase = "complete"
		cache.mu.Unlock()
		s.releasePreparationPlacements(record)
		return
	}
	defer cache.mu.Unlock()
	expiresAt := time.Now().UTC().Add(cache.idleTTL)
	if !record.isLaunch() {
		// Nothing consumes it: the environments stay on disk, where a launch finds them by key.
		record.response.Status = "ready"
		record.response.Phase = "complete"
		record.response.ExpiresAt = expiresAt
		return
	}
	for _, agent := range record.agents {
		reserved, err := scheduler.GlobalPreparedPlacementMap.Reserve(scheduler.PreparedPlacement{
			PreparationID: record.response.ID, GuildID: record.guildID, AgentID: agent.spec.ID,
			NodeID: agent.nodeID, Capacity: scheduler.RequestedCapacity(agent.spec), ExpiresAt: expiresAt,
		})
		if err != nil {
			// A refused reservation (this replica no longer leads) fails the preparation, which
			// the caller starts again on the new leader.
			record.response.Status = "failed"
			record.response.Phase = "complete"
			record.response.Error = &LaunchPreparationError{Code: "prepared_node_unavailable", Message: preparationFailureMessage("prepared_node_unavailable")}
			slog.Warn("launch preparation: reservation refused", "preparation_id", record.response.ID, "error", err)
			return
		}
		expiresAt = reserved.ExpiresAt
	}
	record.response.Status = "ready"
	record.response.Phase = "complete"
	record.response.ExpiresAt = expiresAt
}

func preparationFailureCode(err error, fallback string) string {
	var setupError *launchPreparationSetupError
	if errors.As(err, &setupError) {
		return setupError.code
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "preparation_expired"
	}
	if errors.Is(err, context.Canceled) {
		return "preparation_canceled"
	}
	return fallback
}

// waitForStamp waits for the leader to read the node's record, as a dispatch does: a server that
// has only just started reads its built-in node's first record a poll later. A node with no record
// for a whole lease holds no lease, and its preparation fails.
func waitForStamp(ctx context.Context, d LeaderDecisions, nodeID string, wait time.Duration) (protocol.CommandStamp, error) {
	deadline := time.Now().Add(wait)
	for {
		if stamp, ok := d.Stamp(nodeID); ok {
			return stamp, nil
		}
		if time.Now().After(deadline) {
			return protocol.CommandStamp{}, fmt.Errorf("no record of node %s has been read", nodeID)
		}
		select {
		case <-ctx.Done():
			return protocol.CommandStamp{}, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// errPrepareNoAnswer is a node that didn't answer a prepare command in time.
var errPrepareNoAnswer = errors.New("runtime preparation timed out")

// nodePrepareError is a node's refusal of a prepare command. Its text is the node's error, as
// before; failure is the node's classification, absent from a node built before it.
type nodePrepareError struct {
	text    string
	failure *protocol.PrepareFailure
}

func (e *nodePrepareError) Error() string { return e.text }

// classified is the node's failure; an older node's text is unknown, scrubbed, and its lines.
func (e *nodePrepareError) classified() *protocol.PrepareFailure {
	if e.failure != nil {
		return e.failure
	}
	var lines []string
	for _, line := range strings.Split(strings.TrimRight(strings.ReplaceAll(e.text, "\r\n", "\n"), "\n"), "\n") {
		lines = append(lines, agentlog.Scrub(line))
	}
	lines = protocol.CapLines(lines, protocol.MaxPrepareLines, protocol.MaxPrepareLineBytes)
	message := ""
	for i := len(lines) - 1; i >= 0 && message == ""; i-- {
		message = strings.TrimSpace(lines[i])
	}
	return &protocol.PrepareFailure{
		Reason: string(launchevents.ReasonDependencyInstall), Cause: string(launchevents.CauseUnknown),
		Message: message, Lines: lines,
	}
}

// prepareOnNodeFor sends one prepare command and waits up to wait for the node's answer. The node
// writes the attempt's outcome to the log store under the preparation's id and the unit's name.
func (s *Server) prepareOnNodeFor(ctx context.Context, record *launchPreparationRecord, nodeID, kind, unit string, agentSpec protocol.AgentSpec, wait time.Duration) (bool, error) {
	requestID := "prepare-" + newLaunchPreparationID()
	payload, _ := json.Marshal(protocol.PrepareRuntimeRequest{
		RequestID: requestID, OrganizationID: record.orgID, GuildID: record.guildID, Kind: kind, AgentSpec: agentSpec,
		PreparationID: record.response.ID, Unit: unit,
	})
	message := control.ControlMessageWrapper{Command: "prepare_runtime", Payload: payload}
	if s.decisions != nil {
		// A prepare is stamped from the node's latest record, as a spawn is.
		stamp, err := waitForStamp(ctx, s.decisions, nodeID, nodestate.LeaseTTL)
		if err != nil {
			return false, err
		}
		message.Stamp = &stamp
	}
	wrapper, _ := json.Marshal(message)
	if err := s.preparationControl.Push(ctx, scheduler.NodeControlTopic(nodeID), wrapper); err != nil {
		return false, err
	}
	response, err := s.preparationControl.WaitResponse(ctx, requestID, wait)
	if err != nil {
		return false, err
	}
	if len(response) == 0 {
		return false, errPrepareNoAnswer
	}
	var result protocol.PrepareRuntimeResponse
	if err := json.Unmarshal(response, &result); err != nil {
		return false, err
	}
	if !result.Success {
		if result.Error == "" {
			result.Error = "worker rejected runtime preparation"
		}
		return false, &nodePrepareError{text: result.Error, failure: result.Failure}
	}
	return result.Cached, nil
}

func (s *Server) updatePreparation(record *launchPreparationRecord, update func(*LaunchPreparationResponse)) {
	cache := s.preparationStore()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if current := cache.records[record.response.ID]; current != nil &&
		(current.response.Status == "queued" || current.response.Status == "preparing") {
		update(&current.response)
	}
}

func (s *Server) completePreparationUnit(record *launchPreparationRecord, cached bool) {
	cache := s.preparationStore()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if current := cache.records[record.response.ID]; current == nil ||
		(current.response.Status != "queued" && current.response.Status != "preparing") {
		return
	}
	record.response.CompletedUnits++
	if cached {
		record.response.CachedUnits++
	}
	s.extendPreparationDeadlineLocked(record)
}

// launchPreparationSnapshot is the record's response, copied with its slices under the lock, since
// the run appends to them while it is encoded.
func (s *Server) launchPreparationSnapshot(record *launchPreparationRecord) LaunchPreparationResponse {
	cache := s.preparationStore()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return snapshotLocked(record, time.Now().UTC())
}

func snapshotLocked(record *launchPreparationRecord, now time.Time) LaunchPreparationResponse {
	response := record.response
	response.GeneratedAt = now
	running := response.Status == "queued" || response.Status == "preparing"
	if record.retrying != nil && running {
		retry := record.retrying
		response.Retrying = &PreparationRetrying{
			Kind: retry.kind, Agents: append([]PreparationUnitAgent{}, retry.agents...), Reason: retry.reason,
			Cause: retry.cause, Attempt: retry.attempt, MaxAttempts: retry.maxAttempts,
			RetryInS: max(0, int(math.Ceil(retry.at.Sub(now).Seconds()))),
		}
	}
	if response.Error != nil {
		copied := *response.Error
		response.Error = &copied
	} else if len(record.failures) > 0 && (running || response.Status == "failed") {
		response.Error = unitsError(record.failures, response.Status == "failed")
		capPreparationResponse(&response, maxPreparationResponseBytes)
	}
	return response
}

// unitsError summarises failed units: the first one's message, and terminal when every cause is
// final. Lines are sent only once the run has failed.
func unitsError(failures []PreparationUnitFailure, withLines bool) *LaunchPreparationError {
	code := "dependency_prepare_failed"
	terminal := true
	units := make([]PreparationUnitFailure, len(failures))
	for i, failure := range failures {
		units[i] = failure
		units[i].Agents = append([]PreparationUnitAgent{}, failure.Agents...)
		if withLines {
			units[i].Lines = append([]string(nil), failure.Lines...)
		} else {
			units[i].Lines = nil
		}
		if failure.Kind == protocol.PrepareRuntimePython {
			code = "python_download_failed"
		}
		terminal = terminal && failure.Terminal
	}
	return &LaunchPreparationError{Code: code, Message: failures[0].Message, Terminal: &terminal, Units: units}
}

// capPreparationResponse keeps the response within limit bytes of JSON, dropping the oldest lines
// of the largest units first.
func capPreparationResponse(response *LaunchPreparationResponse, limit int) {
	if response.Error == nil {
		return
	}
	data, err := json.Marshal(response)
	if err != nil || len(data) <= limit {
		return
	}
	units := response.Error.Units
	sizes := make([]int, len(units))
	lineSize := func(line string) int {
		encoded, _ := json.Marshal(line)
		return len(encoded) + 1
	}
	for i, unit := range units {
		for _, line := range unit.Lines {
			sizes[i] += lineSize(line)
		}
	}
	size := len(data)
	for size > limit {
		largest := -1
		for i := range units {
			if len(units[i].Lines) > 0 && (largest < 0 || sizes[i] > sizes[largest]) {
				largest = i
			}
		}
		if largest < 0 {
			return
		}
		dropped := lineSize(units[largest].Lines[0])
		units[largest].Lines = units[largest].Lines[1:]
		sizes[largest] -= dropped
		size -= dropped
	}
}

func preparationFailureMessage(code string) string {
	switch code {
	case "python_download_failed":
		return "Python runtime preparation failed."
	case "prepared_node_unavailable":
		return "No prepared worker is available."
	case "preparation_canceled":
		return "Launch preparation was canceled."
	case "preparation_expired":
		return "Launch preparation expired."
	default:
		return "Agent runtime preparation failed."
	}
}

// preparationErrorCodeLocked is a finished record's error code.
func preparationErrorCodeLocked(record *launchPreparationRecord) string {
	if record.response.Error != nil && record.response.Error.Code != "" {
		return record.response.Error.Code
	}
	if len(record.failures) > 0 {
		return unitsError(record.failures, false).Code
	}
	if record.response.Status == "canceled" {
		return "preparation_canceled"
	}
	return "dependency_prepare_failed"
}

func (s *Server) releasePreparationPlacements(record *launchPreparationRecord) {
	cache := s.preparationStore()
	cache.mu.Lock()
	if record.released {
		cache.mu.Unlock()
		return
	}
	record.released = true
	agents := append([]preparedAgent(nil), record.agents...)
	preparationID := record.response.ID
	cache.mu.Unlock()

	placements := scheduler.GlobalPreparedPlacementMap.RemovePreparation(preparationID)
	for _, value := range placements {
		scheduler.GlobalNodeRegistry.DeallocateCapacity(value.NodeID, value.Capacity)
	}
	if len(placements) == 0 {
		for _, agent := range agents {
			scheduler.GlobalNodeRegistry.DeallocateCapacity(agent.nodeID, scheduler.RequestedCapacity(agent.spec))
		}
	}
}

func (s *Server) handleGetLaunchPreparation() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cache := s.preparationStore()
		cache.mu.Lock()
		record := cache.records[r.PathValue("preparation_id")]
		if record == nil {
			cache.mu.Unlock()
			ReplyError(w, http.StatusNotFound, "launch preparation not found")
			return
		}
		if !launchPreparationIdentityMatches(r, record) {
			cache.mu.Unlock()
			ReplyError(w, http.StatusForbidden, "launch preparation belongs to another identity")
			return
		}
		now := time.Now().UTC()
		expired := !record.response.ExpiresAt.After(now)
		if expired {
			record.response.Status = "failed"
			record.response.Phase = "complete"
			record.response.Error = &LaunchPreparationError{Code: "preparation_expired", Message: "launch preparation expired"}
			if record.cancel != nil {
				record.cancel()
			}
		}
		response := snapshotLocked(record, now)
		cache.mu.Unlock()
		if expired {
			s.releasePreparationPlacements(record)
		}
		ReplyJSON(w, http.StatusOK, response)
	}
}

func (s *Server) handleCancelLaunchPreparation() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cache := s.preparationStore()
		cache.mu.Lock()
		record := cache.records[r.PathValue("preparation_id")]
		if record == nil {
			cache.mu.Unlock()
			ReplyError(w, http.StatusNotFound, "launch preparation not found")
			return
		}
		if !launchPreparationIdentityMatches(r, record) {
			cache.mu.Unlock()
			ReplyError(w, http.StatusForbidden, "launch preparation belongs to another identity")
			return
		}
		if !record.consumed && record.response.Status != "failed" && record.response.Status != "canceled" {
			record.response.Status = "canceled"
			record.response.Phase = "complete"
			record.response.Error = &LaunchPreparationError{Code: "preparation_canceled", Message: "launch preparation canceled"}
			if record.cancel != nil {
				record.cancel()
			}
		}
		cache.mu.Unlock()
		s.releasePreparationPlacements(record)
		w.WriteHeader(http.StatusNoContent)
	}
}

// launchPreparationIdentityMatches is who may read and cancel a preparation: a launch's, the user
// and organization that created it; an install's or an update's, any member of the organization it
// prepares for, since it prepares that organization's environments and holds no chat.
func launchPreparationIdentityMatches(r *http.Request, record *launchPreparationRecord) bool {
	userID := strings.TrimSpace(r.Header.Get("X-Forge-Effective-User"))
	orgID := strings.TrimSpace(r.Header.Get("X-Forge-Effective-Org"))
	orgMatches := orgID == "" || orgID == record.orgID
	if !record.isLaunch() {
		return orgMatches
	}
	return (userID == "" || userID == record.userID) && orgMatches
}

func (s *Server) validateLaunchPreparation(id string, req LaunchGuildFromBlueprintRequest, blueprintID, fingerprint string) (*launchPreparationRecord, string) {
	cache := s.preparationStore()
	cache.mu.Lock()
	record := cache.records[id]
	if record == nil || record.consumed {
		cache.mu.Unlock()
		return nil, "preparation_expired"
	}
	if !record.response.ExpiresAt.After(time.Now().UTC()) {
		if record.response.Status != "canceled" {
			record.response.Status = "failed"
			record.response.Phase = "complete"
			record.response.Error = &LaunchPreparationError{Code: "preparation_expired", Message: "launch preparation expired"}
		}
		code := "preparation_expired"
		if record.response.Status == "canceled" {
			code = "preparation_canceled"
		}
		cache.mu.Unlock()
		s.releasePreparationPlacements(record)
		return nil, code
	}
	if record.response.Status != "ready" {
		code := preparationErrorCodeLocked(record)
		if record.response.Status == "queued" || record.response.Status == "preparing" {
			record.response.Status = "failed"
			record.response.Phase = "complete"
			if record.response.Error == nil && len(record.failures) == 0 {
				record.response.Error = &LaunchPreparationError{Code: code, Message: preparationFailureMessage(code)}
			}
			if record.cancel != nil {
				record.cancel()
			}
		}
		cache.mu.Unlock()
		s.releasePreparationPlacements(record)
		return nil, code
	}
	if !record.isLaunch() || record.userID != req.UserID || record.orgID != req.OrgID || record.blueprintID != blueprintID || req.GuildID == nil || record.guildID != *req.GuildID || record.response.Fingerprint != fingerprint {
		cache.mu.Unlock()
		return nil, "dependency_prepare_failed"
	}
	agents := append([]preparedAgent(nil), record.agents...)
	cache.mu.Unlock()
	for _, agent := range agents {
		placement, found := scheduler.GlobalPreparedPlacementMap.Find(record.guildID, agent.spec.ID)
		if !found || placement.PreparationID != record.response.ID || placement.NodeID != agent.nodeID ||
			!scheduler.GlobalNodeRegistry.IsHealthy(agent.nodeID) {
			cache.mu.Lock()
			record.response.Status = "failed"
			record.response.Phase = "complete"
			record.response.Error = &LaunchPreparationError{Code: "prepared_node_unavailable", Message: "a prepared worker is unavailable"}
			cache.mu.Unlock()
			s.releasePreparationPlacements(record)
			return nil, "prepared_node_unavailable"
		}
	}
	return record, ""
}

func (s *Server) consumeLaunchPreparation(record *launchPreparationRecord) {
	cache := s.preparationStore()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if current := cache.records[record.response.ID]; current != nil {
		current.consumed = true
	}
}

func replyPreparationPrecondition(w http.ResponseWriter, code, message string) {
	ReplyJSON(w, http.StatusPreconditionFailed, map[string]interface{}{
		"detail":            message,
		"preparation_error": LaunchPreparationError{Code: code, Message: message},
	})
}
