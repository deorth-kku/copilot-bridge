package mirror

import (
	"strings"

	"golang.org/x/exp/collection/set"

	"copilot-bridge/internal/workspaces"
)

// sessMissBeforeDrop is how many consecutive observations must find no live
// window for a workspace before its sessions end. One miss is not evidence:
// cdp.WorkspaceURI returns "" on a failed probe, so a single CDP hiccup
// would otherwise look like every workspace having closed and power the
// machine off while the user is still working. The window-set signal and
// the 1s fallback tick are the observations, so a genuinely closed
// workspace is dropped about a second later.
const sessMissBeforeDrop = 2

// pruneSessions ends the sessions of every workspace that no longer has a
// live window. A closed window never delivers a Stop for its sessions, so
// without this they would stay tracked forever and the armed power-off
// would never fire again.
//
// It runs from the publish loop (the window-set signal and the fallback
// tick) and does nothing unless the power-off is armed and some tracked
// session belongs to a workspace — so no CDP probing happens while the
// feature is unused. Sessions whose workspace is unknown (the payload's
// cwd matched no known workspace) are never dropped here; only their own
// Stop ends them.
func (m *Mirror) pruneSessions() {
	if m.planner == nil || !m.planner.Armed() {
		return
	}
	tracked := m.planner.TrackedWorkspaces()
	if len(tracked) == 0 {
		return
	}
	m.pruneObservation(tracked, m.liveWorkspaces())
}

// pruneObservation applies ONE observation of the live window set: a tracked
// workspace with no live window counts up, and at sessMissBeforeDrop
// consecutive misses its sessions end. Split out from pruneSessions so the
// counter can be tested without racing the publish loop's tickers.
func (m *Mirror) pruneObservation(tracked []string, live map[string]string) {
	isLive := func(uri string) bool {
		for _, u := range live {
			if workspaces.SameURI(uri, u) {
				return true
			}
		}
		return false
	}
	seen := make(set.Set[string], len(tracked))
	for _, uri := range tracked {
		key := strings.ToLower(uri)
		seen.Insert(key)
		if isLive(uri) {
			delete(m.sessMiss, key)
			continue
		}
		m.sessMiss[key]++
		if m.sessMiss[key] < sessMissBeforeDrop {
			continue
		}
		delete(m.sessMiss, key)
		if dropped := m.planner.DropWorkspace(uri); len(dropped) > 0 {
			m.log.Info("shutdown: workspace closed, sessions ended",
				"uri", uri, "sessions", len(dropped))
		}
	}
	// Forget workspaces that are no longer tracked: a stale count would let
	// the next single miss end the sessions of a freshly started one.
	for key := range m.sessMiss {
		if !seen.Contains(key) {
			delete(m.sessMiss, key)
		}
	}
}
