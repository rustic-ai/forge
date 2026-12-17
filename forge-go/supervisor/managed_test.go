package supervisor

import "testing"

// TestManagedAgent_LaunchPIDSurvivesExit pins the invariant the spawn-response
// path relies on: ClearPID (called when a process exits) zeroes the live PID,
// but the launch PID remains readable so a short-lived agent's spawn response
// can still report the PID it launched instead of 0.
func TestManagedAgent_LaunchPIDSurvivesExit(t *testing.T) {
	m := NewManagedAgent("guild-1", "agent-1")

	m.SetPID(4242)
	if got := m.GetPID(); got != 4242 {
		t.Fatalf("GetPID after launch = %d, want 4242", got)
	}
	if got := m.GetLaunchPID(); got != 4242 {
		t.Fatalf("GetLaunchPID after launch = %d, want 4242", got)
	}

	// Process exits: the monitor clears the live PID.
	m.ClearPID()
	if got := m.GetPID(); got != 0 {
		t.Errorf("GetPID after exit = %d, want 0", got)
	}
	if got := m.GetLaunchPID(); got != 4242 {
		t.Errorf("GetLaunchPID after exit = %d, want 4242 (must survive exit)", got)
	}

	// A restart assigns a new PID; the launch PID tracks the latest launch.
	m.SetPID(5353)
	if got := m.GetLaunchPID(); got != 5353 {
		t.Errorf("GetLaunchPID after restart = %d, want 5353", got)
	}
}

// A fenced launch stays listed as fenced until the node receives a stop of it
// (agent-state-authority.md, "Fenced launches are silence, not crashes"): its exit, a restart or a
// failure found after the fence don't change it; only its stop does. A stopped launch stays
// stopped.
func TestManagedAgent_AFencedLaunchStaysFencedUntilItsStop(t *testing.T) {
	m := NewManagedAgent("g1", "a1")
	if !m.fence() {
		t.Fatal("a starting launch is fenced")
	}
	for _, s := range []AgentState{StateRunning, StateRestarting, StateStopped} {
		m.SetState(s)
	}
	m.Fail("crash_loop", "", "")
	if got := m.GetState(); got != StateFenced {
		t.Fatalf("state after the fence = %s, want fenced", got)
	}
	if !m.IsStopRequested() {
		t.Fatal("a fenced launch's restart loop is stopped")
	}
	m.MarkStopped()
	if got := m.GetState(); got != StateStopped {
		t.Fatalf("state after the stop = %s, want stopped", got)
	}
	m.SetState(StateRunning)
	if got := m.GetState(); got != StateStopped {
		t.Fatalf("a stopped launch stays stopped, got %s", got)
	}
}

// A launch enters failed only with its reason, so the inventory never lists a failure without
// one.
func TestManagedAgent_FailedOnlyWithItsReason(t *testing.T) {
	m := NewManagedAgent("g1", "a1")
	m.SetState(StateFailed)
	if got := m.GetState(); got == StateFailed {
		t.Fatal("SetState does not fail a launch; Fail does, with its reason")
	}
	m.Fail("agent_class_not_found", "", "")
	info := m.info()
	if info.State != StateFailed || info.Reason != "agent_class_not_found" {
		t.Fatalf("listed as %s (%q), want failed with its reason", info.State, info.Reason)
	}
}

// What a launch starts is recorded together with whether a stop or fence came first, so one of the
// two always sees the other: a fence while the PID is 0 can't miss the process that starts after.
func TestManagedAgent_StartedReportsAFenceThatCameFirst(t *testing.T) {
	m := NewManagedAgent("g1", "a1")
	if m.started(42, 42) {
		t.Fatal("no stop came first")
	}
	m2 := NewManagedAgent("g1", "a2")
	m2.fence()
	if !m2.started(43, 43) {
		t.Fatal("the fence came first: the launch kills what it started")
	}
}
