package mirror

import (
	"encoding/json/v2"
	"io"
	"net/http"
)

// handleHook receives one VS Code agent hook event, forwarded verbatim by
// the "hook" subcommand (its stdin payload becomes this request body),
// and feeds the event name and session id to the shutdown planner. The
// planner tracks which sessions are still running (any event
// other than Stop marks a session as running, Stop marks it as finished);
// the power-off countdown only starts when the last running session stops.
// The response also carries the mirror URL of the workspace the event
// belongs to (resolved from the request's source machine and the payload's
// cwd), so the caller can jump straight to it.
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
	m.log.Info("hook event", "name", ev.Name, "session", ev.SessionID)
	m.planner.HookEvent(ev.Name, ev.SessionID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, map[string]any{"ok": true, "mirror": m.hookMirrorURL(r, ev.Cwd)})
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
