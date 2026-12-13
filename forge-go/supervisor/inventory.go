package supervisor

import (
	"context"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/launchevents"
)

// ManagedLaunchInfo is one launch a supervisor holds, as the node's inventory lists it
// (agent-state-authority.md, "Where the inventory comes from"). The supervisors' own tables are
// the ones that refuse a second launch, so the inventory can't disagree with what the node does.
type ManagedLaunchInfo struct {
	GuildID    string
	AgentID    string
	LaunchID   string
	Generation int64
	State      AgentState
	Reason     string // of a failed launch
	// Of a failed launch: its cause, verdict, message and fingerprint.
	Cause       launchevents.Cause
	Terminal    bool
	Message     string
	Fingerprint string
	PID         int
	Since       time.Time
}

// LaunchLister lists every launch a supervisor holds, leaving out stopped ones. A failed launch is
// listed with its reason, and a fenced one as fenced, until the node receives a stop of it.
type LaunchLister interface {
	ListManaged() []ManagedLaunchInfo
}

// Fencer kills every launch a supervisor holds, without the stop grace, and keeps each listed as
// fenced. A node fences when it could not renew its lease.
type Fencer interface {
	Fence(ctx context.Context)
}

// ListManaged lists what a supervisor holds; a supervisor that holds nothing lists nothing.
func ListManaged(sup AgentSupervisor) []ManagedLaunchInfo {
	if lister, ok := sup.(LaunchLister); ok {
		return lister.ListManaged()
	}
	return nil
}

// Fence fences a supervisor.
func Fence(ctx context.Context, sup AgentSupervisor) {
	if fencer, ok := sup.(Fencer); ok {
		fencer.Fence(ctx)
	}
}

// listManagedAgents lists the agents of a process-style table.
func listManagedAgents(mu *sync.RWMutex, agents map[string]*ManagedAgent) []ManagedLaunchInfo {
	mu.RLock()
	held := make([]*ManagedAgent, 0, len(agents))
	for _, agent := range agents {
		held = append(held, agent)
	}
	mu.RUnlock()
	out := make([]ManagedLaunchInfo, 0, len(held))
	for _, agent := range held {
		if info := agent.info(); info.State != StateStopped {
			out = append(out, info)
		}
	}
	return out
}

// fenceManagedAgents fences every live agent of a table, in parallel: each is marked fenced and
// its stop requested, so its restart loop leaves it fenced and writes no status, then kill ends
// what it runs. A launch that has started nothing yet is killed by the launch itself, which sees
// the fence when it records what it started.
func fenceManagedAgents(mu *sync.RWMutex, agents map[string]*ManagedAgent, kill func(*ManagedAgent)) {
	mu.RLock()
	held := make([]*ManagedAgent, 0, len(agents))
	for _, agent := range agents {
		held = append(held, agent)
	}
	mu.RUnlock()
	var wg sync.WaitGroup
	for _, agent := range held {
		if !agent.fence() {
			continue
		}
		wg.Add(1)
		go func(agent *ManagedAgent) {
			defer wg.Done()
			kill(agent)
		}(agent)
	}
	wg.Wait()
}

// killProcessTree kills a fenced agent's process tree without the stop grace.
func killProcessTree(agent *ManagedAgent, detach bool) {
	pid, pgid := agent.GetPID(), agent.GetProcessGroupID()
	if pid > 0 || pgid > 0 {
		_ = terminateProcessTreeWithTimeout(pid, pgid, detach, 0, fenceKillWait)
	}
}

// fenceKillWait bounds how long fencing waits for a killed process tree to go.
const fenceKillWait = 2 * time.Second

// heldLaunchState reports whether a launch in this state is held: one that is stopped, failed or
// fenced no longer runs, so a new launch of its agent may start.
func heldLaunchState(state AgentState) bool {
	return state != StateStopped && state != StateFailed && state != StateFenced
}
