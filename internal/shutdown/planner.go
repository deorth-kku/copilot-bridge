package shutdown

import (
	"sync"
	"sync/atomic"
	"time"
)

// subagentStop is the hook event name for a subagent finishing. It is
// ignored for session tracking: subagent hook events carry the PARENT
// session's session_id — VS Code's subagent loop reuses the parent
// conversation's sessionId (microsoft/vscode: extensions/copilot
// executionSubagentTool.ts + toolCallingLoop.ts + chatHookService.ts) —
// so removing on SubagentStop would drop the still-running parent from
// the active set and could power off while it runs.
const subagentStop = "SubagentStop"

// Planner decides when to power off the machine. It is fed VS Code agent
// hook events (SessionStart / Stop / PreToolUse / PostToolUse / ...) and
// fires onTrigger exactly once when all of the following hold:
//
//   - armed: the user asked for "power off at the end of the next task"
//   - every tracked session has stopped: each event carries a
//     session_id identifying its session; any event other than Stop
//     marks that session as running (it joins the active set), Stop marks
//     it as finished (it leaves the set). The grace countdown starts only
//     when the LAST running session stops — parallel sessions all have
//     to end.
//   - no session re-activates inside the grace window: any event other
//     than Stop cancels the pending countdown (re-checked when the timer
//     expires).
//
// A cancellation keeps the armed flag, so the next stop (with every
// session finished again) still triggers the power-off.
//
// The planner is safe for concurrent use; HookEvent is called from the
// mirror server's HTTP handler goroutines.
type Planner struct {
	mu        sync.Mutex
	grace     time.Duration
	armed     bool
	active    map[string]struct{} // session IDs of sessions still running
	timer     *time.Timer
	triggered atomic.Bool
	onTrigger func()
}

// NewPlanner creates a planner with the given grace window. onTrigger
// runs (on the timer's goroutine) exactly once, when the power-off
// conditions are met.
func NewPlanner(grace time.Duration, onTrigger func()) *Planner {
	return &Planner{grace: grace, onTrigger: onTrigger, active: map[string]struct{}{}}
}

// Arm enables the power-off once every tracked session has stopped.
func (p *Planner) Arm() {
	p.mu.Lock()
	p.armed = true
	p.mu.Unlock()
}

// Disarm disables the power-off and cancels any pending trigger.
func (p *Planner) Disarm() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.armed = false
	p.stopTimer()
}

// Armed reports whether a power-off has been requested.
func (p *Planner) Armed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.armed
}

// HookEvent feeds one hook event into the state machine. sessionID
// identifies the session the event belongs to (the payload's session_id;
// empty on malformed payloads — such events cannot be tracked).
//
// Every event other than Stop marks its session as running: it joins the
// active set and cancels any pending countdown. Stop marks the session as
// finished; when it was the last running session (the set is empty), the
// armed power-off countdown starts. SubagentStop is ignored entirely.
func (p *Planner) HookEvent(name, sessionID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if name == subagentStop {
		return
	}
	if name == "Stop" {
		delete(p.active, sessionID)
		// The last running session finished: (re)start the countdown.
		if p.armed && !p.triggered.Load() && len(p.active) == 0 {
			p.armTimer()
		}
		return
	}
	// Any other event (SessionStart, PreToolUse, PostToolUse, ...): the
	// session is running — join the active set (when it carries an id)
	// and cancel any pending countdown. Armed stays.
	if sessionID != "" {
		p.active[sessionID] = struct{}{}
	}
	p.stopTimer()
}

// armTimer (re)starts the grace timer. Called with p.mu held.
func (p *Planner) armTimer() {
	p.stopTimer()
	p.timer = time.AfterFunc(p.grace, p.fire)
}

// stopTimer cancels the pending timer, if any. Called with p.mu held.
func (p *Planner) stopTimer() {
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
}

// fire runs on the timer goroutine when the grace window elapses. It
// re-checks the conditions under the lock (a session may have re-joined
// the active set in the meantime) and invokes onTrigger at most once.
func (p *Planner) fire() {
	p.mu.Lock()
	if !p.armed || p.triggered.Load() || len(p.active) != 0 {
		p.stopTimer()
		p.mu.Unlock()
		return
	}
	p.triggered.Store(true)
	p.timer = nil
	fn := p.onTrigger
	p.mu.Unlock()
	if fn != nil {
		fn()
	}
}
