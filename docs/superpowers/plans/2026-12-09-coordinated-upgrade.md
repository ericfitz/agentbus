# Coordinated Upgrade Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Let agentbus coordinate its own upgrade (drain notice, per-agent ready replies, final restart message, automatic handling of the TUI, waits and hooks), ship it with schema 17 and floor 17, and close issues #67, #68 and #69.

**Architecture:** A drain state machine (`none`, `draining`, `final`) lives in two new schema 17 tables. There is no daemon, so every reader of the state advances it first when a transition is due, and each transition commits with its messages in one transaction. One timestamp, `final_at`, separates old from new everywhere: a process that opened the bus at or before it is drained (refuses tools except `receive`, then exits), and a session row registered after it is a restarted session (serves, may arm a wait, never holds the drain open). Messages are ordinary bus messages from a reserved sender, `agentbus-upgrade`.

**Tech Stack:** Go (pure, `CGO_ENABLED=0`), SQLite via `modernc.org/sqlite`, `github.com/modelcontextprotocol/go-sdk` v1.8.0, Bubble Tea, golangci-lint v2.

**Spec:** `docs/superpowers/specs/2026-12-09-coordinated-upgrade-design.md` (issue #66), on top of `docs/adr/0035-session-key-identity-and-workspace-scoping.md` and `docs/adr/0036-antigravity-harness-support.md`. Issues #67, #68, #69 (`gh issue view <n>`).

## Open design gaps

These need Eric. No task below depends on them.

1. **Early install plus a floor-raising migration (macOS, Linux).** Decision 8 has the user install during `draining`. From then on every short-lived process of the new build (a hook, `agentbus wait`, any CLI command) opens the database and migrates it. If that migration raises `min_compatible_schema`, running servers return `restart_required` before their agents reach a pause point, which defeats the drain. It cannot happen in this release (no migration past 17 exists), so nothing is built for it here. Before the first floor-raising migration ships, decide: (A) `Open` refuses to run such a migration while the phase is `draining` and hooks fail open; (B) macOS and Linux also install only after `final`; (C) accept it. Task 17 records it as open in ADR 0037.
2. **#68, clear-on-new-key in a shared process named `agy`.** Nothing agentbus sees today tells `/clear` in the `agy` CLI from a second tab in a desktop or IDE host with the same process name (the spike never ran Desktop or the IDE). Task 13 adds the one guard that is provable from bus data (a process that already holds two keyed conversations never clears) and leaves the first-to-second-tab case until a Desktop/IDE probe reports the host's process name and `clientInfo`.
3. **Release version.** The notes file is `release/notes-v<tag>.md`. Task 17 writes `release/notes-v1.24.0.md`; if Eric picks another version (decision 1 allows a breaking release), `git mv` the file. Nothing else references the name.

## Global Constraints

- The design is approved and frozen. Do not change a design decision; if a step cannot be done as written, stop and report.
- Project facts: done gate is `make verify` (build, vet, vet-cross, gofmt, lint, unit tests); `make test-race` for concurrency-heavy tasks; work lands on main, no PRs; American English; tests must pass on Windows too (absolute paths in tests must be absolute on Windows: use a helper, not "/r"); shell runs zsh; search with `rg PATTERN path`; Python only via uv; a bug fix needs a regression test that fails without the fix.
- Every task ends with `make verify` green; paste its final lines in the task report. Tasks 3, 5, 6, 7, 8 and 13 also run `make test-race`. A subset is not done. Do not push.
- Windows-safe paths in tests: `t.TempDir()` everywhere; in package `bus` the existing `testRoot()` (`internal/bus/sessionkey_test.go:27`) for a path that need not exist.
- Task order is fixed: Tasks 1 to 4, then 5 to 12, then 13 to 17.
- Schema stays 17. All data survives the 16 to 17 migration (decision 2). `min_compatible_schema` is 17.
- Agentbus never runs a package manager (decision 7). The drain uses bus messages only (decision 3).
- Hooks fail open: exit 0, never block or loop during a drain. Hook diagnostics never contain raw stdin, subjects or DM bodies.
- No new dependencies. Reuse the helpers each task names.
- Never run a built `agentbus` against the real bus on this machine: a drain there orders every live agent to restart. Any command run by hand (Task 12 Step 5, Task 17 Step 6) uses `export AGENTBUS_DATA_DIR="$(mktemp -d)"` and a `HOME` set to another empty temporary directory in that shell, as `execBinIn` does for tests. Do not call the agentbus MCP tools to try a drain.
- Stage only the files a task names. End every commit message with the attribution lines your own session's instructions give.

## Builder decisions

The spec leaves these to the builder. Each is settled here, once.

1. **Storage.** Two tables in schema 17: `upgrade_drain` (one row: `drain_id`, `phase`, `started_at`, `deadline_at`, `final_at`, `ended_at`, `started_build`) and `upgrade_participants` (`sender` primary key, `drain_dm_seq`, `final_dm_seq`, `ready_at`, `ready_seq`, `ready_text`). `meta.value` is an integer column, so the state cannot live there.
2. **Coordinator identity.** `agentbus-upgrade`. `RegisterSession` refuses it as a name and as the top segment of a parent. Its inbox `dm/agentbus-upgrade` is created when a drain starts. Its messages are inserted by the bus with no session row, sender `agentbus-upgrade`, context `upgrade`.
3. **Old versus new.** The spec ends the drain "once no participant session row remains"; read literally, a participant that reconnects at once would hold it open, so rows are split by time. `final_at` is set when a drain enters `final` and cleared by cancel and by the next start. A process is drained when `final_at > 0` and it opened the bus at or before `final_at`. A session row is old when it was registered at or before `final_at`. `final` returns to `none` when no participant name has a live old row.
4. **Readiness.** Any send by a participant to `dm/agentbus-upgrade` while the phase is `draining` counts as ready, with or without `reply_to` (models omit it). The first one wins; later ones change nothing.
5. **Who advances.** Every reader: `DrainStatus` advances first when a transition is due. Callers are the MCP server's drain watcher (every 2 s), the TUI's status tick (5 s), `agentbus upgrade`, `register`, the hooks and `wait`. Nothing depends on the coordinator command or the maintenance lease.
6. **Final DM recipients.** Participants with a live session row at the flip. One that is gone gets none (it would read a stale restart order on its next resume).
7. **Server exit.** A drained server exits 3 s after the final DM of every participant row it owns has been handed out by `receive` (the subscription's cursor or pending batch end is at or past `final_dm_seq`), and in any case 60 s after `final_at`. A server that owns no participant row uses the 60 s only.
8. **Wait exit code.** 5, with one stderr line. It also covers `restart_required` (Task 2). A wait checks for messages first, so the final DM still wakes its agent.
9. **TUI key.** `U`.
10. **A different build.** The TUI records, at start, the path it was invoked by (unresolved, so Homebrew's `bin` symlink is followed anew on each poll) and that file's identity. A different build is a file at that path that `os.SameFile` says is another file, or whose size or modification time changed, that is identical on two polls 1 s apart, and that runs `version` with exit 0.
11. **`--force` with no drain** is an error (exit 2); `--cancel` with no drain prints so and exits 0.
12. **Install detection** also knows `install.ps1` (`%LocalAppData%\Programs\agentbus`), the Windows twin of `install.sh`.
13. **#68.** A keyless top-level `register` from a process that holds two or more keyed conversations is refused with a message that names them and asks for `session_key`, with or without `rename`. It fits ADR 0035: keys are the only way to tell conversations in one process apart.
14. **Stop hook.** "Never block or loop" is read as: the hook's ordinary one-time report of unread messages still runs for a participant that has not replied (that is how a busy agent learns of the drain at the end of its turn); it prints nothing for a participant that has replied, for anyone while the phase is `final`, and for a session row older than `final_at`.
15. **Two readings of the spec, stated.** A subagent of a participant may register in `final` as well as in `draining` (old servers refuse every tool by then, so this only admits subagents of a participant that has already restarted). On Windows the install command waits for every live session row to be gone, restarted ones and the TUI's included, not only the participants' old rows: any of them holds the old executable open.
16. **#69 choices.** Harness mismatch: print one stderr line, keep exit 3; ancestry matching is not added (nested harnesses would be mistaken for one). Antigravity `Stop` reason: strip the channel names, as spec 4.3 says. A handoff directory that no longer exists: `register` falls back to the next directory source. `ReadHookCwd`, `StdinHookCwd`, `cli.Unpark` and `cli.Identity` are deleted.

## Review Focus

Inputs the spec implies but lists no test for, most likely first. Each has a test in the task that owns the code.

1. A participant says it is ready without `reply_to`, or replies to the `general` notice instead of its DM: it counts as ready. Otherwise the agent waits, believing it is done, until the deadline. Test in Task 5.
2. A participant reconnects on the new build and registers again while the phase is still `final`: the new server serves every tool, its wait runs, and the drain still returns to `none`. Tests in Tasks 6, 7 and 8.
3. The final DM is read late (Codex has no idle wake; a busy agent's server exits on the grace) by a session that has already restarted: it must not restart again. The DM gives a test the reader can run: if its agentbus tools work, it has already restarted. Test in Task 5.
4. A drain is started with no agent running, or passes through `final` between two polls: a TUI or server that looks later still sees `final_at` and acts, and registration is open again at once. Test in Task 5.
5. The machine sleeps past the deadline, or no long-lived process is left in `final`: the next reader of any kind (a `register`, a hook, `--status`) moves the state on; registration never stays closed until someone cancels. Tests in Tasks 5 and 6.

## File structure

- `internal/bus/upgrade.go` (new): drain state, transitions, messages, predicates. `internal/bus/upgrade_test.go` (new).
- `internal/bus/schema.go`, `migrate.go`, `admin.go`, `bus.go`, `sessions.go`, `messages.go`, `wait.go`: small hooks into the above.
- `internal/mcpserver/drain.go` (new): tool refusal middleware and the exit watcher.
- `internal/cli/installmech.go` (new): install mechanism detection. `internal/cli/upgrade.go` (new): the `agentbus upgrade` command.
- `internal/tui/upgrade.go` (new): overlay, badge, final screen. `internal/tui/binary.go`, `reexec_unix.go`, `reexec_windows.go` (new).
- `docs/adr/0037-coordinated-upgrade.md` (new), `release/notes-v1.24.0.md` (new).

Line numbers below are as of commit 48bf799.

---

## Phase A: fixes the drain builds on

### Task 1: `agentbus install` and JSON `null` (#67)

**Files:**
- Modify: `internal/cli/init.go:445-481` (`hooks`), `internal/cli/uninstall.go:166-183` (`readHookFile`), `internal/cli/antigravity_hooks.go:21-68` (`readAntigravityHooks`), `internal/repoconfig/repoconfig.go:37-56` (`Load`)
- Test: `internal/cli/init_test.go`, `internal/cli/uninstall_test.go`, `internal/cli/antigravity_install_test.go`, `internal/cli/harnesses_test.go`, `internal/repoconfig/repoconfig_test.go`

**Interfaces:**
- Consumes: `initOpts`, `readJSON` (`init_test.go:68`, `:77`), the harness table (`harnesses.go`).
- Produces: `func readHookFile(path string, events []string) (root, hooks map[string]any, present bool, err error)`: a missing file or a `null` body is an empty root; `hooks` is the live `root["hooks"]` map, or a new map not yet attached; an error naming `path` and ending `(fix or remove it, then rerun)` when the top level is not an object, `hooks` is neither an object nor `null`, or a listed event is neither an array nor `null`. Rule for all three readers: `null` means absent at every level.

- [ ] **Step 1: Write the failing tests.**
  - `TestInstallHooksFileNull` (`init_test.go`): for each of `claude`, `codex`, `grok` and each body `null`, `{"hooks":null}`, `{"hooks":{"Stop":null}}`: `Install` returns nil, and the file then holds every hook in that harness's `hooks` list. Today the first body panics with "assignment to entry in nil map".
  - `TestInstallHooksFileWrongTypes`: bodies `[]`, `"x"`, `{"hooks":[]}`, `{"hooks":{"Stop":{}}}`: `Install` returns an error containing the file path, and the file's bytes are unchanged (today `{"hooks":[]}` is silently replaced).
  - `TestUninstallHooksFileNull` (`uninstall_test.go`): body `null`: no error, output says the hooks are not present, bytes unchanged.
  - `TestAntigravityNullGroupAndEvent` (`antigravity_install_test.go`, issue #69): bodies `{"agentbus":null}` and `{"agentbus":{"Stop":null}}` install all three handlers; add cases to `TestAntigravityMalformedHooksAbort` (`:98`) for `PreInvocation` and `SessionStart` as `{}` and as `["x"]`. In the two tests at `:93` and `:233`, replace the vacuous "`~/.gemini/config` exists" assertion with: the directory still holds `hooks.json` or, when uninstall emptied it, still exists and `~/.gemini` was not removed.
  - `TestLoadNullFile` (`repoconfig_test.go`): `.local/agentbus.json` holding `null` returns an error naming the path, never a `*File` with a nil `Raw`.
- [ ] **Step 2: Run** `go test ./internal/cli ./internal/repoconfig -run 'Null|WrongTypes|MalformedHooksAbort' -count=1`. Expected: FAIL, the first with a panic.
- [ ] **Step 3: Implement.** `hooks` calls `readHookFile(path, events)` and writes into the returned maps; `uninstall` uses the same function (it replaces the call at `uninstall.go:138`). `readAntigravityHooks` treats a `null` group and a `null` event as absent. `repoconfig.Load` returns `"%s: must be a JSON object"` when the decoded map is nil.
- [ ] **Step 4: Search for other instances.** Run `rg -n 'json\.(Unmarshal|NewDecoder)' internal main.go --glob '!*_test.go'` and check each site that later writes into the decoded map. Expected: only the four above merge into a file; `config.Load` and `SaveTUIRailWidth` already reject `null`; MCP server entries are written by each harness's own CLI (`mcpEntry`, `init.go:331`), and `jsonMCPPresent` (`init.go:355`) decodes `null` to "absent". Add `null` and `{"mcpServers":null}` cases to `TestJSONMCPPresent` (`harnesses_test.go:128`) to pin that. List the sites checked in the task report.
- [ ] **Step 5: Run** the Step 2 command, then `go test ./internal/cli ./internal/repoconfig -count=1`. Expected: PASS.
- [ ] **Step 6: Run `make verify`**, show the result, commit: `fix: install treats null in a hooks file as absent and refuses wrong types (#67)`.

### Task 2: `restart_required` reaches every writer and every wait (#69)

**Files:**
- Modify: `internal/bus/bus.go:113-142`, `:226-232`; `internal/bus/errors.go`; `internal/bus/channels.go:123`, `:223`, `:349`; `internal/bus/status.go:47`; `internal/bus/memories.go:449`; `internal/bus/sessions.go:872`; `internal/bus/wait.go:91-190`
- Modify: `internal/cli/wait.go`, `internal/cli/watch.go`, `main.go:235-246`, `:285-293`
- Test: `internal/bus/bus_test.go`, `internal/bus/wait_test.go`, `internal/cli/wait_test.go`, `main_test.go`

**Interfaces:**
- Produces:
  - `func minCompatible(db *sql.DB) (v int, found bool, err error)`: `found` is false for a missing table or row; any other read failure is `err`.
  - `var ErrRestartRequired` in package `bus`: `errors.Is(err, bus.ErrRestartRequired)` is true for the `restart_required` `*Error` (give `*Error` an `Is` method matching on `Code`).
  - `var ErrWaitRestart = errors.New("agentbus is upgrading or this build is too old")` in package `cli`; `Wait` and `Watch` return it; `main` prints `agentbus: upgrade in progress or this build is too old; restart or reconnect your agentbus session, register again, then start a new wait` to stderr and exits 5. Task 8 reuses the error and the exit code. `Open`'s refusal of a database whose floor is above this build (`bus.go:232`) wraps `ErrRestartRequired` as well, so a wait started by an outdated binary also exits 5; its message text stays.

- [ ] **Step 1: Write the failing tests.**
  - `TestOpenReportsFloorReadError` (`bus_test.go`): a database stamped `schemaVersion+1` whose `meta.value` for the floor is the text `x`: `Open` fails with an error containing `min_compatible_schema`, not "newer than this binary supports".
  - Extend `TestRunningProcessStopsWhenFloorRises` (`:279`): assert `Heartbeat` returns nil; add a case with the floor equal to `schemaVersion` (still compatible; `Send` works); assert the log holds exactly one line containing `restart required` after three `Heartbeat` calls.
  - `TestWritersRefuseWhenIncompatible`: with the floor raised and one `Heartbeat`, each of `EnsureChannel`, `DeleteChannel`, `RenameChannel`, `SetStatusFor`, `TouchMemoryAccess` returns an error for which `errors.Is(err, ErrRestartRequired)`; `EndSessions` returns it too and leaves the rows (they lapse with the heartbeat). Row counts are unchanged after each call. `PutHookHandoff`, `Park`, `Unpark` and `Reset` are not gated: they run only in one-shot processes, which `Open` already refuses, or write no database row.
  - `TestWaitEndsWhenFloorRises` (`wait_test.go`): a `Wait` with no timeout returns `ErrRestartRequired` within 3 poll intervals of the floor being raised by a raw statement; same for `WaitAbove`.
  - `TestWaitReturnsRestart` (`cli/wait_test.go`): `cli.Wait` and `cli.Watch` return `ErrWaitRestart` when the floor rises during the wait. `TestWaitExitsFiveOnRestartRequired` (`main_test.go`, through `execBinIn`): with the floor raised to `schemaVersion+1` and `user_version` to match before the child starts, `agentbus wait` exits 5 and stderr holds the line above.
- [ ] **Step 2: Run** `go test ./internal/bus ./internal/cli . -run 'FloorReadError|FloorRises|RefuseWhenIncompatible|ReturnsRestart|ExitsFive' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement.** `Open` returns `fmt.Errorf("reading min_compatible_schema: %w", err)` on a read error. `checkCompatible` logs one warning, `restart required: database needs schema N, this process has M`, on the transition only (`CompareAndSwap(0, v)`), and a rate-limited warning on a read error. Each writer above starts with `if err := b.errRestartRequired(); err != nil { return ..., err }`. `Wait` and `WaitAbove` call `checkCompatible` on each pass through the loop, after the message check and the timeout check, and return the refusal.
- [ ] **Step 4: Run** the Step 2 command and `go test ./internal/bus ./internal/cli . -count=1`. Expected: PASS.
- [ ] **Step 5: Run `make verify`**, show the result, commit: `fix: restart_required covers unauthenticated writers and waits; floor read errors are reported (#69)`.

### Task 3: Schema 17 gains the drain tables and floor 17

**Files:**
- Modify: `internal/bus/schema.go:5-8`, `:236`; `internal/bus/migrate.go:14-23` (comment), `:334-357`; `internal/bus/admin.go:220-229` (`Reset`); `internal/config/config.go` (struct, `Default`, `validate`)
- Test: `internal/bus/migrate_test.go`, `internal/bus/bus_test.go`, `internal/bus/admin_test.go`, `internal/config/config_test.go`

**Interfaces:**
- Consumes: `shapeV16`, `reopenQuiet`, `rawDB`, `mustExec` (`migrate_test.go`).
- Produces: `const minCompatibleSchema = 17`; `const upgradeDDL` (below), included in `schema`; `config.Config.UpgradeDrainMinutes int` with JSON key `upgrade_drain_minutes`, default 30, valid range 1 to 1440.

```sql
CREATE TABLE IF NOT EXISTS upgrade_drain (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  drain_id INTEGER NOT NULL DEFAULT 0,
  phase TEXT NOT NULL DEFAULT 'none' CHECK (phase IN ('none','draining','final')),
  started_at INTEGER NOT NULL DEFAULT 0,
  deadline_at INTEGER NOT NULL DEFAULT 0,
  final_at INTEGER NOT NULL DEFAULT 0,
  ended_at INTEGER NOT NULL DEFAULT 0,
  started_build TEXT NOT NULL DEFAULT ''
);
INSERT OR IGNORE INTO upgrade_drain(id) VALUES (1);
CREATE TABLE IF NOT EXISTS upgrade_participants (
  sender TEXT PRIMARY KEY,
  drain_dm_seq INTEGER NOT NULL,
  final_dm_seq INTEGER NOT NULL DEFAULT 0,
  ready_at INTEGER NOT NULL DEFAULT 0,
  ready_seq INTEGER NOT NULL DEFAULT 0,
  ready_text TEXT NOT NULL DEFAULT ''
);
```

**State:** every statement is idempotent and runs on each `Open` by a binary that knows schema 17, so a development database already stamped 17 with floor 16 gets the tables and floor 17 on its next open. Two openers serialize on the write lock. An interrupted 16 to 17 migration rolls back as before.

- [ ] **Step 1: Write the failing tests.**
  - `TestSchema17FromThreeStarts` (`migrate_test.go`): (a) a fresh directory; (b) `shapeV16`; (c) a schema 17 file with `upgrade_drain` and `upgrade_participants` dropped and the floor set to 16. After `reopenQuiet`, in all three: `user_version` is 17, the floor is 17, `upgrade_drain` has exactly one row with phase `none`, `upgrade_participants` exists; a second open changes nothing. In (b) a `sessions` row and a message inserted before the migration are still there.
  - Change the floor assertion in `TestMigrate16To17KeepsRunningV16Sessions` from 16 to 17.
  - Rewrite `TestMigrate16To17TwoOpeners` (`:1879`, issue #69) so the overlap is forced: a raw connection holds `BEGIN IMMEDIATE` on the `shapeV16` file while two goroutines call `Open`; release it once both have signaled that they are about to open; both return nil; `user_version` is 17 and there is one `session_key` column. Close the buses with `t.Cleanup`, not a `defer` inside the loop.
  - `TestFloorNeverLowered` (`bus_test.go`): set the floor to 18 with a raw statement in a schema 17 file, close, reopen with `Open`, and read the floor with a raw query: still 18 (the DDL takes the larger value).
  - `TestResetClearsDrain` (`admin_test.go`): after raw writes that put the drain in `final` with one participant, `Reset` leaves phase `none`, `final_at` 0 and no participant row.
  - `TestUpgradeDrainMinutes` (`config_test.go`): default 30; 0, -1 and 1441 are rejected with an error naming `upgrade_drain_minutes`; `null` is rejected like every other key.
- [ ] **Step 2: Run** `go test ./internal/bus ./internal/config -run 'Schema17|TwoOpeners|KeepsRunningV16|FloorNeverLowered|ResetClearsDrain|UpgradeDrainMinutes' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement.** The floor line in `schema` becomes `INSERT INTO meta(key,value) VALUES('min_compatible_schema',17) ON CONFLICT(key) DO UPDATE SET value=max(value,excluded.value);`. `addSessionKeys` keeps its upsert, which now writes 17, and executes `upgradeDDL` inside its transaction. `Reset` deletes `upgrade_participants` and runs `UPDATE upgrade_drain SET phase='none', started_at=0, deadline_at=0, final_at=0, ended_at=0, started_build=''`. Update the `migrations` comment: schema 16 processes are no longer expected to keep working (ADR 0037).
- [ ] **Step 4: Run** the Step 2 command and `go test ./internal/bus ./internal/config -count=1`. Expected: PASS.
- [ ] **Step 5: Run `make verify` and `make test-race`**, show both results, commit: `feat: schema 17 carries the upgrade drain tables and floor 17`.

### Task 4: Remove the pre-upgrade `SessionStart` path; open the bus once

**Files:**
- Modify: `internal/cli/identity.go:33-80`, `:130-260`; `internal/bus/sessions.go:137-161`; `internal/bus/sessionkey.go:137-161`; `internal/cli/antigravity.go:91`
- Test: `internal/cli/identity_keyed_test.go`, `internal/cli/identity_hook_test.go`, `internal/cli/hook_resolution_test.go`, `internal/cli/cli_test.go`, `internal/bus/sessionkey_test.go`, `internal/bus/harness_identity_test.go`

**Interfaces:**
- Consumes: `runIdentityHook`, `freshCfg`, `keyRow`, `handoffFor` (`identity_keyed_test.go`).
- Produces:
  - `func (b *Bus) HarnessSession(h procs.Ref) (name string, keyed bool, err error)`: the most recently registered live top-level row of harness `h`. `IdentityForHarness` becomes a wrapper returning the name; `IdentityForHarnessKeyless` is deleted.
  - `func bindSessionStart(b *bus.Bus, h procs.Ref, key, cwd string, workspacePaths []string, source string, warn io.Writer) (name string, ok bool)`: `h` is the harness the caller already found (zero when unknown).
  - `IdentityHook` opens the bus at most once and calls `findHarness` at most once per run.
  - `cli.Identity` is deleted (tests call `identity`).

Only decision 7 goes: the check in `keyedHookName` that prints the keyless text when the harness's live row is keyless. The fallback in `hookSessionIdentity` (a keyless row found by harness process, ADR 0035 ruling 5 and decision 10, Grok Build) stays.

- [ ] **Step 1: Write the failing tests.**
  - `TestSessionStartKeyedOverKeylessRow` (`identity_keyed_test.go`): the harness holds a live keyless row `repo`; a `SessionStart` with a valid `session_id` prints the keyed line (`session_key "<id>"`) and writes a handoff. Today it prints the keyless line. Delete the cases in `TestIdentityHookFallsBackKeyless` (`:160`) that pin the old behavior; keep its other cases.
  - `TestIdentityHookOpensBusOnce`: count through seams (a new `var openHookBus = bus.Open` used only by `identity.go`, and the existing `findHarness` var) that one hook run with a valid key calls each once, and that a run that falls back to the keyless line (invalid `session_id`) also calls each at most once.
  - `TestHarnessSession` (`sessionkey_test.go`): an older keyed and a newer keyless row give the keyless name and `keyed == false`; the reverse gives `keyed == true` (issue #69: keyless-newest with older keyed); same pid with a different start time finds nothing; a zero `Ref` finds nothing.
  - `TestHookSessionIdentityKeepsKeylessFallback` (`hook_resolution_test.go`): with a valid `session_id` that has no row and a keyless row for the harness, the hook resolves to that row; with a keyed row for the harness it resolves to "".
- [ ] **Step 2: Run** `go test ./internal/cli ./internal/bus -run 'KeyedOverKeylessRow|OpensBusOnce|TestHarnessSession|KeepsKeylessFallback' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement** as the Interfaces block says. `hookSessionIdentity` uses one `HarnessSession` call where it made two (`:233-234`). `IdentityAntigravity` passes the harness it finds to `bindSessionStart`.
- [ ] **Step 4: Run** `go test ./internal/cli ./internal/bus ./internal/mcpserver . -count=1`. Expected: PASS.
- [ ] **Step 5: Run `make verify`**, show the result, commit: `refactor: SessionStart always hands off by session key; one bus open and one harness lookup per hook`.

---

## Phase B: the coordinated drain (#66)

### Task 5: Drain state machine in the bus

**Files:**
- Create: `internal/bus/upgrade.go`, `internal/bus/upgrade_test.go`
- Modify: `internal/bus/bus.go:279` (set `openedAt` in `Open`), `internal/bus/sessions.go:239-251` (reserved name), `internal/bus/messages.go:420-424` (`Send`, after `insertMessage`), `internal/bus/admin.go:9-33`, `:167-205` (`Status.Upgrade`, `StatusReport`)

**Interfaces:**
- Consumes: `insertMessage` (`messages.go:227`), `liveCutoff`, `newTestBus`, `openSynced` (a second `Bus` on `b.cfg` stands for another process), `config.Config.UpgradeDrainMinutes` (Task 3).
- Produces:

```go
const CoordinatorName = "agentbus-upgrade"

type DrainPhase string
const (
	DrainNone     DrainPhase = "none"
	DrainDraining DrainPhase = "draining"
	DrainFinal    DrainPhase = "final"
)

type DrainParticipant struct {
	Sender  string `json:"sender"`
	Ready   bool   `json:"ready"`
	ReadyAt int64  `json:"ready_at,omitempty"`
	Reply   string `json:"reply,omitempty"` // first line of the ready message, at most 200 runes, unsafe runes dropped
	Live    bool   `json:"live"`            // a live session row holds the name
	Old     bool   `json:"old"`             // that row was registered at or before FinalAt (false while FinalAt is 0)
}

// State: while draining "ready", else "gone" (not Live), else "pending".
// In any other phase "stopping" (Old), else "restarted" (Live), else "exited".
func (p DrainParticipant) State(phase DrainPhase) string

type DrainStatus struct {
	ID           int64              `json:"id"` // 0: no drain has run
	Phase        DrainPhase         `json:"phase"`
	StartedAt    int64              `json:"started_at,omitempty"`
	DeadlineAt   int64              `json:"deadline_at,omitempty"`
	FinalAt      int64              `json:"final_at,omitempty"`
	EndedAt      int64              `json:"ended_at,omitempty"`
	StartedBuild string             `json:"started_build,omitempty"`
	Participants []DrainParticipant `json:"participants"`
	LiveSessions int                `json:"live_sessions"` // live session rows of any kind, the TUI's included
}

func (b *Bus) DrainStatus() (DrainStatus, error)                        // advances first; needs no registration
func (b *Bus) StartDrain(build string) (DrainStatus, bool, error)       // started is false when it attached
func (b *Bus) ForceDrain() (DrainStatus, error)                         // validation error from none; no change in final
func (b *Bus) CancelDrain() (st DrainStatus, canceled bool, err error)  // any phase to none; FinalAt becomes 0
func (b *Bus) OpenedAt() int64                                          // unix ms when this process opened the bus
func (b *Bus) Drained() bool                                            // FinalAt > 0 && OpenedAt() <= FinalAt; false on a read error
func drainDMContent(minutes int) string
func finalDMContent(goos string) string
```
  `Status` gains `Upgrade DrainStatus` with JSON key `upgrade`.

**Transitions.** `advanceDrain` first reads the row without a transaction (every `Begin` takes the write lock here) and opens one only when a transition is due; it repeats until none is.
- `none` to `draining` (`StartDrain`): one transaction. `INSERT INTO upgrade_drain(id, drain_id, phase, ...) VALUES (1, 1, 'draining', ...) ON CONFLICT(id) DO UPDATE SET drain_id = drain_id + 1, phase = 'draining', ..., final_at = 0, ended_at = 0 WHERE upgrade_drain.phase = 'none'`; one row affected means this call started it. Then: replace `upgrade_participants` with the live top-level rows whose context is not `tui`; `INSERT OR IGNORE` the channel `dm/agentbus-upgrade`; insert the notice on `general` and one DM per participant; store each DM's seq. `deadline_at = now + upgrade_drain_minutes`.
- `draining` to `final`: when `now >= deadline_at`, or no participant is `pending`, or `ForceDrain`. `UPDATE ... SET phase = 'final', final_at = ? WHERE phase = 'draining' AND drain_id = ?`; the one caller whose update affects a row inserts the final DMs (participants with a live row) and stores their seqs, in the same transaction.
- `final` to `none`: when no participant has `Old`. Sets `ended_at`; keeps `final_at`.
- Cancel: phase `none`, `final_at = 0`, a notice on `general` and a DM to each participant with a live row.

**Messages** (sender `agentbus-upgrade`, context `upgrade`, inserted without the inspection hook, rate limit, capacity check or receipt):

| Message | Subject | Tags | Content |
|---|---|---|---|
| Notice, `general` | `Agentbus upgrade: drain started` | `maintenance`, `upgrade` | `Agentbus is shutting down for an upgrade. Every agent: reach a pause point and reply to the direct message agentbus-upgrade sent you. New sessions cannot register until the upgrade finishes.` |
| Drain DM | `Agentbus upgrade: pause and reply` | `maintenance`, `upgrade` | `Agentbus is shutting down for an upgrade. As soon as you can: finish or checkpoint your current step and write anything you need to keep (handoff, memory, task updates). If you run subagents, bring each one to a pause point and stop its agentbus use first. Then reply to this message: send to dm/agentbus-upgrade with reply_to set to this message's seq; any text is fine and the user sees it. After replying, make no agentbus calls except receive, and keep your background agentbus wait running: a final message will tell you when to restart. In <N> minutes agentbus restarts whether or not you have replied.` |
| Final DM, macOS and Linux | `Agentbus upgrade: restart now` | `maintenance`, `upgrade`, `needs-human` | `Agentbus is restarting now for the upgrade. Restart your session or reload the agentbus MCP server: in Claude Code, /mcp reconnect keeps the conversation, and --resume also keeps your name and inbox. Then register again with the same name and session_key. If you cannot do that yourself, tell the user. Do not start agentbus wait again until you have registered (it exits 5 until then). If your agentbus tools already work (discover returns a result, not restart_required or a connection error), you have restarted since this was sent: ignore it.` |
| Final DM, Windows | same | same | `Your agentbus server is shutting down for the upgrade. Stop using agentbus and tell the user to install the new version; agentbus upgrade prints the install command once every old process has exited. Then reconnect or resume your session and register again with the same name and session_key. Do not start agentbus wait again until you have registered (it exits 5 until then). If your agentbus tools already work (discover returns a result, not restart_required or a connection error), you have restarted since this was sent: ignore it.` |
| Cancel, `general` and DM | `Agentbus upgrade canceled` | `maintenance`, `upgrade` | `The agentbus upgrade was canceled. Carry on with your work and ignore the earlier drain message. If your agentbus server already stopped, reconnect it and register again.` |

The process that makes the flip picks the final DM by its own `runtime.GOOS` (every process is on one machine).

**State:** a second `StartDrain` attaches. Two at once: one starts, one attaches. A process killed between transactions leaves a consistent phase; the next reader advances it. A reply after `final`, or a second reply, changes nothing.

- [ ] **Step 1: Write the failing tests** in `upgrade_test.go`. Add a helper `agentOn(t, cfg, name, key) *Bus` (a second `Bus` that registers `name`, keyed when `key != ""`).
  - `TestStartDrainNotifies`: agents `repo` and `api`, a TUI-context session `eric`, a subagent row `repo/impl`. `StartDrain("1.24.0")` from a `Bus` with no session: `started`; participants are exactly `repo` and `api`; one message on `general` and one on each of `dm/repo`, `dm/api`, all from `agentbus-upgrade` with tags `maintenance`, `upgrade`; none on `dm/eric`; channel `dm/agentbus-upgrade` exists; `DeadlineAt - StartedAt` is 30 minutes; `StartedBuild` is `1.24.0`.
  - `TestStartDrainTwice`: a second call attaches (same `ID`, no new message). Two goroutines calling at once: exactly one `started`, message counts as for one start.
  - `TestReadyFromAnySendToCoordinator` (Review Focus 1): `repo` sends to `dm/agentbus-upgrade` with `reply_to` its DM and content `checkpointed\nmore`: `Ready`, `Reply == "checkpointed"`. `api` sends with no `reply_to`: `Ready`. A third participant sends with `reply_to` set to the `general` notice: `Ready` (`validateSendRefs` only requires that the seq exists). A second send from `repo` leaves `ReadyAt` and `Reply` as they were. Sends from a non-participant and from `repo/impl` are stored and mark nobody.
  - `TestAdvanceWhenAllReadyOrGone`: three participants: one ready, one after `EndSessions`, one whose heartbeat is aged past the cutoff by a raw update. `DrainStatus` from an unrelated `Bus` returns `final` with `FinalAt > 0`; the final DM exists only for the participant with a live row, carries `needs-human`, and its seq is stored. A second `DrainStatus` adds no message. Eight goroutines calling `DrainStatus` at the flip produce one final DM per recipient.
  - `TestDeadlineAutoForces` (Review Focus 5): nobody replies; on a fresh `Bus` with no session and `Now` set past `DeadlineAt`, `DrainStatus` returns `final` and each pending participant has a final DM.
  - `TestForceAndCancel`: `ForceDrain` from `none` is a validation error containing `no upgrade drain`; from `draining` it is `final` at once; from `final` nothing changes. `CancelDrain` from `draining` and from `final`: `canceled`, phase `none`, `FinalAt == 0`, one notice on `general`, one DM per participant with a live row; from `none`: not canceled, no message.
  - `TestFinalReturnsToNone` (Review Focus 2): in `final` with two participants, the first re-registers from a new `Bus` whose clock is later: its `State` is `restarted` and the phase stays `final` while the second's old row lives; when that row ends the next `DrainStatus` is `none`, `EndedAt > 0`, `FinalAt` unchanged.
  - `TestDrainWithNoAgents` (Review Focus 4): only a TUI-context session exists. After `StartDrain` the status is `none` with `FinalAt > 0` and `EndedAt > 0`; the TUI's `Bus` reports `Drained()`; a `Bus` whose `openedAt` is later does not.
  - `TestDrainedPredicate`: false with no drain and while `draining`; true after `final` for a `Bus` opened before; false after `CancelDrain`; false after the next `StartDrain`.
  - `TestUpgradeMessageTexts`: `finalDMContent("darwin")` and `("linux")` are equal and contain `/mcp`, `--resume` and `register again`; `("windows")` contains `install the new version`; all three contain `you have restarted since this was sent: ignore it` (Review Focus 3); `drainDMContent(30)` does not (a participant that runs `/clear` or compacts during the drain registers again and must still reply) and contains `reply_to`, `dm/agentbus-upgrade`, `subagents`, `except receive` and `30 minutes`.
  - `TestCoordinatorNameReserved`: registering name `agentbus-upgrade`, parent `agentbus-upgrade`, or parent `agentbus-upgrade/x` is a validation error containing `reserved`.
  - `TestStatusReportCarriesDrain`: `StatusReport().Upgrade.Phase` follows the drain.
- [ ] **Step 2: Run** `go test ./internal/bus -run 'Drain|Coordinator|UpgradeMessage|ReadyFrom|AdvanceWhen|DeadlineAuto|ForceAndCancel|FinalReturns' -count=1`. Expected: FAIL (undefined names).
- [ ] **Step 3: Implement** `upgrade.go` as specified above, `openedAt`, the reserved-name check, the `Send` hook (`noteDrainReply(tx, as, in, seq)`: when `in.Channel == DMChannel(CoordinatorName)`, one conditional `UPDATE upgrade_participants ... WHERE sender = ? AND ready_at = 0` guarded by the phase being `draining`), and `Status.Upgrade`.
- [ ] **Step 4: Run** the Step 2 command, then `go test ./internal/bus -count=1`, then `go test -race ./internal/bus -run 'Drain|AdvanceWhen' -count=1`. Expected: PASS.
- [ ] **Step 5: Run `make verify` and `make test-race`**, show both results, commit: `feat: upgrade drain state machine with ready replies, deadline and cancel`.

### Task 6: Registration and `SessionStart` during a drain

**Files:**
- Modify: `internal/bus/sessions.go:252-282` (`RegisterSession`), `internal/bus/upgrade.go`, `internal/cli/identity.go` (`IdentityHook`, `identity`), `internal/cli/antigravity.go:63-93`
- Test: `internal/bus/upgrade_test.go`, `internal/cli/identity_keyed_test.go`, `internal/cli/antigravity_test.go`, `internal/mcpserver/server_test.go`

**Interfaces:**
- Consumes: Task 5's drain API; `bindSessionStart` and the single harness lookup from Task 4.
- Produces:
  - `func (b *Bus) drainGate(tx *sql.Tx, o RegisterOptions, keyed bool) error`, called in `RegisterSession` after the stale-row delete; `RegisterSession` calls `advanceDrain` before it begins its transaction.
  - Refusal: code `upgrade_in_progress`, retryable, message `agentbus is upgrading (phase <phase>): new sessions cannot register until it finishes. Tell the user. "agentbus upgrade --status" shows progress; register again when it reports no drain.`
  - `func (b *Bus) DrainAdmitsHook(sessionKey string, h procs.Ref) (phase DrainPhase, admit bool, err error)`.
  - `const upgradeHookLine = "Agentbus: an upgrade is in progress, so do not register now; new sessions cannot join until it finishes. Tell the user, and register when \"agentbus upgrade --status\" reports no drain.\n"` in package `cli`.

**Gate** (phase `draining` or `final`; P is the participant names; anything not listed is refused):

| Register | Allowed when |
|---|---|
| context `tui` | always |
| with `parent` | the parent's top segment is in P |
| keyed, top-level | a live row holds the key and its sender is in P; or `session_bindings` names a sender in P for the key; or `Clear`/`ClearOnNewKey` is set and this process owns a top-level row whose sender is in P |
| keyless, top-level | this process already owns the row named `Name` and it is in P |
| any of the above with `Rename` to a different name | never |

`DrainAdmitsHook` admits when the phase is `none`, when the key's live row or binding names a sender in P, or when the live top-level row of harness `h` is in P. On a read error the hooks behave as with no drain (fail open).

- [ ] **Step 1: Write the failing tests.**
  - `TestRegisterGateDuringDrain` (`upgrade_test.go`), run for `draining` and for `final`, one subtest per table row plus the refusals: a new keyless name; a new keyed name with an unknown key (its handoff row is still there afterwards and no session row or binding was written); a subagent of a non-participant; a participant renaming itself. Each refusal has code `upgrade_in_progress` and names the phase.
  - `TestRegisterInFinalIsANewSession` (Review Focus 2): in `final`, after the old row ended, a new `Bus` with a later clock registers with the bound key: allowed, same name, `Drained()` is false for it, and the next `DrainStatus` is `none`.
  - `TestRegisterAdvancesAStaleDrain` (Review Focus 5): `draining` with the deadline passed and every participant row ended, and nothing polling: the first `Register` of an unrelated name succeeds.
  - `TestSessionStartDuringDrain` (`identity_keyed_test.go`): an unknown key prints exactly `upgradeHookLine` and writes no handoff; a key bound to a participant prints the keyed line and writes the handoff; `source: "clear"` from a participant's harness prints the keyed line; `agentbus identity` with no stdin prints the normal line from a participant's harness and `upgradeHookLine` from any other.
  - `TestAntigravitySessionStartDuringDrain` (`antigravity_test.go`): a top-level conversation with an unknown key gets `injectSteps` whose text is `upgradeHookLine`; no handoff.
  - `TestRegisterRefusedDuringDrainEnvelope` (`server_test.go`): the `register` tool returns `{"code":"upgrade_in_progress", ..., "retryable":true}`.
- [ ] **Step 2: Run** `go test ./internal/bus ./internal/cli ./internal/mcpserver -run 'DuringDrain|InFinalIsANew|AdvancesAStale' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement** the gate and the hook check as specified.
- [ ] **Step 4: Run** the Step 2 command and `go test ./internal/bus ./internal/cli ./internal/mcpserver -count=1`. Expected: PASS.
- [ ] **Step 5: Run `make verify` and `make test-race`**, show both results, commit: `feat: register and SessionStart admit only drain participants while an upgrade drains`.

### Task 7: Drained MCP servers refuse tools and exit

**Files:**
- Create: `internal/mcpserver/drain.go`, `internal/mcpserver/drain_test.go`
- Modify: `internal/mcpserver/server.go:383` (middleware), `:741-758` (`Run`); `internal/bus/upgrade.go`
- Test: `internal/bus/upgrade_test.go`, `internal/mcpserver/integration_more_test.go`

**Interfaces:**
- Consumes: `Drained`, `DrainStatus` (Task 5); `spawn`, `(*proc).call`, `decodeErr` (`integration_test.go`); `sessionAndBus` (`project_test.go:35`).
- Produces:
  - `var FinalExitGrace = 60 * time.Second` (package `bus`).
  - `func (b *Bus) DrainExit() (drained, delivered bool, graceLeft time.Duration, err error)`: `delivered` is true when this process owns at least one participant row and, for every one it owns, `max(cursor_seq, pending_end_seq)` of the `dm/<sender>` subscription is at or past a nonzero `final_dm_seq`.
  - `func refuseWhenDrained(b *bus.Bus) mcp.Middleware`: for `tools/call` with a name other than `receive`, when `b.Drained()`, a `CallToolResult` with `IsError` and the envelope `{"code":"restart_required","message":"agentbus upgrade (phase final): this server is shutting down. Restart your session or reconnect the agentbus MCP server (in Claude Code: /mcp), then register again with the same name and session_key.","retryable":false}`. It is the first receiving middleware.
  - `func watchDrain(ctx context.Context, every, linger time.Duration, state func() (bool, bool, time.Duration, error), exit func())`: calls `exit` once, when `drained` and either `delivered` has held for `linger` or `graceLeft <= 0`; a state error never exits.
  - `Run` starts `watchDrain(ctx, 2*time.Second, 3*time.Second, b.DrainExit, ...)` on the background wait group; `exit` logs `upgrade drain: exiting so the old binary is unloaded` and cancels the context; `Run` then ends its sessions as on any shutdown and returns nil.

- [ ] **Step 1: Write the failing tests.**
  - `TestDrainExit` (`upgrade_test.go`): not drained gives `false, false`; drained with the final DM not yet handed out gives `delivered == false` and `graceLeft` near 60 s; after a `Receive` whose batch holds the final DM (not yet acked) `delivered` is true; a `Bus` that owns only a subagent row never reports `delivered`; with `Now` 61 s past `FinalAt`, `graceLeft <= 0`.
  - `TestRefuseWhenDrained` (`drain_test.go`, in process): after `final`, `list_channels`, `send`, `register` and `set_status` return the envelope above; `receive` returns the final DM. A session on a `Bus` opened after `FinalAt` is refused nothing. While `draining` nothing is refused.
  - `TestWatchDrain` (fake `state`, millisecond durations): exits once after `delivered` holds for `linger`; exits when the grace runs out with nothing delivered; never exits when not drained; a `state` error does not exit; canceling the context ends it without calling `exit`.
  - `TestDrainedServerExitsAfterFinalDM` (`integration_more_test.go`, child binary): spawn A and register `repo` with a session key; from a `Bus` opened in the test on the same data directory, `StartDrain`; A sends `ready` to `dm/agentbus-upgrade`; `DrainStatus` is `final`; A's `receive` returns a message from `agentbus-upgrade` tagged `needs-human` (the response arrives whole); A's `discover` returns `restart_required`; A's process exits by itself within 15 s with status 0; no session row remains for `repo`; `DrainStatus` is `none`. Then spawn B: `register` with the same name and key succeeds, `receive` and `discover` work (Review Focus 2).
- [ ] **Step 2: Run** `go test ./internal/bus ./internal/mcpserver -run 'DrainExit|RefuseWhenDrained|WatchDrain|DrainedServerExits' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement** as specified.
- [ ] **Step 4: Run** the Step 2 command and `go test ./internal/bus ./internal/mcpserver -count=1`. Expected: PASS.
- [ ] **Step 5: Run `make verify` and `make test-race`**, show both results, commit: `feat: drained MCP servers serve only receive and exit after the final DM`.

### Task 8: Waits, hooks and agent instructions during a drain

**Files:**
- Modify: `internal/bus/wait.go:91-190`, `internal/bus/upgrade.go`, `internal/cli/wait.go:68-110`, `internal/cli/watch.go:48-93`, `internal/cli/stophook.go:53-86`, `internal/cli/identity.go:341-360` (`protocol`), `internal/cli/skills/using-agentbus/SKILL.md`, `main.go:208-209`, `:259`
- Test: `internal/bus/upgrade_test.go`, `internal/cli/wait_test.go`, `internal/cli/watch_test.go`, `internal/cli/stophook_test.go`, `internal/cli/antigravity_test.go`, `internal/cli/cli_test.go:122`, `internal/cli/agent_text_test.go`, `main_test.go`

**Interfaces:**
- Consumes: `ErrWaitRestart` and exit 5 (Task 2); the drain API (Task 5).
- Produces:
  - `func (b *Bus) GuardUpgrade()` and `var ErrUpgradeInProgress = errors.New("agentbus upgrade in progress")`. After `GuardUpgrade`, `Wait` and `WaitAbove` return `ErrUpgradeInProgress` on a pass that found no message to return, when `FinalAt > 0`, no live row named by the top segment of `as` was registered after `FinalAt`, and either that name is a participant or the phase is `final`. The check sits after the message check and the timeout check and before `guardMiss`.
  - `func (b *Bus) DrainSilencesStop(as string) bool`: the phase is `final`; or the phase is `draining` and the top segment of `as` is a participant that is `Ready`; or `FinalAt > 0` and the live row of `as` is old.
  - `cli.Wait` and `cli.Watch` always call `b.GuardUpgrade()` (also with `NoHarnessWatch`) and return `ErrWaitRestart` for `ErrUpgradeInProgress`.
  - `stopReason` returns "" when `DrainSilencesStop(as)`.
  - `protocol` gains, after the sentence on exits 3 and 4: `Exit 5 (agentbus is upgrading, or this build is too old for the database): do not start the wait again until you have restarted or reconnected your agentbus session and registered again.` and a new bullet: `- A direct message from agentbus-upgrade means agentbus is being upgraded. Follow it: finish or checkpoint your step, save what you need, bring your subagents to a pause point, then answer it by sending to dm/agentbus-upgrade with reply_to set to its seq. After that call only receive, and keep your wait running until the final message tells you to restart.` `SKILL.md` gets a short "Upgrades" section saying the same and naming the `upgrade_in_progress` and `restart_required` errors.

`unpark` and `subagent-hook` need no change; the tests below pin that they stay quick and silent.

- [ ] **Step 1: Write the failing tests.**
  - `TestWaitInFinalDeliversThenStops` (`upgrade_test.go`): a guarded `Wait` for participant `repo` is running while `draining`; after the flip it returns the final DM, not an error. Once `Receive` has handed that DM out, a new guarded `Wait` returns `ErrUpgradeInProgress` within two poll intervals. After `repo` registers again from a new `Bus` with a later clock, a new guarded `Wait` blocks and then returns a message sent to it (Review Focus 2). After the phase is back to `none`, a guarded wait for a participant that never registered again still returns `ErrUpgradeInProgress`. After `CancelDrain` it does not. A `Wait` without `GuardUpgrade` (the stop hook's one-shot form) never returns it. `WaitAbove` behaves the same.
  - `TestWaitAndWatchReturnRestartInFinal` (`wait_test.go`, `watch_test.go`): `cli.Wait` and `cli.Watch` return `ErrWaitRestart` with nothing written to `out`, with and without `NoHarnessWatch`. `TestWaitExitsFiveInFinal` (`main_test.go`): exit code 5 and the Task 2 stderr line.
  - `TestStopHookDuringDrain` (`stophook_test.go`): `draining`, drain DM unread, not ready: the hook blocks and its reason reports the new message; after the ready reply, with another unread message on `general`: empty stdout; `final` with the final DM unread: empty stdout; no status nudge in the last two. `TestAntigravityStopDuringDrain`: the same three cases with the Antigravity envelope.
  - `TestHooksStayQuickInFinal` (`main_test.go`): with a bus in `final`, `stop-hook`, `unpark`, `subagent-hook` and `identity` each exit 0 within 2 s; `unpark` and `subagent-hook` print nothing.
  - `TestIdentityLineIsPrescriptive` (`cli_test.go:122`): add assertions for `Exit 3 (replaced` (issue #69) and `Exit 5 (`. `TestSkillMentionsUpgrade` (`agent_text_test.go`): `SKILL.md` contains `agentbus-upgrade` and `upgrade_in_progress`. The `-timeout` help of `wait` and the help of `watch` mention exit 5.
- [ ] **Step 2: Run** `go test ./internal/bus ./internal/cli . -run 'InFinal|DuringDrain|QuickInFinal|IsPrescriptive|SkillMentions' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement** as specified. Add `maintenance` and `upgrade` to the tag vocabulary in `SKILL.md`. If `TestInstallGolden` fails because its files embed the changed text, regenerate them with `go test ./internal/cli -run TestInstallGolden -update-golden` and read the diff: only the new sentences may differ.
- [ ] **Step 4: Run** the Step 2 command and `go test ./... -count=1`. Expected: PASS.
- [ ] **Step 5: Run `make verify` and `make test-race`**, show both results, commit: `feat: waits exit 5 and the stop hook stays quiet once an upgrade reaches final`.

### Task 9: Install mechanism detection

**Files:**
- Create: `internal/cli/installmech.go`, `internal/cli/installmech_test.go`

**Interfaces:**
- Produces:

```go
type InstallMechanism struct{ Name, Command string } // Name: homebrew, scoop, winget, install.sh, install.ps1, unknown
func DetectInstall(osName, exe, home string, getenv func(string) string) InstallMechanism
func (m InstallMechanism) Hint() string
func CurrentInstall() InstallMechanism // os.Executable with symlinks resolved, runtime.GOOS, os.UserHomeDir, os.Getenv
```

`DetectInstall` is pure: it never touches the file system, and it splits and compares paths by `osName`, not by the OS running the test (on `windows`: either separator, case-insensitive). First match wins:

| Condition on `exe` | Name | Command |
|---|---|---|
| contains `/Cellar/agentbus/` | `homebrew` | `brew upgrade agentbus` |
| `windows`, contains `\scoop\apps\agentbus\` | `scoop` | `scoop update agentbus` |
| `windows`, contains `\Microsoft\WinGet\Packages\` | `winget` | `winget upgrade ericfitz.agentbus` |
| not `windows`, its directory is `AGENTBUS_INSTALL_DIR` (when set) or `<home>/.local/bin` | `install.sh` | `curl -fsSL https://github.com/ericfitz/agentbus/releases/latest/download/install.sh \| sh` |
| `windows`, its directory is `AGENTBUS_INSTALL_DIR` (when set) or `%LocalAppData%\Programs\agentbus` | `install.ps1` | `irm https://github.com/ericfitz/agentbus/releases/latest/download/install.ps1 \| iex` |
| anything else, or an empty `exe` | `unknown` | (empty) |

`Hint()` is ``Run `<Command>` `` for a known mechanism and `See docs/install.md (https://github.com/ericfitz/agentbus/blob/main/docs/install.md) to install the new version` for `unknown`.

- [ ] **Step 1: Write the failing test** `TestDetectInstall`, a table with at least: `/opt/homebrew/Cellar/agentbus/1.23.2/bin/agentbus` (`darwin`), `/usr/local/Cellar/agentbus/1.23.2/bin/agentbus` (`darwin`), `/home/linuxbrew/.linuxbrew/Cellar/agentbus/1.23.2/bin/agentbus` (`linux`), `C:\Users\e\scoop\apps\agentbus\current\agentbus.exe`, the same in upper case with `/` separators, `C:\Users\e\AppData\Local\Microsoft\WinGet\Packages\ericfitz.agentbus_Microsoft.Winget.Source_8wekyb3d8bbwe\agentbus.exe`, `/home/e/.local/bin/agentbus` with home `/home/e`, `/opt/ab/agentbus` with `AGENTBUS_INSTALL_DIR=/opt/ab`, `C:\Users\e\AppData\Local\Programs\agentbus\agentbus.exe` with `LocalAppData=C:\Users\e\AppData\Local`, `/tmp/x/agentbus` (unknown), `/home/e/scoop/apps/agentbus/agentbus` on `linux` (unknown), and "" (unknown). Assert `Name`, `Command` and that `Hint()` contains the command or `docs/install.md`.
- [ ] **Step 2: Run** `go test ./internal/cli -run TestDetectInstall -count=1`. Expected: FAIL (undefined).
- [ ] **Step 3: Implement** as specified.
- [ ] **Step 4: Run** the Step 2 command. Expected: PASS.
- [ ] **Step 5: Run `make verify`**, show the result, commit: `feat: detect how agentbus was installed and name the upgrade command`.

### Task 10: `agentbus upgrade`

**Files:**
- Create: `internal/cli/upgrade.go`, `internal/cli/upgrade_test.go`
- Modify: `main.go:34` (usage), new `case "upgrade"` in `run`; `internal/cli/status.go` (one line)
- Test: `main_test.go`, `internal/cli/statuscmd_test.go` or the existing test file for `Status`

**Interfaces:**
- Consumes: the drain API (Task 5), `InstallMechanism` (Task 9), `readPidfile` and `procs.Alive` (`waitlock.go`), `freshCfg`, `peerOpen` (`identity_keyed_test.go`).
- Produces:

```go
type UpgradeOptions struct {
	Config  config.Config
	Mode    string // "" (start or attach), "status", "force", "cancel"
	Build   string // mcpserver.Version; main passes it (cli cannot import mcpserver)
	OS      string // runtime.GOOS; tests set it
	Install InstallMechanism
	Poll    time.Duration // 1 s in main
}
var ErrNoDrain = errors.New("no upgrade drain is in progress; run agentbus upgrade to start one")
func Upgrade(ctx context.Context, o UpgradeOptions, out io.Writer) error
func liveWaits(dataDir string) int // pidfiles under <dataDir>/wait that name a live process
```

`main`: flags `-config`, `-status`, `-force`, `-cancel`; more than one of the last three is a usage error (exit 2); `ErrNoDrain` exits 2; any other error exits 1; the context is canceled by SIGINT and SIGTERM.

**Output** (one line each; `<hint>` is `o.Install.Hint()`):
- Start: `upgrade drain #<id> started; deadline <HH:MM:SS> (<N>m)`. Attach: `attached to upgrade drain #<id> (<phase>)`.
- Right after, macOS and Linux: `Install the new version now, while agents pause: <hint>`. Windows: `Do not install yet: Windows cannot replace a running program. The install command is printed once every old process has exited.`
- The participant table once, then one line per change: `<state>  <sender>  <reply>`, and after each change `<done> of <n> done; deadline in <duration>`.
- On `final`: `final: restart instructions sent`.
- End, macOS and Linux (phase `none` after `final`): `upgrade drain #<id> finished: <r> restarted, <e> exited.`
- End, Windows (`FinalAt > 0`, `LiveSessions == 0` and `liveWaits == 0`; a session that reconnected early on the old binary therefore keeps it waiting): `Every agentbus process with a session has exited (best effort: a process with no session row, such as a hook in mid-run, is not tracked). Install now: <hint> Then restart your agents and agentbus tui.` Until then, on each change: `waiting for <n> session(s) and <w> wait(s) to exit`. The command then returns, so the old binary is not held by it.
- Canceled by someone else: `upgrade drain #<id> was canceled`. Context canceled: `detached; the drain continues. agentbus upgrade attaches again; agentbus upgrade --cancel stops it.`
- `--status`: `no upgrade drain in progress`, or `upgrade drain #<id>: <phase>, started by build <build>, deadline in <duration>` and the table (plus the Windows waiting line in and after `final`).
- `--force`: `upgrade drain #<id>: final (forced)`. `--cancel`: `upgrade drain #<id> canceled`, or `no upgrade drain in progress`.
- `agentbus status` adds `upgrade: <phase>, <done> of <n> done, deadline in <duration>` while the phase is not `none`.

**State:** a second `agentbus upgrade` attaches; two at once share one drain; after a killed coordinator the next run attaches; `--force` and `--cancel` repeated change nothing and say so.

- [ ] **Step 1: Write the failing tests** in `upgrade_test.go`, with `Poll` 10 ms and peers acting from the test goroutine; bound each with a context timeout.
  - `TestUpgradeUnixFlow` (`OS: "darwin"`, install `homebrew`): the install line is printed before any participant is ready; after the peer replies the output has `ready  repo  checkpointed`; after the peer's rows end it has the `finished` line and `Upgrade` returns nil.
  - `TestUpgradeWindowsFlow` (`OS: "windows"`, install `scoop`): no `scoop update` before the end; in `final` with the old row live the output has `waiting for 1 session(s)`; a row registered again after `FinalAt` keeps it waiting too; a pidfile naming the test process keeps it waiting after the row ends; once the pidfile is removed the install line with `best effort` and `scoop update agentbus` is printed and `Upgrade` returns nil.
  - `TestUpgradeAttachAndDetach`: a second call prints `attached`; canceling the context prints `detached` and leaves the phase `draining`.
  - `TestUpgradeStatusForceCancel`: each mode's line; `force` with no drain returns `ErrNoDrain`; `cancel` with no drain prints `no upgrade drain in progress`; each mode run twice.
  - `TestUpgradeCommand` (`main_test.go`): `agentbus upgrade -status` on an empty bus exits 0; `-force` exits 2; `-status -cancel` exits 2; the usage line lists `upgrade`.
  - `TestStatusShowsDrain`: `agentbus status` output has the `upgrade:` line during a drain and not otherwise.
- [ ] **Step 2: Run** `go test ./internal/cli . -run 'TestUpgrade|StatusShowsDrain' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement** as specified.
- [ ] **Step 4: Run** the Step 2 command and `go test ./internal/cli . -count=1`. Expected: PASS.
- [ ] **Step 5: Run `make verify`**, show the result, commit: `feat: agentbus upgrade starts, shows, forces and cancels the drain`.

### Task 11: TUI upgrade overlay

**Files:**
- Create: `internal/tui/upgrade.go`, `internal/tui/upgrade_test.go`
- Modify: `internal/tui/model.go:22-31` (mode), `:400-410` (dispatch), `:687-690` (key), `internal/tui/view.go:305-314` and the status bar, `internal/tui/help.go`, `internal/tui/msgs.go`

**Interfaces:**
- Consumes: `bus.Status.Upgrade` (already fetched every 5 s by `statusCmd`), `StartDrain`, `ForceDrain`, `CancelDrain`, `cli.InstallMechanism`, `mcpserver.Version`, `newFixture` (`model_test.go:27`).
- Produces: `modeUpgrade`; `upgradeMsg struct{ st bus.DrainStatus; err error }`; `Model.upgrade struct{ confirm string }` (one of "", `start`, `force`, `cancel`); `Model.install cli.InstallMechanism` (set from `cli.CurrentInstall()` in `New`); `func (m *Model) openUpgrade() tea.Cmd`, `updateUpgrade(tea.Msg) tea.Cmd`, `(m Model) viewUpgrade() string`, `upgradeBadge() string`.

Keys: `U` in normal mode opens the overlay (in insert mode it types). In the overlay: with no drain, `y` starts one; while `draining`, `F` then `y` forces and `C` then `y` cancels; in `final`, `C` then `y` cancels; `esc` closes (the drain goes on); any other key clears a pending confirmation. Bus calls run in a `tea.Cmd` and come back as `upgradeMsg`.

View: with no drain, `No drain in progress. y starts one: every agent is told to pause and reply, then to restart. esc closes.` Otherwise `drain #<id>: <phase>, deadline in <duration>`, one row per participant (`<state>  <sender>  <reply>`), `Install the new version now: <hint>` on macOS and Linux, and the key line. The status bar shows `UPGRADE <phase> <done>/<n>` while the phase is not `none`. The help overlay lists `U`.

- [ ] **Step 1: Write the failing tests** (`upgrade_test.go`, using `newFixture`, whose agent `Sam` is a participant and whose TUI `eric` is not):
  - `TestUpgradeKeyOpensOverlay`: `U` in normal mode sets `modeUpgrade` and the view has `No drain in progress`; `U` in insert mode types `U`.
  - `TestUpgradeStartFromTUI`: `U`, `y`: the bus phase is `draining`, the participants are exactly `Sam`, and the view lists `pending  Sam`.
  - `TestUpgradeShowsReply`: after `Sam` sends `checkpointed` to `dm/agentbus-upgrade` and a status tick, the view has `ready` and `checkpointed`.
  - `TestUpgradeForceAndCancelNeedConfirm`: `F` alone leaves `draining`; `F`, `x` clears; `F`, `y` gives `final`; `C`, `y` gives `none`.
  - `TestUpgradeBadgeAndHelp`: the status bar has `UPGRADE draining 0/1` during a drain and nothing otherwise; the help text has `U`.
- [ ] **Step 2: Run** `go test ./internal/tui -run TestUpgrade -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement** as specified.
- [ ] **Step 4: Run** the Step 2 command and `go test ./internal/tui -count=1`. Expected: PASS.
- [ ] **Step 5: Run `make verify`**, show the result, commit: `feat: TUI key U starts or attaches to the upgrade drain`.

### Task 12: The TUI in `final`: restart on macOS and Linux, exit dialog on Windows

**Files:**
- Create: `internal/tui/binary.go`, `internal/tui/binary_test.go`, `internal/tui/reexec_unix.go` (`//go:build !windows`), `internal/tui/reexec_windows.go`
- Modify: `internal/tui/tui.go:14-39` (`Run`), `internal/tui/upgrade.go`, `internal/tui/model.go` (`New`, `onStatus`), `internal/tui/view.go:305-314`, `internal/tui/msgs.go`
- Test: `internal/tui/upgrade_test.go`

**Interfaces:**
- Consumes: `(*bus.Bus).Drained`, `bus.Status.Upgrade`, `Model.install` (Task 11).
- Produces:
  - `type binaryID struct{ path string; info os.FileInfo }`; `func invokedBinary(args0 string) (binaryID, error)`: `args0` with a path separator is made absolute; a bare name goes through `exec.LookPath`; `os.Executable` is the fallback. The path is never symlink-resolved. `func (b binaryID) changed() bool`: `os.Stat(b.path)` names another file (`os.SameFile` is false) or a different size or modification time; false on any stat error.
  - `var runVersion = func(path string) error` (runs `<path> version` with a 5 s timeout).
  - `func reexec(path string, args, env []string) error`: `syscall.Exec` on Unix; `errors.ErrUnsupported` on Windows.
  - `modeUpgradeFinal`; `binaryTickMsg`; `Model.bin binaryID`, `Model.finalSeen int64` (the drain ID already handled), `Model.reexec string`, `Model.goos string` (`runtime.GOOS`; tests set it).
  - `Run` calls `invokedBinary(os.Args[0])` before it opens the bus and, after the program has quit and the client is closed, calls `reexec(m.reexec, os.Args, os.Environ())` when the final model has `reexec != ""`.

Behavior: on a `statusMsg` with `Upgrade.FinalAt > 0`, `c.b.Drained()` true and `Upgrade.ID != finalSeen`, the model enters `modeUpgradeFinal` from any mode (compose text is kept). When `FinalAt` returns to 0 (cancel) it leaves it.
- macOS and Linux: the screen reads `Agentbus upgrade in progress, waiting for the new binary at <path>.`, then `<hint>`, then `This TUI restarts by itself when the new build appears. r restarts now (use it if you installed before starting this TUI). q quits; esc keeps this build running (not upgraded).` A 1 s tick checks `bin.changed()`; when it is true on two ticks in a row with the same file identity and `runVersion` returns nil, set `reexec` and quit. `r` sets `reexec` and quits when `runVersion` returns nil, and shows its error otherwise (a TUI started on the new build during the drain sees no later change to wait for). `esc` sets `finalSeen` and returns to normal mode.
- Windows: the screen reads exactly `Agentbus upgrade in progress, TUI must be upgraded now. Press any key to exit, and then upgrade agentbus before restarting.` and, for a known mechanism, ``Run `<Command>` to upgrade and then run `agentbus tui` to resume``. Any key quits. No tick is scheduled.

- [ ] **Step 1: Write the failing tests.**
  - `binary_test.go`: `TestInvokedBinary`: a bare name found through a `PATH` directory set with `t.Setenv` gives a path inside that directory (write the file with mode 0755, and name it with `.exe` on Windows, or `LookPath` will not find it); a relative name with a separator gives an absolute path. `TestBinaryChangedSymlinkSwap` (skipped on Windows): `bin/agentbus` links to `v1/agentbus`; after the link is repointed to `v2/agentbus`, `changed()` is true and `path` is the same. `TestBinaryChangedInPlace`: rewriting the file with other bytes and a new modification time gives true; an untouched file gives false; a removed file gives false. `TestReexecMissingBinary` (Unix build tag): an absent path returns an error.
  - `upgrade_test.go`: `TestFinalScreenUnix` (`goos = "linux"`): after `final` the view has `waiting for the new binary` and the path; one changed tick does not quit; with `runVersion` returning an error (a half-written file) no tick quits; a second changed tick with `runVersion` nil sets `reexec` and returns `tea.Quit`; `r` with an unchanged file sets `reexec` and returns `tea.Quit`; `esc` dismisses and the screen does not return for the same drain ID; a model whose bus opened after `FinalAt` never enters the mode; a cancel leaves it. `TestFinalScreenWindows` (`goos = "windows"`): the view has the decision 6 sentence exactly; with install `scoop` it has ``Run `scoop update agentbus` to upgrade and then run `agentbus tui` to resume``; with `unknown` it has no `Run` line; any key returns `tea.Quit`; no tick command is scheduled.
- [ ] **Step 2: Run** `go test ./internal/tui -run 'InvokedBinary|BinaryChanged|Reexec|FinalScreen' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement** as specified.
- [ ] **Step 4: Run** the Step 2 command and `go test ./internal/tui -count=1`. Expected: PASS.
- [ ] **Step 5: Check by hand, in a shell isolated as Global Constraints say,** that `invokedBinary` follows a Homebrew-style layout: build to a temp directory, link it from a second directory on `PATH`, start `agentbus tui`, start and force a drain from another shell, repoint the link to a second build, and confirm the TUI restarts. Report what you saw; if no terminal is available, say so and leave the check for Eric.
- [ ] **Step 6: Run `make verify`**, show the result, commit: `feat: TUI restarts on the new build after an upgrade (macOS, Linux) or exits with instructions (Windows)`.

---

## Phase C: #68, #69 and documents

### Task 13: Keyless register in a process with several conversations (#68)

**Files:**
- Modify: `internal/bus/sessions.go:429-524` (`registerKeyless`), `:526-641` (`registerKeyed`, case 4), `:849` (`Heartbeat`)
- Test: `internal/bus/sessions_keyed_test.go`, `internal/mcpserver/project_test.go`

**Interfaces:**
- Consumes: `keyed(t, b, name, key, mut...)`, `binding(t, b, key)` (`sessions_keyed_test.go`).
- Produces:
  - `func registerRefusal(held, name string) *Error`: the one source of the ADR 0025 decision 8 text now written out at `sessions.go:466` and `:560` (issue #69).
  - In `registerKeyless`, before the name walk, for a top-level register (with or without `Rename`): when this process owns two or more live top-level rows with a session key, a validation error `this process holds <n> conversations (<names, sorted, comma separated>), each registered with a session_key, so a register without session_key cannot tell which one you are. Register with the session_key from your session-start instructions.`
  - With one keyed row or none, behavior stays as it is, except that a top-level row dropped by the "one top-level name per process" delete also loses its `session_bindings` row (`DELETE ... WHERE sender = ? AND owner = ?`), as ADR 0035 decision 10 already does for a row reused in place.
  - In `registerKeyed`, `ClearOnNewKey` is ignored when this process already owns two or more live keyed top-level rows (`Clear` from a hook's `source` is unaffected).
  - `Heartbeat` refreshes only bindings whose sender has a session row owned by this process.

**State:** registering twice with the same arguments gives the same refusal or the same row. The refusal writes nothing.

- [ ] **Step 1: Write the failing tests** (`sessions_keyed_test.go`).
  - `TestKeylessRegisterWithTwoConversations`: one `Bus` holds `repo` (key A) and `repo2` (key B). A keyless register of `repo`, of `other`, and of `other` with `Rename` are each refused with the message above naming `repo, repo2`; afterwards both rows, both keys and both bindings are unchanged. Today the first two say `already registered as "repo2"` and the third deletes a row.
  - `TestKeylessRenameRetiresDroppedBinding`: one keyed row `repo` (key A); a keyless `Rename` to `other` succeeds, `repo` is gone and `binding(t, b, A)` finds nothing; after a `Heartbeat` it still finds nothing.
  - `TestKeylessOverAnotherOwnersKeyedRow`: another process holds keyed `repo`; a keyless register of `repo` here gets `repo2`, and the other row keeps its key and binding.
  - `TestClearOnNewKeyWithTwoConversations`: with `repo` (A) and `repo2` (B) held, a register with key C and `ClearOnNewKey` gets `repo3` and retires nothing. With only `repo` (A) held, key B and `ClearOnNewKey` still takes over `repo` (the `agy` CLI case, unchanged).
  - `TestHeartbeatSkipsOrphanBindings`: a binding row whose sender has no session row keeps its `updated_at` across a `Heartbeat` and is pruned by `Tick` once it is old enough.
  - `TestRegisterToolKeylessInSharedProcess` (`project_test.go`): through the `register` tool, the refusal arrives as a `validation` envelope.
- [ ] **Step 2: Run** `go test ./internal/bus ./internal/mcpserver -run 'TwoConversations|RetiresDroppedBinding|AnotherOwnersKeyed|OrphanBindings|SharedProcess' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement** as specified.
- [ ] **Step 4: Run** the Step 2 command and `go test ./internal/bus ./internal/mcpserver ./internal/cli -count=1`. Expected: PASS.
- [ ] **Step 5: Run `make verify` and `make test-race`**, show both results, commit: `fix: keyless register is refused in a process that holds several keyed conversations (#68)`.

### Task 14: Deferred review findings, behavior (#69)

**Files:**
- Modify: `internal/mcpserver/server.go:462-496`, `internal/bus/wait.go:54-57`, `internal/cli/wait.go:88-90`, `internal/cli/watch.go:73-75`, `internal/cli/identity.go:154-157`, `internal/cli/hookinput.go`, `internal/cli/stophook.go:53-86`, `internal/cli/antigravity.go:68-71`, `:100`, `main.go:238-239`, `:286-287`, `:348-357`, `:447-453`
- Test: `internal/mcpserver/project_test.go`, `internal/bus/wait_test.go`, `internal/cli/hookinput_test.go`, `internal/cli/antigravity_test.go`, `internal/cli/stophook_test.go`, `main_test.go:391`

**Interfaces:**
- Consumes: `sessionAndBus`, `repoDir` (`project_test.go`), `putHandoff`.
- Produces:
  - `var ErrHarnessMismatch = errors.New("session belongs to another harness process")` (package `bus`): `guardPoll` returns it where it returns `ErrSessionTaken` for a harness difference today. `cli.ErrWaitMismatch`: `Wait` and `Watch` return it; `main` prints `agentbus: <name> is registered from a different harness process than this wait's (a wrapper such as bwrap or op run sits between them?); not waiting` to stderr and exits 3. A wait replaced by a newer wait stays silent.
  - `register`: a handoff's directory is used only when `validDir` accepts it; otherwise the next source applies, as if the handoff had none. `Clear` and `ClearOnNewKey` are set only when `ho.Harness.Pid > 0` and it equals `b.Harness()`; when both are known and differ, the server logs `handoff harness <pid> differs from this server's <pid>; treating the session as a separate conversation` once per key. `identity.go:154-157` gets the same `Pid > 0` condition.
  - `ReadHookInput`: on a `*json.UnmarshalTypeError` it returns the fields that did decode and `true`; any other error still returns the zero value and `false`.
  - `stopReason(b, cfg, as, withChannels bool)`: `StopHookAntigravity` passes false, and the reason then reads `Agentbus: <n> new message(s) for <as>. Call receive ...` with no channel list.
  - `StopHookAntigravity` returns early when `ExecutionNum != 0`. `IdentityAntigravity` uses `workspacePaths[0]` when `cwd` is empty or not an existing absolute directory.
  - An unknown `-format` on `stop-hook` and `unpark` prints `agentbus <cmd>: unknown -format "<v>" (want claude, codex, grok or antigravity); doing nothing` to stderr and exits 0 (a hook must not fail its harness).

- [ ] **Step 1: Write the failing tests.**
  - `TestRegisterIgnoresDeletedHandoffDir` (`project_test.go`): a handoff whose directory was removed: `register` succeeds and the session's directory is the `cwd` argument's, or unset when there is none; the removed path is stored nowhere.
  - `TestRegisterZeroHarnessNeverClears`: a handoff with a zero harness and `source: "clear"`, on a server whose harness is also zero: the predecessor row is not retired (the new key gets `repo2`).
  - `TestWaitHarnessMismatch` (`wait_test.go`): a guarded wait whose harness differs returns `ErrHarnessMismatch`; one displaced by a re-register from the same harness still returns `ErrSessionTaken`. `TestWaitHarnessMismatchLine` (`main_test.go`): exit 3 and the stderr line; the replaced case prints nothing.
  - `TestReadHookInputPartial` (`hookinput_test.go`): `{"cwd":"<dir>","session_id":5}` gives the `cwd` and `true`; `{"cwd":` gives `false`.
  - `TestAntigravityStopReasonHasNoChannels`: the reason has the count and `receive` and none of the channel names; `TestStopHookReasonKeepsChannels` pins that the other harnesses keep them.
  - `TestAntigravityStopNegativeExecutionNum`: `executionNum: -1` prints nothing. `TestAntigravityCwdFallback`: a `cwd` that does not exist with a valid `workspacePaths[0]` resolves from the latter.
  - Rewrite `TestHookFormatFlag` (`main_test.go:391`): an unknown format exits 0 with the stderr line for both commands.
- [ ] **Step 2: Run** `go test ./internal/bus ./internal/cli ./internal/mcpserver . -run 'DeletedHandoffDir|ZeroHarness|HarnessMismatch|InputPartial|NoChannels|KeepsChannels|NegativeExecutionNum|CwdFallback|HookFormatFlag' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement** as specified.
- [ ] **Step 4: Run** the Step 2 command and `go test ./... -count=1`. Expected: PASS.
- [ ] **Step 5: Run `make verify`**, show the result, commit: `fix: deferred session-key review findings: handoff checks, hook input, Antigravity stop, format flag (#69)`.

### Task 15: Deferred review findings, tidy-ups (#69)

**Files:**
- Modify: `internal/cli/subagenthook.go:59-60`, `internal/cli/park.go:62`, `:104-120`, `internal/cli/harnesses.go:156`, `:215`, `:244`, `:253`, `internal/cli/init.go:300`, `internal/cli/antigravity_hooks.go:141`, `internal/cli/uninstall.go`, `internal/mcpserver/server.go:537-606`
- Test: `internal/cli/subagenthook_test.go`, the test files that call the deleted functions

**Interfaces:**
- Produces (no behavior change except the first):
  - `SubagentHook` returns before `SessionLive` when the parent name is empty.
  - Deleted: `cli.Unpark`, `cli.StdinHookCwd`, `cli.ReadHookCwd`, `detectDirs()` (callers use the harness's `dirs` directly). Their tests move to the function that is used in production (`UnparkHook`, `ReadHookInput`) or go with them when they pin nothing else.
  - `func (s *server) persistSubscription(as, channel string, add bool) (note string)` (or the equivalent free function in `server.go`) replaces the four copies in `subscribe` and `unsubscribe`.
  - `removeAntigravityHooks` no longer returns `present`; its one caller derives it from the removed count.
  - `install` and `uninstall` read Antigravity's `hooks.json` once and pass the parsed value on.

- [ ] **Step 1: Write the failing test** `TestSubagentHookEmptyParent` (`subagenthook_test.go`): a payload that resolves to no parent makes no `SessionLive` query (count through a seam, or assert no bus is opened) and prints nothing.
- [ ] **Step 2: Run** `go test ./internal/cli -run SubagentHookEmptyParent -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement** the list above, one item at a time, running `go build ./... && go test ./internal/cli ./internal/mcpserver -count=1` after each. Confirm with `rg -n 'StdinHookCwd|ReadHookCwd|detectDirs\(|cli\.Unpark\b' . --glob '*.go'` that nothing refers to a deleted name.
- [ ] **Step 4: Run** `go test ./... -count=1`. Expected: PASS, with the subscribe and unsubscribe tests in `internal/mcpserver` unchanged.
- [ ] **Step 5: Run `make verify`**, show the result, commit: `refactor: remove dead hook helpers and duplicate persist and parse paths (#69)`.

### Task 16: Deferred review findings, tests (#69)

Tests only. A test that fails here has found a bug: stop and report it; do not change production code in this task.

**Files:**
- Modify: `internal/bus/sessionkey_test.go:47-160`, `internal/bus/sessions_keyed_test.go:137-160`, `:296`, `internal/bus/admin_test.go:334`, `internal/mcpserver/project_test.go:277`, `internal/cli/identity_keyed_test.go:273`, `internal/cli/waitlock_test.go:255`, `internal/cli/watch_test.go`, `internal/cli/harnesses_test.go:178`, `internal/cli/antigravity_test.go`, `main_test.go:391-420`

**Interfaces:**
- Consumes: `newTestBus` (its `Now` can be pinned), `putHandoff`, `handoffCount`, `testRoot`, `runIdentityHook`, `execBinIn`.

- [ ] **Step 1: Bus tests.**
  - `TestHookHandoffLifecycle` (`:47`): pin `b.Now` and step it by hand; check every error it drops today.
  - `TestHookHandoffConcurrentPut` (`:110`) and `TestSessionKeyLookups` (`:139`): check every returned error.
  - New: `TestHookHandoffCrossKey` (a put, consume or expiry for key A leaves key B's row alone); `TestHookHandoffExpiryBoundary` (visible when `Now` equals `expires_at`, gone 1 ms later); `TestHandoffHarnessStartMismatch` (a handoff with the server's pid and another start time never sets `Clear`, tested through `register` in `project_test.go`).
  - `TestKeyedConcurrentSameKey` (`:296`): also assert `binding_epoch == 2` on the surviving row. In the "clear by new key" subtest (`:137`), drop the `Rename` that does nothing.
  - `admin_test.go:334`: use `testRoot()` for the path written by raw SQL.
- [ ] **Step 2: Server and CLI tests.**
  - `TestRegisterHandoffNamedTUIRefused` (`project_test.go:277`): also assert the handoff row is still there. New `TestRegisterRenameRefusedKeepsHandoff`. New `TestRegisterGitRootFailingNameRule`: a repository directory whose base name breaks `NameRule` (a space) registers under the name the caller passed, with no error from the default-name path (`project.go:83-85`).
  - `TestIdentityHookConfiguredIdentity` (`identity_keyed_test.go:273`): add the case where a live row already holds the configured name under this key (the hook prints that name). New `TestIdentityHookWarnOmitsInput`: with an unreadable data directory, the `warn` output contains neither the `cwd` nor any stdin field value.
  - Rename `TestAcquireWaitLockSubagentDoesNotScanOrRecordHarness` (`waitlock_test.go:255`) to `TestAcquireWaitLockSubagentRecordsNoHarness`, and fix any other test name or comment that `rg -n 'Scan' internal/cli/*_test.go` shows still describing the removed process scan.
  - New `TestWatchKeepsWatching` (`watch_test.go`), the twin of `TestWaitKeepsWaiting` (`wait_orphan_test.go:193`): with `NoHarnessWatch`, ending the session row does not end the watch.
  - `TestWantsAnyDetectDir` (`harnesses_test.go:178`): add a harness forced by flag with none of its directories present.
- [ ] **Step 3: Antigravity binary tests** (`main_test.go:391-420`, `antigravity_test.go`): give the tests at `:391` and `:404` a registered Antigravity session with an unread message, and assert the output is the Antigravity envelope (`injectSteps` or its `Stop` form), which a fall-through to the Claude format would not produce. New `TestAntigravityLapsedRootSubagent` (a subagent payload whose root conversation has no live row prints nothing and exits 0) and `TestAntigravityStopNudgeOnly` (no unread message, status nudge due: the reason is the nudge alone).
- [ ] **Step 4: Run** `go test ./... -count=1`. Expected: PASS. For each new test, break the line it pins by hand once, see it fail, and restore it; list the tests checked that way in the task report.
- [ ] **Step 5: Run `make verify`**, show the result, commit: `test: close the test gaps deferred from the session-key and Antigravity reviews (#69)`.

### Task 17: ADR 0037, ADR amendments, install guide, README, release notes

**Files:**
- Create: `docs/adr/0037-coordinated-upgrade.md`, `release/notes-v1.24.0.md`
- Modify: `docs/adr/0035-session-key-identity-and-workspace-scoping.md`, `docs/adr/0036-antigravity-harness-support.md:50`, `docs/install.md`, `docs/configuration-proposal.md`, `README.md`

No code. Check every statement against the code as it now is (run the command, read the constant); do not copy from this plan without checking. Before committing, read the diff for private hostnames, user names and machine paths: the repository is public.

- [ ] **Step 1: `docs/adr/0037-coordinated-upgrade.md`**, in the shape of ADR 0035: Context (no daemon; a floor-raising upgrade stops every running process at once; issue #66); `### Human decisions (Eric, 2026-12-09)` with the spec's nine decisions in its words; `### Proposed implementation rulings` with builder decisions 1 to 12, 14 and 15 from this plan as built; `### Open questions` with Open design gaps 1 and 2 above, each with its options; Consequences (1.23.x has no `restart_required` check, so a running 1.23.x process is not stopped and a newly started one refuses the schema 17 database; the upgrade from 1.23.x is not coordinated; the drain cannot wedge because every reader advances it and the deadline forces it; exit code 5).
- [ ] **Step 2: Amend ADR 0035.** Under decision 7 add `Amended 2026-12-09 (ADR 0037): removed. min_compatible_schema is 17, schema 16 processes are not expected to keep working, and SessionStart always hands off by session key. Keyless registration stays for harnesses with no session hook (Grok Build).` Under the implementation rulings add the #68 ruling (Task 13: refusal with two or more keyed conversations; a dropped keyed row loses its binding; `ClearOnNewKey` ignored with two or more). In ADR 0036 line 50, say the `Stop` reason carries counts and the wake instruction only.
- [ ] **Step 3: `docs/install.md`.** Add `## Upgrading` before `## Before first run`: what `agentbus upgrade` does (notice, ready replies, deadline of `upgrade_drain_minutes`, final message), the macOS and Linux flow (install as soon as it starts; TUI restarts itself; agents reconnect), the Windows flow (wait for the printed install command, install, restart agents and the TUI), `--status`, `--force`, `--cancel`, the TUI key `U`, what agents see (`upgrade_in_progress`, `restart_required`, wait exit 5), and a paragraph `From 1.23.x` saying that upgrade is not coordinated: stop every agent session and the TUI, install, start them again. Replace the Windows text at `:108-110` with a pointer to that section. Fix the Antigravity verification step at `:638-640` (running agents do not keep working across this upgrade). Add `upgrade_drain_minutes` (default 30, 1 to 1440) to the table under `## User-configurable values` in `docs/configuration-proposal.md` and wherever `docs/install.md` lists configuration keys. Update the hook `-format` text at `:703-707` (stderr line, exit 0). Issue #69: reword the `mcp_config.json` step at `:597-602` so it reads as adding one entry to an existing file; add `agy` to the second-run uninstall text at `:261-264`; reflow ragged paragraphs you touch.
- [ ] **Step 4: `README.md`.** Under `### From the shell` add `agentbus upgrade` (three lines, link to the install guide section); add exit 5 to the `wait` entry and reflow the `park` and `wait` entries (`:211-232`); list all three Antigravity detection directories at `:107` (read them from `internal/cli/harnesses.go`); mention key `U` where the TUI keys are listed.
- [ ] **Step 5: `release/notes-v1.24.0.md`**, in the shape of `release/notes-v1.23.2.md`: a summary; `## Coordinated upgrade`; `## Fixes` (#67, #68, the user-visible #69 items, including: `agentbus identity` now reads stdin, and a caller that leaves a pipe open without closing it waits 500 ms); `## Changes that can break scripts` (wait and watch exit 5; unknown hook `-format` now prints to stderr; keyless register refused with several keyed conversations; `min_compatible_schema` 17); `## Upgrading` beginning with: `The upgrade from 1.23.x is not coordinated. Stop every agent session and the TUI, install this version, then start them again. Nothing stops a 1.23.x process that is left running: it has no compatibility check, knows nothing of the new schema or of drains, and must be stopped by hand. A 1.23.x binary started afterward refuses to open the database ("database schema version 17 is newer than this binary supports"). No data is lost.` (verified against `git show v1.23.2:internal/bus/bus.go`: schema 16, no `restart_required`; check again before writing) and ending with one sentence that later upgrades use `agentbus upgrade`.
- [ ] **Step 6: Verify.** `rg -n 'agentbus upgrade' README.md docs/install.md release/notes-v1.24.0.md docs/adr/0037-coordinated-upgrade.md` shows each file; run the built binary's `upgrade -status` and `help` in a shell isolated as Global Constraints say and compare with the documents; `rg -n 'decision 7' docs internal --glob '!docs/superpowers/**'` shows no text that still describes the pre-upgrade path as current.
- [ ] **Step 7: Run `make verify`**, show the result, commit: `docs: ADR 0037 coordinated upgrade, upgrading guide and 1.24.0 release notes`.

---

## Self-review record

- Spec coverage: phases and participants (Task 5); messages and tags (Task 5); coordinator command and install hint (Tasks 9, 10); TUI key and final behavior (Tasks 11, 12); server refusal and exit, subagent-only servers (Task 7); registration during a drain (Task 6); wait, watch and hooks (Task 8); schema 17, floor 17, decision 7 removal (Tasks 3, 4); cancel, crash, attach, second runs (Tasks 5, 10); ADRs, guide, release notes (Task 17). Issue #67: Task 1. Issue #68: Task 13. Issue #69: code items in Tasks 2, 4, 13, 14, 15; test items in Tasks 1, 2, 3, 4, 8, 16; document items in Task 17; the "pre-upgrade detection is sticky" item is superseded by Task 4.
- Names used across tasks: `DrainStatus`, `DrainParticipant.State`, `Drained`, `OpenedAt`, `DrainExit`, `GuardUpgrade`, `ErrUpgradeInProgress`, `DrainSilencesStop`, `DrainAdmitsHook`, `ErrRestartRequired`, `ErrWaitRestart`, `InstallMechanism`, `CurrentInstall`, `HarnessSession`.
