# ADR 0035: session-key identity and workspace scoping

Status: Accepted (approved by Eric 2026-12-08, after `gpt-security-reviewer`'s revised review). Amends ADR 0014 (wait replacement), ADR 0017 (identity from harness process), ADR 0022 (restore row), and ADR 0025 (one top-level name per process).

## Context

`agentbus` runs locally under one OS user with no daemon or network listener; every local agent acts with that user's identity. Names, DM channels, and conversation IDs route and group messages; they are not security principals. Any agent may choose a display name, select another project, or read and write any channel, by design.

`agentbus` derives an agent's default identity from its repository (`.local/agentbus.json` or the directory name), so agents run in parallel across repositories and agents sharing one repository get distinct names (`repo`, `repo2`, …).

Two assumptions tie every session to OS process identity today:
1. **MCP server startup directory:** `agentbus mcp` calls `os.Getwd()` once to find `defaultContext` and `.local/agentbus.json`. This fails when the server starts outside the workspace (`$HOME`, a plugin directory) or serves several workspaces.
2. **Parent PID correlation (`procs.FindHarness`, ADR 0017):** hooks and `agentbus wait` find their session through the first non-shell ancestor PID (`harness_pid`, `harness_start`). This:
   - does not survive restarts or resumes (`--resume`, `agy -r`), which get a new PID;
   - bumps a fast crash-and-restart to `repo2`, because the dead process's `owner` still holds `repo` for the 30-second heartbeat window;
   - breaks when several conversations share one process (multi-chat desktop and IDE apps such as Antigravity 2.0 and Antigravity IDE): hooks check the wrong inbox and `acquireWaitLock` kills sibling waits.

Antigravity (`conversationId`, `rootConversationId`, `cwd`, `workspacePaths`), Claude Code (`session_id`, `cwd`, `source`), and Codex (`session_id`, `cwd`, `source`) already supply stable conversation IDs and workspace directories in hook stdin.

The full design is in [2026-12-08-session-key-and-antigravity-design.md](../superpowers/specs/2026-12-08-session-key-and-antigravity-design.md).

## Decision

### Human decisions (Eric, 2026-12-08)

1. **Correlate sessions by the harness conversation ID (`session_key`) plus workspace binding (Path B)**, so each conversation keeps its repo identity and `.local/agentbus.json` across parallel projects, restarts, resumes, and `/clear`.
2. **Keep `harness_pid` / `harness_start` as the fallback for Grok Build** (and other keyless callers), because Grok ignores `SessionStart` hook output and registers through a shell rule without a key.
3. **Keep `watchHarness` and per-identity `waitPidfile` supervision** in `agentbus wait` (exit 4 when the parent dies, exit 3 on same-identity replacement), and remove cross-identity wait killing by harness PID.
4. **Models learn their conversation ID from `SessionStart`:** the hook injects the validated `session_key` and the identity name (both restricted character sets) into the instruction, and the model passes `session_key` to `register`. The workspace path stays out of the instruction and travels through `hook_handoffs`, now keyed by `session_key` so tabs sharing one process get separate handoffs.
5. **Upgrade in place:** the schema 17 migration is additive and runs on first open with no drain check and no `reset_generation` bump; running schema 16 agents keep working as keyless sessions until restarted. A `min_compatible_schema` meta value lets later breaking changes tell running processes to restart. A coordinated drain-and-restart protocol is deferred to issue #66.
   Amended 2026-12-09 (ADR 0037): the drain-and-restart protocol is built (`agentbus upgrade`), and this release's `min_compatible_schema` is 17, so running schema 16 processes are not expected to keep working. The upgrade from 1.23.x is not coordinated: those binaries have no drain code.
6. **Drop the security machinery the revised review withdrew:** no `os.OpenRoot` confinement for workspace files, no special bounded stdin reader (hooks keep the existing reader and 500ms deadline), and no fixed-prose rule beyond keeping repository paths out of instructions. Exact handler matching and validate-before-mutate stay as correctness properties.
7. **Pre-upgrade servers:** `SessionStart` emits today's keyless instruction when the live row for its harness process is keyless, because 1.23.x MCP servers reject `session_key` on `register`.
   Amended 2026-12-09 (ADR 0037): removed. `min_compatible_schema` is 17, schema 16 processes are not expected to keep working, and `SessionStart` always hands off by session key. Keyless registration stays for harnesses with no session hook (Grok Build).
8. **Handoff lifetime:** `register` deletes a `hook_handoffs` row when it consumes it; unconsumed rows expire after 24 hours.
9. **Orphaned waits:** a wait exits 3 when its identity's session row is held by a different harness process, and wakes the agent (exit 0) when the row is missing on two consecutive polls, so a lapsed row is restored by `receive` and the agent re-arms (amended 2026-12-09). This replaces the issue #39 scan that killed every other wait from the same harness process.
10. **Keyless register over a keyed row (2026-12-09):** a keyless `register` that reuses the process's own keyed top-level row clears its `session_key` and retires the key's binding, so hooks can find it again through the harness-PID fallback, as in 1.23.
11. **Repeat register with a known key (2026-12-09):** with no handoff row and no explicit `cwd`, `register` reuses the project directory this MCP process recorded for that `session_key`, falling back to the startup directory only when none is recorded.

### Proposed implementation rulings

1. **Schema 17:**
   - `sessions` gains `session_key TEXT NOT NULL DEFAULT ''` and `binding_epoch INTEGER NOT NULL DEFAULT 0`, with a partial unique index allowing at most one top-level row per non-empty `session_key`:
     ```sql
     CREATE UNIQUE INDEX IF NOT EXISTS sessions_live_session_key
       ON sessions(session_key)
       WHERE session_key <> '' AND instr(sender, '/') = 0;
     ```
   - `session_bindings(session_key PRIMARY KEY, sender, owner, binding_epoch, updated_at)` remembers the latest top-level identity and epoch per key across clean exits (pruned after `cursor_idle_hours`; cleared by `Reset`).
   - `hook_handoffs(session_key PRIMARY KEY, harness_pid, harness_start, authorized_root, rel_cwd, suggested_name, source, created_at, expires_at)` carries `SessionStart` metadata to `register`; `register` deletes the row it consumes, and unconsumed rows expire after 24 hours. `harness_pid` / `harness_start` are plain columns used to recognize `/clear` on single-conversation CLIs.
   - `meta.min_compatible_schema = 16` (amended 2026-12-09, ADR 0037: 17). From schema 17 on, `Open()` accepts a newer database when `min_compatible_schema` is at or below the binary's schema, and a running process whose schema falls below it stops serving and asks for a restart.

2. **`register` parameters:** `register` accepts optional `session_key` and `cwd`; `subscribe` / `unsubscribe` accept optional `cwd`, defaulting to the directory recorded at `register`. With `session_key` and a handoff row, `register` takes the root and (when `name` is omitted) the name from the row; an explicit `cwd` overrides the root. Without a key, `register` behaves as today. `.local/agentbus.json` is found with the existing `repoconfig.Find` from the session's directory; persistent subscribe/unsubscribe validate before changing the bus or the file.

3. **Registration, restart, `/clear`, and tabs:**
   - **Restart / crash reclaim:** a live non-TUI top-level row with the same key is reused (owner updated, `binding_epoch` incremented in `sessions` and `session_bindings`), keeping its subscriptions and inbox.
   - **Stale-owner fencing:** keyed `sessionRow`s (ADR 0022) carry `sessionKey` and `bindingEpoch`; `restore()` re-inserts only while `session_bindings` still matches `(session_key, owner, binding_epoch)`, and otherwise forgets the row.
   - **Resume after clean exit (`agy -r`, `claude --resume`):** `SessionStart` finds the key in live `sessions`, then `session_bindings`, and suggests that name when free.
   - **`/clear` and `/new` on single-conversation CLIs (`claude`, `codex`, `agy`):** recognized by `source == "clear"` (Claude Code, Codex) or by a new key arriving from a process that holds a live keyed row under another key (`agy`). `register` keeps the process's name, retires the predecessor's binding (bumping its epoch), and leaves other processes alone.
   - **Tabs sharing one process (ADR 0025 decision 8 amendment):** different keys coexist as distinct top-level sessions (`repo-a` and `repo-b`, or `repo-a` and `repo-a2`) with independent cursors, names, and waits. Telling `/clear` apart from a new tab in such apps is settled by path classification (ADR 0036, issue #72 amendment), and issue #80 recorded it live on Desktop.
   - **Subagents** never write `hook_handoffs` or `session_bindings` and never trigger reclaim or `/clear`.

4. **In-place migration and mixed versions:** the DDL, `min_compatible_schema`, and `user_version = 17` commit in one `BEGIN IMMEDIATE` transaction that re-checks `user_version`, so simultaneous openers serialize and an interrupted migration rolls back. Running schema 16 processes keep their rows and register keyless rows (the new columns' defaults cannot collide with the partial index; ADR 0037 raises the floor to 17, so they are expected to restart). A schema 16 binary started afterward is refused at `Open()`, which `brew upgrade` / `scoop update` make moot by replacing the binary on disk.

5. **Hook resolution and waits:**
   - Claude Code and Codex hooks resolve by `session_key`, falling back to the harness-PID lookup only when the row found that way is keyless. Amended 2026-12-09 (ADR 0037): the pre-upgrade rationale is gone (schema 16 processes are expected to restart); the keyless fallback now serves Grok Build and other keyless callers. Antigravity hooks resolve only by key (amended 2026-12-16, #99: its stop hook and unpark also use the `session_bindings` step below; see ADR 0036). Grok Build and manual shell use keep the PID / `cwd` lookup. Amended 2026-12-16 (#98): between the live row and the harness lookup, a key with no live row resolves to the name its `session_bindings` row records, if no live session holds that name (as `SessionStart` does on resume), so a hook in a resumed thread whose agent has not registered again, on a harness another agent also holds (the Codex daemon), finds its own name. Amended 2026-12-16 (#90; human-made decision, Eric, 2026-12-16): a failed bus read at any step of identity resolution (the harness's live row, the key's row or binding, the working-directory name's holder) ends the resolution with no identity: no later rule and no working-directory fallback runs, because an unreadable name is not a free one. This applies to the hooks (`unpark`, `stop-hook`, `subagent-hook`), to `park`, `unpark` and `set-status` without `-as`, and to `agentbus wait` and `watch` without `-as`, which exit 2 with a message that the bus could not be read (retry, or pass `-as`) instead of waiting under the working-directory name. A failed harness lookup is not a bus read and keeps the rules above, and a wait whose `Open` fails still falls back to the working-directory name (ADR 0037). The `SessionStart` line and the drain-unknown line still name the working-directory name: they are instructions to register, not an action on a session.
   - `acquireWaitLock` stops killing other identities' waits by harness PID; a wait exits 3 when another harness holds its identity's row and wakes the agent when the row is missing. Protocol and skill text tell agents to pass `-as <your as>` to `agentbus wait` and `agentbus park`; both still work without it.
6. **Keyless `register` in a process that holds several conversations (issue #68, 2026-12-09):**
   - A top-level `register` without `session_key` is refused, with or without `rename`, when the calling process holds at least one keyed top-level row and at least two non-TUI top-level rows in all. The message names the rows and asks for the `session_key` from the session-start instructions. Nothing is written. One keyed row alone is decision 10: the keyless register clears its key.
   - A keyless register that does proceed drops the process's other top-level rows (ADR 0025) and now also deletes a dropped keyed row's `session_bindings` row, so a heartbeat cannot keep the binding alive and `restore()` cannot revive the name.
   - `ClearOnNewKey` (a new key from a single-conversation CLI that sends no `source`, which is how `agy` is recognized) is ignored when the process holds two or more keyed conversations. Telling `/clear` in `agy` from a second tab in a host process of the same name is still open (issue #72, ADR 0037).

## Consequences

- Parallel agents work the same way across terminals, `tmux` panes, and shared-process desktop and IDE apps (`repo-a`, `repo-b`, `repo-a2`), with independent waits, cursors, and repo configs.
- Restarts, resumes, compactions, and `/clear` keep the intended display name, and no repository path appears in model instructions.
- Upgrading the binary does not interrupt running agents; they gain keyed behavior on their next restart. Amended 2026-12-09 (ADR 0037): from this release on, an upgrade is coordinated with `agentbus upgrade`, which asks every agent to pause and then to restart.
- Grok Build keeps working through the harness-PID fallback.
- A later breaking schema change has a mechanism (`min_compatible_schema`) to make running processes restart.
