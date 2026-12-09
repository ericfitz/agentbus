# Session-key identity and Antigravity harness support (design)

Date: 2026-12-08.
Status: approved design (Eric, 2026-12-08; human decision), after his decisions on session-ID injection, in-place upgrade, and removing the withdrawn security machinery.
Related docs:
- [Antigravity research spike](2026-12-08-antigravity-research-spike.md)
- [Hook JSON analysis](2026-12-08-hook-json-analysis.md)
- [ADR 0035: session-key identity and workspace scoping](../../adr/0035-session-key-identity-and-workspace-scoping.md)
- [ADR 0036: Antigravity harness support](../../adr/0036-antigravity-harness-support.md)

## 1. Goals and non-goals

### Goals
1. **First-class multi-project parallel agents:** Keep the per-repository `./.local/agentbus.json` identity model so many agents can run at once across repositories, and several agents in one repository get distinct names (`repo`, `repo2`, …), whether they run in separate terminals, `tmux` panes, or multi-tab desktop and IDE apps.
2. **Replace PID-based session correlation with conversation-keyed correlation (`session_key`) plus workspace binding.** `harness_pid` / `harness_start` remain as the fallback for Grok Build, keyless callers, and agents started before the upgrade. `agentbus wait` keeps its process supervision (`watchHarness`, per-identity pidfiles).
3. **Add Google Antigravity support** (`agentbus install` / `agentbus uninstall --harness antigravity`), targeting the `agy` CLI first, on the shared `~/.gemini/config/` layout so Antigravity 2.0 (desktop) and Antigravity IDE reuse the same integration.
4. **In-place upgrade with no regression:** Claude Code, Codex, and Grok Build keep working, including agents that are already running when the binary is upgraded. Claude Code and Codex gain `session_key` continuity on resume, compaction, `/clear`, and subagents once restarted.

### Non-goals
- Bundling the `agentbus` binary inside an Antigravity plugin (distribution stays Homebrew / winget / Scoop / install scripts).
- Unifying hook stdout across harnesses into one JSON schema (incompatible; see [hook JSON analysis](2026-12-08-hook-json-analysis.md)).
- Editing Antigravity's terminal sandbox settings (`~/.gemini/antigravity-cli/settings.json`) during `agentbus install`.
- A coordinated drain-and-restart upgrade protocol (deferred to a GitHub issue; see section 3.1).

---

## 2. Configuration and trust model

`agentbus` runs locally under one logged-in OS user, with no daemon and no network listener. Every local agent acts with that user's identity. Names, DM channels, and conversation IDs are **routing and presentation keys**, not authenticated principals: any agent may choose a display name, select another project, or read and write any channel, by design. A conversation ID is public and sufficient to correlate a restart with its prior display name.

`agentbus` separates machine-level harness wiring from project-level identity (ADR 0029):
- **Machine-level wiring (`agentbus install`):** registers the `agentbus` MCP server, lifecycle hooks, and the `using-agentbus` skill once per machine (`~/.claude*`, `~/.codex*`, `~/.grok*`, `~/.gemini/config/*`). Holds no project names or channel lists.
- **Repository identity (`agentbus config` → `<repo>/.local/agentbus.json`):** lives in each git repository (gitignored) and holds `"identity"`, persistent chat and memory channels, tag subscriptions, and repo tags.

One rule from review stays: **repository-controlled free text (directory paths) is never placed in model instructions.** `SessionStart` injects only values with restricted character sets (the identity name, which passes agentbus name rules, and the validated `session_key`); the workspace path travels out-of-band through `hook_handoffs`.

---

## 3. Phase 1: conversation-keyed sessions and workspace binding

### 3.1 Schema 17, migrated in place (`internal/bus/schema.go`, `internal/bus/migrate.go`)

Bump `schemaVersion` from `16` to `17`. Every change is additive, so binaries on schema 16 that are already running keep working against a schema 17 database.

1. **`sessions` columns** (plain `ALTER TABLE` with defaults):
   ```sql
   ALTER TABLE sessions ADD COLUMN session_key TEXT NOT NULL DEFAULT '';
   ALTER TABLE sessions ADD COLUMN binding_epoch INTEGER NOT NULL DEFAULT 0;
   CREATE UNIQUE INDEX IF NOT EXISTS sessions_live_session_key
     ON sessions(session_key)
     WHERE session_key <> '' AND instr(sender, '/') = 0;
   ```
   The partial unique index allows at most one top-level row per non-empty `session_key`.
2. **`session_bindings`** (last bound identity, owner, and monotonic epoch per `session_key`, surviving clean exits; fences stale `restore()`):
   ```sql
   CREATE TABLE IF NOT EXISTS session_bindings (
     session_key TEXT PRIMARY KEY,
     sender TEXT NOT NULL,
     owner TEXT NOT NULL,
     binding_epoch INTEGER NOT NULL,
     updated_at INTEGER NOT NULL
   );
   CREATE INDEX IF NOT EXISTS session_bindings_updated_at ON session_bindings(updated_at);
   ```
3. **`hook_handoffs`** (short-lived handoff from a `SessionStart` hook to `register`, keyed by `session_key` so conversations sharing one process get separate rows; `harness_pid` / `harness_start` are plain columns used only to recognize `/clear` on single-conversation CLIs, section 3.3):
   ```sql
   CREATE TABLE IF NOT EXISTS hook_handoffs (
     session_key TEXT PRIMARY KEY,
     harness_pid INTEGER NOT NULL,
     harness_start INTEGER NOT NULL,
     authorized_root TEXT NOT NULL,
     rel_cwd TEXT NOT NULL DEFAULT '',
     suggested_name TEXT NOT NULL,
     source TEXT NOT NULL DEFAULT '',
     created_at INTEGER NOT NULL,
     expires_at INTEGER NOT NULL
   );
   CREATE INDEX IF NOT EXISTS hook_handoffs_harness ON hook_handoffs(harness_pid, harness_start);
   CREATE INDEX IF NOT EXISTS hook_handoffs_expires_at ON hook_handoffs(expires_at);
   ```
4. **`meta.min_compatible_schema`**: the lowest schema version whose binaries may keep using this database. Schema 17 sets it to `16`. From schema 17 on:
   - `Open()` accepts a database whose `user_version` is newer than the binary's `schemaVersion` when `min_compatible_schema <= schemaVersion`, instead of refusing every newer database.
   - A running process re-reads `min_compatible_schema` on its periodic maintenance or heartbeat path; if it exceeds its own `schemaVersion`, it stops serving and tells the agent to restart. (A future breaking migration raises the value; schema 17 does not.)
5. **In-place `16 → 17` migration:**
   - The first schema 17 binary to open the database migrates it. It takes `BEGIN IMMEDIATE`, re-reads `PRAGMA user_version` inside the transaction (a second opener sees `17` and commits nothing), applies the DDL, writes `min_compatible_schema`, and stamps `user_version = 17` in the same transaction. An interrupted migration rolls back completely.
   - There is **no drain check**: live schema 16 sessions do not block the migration.
   - The migration does **not** bump `reset_generation` and does not delete session rows. (`restore()` forgets a remembered row whenever `reset_generation` changes, `internal/bus/sessions.go:572`, so a bump would log out every running schema 16 agent whose lease lapses.)
   - **Mixed-version behavior:**
     - A schema 16 process already running keeps its row and its heartbeat. Its `Register()` and `restore()` INSERTs omit the new columns, which default to `session_key = ''` and `binding_epoch = 0`; keyless rows cannot collide with `sessions_live_session_key`.
     - A schema 16 binary *started* after the migration is refused at `Open()` (`internal/bus/bus.go:183`), because 1.23.x rejects any newer `user_version`. In practice, `brew upgrade` / `scoop update` replace the binary on disk, so new processes are schema 17.
   - **Deferred:** a coordinated upgrade (drain queues, pause database access, one participant migrates, the rest verify and restart themselves) is tracked as a GitHub issue. It can only apply from the schema change after 17, since 1.23.x has no coordination code.
6. **`Reset`, maintenance, and `sessionRow`:**
   - `(*Bus).Reset` (`internal/bus/admin.go:214`) clears `session_bindings` and `hook_handoffs`.
   - `maintenance.go` prunes `hook_handoffs` where `expires_at < now` (rows `register` never consumed), and `session_bindings` where `updated_at < now - cursor_idle_hours` and no live `sessions` row holds that `session_key`.
   - `sessionRow` (`internal/bus/sessions.go:503`) gains `sessionKey` and `bindingEpoch`.

### 3.2 `SessionStart` injection, hook handoff, and MCP parameters

- **CLI `SessionStart` (`agentbus identity` on Claude Code, Codex, and Antigravity top-level conversations):**
  - Validates `session_key`: 1–128 bytes of `[A-Za-z0-9_-]`. A key that fails produces today's keyless output (Claude Code, Codex) or nothing (Antigravity).
  - Resolves `authorized_root` from hook stdin: `workspacePaths[0]` when it is an ancestor of `cwd`, else the nearest enclosing `.git` root, else `cwd` (`filepath.EvalSymlinks`, must be a directory).
  - Resolves `suggested_name`: the identity bound to `session_key` (live row, or a free `session_bindings` entry); otherwise `repoconfig.Find(cwd)`'s `"identity"`, falling back to `homeAware(authorizedRoot)`. The name must pass the agentbus name rules; otherwise the hook falls back to the directory-derived default.
  - Upserts `hook_handoffs` for `session_key` with a 24-hour expiry, recording the current `(harness_pid, harness_start)`. A later `SessionStart` for the same key overwrites the row; `register` deletes the row when it consumes it, in the registration transaction (Eric, 2026-12-08: the model's first turn can come long after `SessionStart`).
  - **Pre-upgrade servers (Eric, 2026-12-08):** before injecting, the hook looks up the live row for its `(harness_pid, harness_start)`. If that row is keyless, the MCP server is a pre-upgrade 1.23.x process (which rejects `session_key` as an unknown property; schema 17 servers registering through a hook are keyed), so the hook emits today's keyless instruction and writes no handoff.
  - Injects the instruction with the name and key, built with `json.Marshal` where the harness wants JSON:
    > `Agentbus: call the register tool now with name "<suggested_name>" and session_key "<session_key>", and pass the "as" value it returns on every later Agentbus call. ...`
- **MCP `register` / `subscribe` / `unsubscribe` (`internal/mcpserver/server.go`):**
  - `registerIn` gains:
    - `Cwd string` (`json:"cwd,omitempty"`): explicit project directory, for callers without a hook handoff (validated as an existing absolute directory).
    - `SessionKey string` (`json:"session_key,omitempty"`): the conversation ID the hook injected (same validation as the hook).
  - Resolution order on a top-level `register` (`in.Parent == ""`):
    1. `in.SessionKey` set and an unexpired `hook_handoffs` row exists for it: consume (delete) the row and take `authorized_root`, `rel_cwd`, `source`, and (when `in.Name == ""`) the name from the row. `in.Cwd`, when set, overrides the root.
    2. `in.SessionKey` set without a handoff row: keyed registration with `in.Cwd`, else the directory this MCP process recorded for that `session_key` at an earlier `register` (Eric, 2026-12-09: a repeat register after a lapsed row must not move the session to another repository), else the server's startup `os.Getwd()`.
    3. No key (Grok Build, tests, TUI, manual callers, agents started before the upgrade): keyless mode, as today.
  - `subscribeIn` / `unsubscribeIn` accept optional `Cwd string`, defaulting to the project root recorded at `register` for `in.As` (falling back to `os.Getwd()`).

### 3.3 Registration state machine

All transitions run inside the registration `BEGIN IMMEDIATE` transaction after the existing sweep of expired rows (`heartbeat < cutoff`):

| Case | Condition | Behavior |
|---|---|---|
| **1. TUI names** | `name == cfg.TUIName` or `LiveTUISession(name)` | Refused with a `validation` error (ADR 0025 decisions 5 and 9). Keyed reclaim never touches `context == "tui"`. |
| **2. Same `session_key`, live row** (re-register, fast restart, crash) | `parent == ""`, `sessionKey != ""`, a live top-level non-TUI row has `session_key == sessionKey` | Reuse that row's `sender`, setting `owner = b.owner` and refreshing `context`, `heartbeat`, `registered_at`, `harness*`. Increment `binding_epoch` in `sessions` and `session_bindings`. A different `name` without `rename=true` is refused (ADR 0025 decision 8); with `rename=true`, rename and update `session_bindings`. |
| **3. Resume after clean exit or lease expiry** | `parent == ""`, `sessionKey != ""`, no live row has `sessionKey`, `session_bindings` has `(sessionKey, prevSender, prevEpoch)` | `suggested_name` already carries `prevSender` when free; insert under `b.owner` with `binding_epoch = prevEpoch + 1` and update `session_bindings`. |
| **4. `/clear` or `/new` on a single-conversation CLI** | `parent == ""`, `sessionKey != ""`, no live row has `sessionKey`, the harness is a single-conversation CLI (`claude`, `codex`, `agy`), and either the handoff's `source == "clear"` (Claude Code, Codex) or this process holds a live keyed top-level row whose key differs (`agy`, which sends no `source`) | Reuse `b.owner`'s top-level name, retire the predecessor key in `session_bindings` (bump its epoch, clear its owner), drop the predecessor row, and bind the new key with a fresh epoch. Other processes' conversations are untouched. |
| **5. Several conversations in one process** (desktop/IDE tabs) | `parent == ""`, `sessionKey != ""`, no live row has `sessionKey`, case 4 does not apply | Walk `base`, `base2`, … skipping rows held by other keys (even with `owner == b.owner`) and insert a distinct row (`repo-a` and `repo-b`, or `repo-a` and `repo-a2`), leaving sibling rows, cursors, and waits alone. |
| **6. Keyless** (Grok Build, pre-upgrade agents, TUI) | `sessionKey == ""` | ADR 0025 behavior unchanged: reuse the keyless row with `owner == b.owner`, decision 8 when `!rename`, stamp `harness_pid` / `harness_start`. A keyless register that reuses this process's own keyed top-level row sets its `session_key` to `''` and retires that key's `session_bindings` entry, so the row becomes an ordinary keyless row the harness-PID fallback can find (Eric, 2026-12-09). |
| **7. Subagent** | `parent != ""` | Unchanged (`parent/name`, `-2`, `-3` on collision). Never reads or writes `hook_handoffs` or `session_bindings`; never triggers reclaim or `/clear`. A subagent that omits `parent` without its own key hits decision 8. |

Whether `/clear` in Antigravity 2.0 or the IDE (one process, several conversations) can be told apart from a new tab is unverified; until it is, those clients use case 5 and the cleared conversation's row lapses when its tab's process exits. This is on the desktop/IDE check list in the research spike.

**Stale-owner fencing in `Heartbeat()` / `restore()` (`internal/bus/sessions.go:555`):** for a keyed `sessionRow`, `restore()` checks `reset_generation` and that `session_bindings` still matches `(sessionKey, b.owner, bindingEpoch)`:
```sql
INSERT INTO sessions(sender,context,owner,heartbeat,registered_at,harness,harness_version,harness_pid,harness_start,session_key,binding_epoch)
SELECT ?,?,?,?,?,?,?,?,?,?,?
WHERE coalesce((SELECT value FROM meta WHERE key='reset_generation'),0) = ?
  AND EXISTS (
    SELECT 1 FROM session_bindings
    WHERE session_key = ? AND owner = ? AND binding_epoch = ?
  )
ON CONFLICT(sender) DO NOTHING
```
If nothing is inserted because the binding moved on, `restore()` calls `b.forget(r.sender)`. Keyless rows keep today's `restore()` statement.

### 3.4 Workspace file edits (`internal/repoconfig/`, `internal/mcpserver/server.go`)

- `.local/agentbus.json` is found with the existing `repoconfig.Find` / `Load`, starting from the session's recorded project directory instead of the server's startup directory.
- `subscribe(persistent=true)` and `unsubscribe(persistent=true)` validate channel and tag names and locate the config file **before** changing either bus subscriptions or `.local/agentbus.json`, so a bad request changes neither.

### 3.5 Hook input and identity resolution (`internal/cli/`)

- Hooks read stdin with the existing reader pattern (`ReadHookCwd`, `internal/cli/park.go:95`): one JSON object decoded within the 500ms `hookInputWait` deadline, extended to decode the session and Antigravity fields. Diagnostics omit raw stdin, subjects, and DM bodies.
- **Resolution:**
  - **Claude Code and Codex:** resolve by `session_key` (`IdentityForSessionKey`). When no live row has that key, fall back to the harness-PID lookup (`IdentityForHarness(findHarness())`) **only if the row found is keyless**. This keeps `stop-hook`, `unpark`, and `subagent-hook` working for agents that were running before the upgrade.
  - **Antigravity:** strict; resolve only by `session_key`, with no PID or `cwd` fallback (there are no pre-upgrade Antigravity agents).
  - **Grok Build and manual shell use:** keep `IdentityForHarness(findHarness())` → `IdentityName(cwd)`.

### 3.6 Wait locking (`internal/cli/waitlock.go`, `internal/cli/wait.go`)

- `acquireWaitLock` stops scanning other identities' `*.pid` files by `rec.Harness == harness`, so two conversations sharing a harness process no longer kill each other's waits.
- Same-identity replacement (`waitPidfile(dataDir, as)`, exit 3) and `watchHarness` orphan cleanup (exit 4) stay.
- **Orphaned waits (replaces the issue #39 same-harness scan; Eric, 2026-12-08):** on its existing poll, a wait checks its identity's session row. When the row is held by a different harness (`harness_pid` / `harness_start` known on both sides and not matching), the wait exits 3 (replaced). When the row is missing on two consecutive polls (lapsed during sleep, renamed, forgotten), the wait exits 0 with a wake line (Eric, 2026-12-09), so the agent calls `receive`, which restores a lapsed row, and re-arms under its current name; a renamed identity's old wait is thereby gone. This works per conversation, so tabs sharing one process are unaffected.
- Protocol and skill text tell agents to pass `-as <your as>` to `agentbus wait` and `agentbus park` (matching `stop-hook`). Both keep working without `-as` (today's resolution), because agents started before the upgrade still follow the old protocol text.

---

## 4. Phase 2: Antigravity harness support

### 4.1 Harness table and detection (`internal/cli/harnesses.go`)

- Generalize `harness.dir` to `dirs []string` (helper `detectDirs()`) plus `configRoot string` (the deepest directory `removeEmptyParents` must never delete).
- Add a `hookFormat` enum (`hookFormatNested` for Claude Code, Codex, and Grok; `hookFormatAntigravity`).
- Generalize `claudeMCPPresent` to `jsonMCPPresent`: `command == "agentbus"`, `args == ["mcp"]`, and not `disabled`.

Antigravity table entry:
```go
{
    name: "antigravity", title: "Antigravity",
    dirs:       []string{".gemini/antigravity-cli", ".gemini/antigravity", ".gemini/antigravity-ide"},
    configRoot: ".gemini/config",
    mcp: mcpSpec{
        cli:        "agy",
        remove:     []string{"mcp", "remove", "agentbus"},
        add:        []string{"mcp", "add", "agentbus", "--", "agentbus", "mcp"},
        snippet:    `{ "mcpServers": { "agentbus": { "command": "agentbus", "args": ["mcp"] } } }` + " in ~/.gemini/config/mcp_config.json",
        configFile: ".gemini/config/mcp_config.json",
        present:    jsonMCPPresent,
    },
    hookFile:   ".gemini/config/hooks.json",
    hookFormat: hookFormatAntigravity,
    hooks: []hookSpec{
        {"SessionStart", "agentbus identity -format antigravity", ""},
        {"PreInvocation", "agentbus unpark -format antigravity", ""},
        {"Stop", "agentbus stop-hook -format antigravity", ""},
    },
    files: []fileSpec{
        {".gemini/config/" + skillPath, skillMD},
    },
    notes: []string{
        "Antigravity's terminal sandbox settings are left untouched (MCP tools and all hooks run outside the sandbox). For optional shell commands (agentbus wait/park/config) under the sandbox, approve BypassSandbox when prompted or allow ~/.config/agentbus and ~/.local/share/agentbus in ~/.gemini/antigravity-cli/settings.json (see docs/install.md).",
    },
}
```

### 4.2 Install and uninstall (`internal/cli/init.go`, `internal/cli/uninstall.go`)

- **Files:** create `~/.gemini/config` if missing (`0755`). Reads, `.bak` backups (`0600`, as for the other harnesses, `internal/cli/init.go:250`), and writes follow the existing install code paths. `removeEmptyParents` stops at `configRoot` and never deletes `~/.gemini/config` or `~/.gemini`.
- **Exact handler matching and type validation:**
  - Check that top-level `hooks.json` is a JSON object, that `root["agentbus"]` (when present) is an object, and that each managed event (`SessionStart`, `PreInvocation`, `Stop`) under it (when present) is an array of objects. Abort with an error naming the file otherwise.
  - A handler is ours **only** when `command == hk.command` (exact equality) and `type` is `"command"` or omitted.
  - Preserve unrecognized keys on `"agentbus"` (such as `"enabled": false`), unrelated handlers, and other top-level hook groups.
  - `uninstall` removes only exactly matched handlers; it deletes an event key only if it emptied it, and `"agentbus"` only if no keys remain; it skips the write when nothing changed.

### 4.3 Hook command adapters (`-format antigravity`)

Add `-format` (default `""`; accepted value `"antigravity"`) to `identity`, `stop-hook`, and `unpark`:

1. **`agentbus identity -format antigravity` (`SessionStart`):**
   - Requires `hookEventName == "SessionStart"`, non-empty `conversationId` and `rootConversationId`, and (top-level) a valid directory in `cwd` or `workspacePaths[0]`. Anything else exits 0 with empty stdout and no state change.
   - **Top-level (`conversationId == rootConversationId`):** runs section 3.2 with `session_key = rootConversationId` and emits `{"injectSteps":[{"systemMessage":{"systemMessage":<instruction>}}]}` via `json.Marshal`.
   - **Subagent (`conversationId != rootConversationId`):** looks up `IdentityForSessionKey(rootConversationId)` and requires it to be live. Never touches `hook_handoffs`. If live, emits the ADR 0016 opt-in subagent note (naming the parent's `as`) in `injectSteps`; otherwise exits 0 with empty stdout.
2. **`agentbus stop-hook -format antigravity` (`Stop`):**
   - Requires `hookEventName == "Stop"` and non-empty `conversationId` and `rootConversationId`.
   - Exits 0 with empty stdout if the conversation is a subagent, if `continuationActive || executionNum > 0` (guards against `agy` 1.5.25 reporting `continuationActive: false`), if `terminationReason` is set and not `"NO_TOOL_CALL"`, or if `rootConversationId` has no live session.
   - With unseen messages or a stale-status nudge, emits `{"decision":"continue","reason":reason}` (counts and the wake instruction only; never message content or subjects).
3. **`agentbus unpark -format antigravity` (`PreInvocation`):**
   - Requires `hookEventName == "PreInvocation"` and non-empty `conversationId` and `rootConversationId`.
   - Exits 0 with empty stdout and no state change for a subagent, when `invocationNum != 0`, or when `rootConversationId` has no live session.
   - Otherwise unparks the bound identity silently and exits 0.

---

## 5. Properties

| Property | How the design provides it |
|---|---|
| **No repository paths in model instructions** | `SessionStart` injects only the validated name and `session_key`; paths go through `hook_handoffs`. |
| **Tabs sharing one process route independently** | `hook_handoffs` and sessions are keyed by `session_key`; waits no longer kill other identities by harness PID. |
| **Stale-owner fencing** | `binding_epoch` in `session_bindings` and `sessionRow` stops a sleeping old owner from resurrecting a row after transfer or `/clear`. |
| **In-place upgrade** | Additive schema 17 migration in one transaction, no drain, no `reset_generation` bump; running schema 16 agents keep working keyless; Claude Code and Codex hooks fall back to the harness PID for keyless rows; `min_compatible_schema` prepares later breaking changes. |
| **Validate before mutate** | Persistent subscribe/unsubscribe and installer edits validate names and JSON types before writing anything. |
| **Safe installer** | Never edits `settings.json`; exact handler matching; preserves disabled and unrecognized entries; `0600` backups; never deletes `~/.gemini/config`. |
| **No message content in hook output** | `stop-hook` output and diagnostics carry counts and instructions only. |

---

## 6. Testing and verification

### Automated tests
- **Bus and migration (`internal/bus`):**
  - `16 → 17` migrates while a schema 16 handle holds a live session; that handle keeps heartbeating, and after its lease lapses `restore()` succeeds (no `reset_generation` change). A schema 16 handle with no row can `Register()` afterward and gets a keyless row that coexists with keyed rows. Two schema 17 openers serialize; an interrupted migration rolls back.
  - `Open()` accepts a newer `user_version` when `min_compatible_schema <= schemaVersion` and refuses it otherwise; a running process whose `schemaVersion < min_compatible_schema` stops serving with a restart message.
  - The partial unique index rejects a second top-level row for the same non-empty `session_key`.
  - Restart, resume, and reclaim: a matching key reclaims the prior name across a restart; a stale owner waking after transfer (even after the new owner exits) cannot resurrect its row; a clean exit followed by resume restores `repo2` from `session_bindings`; TUI rows are never reclaimed.
  - Tabs and `/clear`: two keys in one process on different repos (`repo-a`, `repo-b`) and on one repo (`repo-a`, `repo-a2`) coexist; `/clear` on a single-conversation CLI (by `source == "clear"`, and for `agy` by a new key from the same process) retires only the predecessor and keeps siblings' names, cursors, and waits; a subagent cannot write `session_bindings`.
  - Keyless registration (Grok Build) keeps `IdentityForHarness` behavior.
- **Workspace (`internal/mcpserver`):**
  - `register(session_key=…)` with a handoff resolves the repo identity and persistent channels even when `agentbus mcp`'s startup directory is `$HOME`; explicit `cwd` overrides the handoff root; persistent subscribe writes to the selected project's `.local/agentbus.json`; an invalid channel or tag changes neither the bus nor the file.
- **Hooks (`internal/cli`):**
  - `SessionStart` injects exactly the validated name and key; an invalid key gives keyless output (Claude Code, Codex) or nothing (Antigravity); a repo directory whose path contains instruction text produces the same injected text as a plain path.
  - Pre-upgrade fallback: with a keyless live row for the harness PID and an unknown key, Claude Code and Codex `stop-hook` and `unpark` still act on that row; with a keyed row they do not borrow it.
  - Antigravity: an unknown `rootConversationId` exits 0 with empty stdout; malformed payloads are rejected; `Stop` with `executionNum == 1` and `continuationActive == false` allows the stop; a `terminationReason` other than `"NO_TOOL_CALL"` allows the stop; `PreInvocation` with `invocationNum > 0` does nothing; a subagent gets the opt-in note on `SessionStart` only when its parent is live and is ignored on `Stop` and `PreInvocation`.
  - Diagnostics contain no raw stdin, subjects, or DM bodies.
- **Installer, waitlock, and golden files (`internal/cli`, `main_test.go`):**
  - `waitlock_test.go`: two waits for different identities sharing a harness PID do not kill each other; same-identity replacement and `watchHarness` exit 4 still work; `wait` and `park` without `-as` still resolve as today.
  - Antigravity install/uninstall: directory detection (no false positive on a bare `~/.gemini`), `jsonMCPPresent` rejects `disabled: true`, exact handler matching (a user wrapper script containing `agentbus identity` is kept), malformed group or event types abort cleanly, disabled and unrecognized entries are kept, `removeEmptyParents` stops at `~/.gemini/config`, `settings.json` is untouched, golden snapshots updated.

### Live checklist (`agy` CLI)
1. With agents on 1.23.x still running, upgrade the binary; confirm the first schema 17 open migrates, the running agents keep sending and receiving, and their `stop-hook` still wakes them.
2. `agentbus install --harness antigravity` (`settings.json` untouched; a second run changes nothing; `--dry-run`).
3. Start `agy` sessions in two repos (`repo-a`, `repo-b`) and a second one in `repo-a` (`repo-a2`); confirm the injected instruction names the right name and key, `register` picks up the handoff, channels and waits are independent, and the TUI `h` view shows `antigravity-client v1.0.0`.
4. Spawn a subagent with and without "use agentbus": opt-in registration under `parent`, refusal when it omits `parent`, and its `Stop` never blocks on the parent's messages.
5. `/clear` in `agy`: the predecessor binding retires, no leftover row, the name stays `repo-a` / `repo-a2`, siblings unaffected.
6. Exit and resume (`agy -r`): `session_bindings` restores the prior name.
7. `stop-hook` continuation fires once and does not loop on `executionNum == 1`.
8. `agentbus uninstall --harness antigravity` removes only the exact agentbus entries and keeps user hooks and `~/.gemini/config`; then reinstall.
