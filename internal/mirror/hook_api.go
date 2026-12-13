package mirror

import (
	"encoding/json/v2"
	"io"
	"net/http"
)

// handleHook receives one VS Code agent hook event, forwarded verbatim by
// the "hook" subcommand (its stdin payload becomes this request body),
// and feeds the event name, session id, and workspace to the shutdown
// planner. The planner tracks which sessions are still running (any event
// other than Stop marks a session as running, Stop marks it as finished);
// the power-off countdown only starts when the last running session stops,
// and a session also ends when its workspace's window closes (the publish
// loop drops those sessions — see pruneSessions). The response also
// carries the mirror URL of the workspace the event belongs to, so the
// caller can jump straight to it. The workspace is resolved ONCE and used
// for both: the resolution touches DNS and the ssh config.
func (m *Mirror) handleHook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	if m.planner == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.MarshalWrite(w, map[string]string{"err": "shutdown planner not configured"})
		return
	}
	var ev struct {
		Name      string `json:"hook_event_name"`
		SessionID string `json:"session_id"`
		Cwd       string `json:"cwd"`
	}
	if jerr := json.UnmarshalRead(io.LimitReader(r.Body, 1<<20), &ev); jerr != nil {
		// Not fatal: the hook subcommand always exits 0 anyway, but keep
		// the log useful.
		m.log.Warn("hook: bad payload", "err", jerr)
	}
	ws, matched := m.hookWorkspace(r, ev.Cwd)
	workspace := ""
	if matched {
		workspace = ws.URI
	}
	m.log.Info("hook event", "name", ev.Name, "session", ev.SessionID)
	m.planner.HookEvent(ev.Name, ev.SessionID, workspace)
	// The event may have changed the active-session set the workspaces page
	// shows per workspace: signal the publish loop to recompute and push the
	// list. Only when a workspaces tab is actually watching (the recompute
	// probes the live windows over CDP); the fallback tick covers the rest.
	if m.wsPageClients() > 0 {
		select {
		case m.wsRefresh <- struct{}{}:
		default:
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, map[string]any{"ok": true, "mirror": mirrorURLFor(r, ws, matched)})
}

// armReq is the browser -> server request to arm or disarm the power-off.
type armReq struct {
	Armed bool `json:"armed"`
}

// handleShutdownArm arms or disarms the "power off at the next task end"
// toggle and pushes the new state to the workspaces-page clients.
func (m *Mirror) handleShutdownArm(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	if m.planner == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.MarshalWrite(w, map[string]string{"err": "shutdown planner not configured"})
		return
	}
	var req armReq
	if err := json.UnmarshalRead(io.LimitReader(r.Body, 1<<20), &req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.MarshalWrite(w, map[string]string{"err": err.Error()})
		return
	}
	if req.Armed {
		m.planner.Arm()
	} else {
		m.planner.Disarm()
	}
	armed := m.planner.Armed()
	m.log.Info("power-off toggle", "armed", armed)
	m.pushShutdown(armed)
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, map[string]bool{"ok": true, "armed": armed})
}

// pushShutdown fans the armed state out to every connected
// workspaces-page client (the mirror page does not show the toggle).
// Non-blocking per client (sendTo drops for slow clients).
func (m *Mirror) pushShutdown(armed bool) {
	m.clients.All()(func(c *client, _ struct{}) bool {
		if c.wsPage {
			c.sendTo(shutdownMsg{Type: "shutdown", Armed: armed})
		}
		return true
	})
}
