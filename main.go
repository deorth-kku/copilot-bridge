// copilot-bridge: background GUI process that watches VS Code Copilot
// chat inputs via CDP and pre-loads the selected model on the local
// llama.cpp server.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/exp/collection/set"

	"copilot-bridge/internal/cdp"
	"copilot-bridge/internal/config"
	"copilot-bridge/internal/loader"
	"copilot-bridge/internal/mirror"
	"copilot-bridge/internal/shutdown"
)

func main() {
	// Subcommand dispatch before the daemon's flag parsing: "hook" is
	// invoked by VS Code agent hooks and has its own flag namespace
	// (it always exits; it never falls through to the daemon).
	if len(os.Args) > 1 && os.Args[1] == "hook" {
		runHookCommand(os.Args[2:])
	}

	cdpAddr := flag.String("cdp", "127.0.0.1:9222", "CDP HTTP address")
	settingsPath := flag.String("settings", defaultSettingsPath(), "path to VS Code settings.json")
	cooldown := flag.Duration("cooldown", 30*time.Second, "per-model load cooldown")
	debounce := flag.Duration("debounce", cdp.DefaultDebounce, "page-side DOM-change debounce for the injected observers")
	logPath := flag.String("log", defaultLogPath(), "log file path")
	verbose := flag.Bool("verbose", false, "enable debug logging")
	web := flag.String("web", "0.0.0.0:9527", "mirror web address (empty to disable)")
	pane := flag.String("pane", defaultPaneSelectors, "comma-separated candidate selectors for the Copilot pane root")
	window := flag.String("window", "", "mirror this window (title substring; empty = first window)")
	storagePath := flag.String("storage", defaultStoragePath(), "path to VS Code globalStorage storage.json (workspaces page)")
	codePath := flag.String("code", "", "path to the code CLI (empty = auto-detect; workspaces page)")
	sshConfig := flag.String("ssh-config", defaultSSHConfigPath(), "path to the SSH client config (the hook endpoint maps a remote request's source host to a machine; empty disables it)")
	stopGrace := flag.Duration("stop-grace", 10*time.Second, "grace window after the last running session's Stop hook event before the armed power-off fires (any hook event re-activating a session inside it cancels this pending power-off)")
	unloadOthers := flag.Bool("unload-others", false, "before loading a llama.cpp model, send /models/unload to every other llama.cpp model (default off)")
	flag.Parse()

	poweredOff, err := run(*cdpAddr, *settingsPath, *cooldown, *debounce, *logPath, *verbose, *web, *pane, *window, *storagePath, *codePath, *sshConfig, *stopGrace, *unloadOthers)
	if err != nil {
		// GUI builds have no console; the error is also in the log file
		// (if it could be opened).
		fmt.Fprintln(os.Stderr, err)
	} else if poweredOff {
		// The armed power-off trigger fired: the graceful shutdown above
		// already ran, now power off the machine (no-op off-Windows).
		if perr := shutdown.PowerOff(); perr != nil {
			fmt.Fprintln(os.Stderr, "power off:", perr)
		}
	}
}

// run returns poweredOff: true when the armed power-off trigger fired
// (the caller then powers off the machine after the graceful shutdown).
func run(cdpAddr, settingsPath string, cooldown, debounce time.Duration, logPath string, verbose bool, webAddr, paneSel, windowFilter, storagePath, codePath, sshConfigPath string, stopGrace time.Duration, unloadOthers bool) (bool, error) {
	if dir := filepath.Dir(logPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return false, fmt.Errorf("create log dir: %w", err)
		}
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return false, fmt.Errorf("open log file %s: %w", logPath, err)
	}
	defer f.Close()

	level := slog.LevelInfo
	if verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(f, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(log)

	// settings.json is loaded once up front, then hot-reloaded via fsnotify.
	// The current snapshot lives in an atomic pointer inside the Store, so
	// readers never take a lock.
	store, err := config.NewStore(settingsPath, log)
	if err != nil {
		return false, fmt.Errorf("load settings: %w", err)
	}
	log.Info("settings loaded", "path", settingsPath, "models", len(store.Load().Models))

	ctx, stop := signal.NotifyContext(context.Background(), signals...)
	defer stop()
	if err := store.Watch(ctx); err != nil {
		// Non-fatal: keep monitoring with the initial snapshot.
		log.Error("start settings watcher", "err", err)
	}

	// Armed power-off: the user arms it from the workspaces page
	// (POST /api/shutdown); the "hook" subcommand feeds hook events to the
	// mirror server (POST /api/hook), which drives the planner: every
	// session is tracked by its session_id, and the power-off
	// countdown starts only when the last running session stops. The
	// trigger cancels the main context (graceful shutdown of CDP and the
	// web server); run() then reports poweredOff and main() calls
	// shutdown.PowerOff() on the way out.
	poweredOff := atomic.Bool{}
	planner := shutdown.NewPlanner(stopGrace, func() {
		log.Warn("shutdown trigger fired: shutting down, will power off")
		poweredOff.Store(true)
		stop()
	})

	// The loader resolves the proxy per-request from the current atomic
	// snapshot, so http.proxy / http.noProxy changes hot-reload too.
	ld := loader.New(cooldown, log, store.ProxyFunc, unloadOthers)
	events := make(chan cdp.Event, 256)
	disc := cdp.NewDiscovery(cdpAddr, events, log, int(debounce.Milliseconds()))
	go disc.Run(ctx)

	// Optional: forward the Copilot pane to a browser page.
	if webAddr != "" {
		mir := mirror.New(disc, log, webAddr, splitSelectors(paneSel), windowFilter, storagePath, codePath, sshConfigPath)
		mir.SetPlanner(planner)
		go func() {
			if err := mir.Run(ctx); err != nil {
				log.Error("mirror server", "err", err)
			}
		}()
	}

	log.Info("monitoring", "cdp", cdpAddr, "cooldown", cooldown.String(), "debounce", debounce.String())

	for {
		select {
		case <-ctx.Done():
			log.Info("shutting down")
			return poweredOff.Load(), nil
		case ev := <-events:
			processEvent(ev, store, ld, log)
		}
	}
}

// processEvent handles one chat input event: skip empty input / missing
// model, look the model up in the settings table, then request a load
// (cooldown-gated inside the loader).
//
// Note: the attach-time startup snapshot (restored state from the previous
// session) is already filtered out per-session inside cdp.Session, so the
// first event that reaches here is real user input.
func processEvent(ev cdp.Event, store *config.Store, ld *loader.Loader, log *slog.Logger) {
	// Monaco inserts nbsp; normalize before the emptiness check.
	input := strings.TrimSpace(strings.ReplaceAll(ev.Input, "\u00a0", " "))

	if input == "" {
		log.Debug("skip: empty input", "window", ev.Window)
		return
	}
	if ev.Model == "" {
		log.Debug("skip: no model", "window", ev.Window)
		return
	}
	// Atomic read of the current settings snapshot (no lock).
	m, ok := store.Load().Models[ev.Model]
	if !ok {
		log.Warn("model not found in settings, skip", "model", ev.Model, "window", ev.Window)
		return
	}
	// Only llama.cpp-backed models are pre-loaded. The decision is taken
	// from the settings "optimization" field: other values (openrouter,
	// etc.) are remote API providers with no /models/load endpoint.
	if m.Optimization != "llama.cpp" {
		log.Debug("skip: not a llama.cpp model", "model", ev.Model, "optimization", m.Optimization, "window", ev.Window)
		return
	}
	log.Info("input event", "window", ev.Window, "model", ev.Model,
		"effort", ev.Effort, "mode", ev.Mode, "inputLen", len(input))
	// When the loader is configured to unload others, gather every other
	// llama.cpp server (deduped by BaseURL) so Load can query GET /models
	// on each to discover which models are actually loaded, then unload
	// those before loading this one.
	var others set.Set[string]
	if ld.UnloadOthers() {
		others = set.Set[string]{}
		for _, om := range store.Load().Models {
			if others.Contains(om.BaseURL) ||
				(om.ID == m.ID && om.BaseURL == m.BaseURL) ||
				om.Optimization != "llama.cpp" {
				continue
			}
			others.Insert(om.BaseURL)
		}
	}
	// Async: Load does a blocking HTTP POST (up to the client timeout).
	// A goroutine keeps the event loop responsive for all windows; the
	// mutex-gated cooldown inside the loader still dedupes concurrent
	// requests per model.
	go ld.Load(m, others)
}

// vscodeUserDir returns the VS Code user data directory for the current
// platform:
//   - Windows: %APPDATA%\Code\User
//   - Linux:   ~/.config/Code/User
//   - macOS:   ~/Library/Application Support/Code/User
func vscodeUserDir() string {
	if dir, err := os.UserConfigDir(); err == nil {
		return filepath.Join(dir, "Code", "User")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "Code", "User")
}

// defaultSettingsPath returns the VS Code user settings.json location
// (vscodeUserDir + settings.json).
func defaultSettingsPath() string {
	return filepath.Join(vscodeUserDir(), "settings.json")
}

// defaultLogPath returns the log file location in the platform temp dir,
// e.g. %TEMP%\copilot-bridge\app.log on Windows, /tmp/... on Linux,
// $TMPDIR/... on macOS.
func defaultLogPath() string {
	return filepath.Join(os.TempDir(), "copilot-bridge", "app.log")
}

// defaultHookLogPath returns the hook subcommand's log file location: the
// SAME folder as the service log (defaultLogPath) with a different name,
// e.g. %TEMP%\copilot-bridge\hook.log on Windows.
func defaultHookLogPath() string {
	return filepath.Join(filepath.Dir(defaultLogPath()), "hook.log")
}

// defaultStoragePath returns the VS Code user globalStorage storage.json
// location (vscodeUserDir + globalStorage/storage.json).
func defaultStoragePath() string {
	return filepath.Join(vscodeUserDir(), "globalStorage", "storage.json")
}

// defaultSSHConfigPath returns the SSH client config location
// (~/.ssh/config); "" when the home directory cannot be resolved.
func defaultSSHConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".ssh", "config")
}

// defaultPaneSelectors are the candidate Copilot pane root selectors, tried
// in priority order. The full chat pane container comes first: it spans both
// the chat-view title bar (back button / session title / sidebar toggle, so
// the mirror can navigate back to the session picker) and the agent-sessions
// list (the session-selection view shown when the user goes back), neither of
// which is inside .interactive-session. It must be high enough in the tree to
// include the .pane-body.chat-viewpane element itself: many workbench CSS
// rules (e.g. the title bar's display:flex) are scoped to the .chat-viewpane
// ancestor, which the mirror's #pane cannot supply on its own. The narrower
// chat-session and input selectors remain as fallbacks. Override with -pane
// if your VS Code version uses different markup.
const defaultPaneSelectors = ".pane.chat-viewpane-container,.pane-body.chat-viewpane,.voice-agent-controls-wrapper,.interactive-session,.chat-view-part,.chat-view,.chat-editor,.interactive-input-part,.chat-input-container"

// splitSelectors splits a comma-separated selector list, trimming blanks.
func splitSelectors(s string) []string {
	var out []string
	for p := range strings.SplitSeq(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
