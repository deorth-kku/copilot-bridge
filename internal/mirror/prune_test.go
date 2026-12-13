package mirror

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"copilot-bridge/internal/cdp"
	"copilot-bridge/internal/shutdown"
)

// TestPruneObservationNeedsTwoMisses pins the guard against a transient CDP
// hiccup: cdp.WorkspaceURI answers "" on a failed probe, so one observation
// without a window must NOT end a session — the next one that sees the
// window resets the count.
func TestPruneObservationNeedsTwoMisses(t *testing.T) {
	uriA := "file:///c%3A/Users/user0/ws-a"
	planner := shutdown.NewPlanner(time.Second, nil)
	planner.Arm()
	planner.HookEvent("SessionStart", "session-a", uriA)
	m := &Mirror{log: discardLog(), planner: planner, sessMiss: map[string]int{}}
	tracked := []string{uriA}
	noWindows := map[string]string{}

	m.pruneObservation(tracked, noWindows)
	if got := planner.TrackedWorkspaces(); len(got) != 1 {
		t.Fatalf("one miss must not end the sessions, tracked = %v", got)
	}
	// The window is back: the count resets, so a later single miss is
	// still not enough.
	m.pruneObservation(tracked, map[string]string{"t1": uriA})
	m.pruneObservation(tracked, noWindows)
	if got := planner.TrackedWorkspaces(); len(got) != 1 {
		t.Fatalf("a miss after a recovery must not end the sessions, tracked = %v", got)
	}
	m.pruneObservation(tracked, noWindows)
	if got := planner.TrackedWorkspaces(); len(got) != 0 {
		t.Fatalf("two consecutive misses must end the sessions, tracked = %v", got)
	}
}

// TestPruneObservationForgetsUntrackedWorkspaces checks the counter cannot
// carry over: a workspace whose sessions ended normally must not leave a
// miss behind that would end a freshly started session on its first miss.
func TestPruneObservationForgetsUntrackedWorkspaces(t *testing.T) {
	uriA := "file:///c%3A/Users/user0/ws-a"
	planner := shutdown.NewPlanner(time.Second, nil)
	planner.Arm()
	planner.HookEvent("SessionStart", "session-a", uriA)
	planner.HookEvent("Stop", "session-a", uriA)
	// A stale count from before the session ended.
	m := &Mirror{log: discardLog(), planner: planner, sessMiss: map[string]int{strings.ToLower(uriA): 1}}

	// The session is gone, so the workspace is not tracked: the stale count
	// is forgotten and nothing is dropped.
	m.pruneObservation(nil, map[string]string{})
	if len(m.sessMiss) != 0 {
		t.Fatalf("stale miss counts must be forgotten, got %v", m.sessMiss)
	}
	// A new session in the same workspace survives one miss.
	planner.HookEvent("SessionStart", "session-b", uriA)
	m.pruneObservation([]string{uriA}, map[string]string{})
	if got := planner.TrackedWorkspaces(); len(got) != 1 {
		t.Fatalf("a fresh session must survive one miss, tracked = %v", got)
	}
}

// TestPruneSessionsEndsSessionsOfAClosedWorkspace runs the real publish loop
// against a mock VS Code: a window closing ends the sessions of its
// workspace (they never receive a Stop), the power-off waits for the LAST
// tracked session, and a session whose workspace is still open is kept.
func TestPruneSessionsEndsSessionsOfAClosedWorkspace(t *testing.T) {
	uriA := "file:///c%3A/Users/user0/ws-a"
	uriB := "file:///c%3A/Users/user0/ws-b"
	storage := writeStorage(t, `{
	  "profileAssociations": {
	    "workspaces": {
	      "`+uriA+`": "__default__profile__",
	      "`+uriB+`": "__default__profile__"
	    }
	  }
	}`)

	var fires atomic.Int32
	planner := shutdown.NewPlanner(50*time.Millisecond, func() { fires.Add(1) })
	planner.Arm()

	mock := newMockLiveCDP(t)
	mock.set(true, map[string]string{"t1": uriA, "t2": uriB})
	disc := cdp.NewDiscovery(strings.TrimPrefix(mock.url, "http://"), make(chan cdp.Event, 1), discardLog(), 50)
	disc.Poll = 20 * time.Millisecond
	addr := freeAddr(t)
	m := New(disc, discardLog(), addr, nil, "", storage, "", "")
	m.SetPlanner(planner)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go disc.Run(ctx)
	go m.Run(ctx)
	base := waitServer(t, addr)

	post := func(body string) {
		if code := postHook(t, base, body); code != http.StatusOK {
			t.Fatalf("POST /api/hook status = %d, want 200", code)
		}
	}
	// The hook requests come from loopback, so both cwds match local
	// workspaces.
	post(`{"hook_event_name":"SessionStart","session_id":"session-a","cwd":"C:\\Users\\user0\\ws-a"}`)
	post(`{"hook_event_name":"SessionStart","session_id":"session-b","cwd":"C:\\Users\\user0\\ws-b"}`)

	// Wait until discovery has attached t2 AND its workspace probe answers,
	// so the prune compares against a live set rather than a cold session.
	waitFor(t, "t2 workspace probe", func() bool {
		s := disc.SessionForID("t2")
		return s != nil && cdp.WorkspaceURI(s) == uriB
	})

	// t2's window closes: session-b must end with it, but session A is
	// still running, so no power-off may happen.
	mock.set(true, map[string]string{"t1": uriA})
	waitFor(t, "session-b dropped with its workspace", func() bool {
		ws := planner.TrackedWorkspaces()
		return len(ws) == 1 && ws[0] == uriA
	})
	time.Sleep(150 * time.Millisecond)
	if n := fires.Load(); n != 0 {
		t.Fatalf("a closed workspace must not power off while another session runs (fires = %d)", n)
	}

	// t1 closes too: the last tracked session is gone, so the armed
	// countdown starts and fires.
	mock.set(true, map[string]string{})
	waitFor(t, "power-off after the last workspace closed", func() bool { return fires.Load() == 1 })
}
