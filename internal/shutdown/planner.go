package shutdown

import (
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/exp/collection/set"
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
//   - every tracked session has ended: each event carries a session_id
//     identifying its session, and (when the payload's cwd resolves to a
//     known workspace) the workspace URI it belongs to. Any event other
//     than Stop marks that session as running (it joins the tracked set),
//     Stop marks it as finished (it leaves the set). The grace countdown
//     starts only when the LAST running session ends — parallel sessions
//     all have to end.
//   - no session re-activates inside the grace window: any event other
//     than Stop cancels the pending countdown (re-checked when the timer
//     expires).
//
// A session whose VS Code window closes never delivers a Stop, so the
// mirror calls DropWorkspace for every workspace that no longer has a
// live window: a closed workspace ends its sessions exactly like a Stop
// does. Sessions whose workspace is unknown (the cwd matched no known
// workspace, or the payload carries none) can only be ended by their own
// Stop.
//
// A cancellation keeps the armed flag, so the next end (with every
// session finished again) still triggers the power-off.
//
// The planner is safe for concurrent use; HookEvent is called from the
// mirror server's HTTP handler goroutines and DropWorkspace from the
// publish loop.
type Planner struct {
	mu    sync.Mutex
	grace time.Duration
	armed bool
	// active maps every tracked (still running) session id to the workspace
	// URI it belongs to; "" when that workspace is unknown. The workspace is
	// what lets a closed window end its sessions (DropWorkspace).
	active    map[string]string
	timer     *time.Timer
	triggered atomic.Bool
	onTrigger func()
}

// NewPlanner creates a planner with the given grace window. onTrigger
// runs (on the timer's goroutine) exactly once, when the power-off
// conditions are met.
func NewPlanner(grace time.Duration, onTrigger func()) *Planner {
	return &Planner{grace: grace, onTrigger: onTrigger, active: map[string]string{}}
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
// empty on malformed payloads — such events cannot be tracked) and
// workspace the workspace URI it belongs to ("" when the payload's cwd
// matched no known workspace, which makes the session un-droppable by
// DropWorkspace).
//
// Every event other than Stop marks its session as running: it joins the
// tracked set and cancels any pending countdown. Stop marks the session as
// finished; when it was the last running session (the set is empty), the
// armed power-off countdown starts. SubagentStop is ignored entirely.
func (p *Planner) HookEvent(name, sessionID, workspace string) {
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
	// session is running — join the tracked set (when it carries an id)
	// and cancel any pending countdown. Armed stays.
	if sessionID != "" {
		p.active[sessionID] = workspace
	}
	p.stopTimer()
}

// DropWorkspace ends every tracked session of the given workspace and
// returns the session ids it dropped (nil when the workspace tracks
// nothing). A workspace whose window closed never delivers a Stop for its
// sessions, so this is the only way they leave the tracked set; when the
// last one goes the armed power-off countdown starts, exactly as a Stop
// would.
//
// The comparison is case-insensitive: the hook side reports the
// storage.json workspace URI, the mirror side the URI a live window
// reports for itself (see workspaces.SameURI).
func (p *Planner) DropWorkspace(workspace string) []string {
	if workspace == "" {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var dropped []string
	for id, ws := range p.active {
		if strings.EqualFold(ws, workspace) {
			dropped = append(dropped, id)
			delete(p.active, id)
		}
	}
	if len(dropped) == 0 {
		return nil
	}
	if p.armed && !p.triggered.Load() && len(p.active) == 0 {
		p.armTimer()
	}
	return dropped
}

// ActiveCounts returns the number of tracked (still running) sessions per
// workspace URI, keyed by the URI exactly as the planner stores it (the
// storage.json key format the hook side resolves). Sessions whose workspace
// is unknown (the "" bucket) are omitted — they belong to no workspace the
// workspaces page lists. The keys are case-folded so a caller matching them
// against a workspace list needs only a case-insensitive compare (the same
// SameURI semantics DropWorkspace uses).
func (p *Planner) ActiveCounts() map[string]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[string]int, len(p.active))
	for _, ws := range p.active {
		if ws == "" {
			continue
		}
		out[strings.ToLower(ws)]++
	}
	return out
}

// TrackedWorkspaces returns the distinct workspace URIs the tracked
// sessions belong to. Sessions whose workspace is unknown are omitted —
// they can never be dropped by workspace, so a caller watching for closed
// workspaces has nothing to check for them.
func (p *Planner) TrackedWorkspaces() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	seen := make(set.Set[string], len(p.active))
	out := make([]string, 0, len(p.active))
	for _, ws := range p.active {
		if ws == "" {
			continue
		}
		key := strings.ToLower(ws)
		if seen.Contains(key) {
			continue
		}
		seen.Insert(key)
		out = append(out, ws)
	}
	return out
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
