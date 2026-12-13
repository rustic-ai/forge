package supervisor

import (
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/agentlog"
	"github.com/rustic-ai/forge/forge-go/launchevents"
)

type AgentState string

const (
	StateStarting   AgentState = "starting"
	StateRunning    AgentState = "running"
	StateStopped    AgentState = "stopped"
	StateRestarting AgentState = "restarting"
	StateFailed     AgentState = "failed"
	// StateFenced is a launch the node killed because it could not renew its lease. It stays
	// listed in the node's inventory until the node receives a stop of it, and writes no status.
	StateFenced AgentState = "fenced"
)

// ManagedAgent tracks the lifecycle, PID, and restart metrics for a specific agent.
type ManagedAgent struct {
	mu sync.RWMutex

	GuildID        string
	ID             string
	State          AgentState
	PID            int
	LaunchPID      int
	ProcessGroupID int
	RestartCount   int
	LastError      error

	// LaunchID is the launch this agent runs; LaunchFile its manifest and WorkDir the
	// directory its runner writes its launch result in.
	LaunchID   string
	LaunchFile string
	// Attempt is the placement attempt of the launch, recorded in the statuses it reports.
	Attempt int
	// Generation is the generation of the launch; every status it writes carries it.
	Generation int64
	WorkDir    string
	// containerID is the container a docker launch runs in.
	containerID string
	// messagingProps are the launch's messaging client properties, kept for a supervisor
	// that replaces the client (supervisor-zmq).
	messagingProps map[string]interface{}

	// failReason is the reason of a failed launch, listed with it in the node's inventory.
	failReason string
	// failCause and failMessage are the failed launch's cause and message, listed with it.
	failCause   launchevents.Cause
	failMessage string
	// stateSince is when the agent entered its current state.
	stateSince time.Time

	// Timestamps
	StartedAt  time.Time
	LastExitAt time.Time

	// Channels for coordinated shutdown
	stopCh chan struct{}
}

func NewManagedAgent(guildID, id string) *ManagedAgent {
	return &ManagedAgent{
		GuildID: guildID,
		ID:      id,
		State:   StateStarting,
		stopCh:  make(chan struct{}),
	}
}

// GetLaunchID returns the launch this agent runs.
func (m *ManagedAgent) GetLaunchID() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.LaunchID
}

// GetGeneration returns the generation of the launch this agent runs.
func (m *ManagedAgent) GetGeneration() int64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.Generation
}

// ended reports whether a launch in this state has ended: a stopped launch stays stopped, and a
// failed or fenced one stays as it is until the node receives its stop.
func ended(state AgentState) bool {
	return state == StateStopped || state == StateFailed || state == StateFenced
}

// SetState moves a live launch to state. It never ends one as failed (Fail does, with the reason)
// and never moves one that ended: a fenced launch stays listed as fenced until its stop
// (agent-state-authority.md, "Fenced launches are silence, not crashes").
func (m *ManagedAgent) SetState(state AgentState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ended(m.State) || state == StateFailed {
		return
	}
	m.setStateLocked(state)
}

func (m *ManagedAgent) setStateLocked(state AgentState) {
	m.State = state
	m.stateSince = time.Now().UTC()
	if ended(state) {
		// The launch's lines are kept for their retention from here.
		agentlog.Default.End(m.logKey())
	}
}

// logKey names this launch's lines in the node's book.
func (m *ManagedAgent) logKey() agentlog.Key {
	return agentlog.Key{GuildID: m.GuildID, AgentID: m.ID, LaunchID: m.LaunchID}
}

// MarkStopped is the stop's own transition, the one way out of failed and fenced.
func (m *ManagedAgent) MarkStopped() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.setStateLocked(StateStopped)
}

// Fail ends a live launch as failed, with its reason, in one step: the inventory never lists the
// failure without it.
func (m *ManagedAgent) Fail(reason launchevents.Reason, cause launchevents.Cause, message string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ended(m.State) {
		return
	}
	m.failReason, m.failCause, m.failMessage = string(reason), cause, message
	m.setStateLocked(StateFailed)
}

// fence marks a live launch fenced and requests its stop, so its restart loop ends and writes no
// status. It reports whether the launch was live.
func (m *ManagedAgent) fence() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ended(m.State) {
		return false
	}
	m.setStateLocked(StateFenced)
	m.requestStopLocked()
	return true
}

// started records the process a launch started and reports whether a stop or fence came first.
// The two are read and written under one lock, so either the stop sees the PID or the launch sees
// the stop, and kills what it started.
func (m *ManagedAgent) started(pid, processGroupID int) (stopped bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.setPIDLocked(pid)
	m.ProcessGroupID = processGroupID
	return m.stopRequestedLocked()
}

// startedContainer records the container a launch created and reports whether a stop or fence
// came first, as started does for a process.
func (m *ManagedAgent) startedContainer(containerID string) (stopped bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.containerID = containerID
	return m.stopRequestedLocked()
}

// markRunning moves a live launch to running, from now, and reports whether it is running: a launch
// stopped or fenced meanwhile is not.
func (m *ManagedAgent) markRunning() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ended(m.State) {
		return false
	}
	m.StartedAt = time.Now()
	m.setStateLocked(StateRunning)
	return true
}

// container is the container a docker launch runs in.
func (m *ManagedAgent) container() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.containerID
}

// info is the agent as the node's inventory lists it.
func (m *ManagedAgent) info() ManagedLaunchInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()
	since := m.stateSince
	if since.IsZero() {
		since = m.StartedAt.UTC()
	}
	info := ManagedLaunchInfo{
		GuildID: m.GuildID, AgentID: m.ID, LaunchID: m.LaunchID, Generation: m.Generation,
		State: m.State, PID: m.PID, Since: since,
	}
	if m.State == StateFailed {
		info.Reason = m.failReason
		info.Cause = m.failCause
		info.Message = launchevents.CutMessage(m.failMessage)
		reason := launchevents.Reason(m.failReason)
		info.Terminal = launchevents.Verdict(reason, m.failCause)
		info.Fingerprint = launchevents.Fingerprint(reason, m.failCause, m.failMessage)
	}
	return info
}

func (m *ManagedAgent) GetState() AgentState {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.State
}

func (m *ManagedAgent) SetPID(pid int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.setPIDLocked(pid)
}

func (m *ManagedAgent) setPIDLocked(pid int) {
	m.PID = pid
	if pid > 0 {
		// LaunchPID records the PID of the most recent launch and, unlike PID,
		// is not cleared when the process exits. It lets a spawn response report
		// the PID it launched even for a short-lived agent that has already
		// exited by the time the response is built.
		m.LaunchPID = pid
	}
	m.StartedAt = time.Now()
}

func (m *ManagedAgent) ClearPID() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.PID = 0
}

func (m *ManagedAgent) GetPID() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.PID
}

// GetLaunchPID returns the PID captured at the most recent launch. It remains
// valid after the process exits (until the next launch overwrites it).
func (m *ManagedAgent) GetLaunchPID() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.LaunchPID
}

func (m *ManagedAgent) SetProcessGroupID(processGroupID int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ProcessGroupID = processGroupID
}

func (m *ManagedAgent) GetProcessGroupID() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.ProcessGroupID
}

func (m *ManagedAgent) ClearProcessGroupID() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ProcessGroupID = 0
}

func (m *ManagedAgent) RequestStop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requestStopLocked()
}

func (m *ManagedAgent) requestStopLocked() {
	if !m.stopRequestedLocked() {
		close(m.stopCh)
	}
}

func (m *ManagedAgent) stopRequestedLocked() bool {
	select {
	case <-m.stopCh:
		return true
	default:
		return false
	}
}

func (m *ManagedAgent) IsStopRequested() bool {
	select {
	case <-m.stopCh:
		return true
	default:
		return false
	}
}

// setLastError records why the launch last stopped running.
func (m *ManagedAgent) setLastError(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.LastError = err
}

// failLaunch ends a launch as failed: the agent is failed with the reason, its manifest removed,
// and the error returned carries the reason for the caller to report.
func failLaunch(agent *ManagedAgent, reason launchevents.Reason, err error) error {
	reason = LaunchFailureReason(err, reason)
	cause := LaunchFailureCause(err)
	agent.setLastError(err)
	agent.Fail(reason, cause, err.Error())
	removeLaunchFile(agent.LaunchFile)
	return newLaunchErrorWith(reason, cause, err)
}
