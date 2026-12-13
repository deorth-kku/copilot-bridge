package shutdown

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Fictional session ids and workspace URIs (fixtures must not contain real
// identifiers).
const (
	sessA = "session-a"
	sessB = "session-b"
	wsA   = "file:///c%3A/Users/user0/ws-a"
	wsB   = "file:///c%3A/Users/user0/ws-b"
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
	p.HookEvent("SessionStart", sessA, wsA)
	p.HookEvent("Stop", sessA, wsA)
	waitFires(t, &fires, 1)
}

func TestPlannerNotArmedDoesNotFire(t *testing.T) {
	var fires atomic.Int32
	p := newTestPlanner(t, &fires)
	p.HookEvent("SessionStart", sessA, wsA)
	p.HookEvent("Stop", sessA, wsA)
	waitNoFire(t, &fires, 0)
}

func TestPlannerMultiSessionFiresOnlyWhenAllStopped(t *testing.T) {
	var fires atomic.Int32
	p := newTestPlanner(t, &fires)
	p.Arm()
	p.HookEvent("SessionStart", sessA, wsA)
	p.HookEvent("SessionStart", sessB, wsB)
	p.HookEvent("PreToolUse", sessA, wsA)
	p.HookEvent("PostToolUse", sessB, wsB)
	// One of the two sessions finished: the other is still running, so
	// no countdown may start.
	p.HookEvent("Stop", sessA, wsA)
	waitNoFire(t, &fires, 0)
	// The last session finishes: the countdown starts and fires.
	p.HookEvent("Stop", sessB, wsB)
	waitFires(t, &fires, 1)
}

func TestPlannerReactivateInsideGraceCancelsButKeepsArmed(t *testing.T) {
	var fires atomic.Int32
	p := newTestPlanner(t, &fires)
	p.Arm()
	p.HookEvent("SessionStart", sessA, wsA)
	p.HookEvent("Stop", sessA, wsA)
	// The session re-activates inside the grace window (another prompt —
	// UserPromptSubmit is the resume signal, since SessionStart does not
	// refire): the pending shutdown is cancelled, the armed flag is kept.
	p.HookEvent("UserPromptSubmit", sessA, wsA)
	waitNoFire(t, &fires, 0)
	if !p.Armed() {
		t.Fatal("reactivation must not disarm the planner")
	}
	// It finishes again (no other session running): the countdown
	// restarts and triggers.
	p.HookEvent("Stop", sessA, wsA)
	waitFires(t, &fires, 1)
}

func TestPlannerStartInsideGraceCancelsButKeepsArmed(t *testing.T) {
	var fires atomic.Int32
	p := newTestPlanner(t, &fires)
	p.Arm()
	p.HookEvent("Stop", sessA, wsA)
	// A new task starts inside the grace window: the pending shutdown
	// is cancelled, but the armed flag is kept.
	p.HookEvent("SessionStart", sessA, wsA)
	waitNoFire(t, &fires, 0)
	if !p.Armed() {
		t.Fatal("start must not disarm the planner")
	}
	// The next stop (no following start) still triggers.
	p.HookEvent("Stop", sessA, wsA)
	waitFires(t, &fires, 1)
}

func TestPlannerDisarmCancels(t *testing.T) {
	var fires atomic.Int32
	p := newTestPlanner(t, &fires)
	p.Arm()
	p.HookEvent("SessionStart", sessA, wsA)
	p.HookEvent("Stop", sessA, wsA)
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
	p.HookEvent("SessionStart", sessA, wsA)
	p.HookEvent("Stop", sessA, wsA)
	p.HookEvent("Stop", sessA, wsA)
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
	p.HookEvent("Stop", sessA, wsA)
	waitFires(t, &fires, 1)
}

func TestPlannerOtherEventsDoNotStartCountdown(t *testing.T) {
	var fires atomic.Int32
	p := newTestPlanner(t, &fires)
	p.Arm()
	p.HookEvent("SessionStart", sessA, wsA)
	p.HookEvent("PreToolUse", sessA, wsA)
	p.HookEvent("PostToolUse", sessA, wsA)
	waitNoFire(t, &fires, 0)
}

func TestPlannerSubagentStopDoesNotRemoveParent(t *testing.T) {
	var fires atomic.Int32
	p := newTestPlanner(t, &fires)
	p.Arm()
	// Subagent events carry the PARENT session's session_id (VS Code's
	// subagent loop reuses the parent conversation's sessionId), so a
	// subagent finishing must NOT remove the still-running parent from
	// the tracked set.
	p.HookEvent("SessionStart", sessA, wsA)
	p.HookEvent("SessionStart", sessB, wsB)
	p.HookEvent("SubagentStart", sessA, wsA)
	p.HookEvent("SubagentStop", sessA, wsA)
	// Session B ends, but session A is still running: no power-off.
	p.HookEvent("Stop", sessB, wsB)
	waitNoFire(t, &fires, 0)
	// A ends: now the last session is gone.
	p.HookEvent("Stop", sessA, wsA)
	waitFires(t, &fires, 1)
}

func TestPlannerSubagentStopDoesNotCancelCountdown(t *testing.T) {
	var fires atomic.Int32
	p := newTestPlanner(t, &fires)
	p.Arm()
	p.HookEvent("SessionStart", sessA, wsA)
	p.HookEvent("Stop", sessA, wsA)
	// A subagent of the finished session reporting in during the pending
	// countdown changes nothing (a subagent finishing is not the end of
	// the user's task).
	p.HookEvent("SubagentStop", sessA, wsA)
	waitFires(t, &fires, 1)
}

func TestPlannerDropWorkspaceEndsSessions(t *testing.T) {
	var fires atomic.Int32
	p := newTestPlanner(t, &fires)
	p.Arm()
	p.HookEvent("SessionStart", sessA, wsA)
	p.HookEvent("SessionStart", sessB, wsB)
	// The window of session A's workspace closes. A never gets a Stop, so
	// dropping the workspace is what ends it — but B is still running, so
	// no countdown may start.
	if dropped := p.DropWorkspace(wsA); len(dropped) != 1 || dropped[0] != sessA {
		t.Fatalf("DropWorkspace(wsA) = %v, want [%s]", dropped, sessA)
	}
	waitNoFire(t, &fires, 0)
	// The last workspace closes: the countdown starts and fires, exactly
	// as the last Stop would.
	p.DropWorkspace(wsB)
	waitFires(t, &fires, 1)
}

func TestPlannerDropWorkspaceIsCaseInsensitive(t *testing.T) {
	// The hook side reports the storage.json URI, the mirror side the URI
	// a live window reports for itself; they must compare the same way
	// workspaces.SameURI does.
	var fires atomic.Int32
	p := newTestPlanner(t, &fires)
	p.Arm()
	p.HookEvent("SessionStart", sessA, wsA)
	if dropped := p.DropWorkspace("file:///c%3a/users/user0/ws-a"); len(dropped) != 1 {
		t.Fatalf("DropWorkspace of a differently-cased URI = %v, want 1 drop", dropped)
	}
	waitFires(t, &fires, 1)
}

func TestPlannerDropWorkspaceOfUnknownWorkspaceDoesNothing(t *testing.T) {
	var fires atomic.Int32
	p := newTestPlanner(t, &fires)
	p.Arm()
	// A session whose cwd matched no known workspace can only be ended by
	// its own Stop.
	p.HookEvent("SessionStart", sessA, "")
	if dropped := p.DropWorkspace(""); dropped != nil {
		t.Fatalf("DropWorkspace(\"\") = %v, want nil", dropped)
	}
	if dropped := p.DropWorkspace(wsA); dropped != nil {
		t.Fatalf("DropWorkspace of an untracked workspace = %v, want nil", dropped)
	}
	waitNoFire(t, &fires, 0)
	p.HookEvent("Stop", sessA, "")
	waitFires(t, &fires, 1)
}

func TestPlannerDropWorkspaceKeepsArmedFlag(t *testing.T) {
	var fires atomic.Int32
	p := newTestPlanner(t, &fires)
	p.Arm()
	p.HookEvent("SessionStart", sessA, wsA)
	p.DropWorkspace(wsA)
	// Disarming is the only way to give up the power-off: a closed
	// workspace must not clear the armed flag.
	if !p.Armed() {
		t.Fatal("a closed workspace must not disarm the planner")
	}
	waitFires(t, &fires, 1)
}

func TestTrackedWorkspaces(t *testing.T) {
	p := newTestPlanner(t, &atomic.Int32{})
	p.HookEvent("SessionStart", sessA, wsA)
	p.HookEvent("SessionStart", sessB, wsA) // two sessions, one workspace
	p.HookEvent("SessionStart", "session-c", wsB)
	p.HookEvent("SessionStart", "session-d", "") // unknown workspace
	got := p.TrackedWorkspaces()
	if len(got) != 2 {
		t.Fatalf("TrackedWorkspaces() = %v, want the 2 distinct URIs", got)
	}
	seen := make(map[string]bool, len(got))
	for _, uri := range got {
		seen[uri] = true
	}
	if !seen[wsA] || !seen[wsB] {
		t.Fatalf("TrackedWorkspaces() = %v, want %s and %s", got, wsA, wsB)
	}
}

func TestPlannerActiveCounts(t *testing.T) {
	p := newTestPlanner(t, &atomic.Int32{})
	p.HookEvent("SessionStart", sessA, wsA)
	p.HookEvent("SessionStart", sessB, wsA) // two sessions, one workspace
	p.HookEvent("SessionStart", "session-c", wsB)
	p.HookEvent("SessionStart", "session-d", "") // unknown workspace: omitted
	got := p.ActiveCounts()
	if got[strings.ToLower(wsA)] != 2 {
		t.Fatalf("ActiveCounts()[wsA] = %d, want 2", got[strings.ToLower(wsA)])
	}
	if got[strings.ToLower(wsB)] != 1 {
		t.Fatalf("ActiveCounts()[wsB] = %d, want 1", got[strings.ToLower(wsB)])
	}
	if len(got) != 2 {
		t.Fatalf("ActiveCounts() = %v, want exactly the 2 known workspaces", got)
	}
	// A session that stops leaves its workspace's count.
	p.HookEvent("Stop", sessA, wsA)
	got = p.ActiveCounts()
	if got[strings.ToLower(wsA)] != 1 {
		t.Fatalf("ActiveCounts()[wsA] after one stop = %d, want 1", got[strings.ToLower(wsA)])
	}
	// Keys are case-folded so a caller can match them case-insensitively.
	if _, ok := got[strings.ToUpper(wsA)]; ok {
		t.Fatal("ActiveCounts keys must be case-folded, found an upper-case key")
	}
}
