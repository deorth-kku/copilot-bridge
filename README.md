# copilot-bridge

Watches VS Code Copilot chat inputs via CDP (port 9222) and pre-loads the selected model on the local llama.cpp server.

## How it works
- Polls `http://127.0.0.1:9222/json/version` until VS Code (started with
  `--remote-debugging-port=9222`) is reachable, then rescans `/json/list`
  every 2s for workbench page targets.
- Per window: page-level CDP WebSocket + injected versioned MutationObserver
  (50ms debounce) pushes `{input, model, effort, mode}` via a runtime binding.
- On every non-empty input event: looks up the model in the VS Code user
  `settings.json` (`oaicopilot.models`, loaded at startup and hot-reloaded
  on change). Only models whose `optimization` field is `llama.cpp` are
  pre-loaded; other values (openrouter, etc.) are remote API providers
  with no `/models/load` endpoint and are skipped.
- For a loadable model, sends
  `POST {server root}/models/load` with
  `{"model": "<id>"}` — the path is relative to the server ROOT
  (baseUrl `http://abc.com/v1` → `http://abc.com/models/load`).
- 30s per-model cooldown (timestamp refreshed when the request is sent).
- Load requests respect VS Code's `http.proxy` / `http.noProxy` settings
  (noProxy entries are host suffixes); with no proxy configured the
  client connects directly.
- Response handling: `400 "model is already running"` is treated as
  normal (model already loaded); `404 "File Not Found"` means the model
  is not on the server.
- Survives VS Code fully exiting and restarting (state machine:
  waiting → monitoring → disconnected → ...).

## Build
| platform | command | output |
|---|---|---|
| Windows | `.\build.ps1` | `copilot-bridge.exe` |
| Linux / macOS | `go build -trimpath -o copilot-bridge .` | `copilot-bridge` |

On Windows the exe is a console-free GUI process (`-H windowsgui`); on
Linux/macOS it's a normal binary you run in the background
(e.g. `nohup ./copilot-bridge &`). `build.ps1` runs
`go build -trimpath -ldflags "-H windowsgui" -o copilot-bridge.exe .`.

## Setup
Enable the CDP debugging port in VS Code (one-time):
1. Open the Command Palette (`Ctrl+Shift+P`) and run
   `Preferences: Configure Runtime Arguments` — this opens `argv.json`.
2. Add `"remote-debugging-port": "9222"` to the JSON object.
3. Restart VS Code.

(Alternatively, launch VS Code with `--remote-debugging-port=9222` on the CLI.)

## Flags
| flag | default | meaning |
|---|---|---|
| `-cdp` | `127.0.0.1:9222` | CDP HTTP address |
| `-settings` | VS Code user `settings.json` (see below) | settings file (hot-reloaded on change) |
| `-cooldown` | `30s` | per-model load cooldown |
| `-debounce` | `50ms` | page-side DOM-change debounce for the injected observers |
| `-log` | `<tempdir>/copilot-bridge/app.log` | log file |
| `-verbose` | `false` | debug-level logging |
| `-stop-grace` | `10s` | grace window after the last running session's `Stop` hook event before the armed power-off fires (see **Power off at task end**) |

Default `settings.json` location per platform:

| platform | path |
|---|---|
| Windows | `%APPDATA%\Code\User\settings.json` |
| Linux | `~/.config/Code/User/settings.json` |
| macOS | `~/Library/Application Support/Code/User/settings.json` |


## Workspaces page

`http://<host>:9527/workspaces` lists the known workspaces (from the
user `settings.json`'s globalStorage `storage.json`, hot-reloaded) with
the live open state overlaid from CDP probes (green dot = a live window
has it open). Clicking a closed row launches it through the `code` CLI;
clicking an open row jumps to its mirror.

Open rows carry a **close button** (✕). It closes the window through the
Chromium DevTools endpoint `PUT /json/close/<windowID>` — a graceful
close (no crash-recovery backup); the green dot disappears via the
WebSocket push when the window is gone. A workspace with running agent
sessions requires a second tap to confirm (the close kills the sessions;
the shutdown planner ends them via its window-closed detection).

## Power off at task end (hook subcommand)

Optional feature: ask the machine to power off after the next agent task
finishes. Arm it from the workspaces page
(`http://<host>:9527/workspaces`, the **下次任务结束时关机** button). The
bridge then powers the machine off when:

1. every tracked agent session has finished: sessions are tracked by
   their `session_id` and by the workspace their `cwd` resolved to — any
   hook event other than `Stop` marks a session as running, `Stop` marks
   it as finished, and the countdown starts only when the LAST running
   session ends (parallel sessions all have to end). A session whose VS
   Code window closes never delivers a `Stop`, so the bridge ends it once
   no live window reports its workspace any more (two consecutive
   observations, so a transient CDP probe failure cannot end it), and
2. no session re-activates within the grace window (`-stop-grace`,
   default 10s): any hook event other than `Stop` cancels the pending
   power-off. A new prompt in an already-started session arrives only as
   `UserPromptSubmit` (`SessionStart` fires on the session's first turn
   alone), so registering that event is what lets a resumed session
   cancel the countdown — even when the reply uses no tools.

A cancellation keeps the armed state, so the NEXT end (with every session
finished again) still powers off. Disarm the toggle any time to cancel.

A session whose `cwd` matches no known workspace (an unusual path, or a
remote machine the ssh config does not identify) cannot be ended by a
closed window — only its own `Stop` ends it.

### How it works
- The `hook` subcommand is registered as a VS Code agent hook for the
  `SessionStart`, `UserPromptSubmit`, `Stop`, `PreToolUse`, and
  `PostToolUse` events. VS Code writes the hook's JSON payload to the
  subcommand's stdin; it is forwarded verbatim to the bridge's
  `POST /api/hook` endpoint (the mirror web server, default
  `127.0.0.1:9527`).
- The bridge's shutdown planner tracks the armed state plus the set of
  running sessions (keyed by `session_id`, each mapped to the workspace
  its `cwd` resolved to). When the conditions above are met it cancels the
  main context (graceful shutdown of CDP and the web server), then powers
  off the machine.
- The publish loop ends the sessions of every workspace whose window
  closed, since a closed window never delivers a `Stop` for them. It only
  probes the live windows while the toggle is armed and some session is
  tracked, so an unused feature costs nothing.
- When `-ntfy-topic` is set, three events also push an ntfy.sh
  notification, each capped at 1500 characters and carrying the mirror
  URL returned by `/api/hook` as the notification's `Click` target, so
  tapping the phone notification opens the mirror of the workspace the
  task ran in. The push is independent of the bridge (a missing bridge
  still notifies, without the Click link):
  - `Stop`: the agent's last message (parsed from the session transcript,
    best effort) as the body.
  - `PreToolUse` of the ask-questions tool (`tool_name`
    `vscode_askQuestions`): the questions and their options as the body,
    so a phone notification arrives while the agent waits for an answer.
    `PreToolUse` fires for every tool; only this tool notifies, and the
    hook never writes to stdout (no `hookSpecificOutput`), so the tool
    call itself is unaffected.
  - `PostToolUse` of the task-complete tool (`tool_name`
    `task_complete`): the `summary` from the tool call arguments as the
    body.
- `PostToolUse` of `task_complete` always writes `{"continue":false}`
  with a `stopReason` to stdout, stopping the entire agent execution: VS
  Code's default is to return to the agent once more after
  `task_complete`, which is unnecessary — the tool call itself signals
  completion.
- **Auto-approval** (opt-in, via a config file): for a `PreToolUse`, the
  hook walks the config's `rules` in order and applies the first whose
  `match` glob matches the `tool_name`. A rule is either:
  - a **local policy** (`"policy": "allow" | "deny" | "ask"`) — decides
    directly with no model call, or
  - a **model rule** (`"server": "<name>"` + `"thresholds": [t1,t2]`) —
    asks the named llama.cpp `/v1/systemone` server a single `noul`
    question ("is this tool call safe?"), reads back the 0–1 `noul`
    probability, and maps it: `< t1` → `deny`, `< t2` → `ask`, else
    `allow`.
  The decision is written to stdout as
  `{"permissionDecision":"allow|deny|ask","permissionDecisionReason":"..."}`
  (the reason is always included; it is required for `deny`). An `ask`
  also pushes an ntfy notification (when `-ntfy-topic` is set) with the
  mirror URL as its Click target. A non-matching tool, or any model /
  config failure, leaves stdout empty so VS Code's own permission flow
  decides (fail-open). Disabled by default: with no `-approve-config` the
  hook never calls a model and never writes a decision.
- Power-off is Windows-only (`ExitWindowsEx(EWX_POWEROFF)`); on Linux /
  macOS it is a no-op.
- The subcommand always exits 0 (a missing bridge must never disrupt the
  agent); failures go to stderr and the app log.

### Install the hook
Create `shutdown.json` in the user-level hook folder with the ABSOLUTE
path to `copilot-bridge.exe`:

```json
{
  "hooks": {
    "SessionStart": [
      { "type": "command", "command": "C:\\Users\\user0\\copilot-bridge\\copilot-bridge.exe hook" }
    ],
    "UserPromptSubmit": [
      { "type": "command", "command": "C:\\Users\\user0\\copilot-bridge\\copilot-bridge.exe hook" }
    ],
    "Stop": [
      { "type": "command", "command": "C:\\Users\\user0\\copilot-bridge\\copilot-bridge.exe hook" }
    ],
    "PreToolUse": [
      { "type": "command", "command": "C:\\Users\\user0\\copilot-bridge\\copilot-bridge.exe hook" }
    ],
    "PostToolUse": [
      { "type": "command", "command": "C:\\Users\\user0\\copilot-bridge\\copilot-bridge.exe hook" }
    ]
  }
}
```

- Windows user-level hook folder: `%USERPROFILE%\.copilot\hooks\`.
- The command must be an absolute path — hooks run through a shell whose
  PATH may not include the exe's directory.
- The bridge must be running with the web server enabled (default
  `0.0.0.0:9527`) for hook events to reach it.
- Hook subcommand flags: `-bridge` (default `http://127.0.0.1:9527`) —
  the bridge HTTP address to forward events to; `-ntfy-topic` (default
  empty = no notification) — the ntfy.sh topic that receives the
  task-finished, question, and task-complete notifications (with the
  mirror URL as their Click link).
- Loop-guard flag: `-loop-guard` (default `0` = disabled) — on
  `PreToolUse`, when the last N tool call rounds recorded in the session
  transcript each contained the current call (same tool, same arguments)
  at least once, the call is denied and the model is told to vary the
  call instead of repeating it. The check runs before the auto-approval
  rules.
- Auto-approval flag: `-approve-config` (default empty = disabled) — the
  path to a JSON config file with two parts:
  - `servers` — named `/v1/systemone` endpoints, each with `model`, `url`,
    `key` (Bearer, optional), and `timeout` (a duration like `5s`;
    default 8s).
  - `rules` — an ordered list; the first rule whose `match` glob matches
    the tool name wins. Each rule is either a local
    `{"match": "<glob>", "policy": "allow|deny|ask"}` (no model) or a
    model rule `{"match": "<glob>", "server": "<name>", "thresholds":
    [t1,t2]}` with `0 <= t1 < t2 <= 1`.

  Example:
  ```json
  {
    "servers": {
      "server0": { "model": "modelname", "url": "https://test.com/v1/systemone", "key": "no-key", "timeout": "5s" }
    },
    "rules": [
      { "match": "vscode_*", "policy": "allow" },
      { "match": "mcp_*", "server": "server0", "thresholds": [0.1, 0.5] }
    ]
  }
  ```

## Testing
`go test ./internal/...` runs everything. The injected JavaScript is
covered in two layers (both skip cleanly when node is not on PATH):

- **Syntax** — every injected JS source is checked with `node --check`
  (`TestInjectedJSCompiles`, `TestPageHTMLInlineScriptsCompiles`).
- **Behavior** — 155 node:test unit tests run the real JS against a minimal
  DOM stub (`internal/jscheck/testdata/domstub.js`):
    - `internal/jscheck/testdata/cdp/*.test.js` (84): the page-global probe
      library (`js/probe_lib.js`), the extraction probes, the two injected
      IIFEs (initial snapshot, 50ms debounce, no stacking on re-injection,
      capture-phase scroll wakes), font data-URI rewriting, and image
      fetching.
    - `internal/jscheck/testdata/mirror/mirror_js.test.js` (65): the
      mirror page's inline client IIFE — WebSocket connect/reconnect,
      window-picker sync, versioned CSS/theme updates, incremental DOM
      patching (node identity preserved), popup placement (anchor-relative
      + viewport clamp), and mouse/keyboard/wheel input capture.
    - `internal/jscheck/testdata/mirror/workspaces_js.test.js` (6): the
      workspaces page client — WebSocket list rendering, row actions
      (jump-to-window / open), and the close button (direct close when
      idle, two-tap confirmation when sessions run).

The JS under test is committed source, not generated fixtures: the cdp
probe expressions live in `internal/cdp/js/` (the shared helpers are the
page-global probe library `js/probe_lib.js`, which the session evaluates
before any probe runs) and the mirror page assets in
`internal/mirror/static/`. The node:test files load those files directly
(via `jscheck/testdata/cdp/loadexpr.js`), so the suites always run against
the live committed sources. They are also runnable directly with node
(node 21+), with no Go prerequisite:

```sh
node --test internal/jscheck/testdata/cdp/*.test.js
node --test internal/jscheck/testdata/mirror/mirror_js.test.js
node --test internal/jscheck/testdata/mirror/workspaces_js.test.js
```

When adding a new injected JS source, create the file
(`internal/cdp/js/` or `internal/mirror/static/`), embed it in Go
(`//go:embed`), add it to `TestInjectedJSCompiles`, and — if it has
behavior — a node:test suite in `internal/jscheck/testdata/` registered in
the matching `TestJSUnit` file list. The mirror page's inline script is
extracted automatically by `pageScripts()` in
`internal/mirror/jsunit_test.go`.

## Caveats
- **Single instance only.** The CDP binding is a page global; a second
  running instance overrides the first one's binding.
- VS Code must expose the CDP port (see **Setup**); without it the tool
  stays in the waiting state.
- `settings.json` is hot-reloaded via fsnotify (debounced 150ms); a failed
  reload (e.g. invalid JSON) keeps the previous snapshot. No restart needed
  after editing it.
