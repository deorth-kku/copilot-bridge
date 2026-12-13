package shutdown

import (
	"sync/atomic"
	"testing"
	"time"
)

// Fictional session IDs (fixtures must not contain real identifiers).
const (
	sessA = "session-a"
	sessB = "session-b"
)

// newTestPlanner builds a planner with a short grace window that counts
// trigger fires.
func newTestPlanner(t *testing.T, fires *atomic.Int32) *Planner {
	t.Helper()
	return NewPlanner(50*time.Millisecond, func() { fires.Add(1) })
}

// waitFires polls until the fire count reaches want (or the deadline).
func waitFires(t *testing.T, fires *atomic.Int32, want int32) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for fires.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %d fires, got %d", want, fires.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitNoFire lets the grace window (plus margin) elapse and asserts no
// NEW trigger fired since the baseline count.
func waitNoFire(t *testing.T, fires *atomic.Int32, baseline int32) {
	t.Helper()
	time.Sleep(150 * time.Millisecond)
	if n := fires.Load(); n != baseline {
		t.Fatalf("expected no new trigger (baseline %d), got %d", baseline, n)
	}
}

func TestPlannerArmStopFires(t *testing.T) {
	var fires atomic.Int32
	p := newTestPlanner(t, &fires)
	p.Arm()
	p.HookEvent("SessionStart", sessA)
	p.HookEvent("Stop", sessA)
	waitFires(t, &fires, 1)
}

func TestPlannerNotArmedDoesNotFire(t *testing.T) {
	var fires atomic.Int32
	p := newTestPlanner(t, &fires)
	p.HookEvent("SessionStart", sessA)
	p.HookEvent("Stop", sessA)
	waitNoFire(t, &fires, 0)
}

func TestPlannerMultiSessionFiresOnlyWhenAllStopped(t *testing.T) {
	var fires atomic.Int32
	p := newTestPlanner(t, &fires)
	p.Arm()
	p.HookEvent("SessionStart", sessA)
	p.HookEvent("SessionStart", sessB)
	p.HookEvent("PreToolUse", sessA)
	p.HookEvent("PostToolUse", sessB)
	// One of the two sessions finished: the other is still running, so
	// no countdown may start.
	p.HookEvent("Stop", sessA)
	waitNoFire(t, &fires, 0)
	// The last session finishes: the countdown starts and fires.
	p.HookEvent("Stop", sessB)
	waitFires(t, &fires, 1)
}

func TestPlannerReactivateInsideGraceCancelsButKeepsArmed(t *testing.T) {
	var fires atomic.Int32
	p := newTestPlanner(t, &fires)
	p.Arm()
	p.HookEvent("SessionStart", sessA)
	p.HookEvent("Stop", sessA)
	// The session re-activates inside the grace window (another prompt —
	// UserPromptSubmit is the resume signal, since SessionStart does not
	// refire): the pending shutdown is cancelled, the armed flag is kept.
	p.HookEvent("UserPromptSubmit", sessA)
	waitNoFire(t, &fires, 0)
	if !p.Armed() {
		t.Fatal("reactivation must not disarm the planner")
	}
	// It finishes again (no other session running): the countdown
	// restarts and triggers.
	p.HookEvent("Stop", sessA)
	waitFires(t, &fires, 1)
}

func TestPlannerStartInsideGraceCancelsButKeepsArmed(t *testing.T) {
	var fires atomic.Int32
	p := newTestPlanner(t, &fires)
	p.Arm()
	p.HookEvent("Stop", sessA)
	// A new task starts inside the grace window: the pending shutdown
	// is cancelled, but the armed flag is kept.
	p.HookEvent("SessionStart", sessA)
	waitNoFire(t, &fires, 0)
	if !p.Armed() {
		t.Fatal("start must not disarm the planner")
	}
	// The next stop (no following start) still triggers.
	p.HookEvent("Stop", sessA)
	waitFires(t, &fires, 1)
}

func TestPlannerDisarmCancels(t *testing.T) {
	var fires atomic.Int32
	p := newTestPlanner(t, &fires)
	p.Arm()
	p.HookEvent("SessionStart", sessA)
	p.HookEvent("Stop", sessA)
	p.Disarm()
	waitNoFire(t, &fires, 0)
	if p.Armed() {
		t.Fatal("disarm must clear the armed flag")
	}
}

func TestPlannerRepeatedStopsFireOnce(t *testing.T) {
	var fires atomic.Int32
	p := newTestPlanner(t, &fires)
	p.Arm()
	p.HookEvent("SessionStart", sessA)
	p.HookEvent("Stop", sessA)
	p.HookEvent("Stop", sessA)
	waitFires(t, &fires, 1)
	// Give a second (impossible) trigger a chance to happen.
	waitNoFire(t, &fires, 1)
}

func TestPlannerStopOfUntrackedSessionFiresWhenNothingRuns(t *testing.T) {
	var fires atomic.Int32
	p := newTestPlanner(t, &fires)
	p.Arm()
	// A Stop for a session the planner never saw (it started before the
	// bridge began tracking, or the payload carries no session_id):
	// nothing is tracked as running, so the countdown starts — the
	// single-session behaviour is preserved.
	p.HookEvent("Stop", sessA)
	waitFires(t, &fires, 1)
}

func TestPlannerOtherEventsDoNotStartCountdown(t *testing.T) {
	var fires atomic.Int32
	p := newTestPlanner(t, &fires)
	p.Arm()
	p.HookEvent("SessionStart", sessA)
	p.HookEvent("PreToolUse", sessA)
	p.HookEvent("PostToolUse", sessA)
	waitNoFire(t, &fires, 0)
}

func TestPlannerSubagentStopDoesNotRemoveParent(t *testing.T) {
	var fires atomic.Int32
	p := newTestPlanner(t, &fires)
	p.Arm()
	// Subagent events carry the PARENT session's session_id (VS Code's
	// subagent loop reuses the parent conversation's sessionId), so a
	// subagent finishing must NOT remove the still-running parent from
	// the active set.
	p.HookEvent("SessionStart", sessA)
	p.HookEvent("SessionStart", sessB)
	p.HookEvent("SubagentStart", sessA)
	p.HookEvent("SubagentStop", sessA)
	// Session B ends, but session A is still running: no power-off.
	p.HookEvent("Stop", sessB)
	waitNoFire(t, &fires, 0)
	// A ends: now the last session is gone.
	p.HookEvent("Stop", sessA)
	waitFires(t, &fires, 1)
}

func TestPlannerSubagentStopDoesNotCancelCountdown(t *testing.T) {
	var fires atomic.Int32
	p := newTestPlanner(t, &fires)
	p.Arm()
	p.HookEvent("SessionStart", sessA)
	p.HookEvent("Stop", sessA)
	// A subagent of the finished session reporting in during the pending
	// countdown changes nothing (a subagent finishing is not the end of
	// the user's task).
	p.HookEvent("SubagentStop", sessA)
	waitFires(t, &fires, 1)
}
