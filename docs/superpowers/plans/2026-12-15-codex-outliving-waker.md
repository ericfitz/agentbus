# Outliving Codex waker (#82) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or
> superpowers:executing-plans to implement this plan task-by-task.

**Goal:** Let a live `agentbus mcp` or agentbus TUI process run `codex queue --resume` for a Codex
thread whose own `agentbus mcp` has exited, off by default (`codex_wake_unloaded`), DMs only,
bounded by a durable per-identity record.

**Architecture:** A new table `codex_wake_targets` (schema 18, additive) holds one row per Codex
identity, written by the #77 bridge. Processes that pass the bridge's probes compete for a second
ranked lease, `codex-wake`; the holder checks the rows every few seconds and fires with one
conditional update per wake. The #84 headless count moves from the bridge's memory into the row,
so both wakers share it.

**Tech Stack:** Go, `modernc.org/sqlite`, the existing `fakedaemon` and `fakecodex` test rigs.

**Spec (frozen):** `docs/superpowers/specs/2026-12-14-codex-outliving-waker-design.md`. Read
"Proposed design" and "Live-check results and the auto_review ruling" before any task. Live-check
facts: `docs/superpowers/specs/2026-12-12-codex-wake-spike-findings.md`, "#82 live checks
(2026-12-15)". Decisions: `docs/adr/0039-codex-outliving-waker.md`.

## Global Constraints

- The design is frozen. A gap is reported to the controller, never filled with new policy. Items
  marked "builder's call" below are this plan's and may be changed only by a later plan edit.
- Done gate, every task: `make verify > "${TMPDIR:-/tmp}/agentbus-82-task<N>-verify.log" 2>&1; echo
  "exit=$?"; tail -n 15 "${TMPDIR:-/tmp}/agentbus-82-task<N>-verify.log"`. Show the exit code and
  the tail in the report. A subset (one package, no lint) is not done.
- Tests use fakes only: `fakedaemon`, `fakecodex`, a `codexwake.Queuer` double, a fake
  `procs.Table`. Data directories are `t.TempDir()`; no test reads or writes
  `~/.local/share/agentbus` or `~/.codex`, and none runs a real `codex`.
- Time: wherever a clock decides (grace, lease expiry, handoff expiry, marker mtime, probe
  backoff) the test sets `b.Now`; no real-time sleep stands in for it. Polling helpers
  (`eventually`, `steady`) are allowed only to wait for a goroutine.
- Schema 18 is additive: `minCompatibleSchema` stays 17 and no statement in a schema-17 build may
  fail against a schema-18 file.
- Unknown states are rejected by default: an unknown thread status, drain phase, command outcome
  or read error means no command. Each such branch has a test.
- Every new `Bus` method that writes calls `b.errRestartRequired()` first and is added to the
  table in `TestWritersRefuseWhenIncompatible`.
- Every bug fix found on the way gets a regression test that fails without the fix; report both
  runs. After a fix, search for the same pattern elsewhere and fix or list it.
- American English in code, comments, logs and docs. Log lines: one per state change, never one
  per pass.
- Windows: the waker never starts. `make verify` cross-vets Linux and Windows; new files that use
  Unix sockets follow the build tags `internal/codexwake` already uses.
- One commit per task on `outliving-waker-82`; stage only that task's files; no push. Commit
  trailer as the controller gives it.

## Rebase and overlap (read before Task 1)

`minors-85` merges to `main` before this work starts. **Task 1 begins with `git fetch && git rebase
main`** (the branch holds only docs, so no conflict is expected) and a green `make verify` on the
rebased tree before any edit. Files both change, so find code by function name, never by the line
numbers of an older read:

| File | `minors-85` changes | This plan |
|---|---|---|
| `internal/bus/bus.go` | `openBus` VACUUM, seam field `afterMarkerDir` | `Close` (lease release), Task 3 |
| `internal/bus/humanturn.go` | `closeInternal` inlined; `NoteHumanTurn` retries after a `Reset` race | `NoteHumanTurn` mtime, `TakeHumanTurnAt`, Task 2 |
| `internal/bus/upgrade.go`, `wake.go` | `DrainAdmitsHook`, `scanDrainRow`, `readWake` | read only (`DrainStatus`, `liveCutoff`) |
| `internal/cli/stophook.go`, `park.go`, `identity.go` | hook harness lookup, drain check | `UnloadedWakePrompt` (Task 5), protocol text (Task 8) |
| `internal/codexwake/bridge_test.go`, `client_test.go`, fakes | deterministic tests, `fakecodex.alive`, fake daemon restart | new tests beside them (Tasks 4, 5) |
| `internal/mcpserver/wake.go`, `wake_test.go` | seam `wakeBeforePrompt`, `Prompt` closure | `Deps` wiring, `received`, `registered` (Task 4) |
| `internal/tui/client.go` | action deadlines, subscribe order | `newClient`, `close` (Task 7) |
| `docs/install.md` | several paragraphs | "Codex idle wake" (Task 8) |

`tui-wake-89` (#89, not merged) also edits the body of `wakeOff` in `internal/mcpserver/wake.go`
and the cap bullet and "Checking the cap by hand" in `docs/install.md`. Whichever lands second
rebases. #89's `w` key writes a human-turn marker only for an online agent; if that agent quits
before its bridge takes the marker, the lease holder takes it (the "prompt, quit, DM" case).

## File map

| File | Responsibility |
|---|---|
| `internal/bus/schema.go`, `migrate.go` | schema 18: table and lease row (Task 1) |
| `internal/bus/codexwaketargets.go` (new) | target row: arm, read, counts, deletes (Task 2); candidates, claim, result, host check (Task 3) |
| `internal/bus/humanturn.go` | marker mtime (Task 2) |
| `internal/bus/maintenance.go`, `bus.go` | named lease, sweep step, release on `Close` (Tasks 2, 3) |
| `internal/bus/sessions.go`, `admin.go` | row deletes on register and reset (Tasks 1, 2) |
| `internal/codexwake/bridge.go`, `client.go` | durable-count `Deps`; `StatusOf` (Tasks 4, 5) |
| `internal/config/config.go` | `codex_wake_unloaded` (Task 5) |
| `internal/cli/stophook.go` | `UnloadedWakePrompt` (Task 5) |
| `internal/mcpserver/wake.go` | bridge wiring to the row (Task 4) |
| `internal/mcpserver/unloadedwake.go` (new) | the waker: one pass (Task 6), loop, probes, lease (Task 7) |
| `internal/mcpserver/server.go`, `internal/tui/client.go` | start and stop the waker (Task 7) |
| docs | Task 8 |

## Builder's calls (values and layout the spec leaves to the builder)

1. Columns: `sender` (primary key), `thread_id`, `socket_path`, `harness_pid`, `harness_start`,
   `human_seen_at`, `headless_wakes`, `last_wake_at`, `wakes_unanswered`, `failed_wakes`, `off`.
   `failed_wakes` is the exit-1 streak behind `off`; times are Unix ms.
2. Lease: a second row `codex-wake` in `leases`, ranked exactly as `maintenance` (ADR 0034).
   Expiry 150 s, renewed once less than half remains, released on clean stop.
3. Poll 5 s; settle 2 s (two status reads that must agree); grace 90 s, which is above the 60 s
   command timeout plus the reload (about 11 s), so a wake in flight is never fired twice.
4. Caps: `headless_wakes` under 3 (`Timing.MaxHeadlessWakes`), `wakes_unanswered` under 3,
   `failed_wakes` 3 sets `off`. No config keys.
5. Probe retry: a process whose probes fail tries again every 60 s; it does not compete meanwhile.
6. The waker lives in `internal/mcpserver` (it needs `bus`, `cli` and `codexwake`); the agentbus
   TUI already imports that package.
7. Rule 4 reads: loaded means in `thread/loaded/list` and `thread/read` says `idle`; not loaded
   means absent from the list and `thread/read` says `notLoaded`. Any other pair, or an RPC error
   (a deleted thread), is no command.
8. Host check: a handoff row with an unknown harness pid (0) counts as another host (fails closed).
9. The claim's `WHERE` also re-checks `off`, both caps and "no live session", so the update is
   atomic against the in-process bridge.
10. Every fire counts when its update commits, whatever the command then does (spec: "each such
    fire counts"). An `OutcomeUnknown` result leaves `failed_wakes` alone.
11. Exit 2 (`OutcomeRejected`) turns this process's waker off and releases the lease, as the bridge
    turns itself off; the reason is `codex queue rejected the arguments`.
12. The in-process bridge writes only `headless_wakes` (and arms the row). Its loop guard stays in
    memory; `wakes_unanswered` and `last_wake_at` belong to the outliving waker.
13. The bridge caps on `max(in-memory count, durable count)` and withholds the wake when the
    durable count cannot be read (fails closed).
14. `NoteCodexWakeReceive` reads first and writes only when `wakes_unanswered` is not 0, so an
    ordinary `receive` adds no write.
15. `TakeHumanTurn` stays (a wrapper) so #89 and existing tests compile; `TakeHumanTurnAt` is new.
16. Wake text count: the number of qualifying DMs, not of all wakeable messages.
17. Agent-facing copy in Task 8 (protocol line, skill paragraph).

## A fact every test author needs

Each fire adds 1 to both `headless_wakes` and `wakes_unanswered`, and both limits are 3. Arming
never lowers either. A test that needs a fourth fire on one row must say how it gets there: a
`NoteHumanTurn` (zeroes `headless_wakes` when taken), a `NoteCodexWakeReceive` (zeroes
`wakes_unanswered`), or raised limits passed to `ClaimCodexWake` or set in `unloadedTiming`. Do
not "fix" such a test by making the arm reset counts or by not counting a failed fire: both break
decision 7A.

## Review Focus

- **Default off costs nothing.** With `codex_wake_unloaded` false: no probe, no daemon connection,
  no lease write, no log line (Task 7, `TestUnloadedOffByDefault`).
- **A wake that silently did not run.** `codex queue` exits 0 for a refused resume and a paused
  queue; only `wakes_unanswered` stops it (Task 6, `TestUnloadedExitZeroWithoutATurn...`).
- **Stale rows written or left by other builds.** A schema-17 process renames, resets and prunes
  without touching the table; rule 2's binding check and the sweep must make such rows inert
  (Task 3 candidates tests, Task 2 sweep test).
- **A holder whose environment resolves another socket** holds the lease and wakes nothing. It
  must log once and never fire (Task 6 rule 2 case; Task 8 documents the limit).
- **No hook, durable count.** Without a working `UserPromptSubmit` hook an identity now gets 3
  wakes for the life of its row, not 3 per process (Task 4 `TestWakeCapSurvivesNewProcess`; Task 8
  rewrites the install.md paragraph that says "per process").

---

### Task 1: schema 18: `codex_wake_targets` and the `codex-wake` lease row

**Files:** `internal/bus/schema.go`, `migrate.go`, `admin.go` (`Reset`), `migrate_test.go`,
`bus_test.go`.

First: rebase and verify (see "Rebase and overlap").

- `schema.go`: `schemaVersion = 18`; `minCompatibleSchema` stays 17 (update its comment: schema
  18 is additive). New const `codexWakeDDL`, idempotent, placed in `schema` after the `leases`
  table is created (its `INSERT` needs that table):

  ```sql
  CREATE TABLE IF NOT EXISTS codex_wake_targets (
    sender TEXT PRIMARY KEY,
    thread_id TEXT NOT NULL,
    socket_path TEXT NOT NULL,
    harness_pid INTEGER NOT NULL DEFAULT 0,
    harness_start INTEGER NOT NULL DEFAULT 0,
    human_seen_at INTEGER NOT NULL DEFAULT 0,
    headless_wakes INTEGER NOT NULL DEFAULT 0,
    last_wake_at INTEGER NOT NULL DEFAULT 0,
    wakes_unanswered INTEGER NOT NULL DEFAULT 0,
    failed_wakes INTEGER NOT NULL DEFAULT 0,
    off INTEGER NOT NULL DEFAULT 0 CHECK (off IN (0,1))
  );
  INSERT OR IGNORE INTO leases(name, owner, expires_at) VALUES ('codex-wake', '', 0);
  ```
- `migrate.go`: `migrations[17] = addTables` with a comment naming the table and the lease row;
  correct the block comment above `migrations` (schema 18 is additive, the floor stays 17).
- `Reset`: add `codex_wake_targets` to the delete list. Its unconditioned `UPDATE leases` already
  clears the new row.

**Tests** (helper `shapeV17(t, stmts...)` beside `shapeV16`: open fresh, `DROP TABLE
codex_wake_targets`, `DELETE FROM leases WHERE name='codex-wake'`, `PRAGMA user_version = 17`,
close):

- `TestSchema18Fresh`: `user_version` 18; the table has exactly the 11 columns above; `leases` has
  `maintenance` and `codex-wake`; `meta.min_compatible_schema` is 17.
- `TestMigrate17To18`: a `shapeV17` file holding a session row, a binding and a held `maintenance`
  lease. Two passes of `reopenQuiet`: `user_version` 18, table and lease row present, floor 17,
  the three old rows unchanged. **Second run:** a row inserted into `codex_wake_targets` after pass
  1 survives pass 2, and `SELECT type,name,sql FROM sqlite_master ORDER BY name` plus the `leases`
  rows are identical after pass 1 and pass 2.
- `TestMigrate17To18TwoOpeners` (overlapping runs): the `migrateHook` pattern of
  `TestMigrate16To17TwoOpeners`; both opens succeed, one `codex-wake` row.
- `TestSchema18Leftovers` (a failed run's leftovers): (a) `user_version` 18 with the table and the
  lease row missing (a crash between the migration commit and the schema DDL): `Open` creates
  both; (b) `user_version` 17 with the table already present and holding a row: `Open` succeeds
  and keeps the row.
- `TestSchema17HandleOnSchema18`: on a schema-18 file with one target row, `rawDB` stands in for a
  schema-17 process. Assert what its `Open` reads (`user_version` 18, `min_compatible_schema` 17,
  compared with the literal 17) and run the statements a schema-17 build runs, copied as test
  constants from the current code before this task's edits: the heartbeat `UPDATE`, the
  `maintenance` lease take from `claimLease`, `DELETE FROM session_bindings`, and `Reset`'s
  `UPDATE leases SET ...`. Each succeeds; the target row is intact; the `codex-wake` row exists.
  A schema-18 `Open` of the file then succeeds.
- `TestOpenNewerSchemaWithinFloor`: set `user_version = schemaVersion+1`, add a table the build
  does not know, close; `Open` succeeds, `sqlite_master` is unchanged by it (no DDL) and
  `Heartbeat` works. This is the code path a schema-17 build takes on a schema-18 file. If an
  equivalent test exists, extend it instead.
- `TestResetClearsCodexWakeTargets`.

`leases` now has two rows. `internal/mcpserver/server_test.go` reads `SELECT owner FROM leases`
with no name (find it with `rg -n "FROM leases" internal --glob '*_test.go'`): add `WHERE
name='maintenance'` there and to any other unfiltered read the search shows, and list them in the
report.

**Acceptance:** tests above; every existing migration and lease test passes unedited except the
unfiltered reads just named and any that pins the literal 17 as the latest version; done gate.

### Task 2: target row lifecycle and the human-turn marker's mtime

**Files:** new `internal/bus/codexwaketargets.go`, `codexwaketargets_test.go`;
`internal/bus/humanturn.go`, `humanturn_test.go`; `sessions.go` (`RegisterSession`);
`maintenance.go` (`Tick`); `bus_test.go` (the incompatible-writers table).

**Interfaces (produced):**

```go
type CodexWakeTarget struct {
	Sender, ThreadID, SocketPath                string
	Daemon                                      procs.Ref // harness of the process that armed the row
	HumanSeenAt, LastWakeAt                     int64     // Unix ms
	HeadlessWakes, WakesUnanswered, FailedWakes int
	Off                                         bool
}
func (b *Bus) ArmCodexWakeTarget(sender, threadID, socketPath string) error
func (b *Bus) CodexWakeTargetFor(sender string) (CodexWakeTarget, bool, error)
func (b *Bus) CountCodexBridgeWake(sender string) error
func (b *Bus) TakeCodexHumanTurn(sender string) bool
func (b *Bus) NoteCodexWakeReceive(sender string) error
func (b *Bus) DropCodexWakeTarget(sender string) error
func (b *Bus) TakeHumanTurnAt(as string) (at time.Time, ok bool)
```

- **#84 changes the spec asks for.** `NoteHumanTurn` sets the marker's mtime to `b.Now()`
  (`os.Chtimes`) whether it created the file or found it. `TakeHumanTurnAt` stats the marker for
  its mtime, then removes it; `ok` is true only for the caller whose `os.Remove` succeeded (if the
  stat failed but the remove succeeded, `at` is `b.Now()`). `TakeHumanTurn` becomes a wrapper.
- **`ArmCodexWakeTarget`** (the only writer that creates a row). Validation error unless
  `NameRule(sender)`, `ValidSessionKey(threadID)` and `filepath.IsAbs(socketPath)`. One
  transaction: require a live session row with `sender`, `owner = b.owner` and `session_key =
  threadID`, else the error `auth` returns for an identity this process does not own and no write;
  delete any row of another sender with this `thread_id`; then, if the sender has no row or its
  `thread_id` differs, replace it with a fresh row (`human_seen_at = now`, counts 0, `off` 0);
  otherwise update only `socket_path`, `harness_pid`, `harness_start` (from `b.harness`), `off = 0`
  and `failed_wakes = 0`. `headless_wakes`, `human_seen_at`, `last_wake_at` and `wakes_unanswered`
  are kept.
- `CountCodexBridgeWake`: `headless_wakes + 1`; no row is not an error.
- `TakeCodexHumanTurn`: `TakeHumanTurnAt`; when taken, set `human_seen_at` to the mtime and
  `headless_wakes = 0` (nothing else). A failed update is logged with `warnLimited` and the result
  is still true.
- `NoteCodexWakeReceive`: zero `wakes_unanswered` only (builder's call 14).
- **Deletes.** In `RegisterSession`, inside the registration transaction, for a top-level
  register: delete the rows of every dropped name (a rename), and `DELETE FROM codex_wake_targets
  WHERE sender = <registered name> AND thread_id <> <session key>` (a keyless register has key
  `''`, so its row goes). A subagent register deletes nothing. `Tick` gets a step `codex wake
  targets`, right after `session bindings`: delete rows with no `session_bindings` row where
  `session_key = thread_id AND sender = sender`. `DropCodexWakeTarget` is a plain delete (Task 4
  uses it for a non-Codex client).

**Tests:**

- `TestNoteHumanTurnRefreshesMtime`: `b.Now` at T1, note; at T2 (an hour later), note again;
  `TakeHumanTurnAt` returns T2 to the second, then `ok` false. `TestTakeHumanTurnAtSingleWinner`:
  8 goroutines, exactly one `ok`. `TestHumanTurnTakeOnce` passes unedited.
- `TestArmCreatesRow` (fields, `human_seen_at = now`, zeros, `Daemon` = `b.Harness()`);
  `TestArmTwiceKeepsCounts` (second run: counts and `human_seen_at` kept, `off` and `failed_wakes`
  cleared, socket and harness refreshed); `TestArmRefusedForNonOwner` (another handle, an ended
  session, a session under another key: error and no row); `TestArmNewThreadResetsRow`;
  `TestArmRemovesOtherSendersRowForThread`; `TestArmRejectsBadInput` (bad name, relative socket,
  invalid key).
- `TestRegisterRenameDeletesTarget`; `TestRegisterOtherKeyDeletesTarget`;
  `TestRegisterKeylessDeletesTarget`; `TestRegisterSameKeyKeepsTarget`;
  `TestSubagentRegisterKeepsTarget`.
- `TestTickDeletesTargetWithoutBinding`: the row stays while the binding exists; with `b.Now`
  past `cursor_idle_hours` and no live session, one `Tick` removes the binding and the row. Also a
  row whose binding maps the thread to another sender is removed.
- `TestTakeCodexHumanTurn` (mtime copied, `headless_wakes` 0, `wakes_unanswered` untouched; no
  marker: false and no change); `TestNoteCodexWakeReceive` (only `wakes_unanswered` changes; an
  unknown sender is a no-op); `TestCountCodexBridgeWake`.

**Acceptance:** tests above; `go test -race ./internal/bus/` passes; done gate.

### Task 3: the `codex-wake` lease and the waker's database half

**Files:** `internal/bus/maintenance.go`, `bus.go` (`Close`), `codexwaketargets.go`,
`codexwaketargets_test.go`, new `internal/bus/codexwakelease_test.go`, `bus_test.go`.

**Interfaces (consumed):** Task 2's `CodexWakeTarget`. **(produced):**

```go
func (b *Bus) TakeCodexWakeLease() bool   // take or renew; true while this process holds it
func (b *Bus) HoldsCodexWakeLease() bool  // read only
func (b *Bus) ReleaseCodexWakeLease()     // clears the row only if this process owns it
func (b *Bus) CodexWakeCandidates() ([]CodexWakeTarget, error)
func (b *Bus) ClaimCodexWake(t CodexWakeTarget, maxHeadless, maxUnanswered int) (bool, error)
func (b *Bus) NoteCodexWakeResult(sender string, failed bool) (off bool, err error)
func (b *Bus) CodexWakeHosted(t CodexWakeTarget, table procs.Table) (bool, error)
```

- **Lease.** `takeLease` and `claimLease` take the lease name and its time to live; the
  `maintenance` call sites pass what they use today, so its behavior and tests are unchanged.
  `TakeCodexWakeLease` uses name `codex-wake`, 150 s, the same rank and stale-read rules, and
  returns true without writing while this process owns the row and more than half the time is
  left. `Close` releases each lease this process took (a second taken flag beside `leaseTaken`);
  it never clears a row another owner holds.
- **`CodexWakeCandidates`**: rows, ordered by `sender`, with `off = 0`, a `session_bindings` row
  where `session_key = thread_id AND sender = sender`, and no live session row (heartbeat at or
  after `liveCutoff`) whose `sender` is the row's sender or whose `session_key` is its `thread_id`.
- **`ClaimCodexWake`** is the fire's one conditional update: set `last_wake_at = max(now,
  last_wake_at + 1)`, `wakes_unanswered + 1`, `headless_wakes + 1` where `sender` and `thread_id`
  match, `last_wake_at` equals `t.LastWakeAt`, `off = 0`, `headless_wakes < maxHeadless`,
  `wakes_unanswered < maxUnanswered`, and no live session holds the name or key. True only when
  one row changed.
- **`NoteCodexWakeResult`**: `failed` adds 1 to `failed_wakes` and sets `off = 1` when it reaches
  3; not failed sets `failed_wakes = 0`. Returns the row's `off`.
- **`CodexWakeHosted`** (decision 3A's handoff half): false when `HookHandoffFor(t.ThreadID)`
  finds nothing unexpired. Otherwise false when the handoff's harness is the row's daemon (same
  pid above 0, and equal starts or either start 0); true when its pid is 0 or below; else
  `procs.Alive(table, handoffHarness)`.

**Tests:**

- Lease (`codexwakelease_test.go`, mirroring `lease_rank_test.go` for the new row): expired row
  taken; equal rank never preempts; newer version preempts; TUI preempts an equal MCP; older never
  preempts; renewal inside the first half writes nothing and after it extends `expires_at`; a
  stale read cannot steal a renewed lease; `Close` and `ReleaseCodexWakeLease` clear only an owned
  row; taking either lease leaves the other row untouched; `Reset` clears the holder. All with
  `b.Now`.
- `TestCandidates`: table over one armed row: included once the session ended; excluded for `off`,
  a deleted binding, a binding mapped to another sender (written directly, as a schema-17 rename
  would leave it), a live row holding the name, and a live row holding the key under another name.
- `TestClaimTwoHandlesOneWinner`: two bus handles read the row, both claim: one true. Repeat 50
  rounds from two goroutines, each round starting from a fresh read of the row, with both limits
  passed as 1000: exactly one winner per round. `TestClaimSameMillisecond`: `b.Now` not advanced between a claim and a second
  claim made with the pre-claim read: the second is false. `TestClaimRefused`: at each cap, `off`,
  a live session, a changed `thread_id`.
- `TestWakeResult`: three failures set `off`; a success in between resets the streak;
  `ArmCodexWakeTarget` clears `off`.
- `TestHosted`: no handoff; handoff from the row's daemon; from another live process; from a dead
  process; pid 0; expired (`b.Now` 24 h on); a stale daemon pid on the row with a handoff from the
  new, live daemon (hosted: fails closed). Use a fake `procs.Table` (as
  `internal/procs/harness_test.go` does).

**Acceptance:** tests above; `go test -race ./internal/bus/` passes; every existing lease test
passes unedited; done gate.

### Task 4: the bridge keeps its headless count in the row

**Files:** `internal/codexwake/bridge.go`, `bridge_test.go`; `internal/mcpserver/wake.go`,
`wake_test.go`.

**Interfaces (consumed):** Task 2's `Bus` methods. **(produced)** new `codexwake.Deps` fields, all
optional (nil keeps today's in-memory behavior, so existing bridge tests pass unedited):

```go
Loaded   func() error        // each time ready finds the thread listed and loaded
Headless func() (int, error) // durable wakes since the last human prompt
Counted  func() error        // one counted wake, after the in-memory count
```

- `ready`: on success call `Loaded`; an error is one Warn (`codex wake target not recorded`) per
  state change and does not stop the bridge.
- `headlessCapped`: as today, then compare `max(b.headless, Headless())` with the cap. A
  `Headless` error withholds the wake with one Warn (`codex wake count unreadable; not waking`)
  until a read succeeds. The cap log's `wakes` is the compared value.
- `counted`: also call `Counted`; an error is one Warn.
- `wake.go`: `Loaded` is `ArmCodexWakeTarget(name, sessionKey, run.socket)`; `Headless` reads
  `CodexWakeTargetFor` (no row is 0); `Counted` arms, then `CountCodexBridgeWake`; `HumanTurn`
  becomes `TakeCodexHumanTurn(name)`. `received(as)` also calls `NoteCodexWakeReceive(as)` for a
  top-level `as` when `cfg.CodexWake` and the OS is not Windows, whatever the client. A top-level
  register by a client other than `codexClientName` calls `DropCodexWakeTarget(name)`, outside
  `m.mu`.

**Tests:**

- `bridge_test.go`, with a fake ledger (an int the three funcs share):
  `TestHeadlessCapUsesDurableCount` (ledger at 2, cap 3: one command, then capped);
  **`TestHeadlessCapAcrossReload`** (the spec's "cap holds across a simulated reload": a first
  `Bridge` fires 2 and ends; a new `Bridge` on the same ledger fires 1 and is capped; a human turn
  then allows 3 more); `TestHeadlessCapLedgerErrorWithholds` (and recovers);
  `TestCountedErrorStillCapsInMemory`; `TestLoadedCalledOnReady` (again after a reconnect).
- `wake_test.go`: `TestWakeArmsTargetRow` (thread id, the fake daemon's socket, `b.Harness()`);
  `TestWakeCapSurvivesNewProcess` (cap 3: Sam receives after each of three wakes; that manager
  stops and ends its sessions; a second bus handle and manager register Sam with the same key; a
  DM gives no command; `cli.UnparkHook` with prompt `go on`, then a DM: one command);
  `TestWakeReceiveZeroesUnanswered` (raise `wakes_unanswered` with `ClaimCodexWake` while Sam is
  offline, re-register, `receive`: 0); `TestWakeNonCodexRegisterDropsTarget` (a Claude client
  registers the freed name; the row is gone); `TestWakeSecondProcessLeavesMarker` passes unedited.

**Acceptance:** tests above; `go test -race -count=20 ./internal/codexwake/... ./internal/mcpserver/
-run 'Headless|WakeCap|WakeArms|WakeReceive|WakeNonCodex'` passes (output to a log, summary
shown); done gate.

### Task 5: config key, wake text, per-thread status read

**Files:** `internal/config/config.go`, `config_test.go`; `internal/cli/stophook.go`,
`wakeprompt_test.go`; `internal/codexwake/client.go`, `client_test.go`.

**Interfaces (produced):**

```go
CodexWakeUnloaded bool `json:"codex_wake_unloaded"` // config.Config, default false
func UnloadedWakePrompt(b *bus.Bus, cfg config.Config, as string) string // package cli
func (c *Client) StatusOf(ctx context.Context, threadID string) (Status, error) // package codexwake
```

- **Config.** Default false. The field comment is the key's description and must say: a live
  agentbus process may start an unattended turn in a closed Codex thread for a DM; the turn runs
  under the thread's stored sandbox and approval policy; with Codex's `approvals_reviewer =
  'auto_review'` such a turn can run commands outside the sandbox with no person present; read
  once at process start.
- **`UnloadedWakePrompt`**: the wake head with no status nudge and no channel names, counting only
  unreceived messages on `bus.DMChannel(as)` that are not `as`'s own and not from
  `bus.CoordinatorName`; `""` when there are none or on any error. It checks neither the drain nor
  liveness (the waker does). Text: `Agentbus: <N> new message(s) for <as>. Call receive (ack the
  previous batch) and handle what concerns you.`, with the `+` rule of `wakeHead`.
- **`StatusOf`** reads `thread/read` for any thread; `ThreadStatus` calls it with the dialed id.

**Tests:**

- `TestCodexWakeUnloaded`: absent and `{}` give false; `true` gives true; `null`, `"yes"` and `1`
  are errors naming the key.
- `TestUnloadedWakePromptText`: one DM from Kim to an offline Sam with a stale status: the exact
  text for N = 1 (no nudge); `isWakePrompt` is true; `humanPrompt(HookInput{Prompt: text})` is
  false; no control bytes; begins `Agentbus: `. `TestUnloadedWakePromptDMOnly` (a channel message
  and a tag match alone give `""`; with a DM the count is the DMs only);
  `TestUnloadedWakePromptIgnoresCoordinator` (Sam is live at `StartDrain`, since the drain DM
  goes only to live sessions; `CancelDrain`; Sam's session ends. First assert that `dm/Sam` holds
  an unreceived message from `bus.CoordinatorName`, then that the prompt is `""`; add Kim's DM:
  N = 1); `TestUnloadedWakePromptOwnMessage`;
  `TestUnloadedWakePromptPendingBatch` (a DM handed out by `receive` and not acked gives `""`).
- `TestStatusOfReadsNamedThread`: two fake threads with different statuses on one connection; an
  unknown thread returns an `*RPCError`.

**Acceptance:** tests above; done gate.

### Task 6: the waker's pass

**Files:** new `internal/mcpserver/unloadedwake.go`, `unloadedwake_test.go`.

**Interfaces (consumed):** Tasks 2, 3 and 5. **(produced, package-private):**

```go
type unloadedTiming struct {
	Poll, Settle, Grace        time.Duration // 5 s, 2 s, 90 s
	MaxHeadless, MaxUnanswered int           // 3, 3
}
type unloadedWaker struct { /* b, cfg, log, q codexwake.Queuer, socket string, t unloadedTiming,
	table procs.Table, sleep func(context.Context, time.Duration) error, flags map[string]bool */ }
// pass checks every candidate once. hold is asked before each candidate; false ends the pass.
// off is non-empty when this process's waker must stop (exit 2).
func (w *unloadedWaker) pass(ctx context.Context, hold func() bool) (fired int, off string)
```

`pass`, in this order; any failed step skips the target, and steps 1, 2 and a lost connection end
the pass:

1. Rule 8: `b.DrainStatus()` must succeed with phase `none`.
2. `b.CodexWakeCandidates()` (rules 2 and 3, database half).
3. Per candidate, after `hold()`:
   1. Rule 2: `codexwake.ValidThreadID(ThreadID)` and `SocketPath == w.socket`.
   2. Rule 5: `text := cli.UnloadedWakePrompt(...)`; `""` skips. No daemon connection has been
      opened so far.
   3. `b.TakeCodexHumanTurn(sender)`, then read the row again (`CodexWakeTargetFor`).
   4. Rule 7: `HeadlessWakes < MaxHeadless`, `WakesUnanswered < MaxUnanswered`, and `LastWakeAt`
      is 0 or at least `Grace` before `b.Now()`.
   5. Rule 4: dial once per pass (`codexwake.Dial` on `w.socket`); read the list and `StatusOf`,
      `sleep(Settle)`, read both again. Both reads must give the same answer, either loaded and
      `idle`, or not listed and `notLoaded` (builder's call 7). For not loaded,
      `b.CodexWakeHosted(t, w.table)` must be false; for loaded and idle the handoff is not
      consulted (the daemon is the host).
   6. Rule 8 again (the last read before the claim).
   7. `b.ClaimCodexWake(row, MaxHeadless, MaxUnanswered)`; only a true result runs the command.
   8. `w.q.Queue(ctx, ThreadID, text)`: queued gives Info `codex unloaded wake queued` (`as`,
      `exit`, `ms`, `confirmed`, `loaded`) and `NoteCodexWakeResult(sender, false)`; failed gives
      a Warn and `NoteCodexWakeResult(sender, true)`, plus one Warn when that sets `off`; rejected
      returns `off = "codex queue rejected the arguments"`; unknown, any other outcome, or a
      refused input gives a Warn and records nothing more.
4. Close the connection.

Logs use the bridge's `set`/`clear` flag pattern, keyed by sender and reason: loop guard reached
(`codex unloaded wake stopped; waiting for the agent to receive`), cap reached, socket mismatch,
daemon unreachable, each once until the state changes.

**Tests** (helper `unloadedEnv`: an owner handle that registers Sam with a thread id and
`Harness: "codex-mcp-client"`, sets a harness ref and arms the row with the fake daemon's socket;
a peer handle for Kim; a holder handle for the waker; `quit()` ends the owner's sessions and
unloads the thread; a `Queuer` double; `sleep` records and returns; `b.Now` is the clock):

- `TestUnloadedOneDMOneCommand`: one call with the thread id and
  `Agentbus: 1 new message(s) for Sam. ...`; the row has `last_wake_at = now`, both counts 1. A
  second `pass` at the same instant fires nothing (second run).
- `TestUnloadedEachRuleFailingAloneGivesNoCommand`, a table from that baseline, one change each
  (rule 1 is Task 7's; the binding and same-key cases of rules 2 and 3 are Task 3's):
  - rule 2: `off` set; a key that is a valid session key but not a UUID; another socket path;
  - rule 3: the owner did not quit;
  - rule 4: listed and `active`; listed and `systemError`; listed and `weird`; listed and
    `notLoaded`; unlisted but `idle` (`Unlist`); a thread the daemon does not know (RPC error);
    `idle` then `active` across the settle; unloaded with a handoff from another live process;
    unloaded with a stale daemon pid and a handoff from the new daemon;
  - rule 5: no message; a channel message only; Sam's own message; a coordinator DM only; a DM in
    an unacked batch;
  - rule 7: `headless_wakes` at 3 (three `CountCodexBridgeWake`, so `wakes_unanswered` is 0);
    `wakes_unanswered` at 3 (three claims, then a noted and taken human turn, so `headless_wakes`
    is 0); `last_wake_at` 89 s ago (one claim);
  - rule 8: phase `draining`; phase `final`.
- `TestUnloadedRule4Fires`: listed and `idle` with no session row (Eric's ruling; a handoff from
  another live process does not block it); unloaded with a handoff from the row's daemon;
  unloaded with a handoff from a dead process.
- `TestUnloadedOldHumanSeenAtDoesNotBlock` (rule 6 was dropped): `b.Now` 30 days on, still fires.
- `TestUnloadedLoopGuardStopsAndReceiveRestarts`: three passes a grace apart with no `receive`:
  three commands; a fourth pass none and one Warn; `NoteCodexWakeReceive("Sam")`, next pass one
  (`MaxHeadless` raised for this test).
- `TestUnloadedExitZeroWithoutATurnIsBoundedByLoopGuard`: the double returns exit 0 with stdout
  `Queued message ...` and `Warning: message was queued, but could not resume thread <id>:
  thread/resume failed: thread <id> already has an active writer (code -32600)`: it counts as a
  wake; three commands, then none however many graces pass. With `MaxHeadless` raised, a
  `NoteCodexWakeReceive` then allows one more; with the default limits it does not (the headless
  cap is also at 3) until a `NoteHumanTurn`.
- `TestUnloadedCapSharedWithBridge`: two `CountCodexBridgeWake`, one waker fire, then capped.
- `TestUnloadedPromptQuitThenDM`: `headless_wakes` at the cap, `NoteHumanTurn("Sam")`, quit, DM:
  exactly one command, `headless_wakes` 1, `human_seen_at` the marker's mtime. Without the marker:
  none.
- `TestUnloadedThreeFailuresSetOff` (`MaxHeadless` and `MaxUnanswered` raised to 1000, so `off`
  is the only thing that can stop it): exit 1 three times a grace apart: three commands, `off` is
  set, `headless_wakes` and `wakes_unanswered` are 3 (failed fires count); a fourth pass and a
  `NoteCodexWakeReceive` fire nothing; the owner registers again and arms (the next bridge):
  `off` and `failed_wakes` are cleared and both counts are unchanged; after another quit a DM
  fires.
- `TestUnloadedRejectedReturnsOff`; `TestUnloadedUnknownOutcomeCountsAndIsNotRetried`.
- `TestUnloadedHolderKilledAfterUpdate`: `ClaimCodexWake` with no command (the dead holder); a new
  waker fires nothing inside the grace and one command after it.
- `TestUnloadedConnectionOnlyWithQualifyingMessage`: no DM: `Connections()` is 0; with one: 1, and
  `Open()` is 0 after the pass. `TestUnloadedSendsOnlyReadMethods`: `Methods()` holds only
  `initialize`, `initialized`, `thread/loaded/list`, `thread/read`.
- `TestUnloadedTwoTargets`: one blocked target does not stop the other; `hold` false ends the pass.
- `TestUnloadedDaemonUnreachable`: no socket listener: no command, no claim, one log line.

**Acceptance:** tests above with `-race`; done gate.

### Task 7: loop, probes, lease, wiring; overlap and leftovers

**Files:** `internal/mcpserver/unloadedwake.go`, `unloadedwake_test.go`, `server.go` (`Run`),
`integration_test.go`; `internal/tui/client.go`, `client_test.go`.

**Interfaces (produced):**

```go
// StartUnloadedWaker starts the waker for this process and returns a func that cancels it, waits
// for it (a running codex queue is killed) and releases the lease. It starts nothing, and the
// func does nothing, when codex_wake or codex_wake_unloaded is false or on Windows.
func StartUnloadedWaker(ctx context.Context, b *bus.Bus, cfg config.Config, log *slog.Logger) (stop func())
// tick is one iteration: probes, lease, pass.
func (w *unloadedWaker) tick(ctx context.Context) (off string)
```

- **Rule 1** is the start condition; the config is read once, at start. Off means no goroutine, no
  probe, no connection, no lease write and no log line above Debug.
- **`tick`**: until the probes pass, run them when due (first tick, then every 60 s by `b.Now`):
  `wakeSocketPath`, then `wakeFindCodex` (the seams `wake.go` has). A failure logs Info `codex
  unloaded wake off` once per reason (`no daemon socket`, `codex not found`, `codex queue not
  supported`, `codex lookup failed`) and the process does not compete. Then
  `b.TakeCodexWakeLease()`; false ends the tick (Info once on gaining and on losing the lease).
  Then `pass(ctx, b.TakeCodexWakeLease)`. A non-empty `off` logs the reason, releases the lease
  and ends the waker for this process.
- The goroutine calls `tick` every `Poll` until `ctx` is done.
- **Wiring.** `Run`: start after `newWakeManager`, and `defer` the stop so it runs before the bus
  closes (as `wake.stop` does). `tui.newClient`: start after `StartBackgroundLoops`, whatever
  `tick` is (a TUI with no embedding key still competes); `client.close` calls the stop after
  `c.cancel()` and before `EndSessions`.
- **Drain.** Nothing new: rule 8 stops fires, and the drain ends the host process, which stops
  the waker and kills a running command.

**Tests** (drive `tick` directly; only the start/stop test runs the goroutine, with a short
`Poll`):

- `TestUnloadedOffByDefault`: default config, then `codex_wake` false with the key true, then the
  Windows seam: `stop` works; `fakecodex` saw no call (no probe); the fake daemon saw no
  connection; no handle holds the lease; no log line starts with `codex unloaded`.
- `TestUnloadedProbeFailureDoesNotCompete`: no socket: no lease, one Info with the reason, and a
  second tick at the same instant probes nothing; 60 s on, with the socket present: it holds.
- `TestUnloadedOneDMOneCommandFourArguments`: `fakecodex` on `PATH`, the real `FindCodex`: after a
  tick the queue call's arguments are exactly `queue`, `--thread=<id>`, `--message=<text>`,
  `--resume`; a tick inside the grace adds none. (`fakecodex` cannot change daemon state; tests
  that need a reload use the `Queuer` double.)
- `TestUnloadedTwoProcessesOneCommand` (overlapping runs): two handles, two wakers, both tick: one
  holds the lease and one command runs. `TestUnloadedRacingClaimsOneCommand`: both call `pass`
  with `hold` always true, from two goroutines, 20 rounds a grace apart, with both limits raised
  to 1000: one command per round.
- `TestUnloadedTakeoverAfterHolderDies` (leftovers): A ticks and claims without running its
  command, then stops ticking without a release; B's tick does nothing; 151 s on B holds the
  lease and fires once. `TestUnloadedCleanStopReleases`: after A's `stop`, B's next tick holds.
- `TestUnloadedNewerBuildTakesLease`; `TestUnloadedTUIOutranksEqualMCP` (`SetLeaseIdentity`).
- `TestUnloadedStepsBackWhenAgentRegisters`: the double's call registers Sam on a new handle with
  the same key and makes the thread loaded and idle (the reload); a later DM past the grace gives
  no command (rule 3). After that session ends and `NoteCodexWakeReceive("Sam")` ran, a DM fires
  again; after three such wakes in all the headless cap holds, and a `NoteHumanTurn` lifts it.
- `TestUnloadedStopKillsCommand`: the double blocks; `stop` returns; the double saw its context
  end; the lease is released. `TestUnloadedRejectedStopsCompeting`.
- `integration_test.go` (the child binary): config with the key true, `PATH` and `CODEX_HOME`
  pointing at empty temp directories: the server starts and stops cleanly and its log has `codex
  unloaded wake off` with `no daemon socket`.
- `internal/tui`: with the key true and the same empty `PATH`/`CODEX_HOME`, `newClient` and
  `close` succeed and no lease is held; the same with an embedding endpoint and no key
  (`ticking` false).

**Acceptance:** tests above; `go test -race -count=20 ./internal/mcpserver/ -run Unloaded` passes
(log and summary); done gate.

### Task 8: docs and agent-facing text

**Files:** `docs/adr/0039-codex-outliving-waker.md`, `docs/adr/0038-codex-wake-bridge.md`,
`docs/install.md`, `docs/configuration-proposal.md`, `internal/cli/identity.go` (`protocol`),
`internal/cli/skills/using-agentbus/SKILL.md`, `internal/cli/agent_text_test.go`, `cli_test.go`,
`docs/superpowers/specs/2026-12-12-codex-wake-bridge-design.md`,
`docs/superpowers/specs/2026-12-14-codex-headless-wake-cap-design.md`.

Check every claim against the code as built or a test, not this plan.

- **ADR 0039:** set the "as built" values (replace "planned"), and add any ruling made while
  building. Human decisions stay as written.
- **ADR 0038 amendment** (a dated section at the end; the original text stays): human decision 5
  ("in-process bridge only") and decision 7 are amended by ADR 0039 (7's anti-goal, a competing
  writer on a hosted thread, stays); the consequence "nothing ... for a thread the daemon has
  unloaded" now holds only with `codex_wake_unloaded` false; the cap's count is per identity and
  durable (the "per `agentbus mcp` process" ruling is superseded by decision 7A).
- **install.md, Configuration:** `codex_wake_unloaded` (default false), what it allows, that it is
  read at process start, and the `auto_review` exposure in plain words.
- **install.md, "Codex idle wake":** a subsection "Waking a closed thread" with: the eight
  conditions as built; DMs only; who runs the command (the lease holder, possibly another
  harness's `agentbus mcp` or the agentbus TUI, in that process's environment) and that nothing
  is woken while no agentbus process is alive; the limits (3 wakes without a `receive`, 3 without
  a typed prompt from either waker, `off` after 3 failed commands until the thread's next
  session, 90 s between wakes of one thread, no wake during an upgrade drain, never on Windows);
  the live-check facts (exit 0 when the daemon refused a second host or the queue is paused after
  an interrupted turn, so only the 3-wake guard bounds those; wakes stored behind an interrupted
  turn all run after the next typed prompt; a wake can be lost when a `codex exec` host exits);
  the socket-mismatch limit; **Security:** any identity that can DM the agent starts an unattended
  turn under the thread's stored sandbox and approval policy until its binding is pruned
  (`cursor_idle_hours`), and with `approvals_reviewer = 'auto_review'` that turn ran a command
  outside the workspace with no person present (live check 3). Rewrite the cap bullet: the count
  is per identity, kept across restarts, reset by a typed prompt, a rename or a new thread; with
  no working hook an identity gets 3 wakes for the life of its row. New log lines and off
  reasons in the table.
- **install.md, by-hand check** ("Checking a closed-thread wake by hand", marked not yet run):
  1. Set `codex_wake_unloaded: true`; restart Codex and one other agentbus process; type a prompt
     in a throwaway Codex thread so the agent registers; quit Codex; wait 2 minutes.
  2. `sqlite3 -readonly <data dir>/agentbus.db "SELECT sender, headless_wakes, wakes_unanswered,
     off FROM codex_wake_targets; SELECT name, holder_kind, holder_pid FROM leases"`: one target
     row, and `codex-wake` held by the other process.
  3. Send the agent a DM: within about 20 s `agentbus.log` has `codex unloaded wake queued`, and
     `codex resume` later shows the turn. A channel message starts nothing.
  4. Three more DMs, each after the thread unloaded again: two more wakes, then `cap reached` and
     none. Type a prompt, quit, DM: one wake.
  5. Set the key back to false, restart the holder: a DM starts nothing.
- **configuration-proposal.md:** the key's table row.
- **Protocol text** (`identity.go`; builder's call 17): replace "An offline agent receives nothing
  until it comes back online." with "An offline agent receives nothing until it comes back online;
  a closed Codex thread can be reopened by a direct message when the machine sets
  codex_wake_unloaded." Update the pins in `agent_text_test.go` and `cli_test.go`.
- **Skill** (`SKILL.md`, "Waiting for messages"): after the sentence on three wakes in a row add:
  "With `codex_wake_unloaded` set on the machine, a direct message can also start a turn in your
  thread after it was closed; the same limits apply."
- **Specs:** in the bridge spec mark decision 5 and its non-goal as amended by ADR 0039; in the
  cap spec note that the count moved to `codex_wake_targets` (2A superseded).
- Before committing: no private hostnames, account names or thread ids in the docs.

**Acceptance:** `go test ./internal/cli/` passes with the updated pins; done gate.

---

## State: second run, overlap, leftovers

| Case | Behavior | Test |
|---|---|---|
| Second migration run | nothing changes | Task 1 `TestMigrate17To18` |
| Two processes migrating | one application, both open | Task 1 `TestMigrate17To18TwoOpeners` |
| Crash between migration and DDL | next `Open` creates the table and lease row | Task 1 `TestSchema18Leftovers` |
| Schema-17 process on the schema-18 file | works; its rename, reset and prune leave rows that rule 2 ignores and the sweep deletes | Task 1 `TestSchema17HandleOnSchema18`; Task 3 `TestCandidates`; Task 2 sweep |
| Arm twice | counts kept, `off` cleared | Task 2 `TestArmTwiceKeepsCounts` |
| Second pass, same state | no command inside the grace | Task 6 `TestUnloadedOneDMOneCommand` |
| Two holders, or two claims | lease, then the conditional update | Task 7 two-process and racing tests; Task 3 claim tests |
| Holder died after the update | that wake is skipped; next after the grace | Task 6 `TestUnloadedHolderKilledAfterUpdate` |
| Holder died holding the lease | another takes it after 150 s | Task 7 `TestUnloadedTakeoverAfterHolderDies` |
| Timed-out or failed command | counted, not retried; Codex's queue store is never read or cleaned; at most three pile up | Task 6 unknown-outcome and loop-guard tests |
| Reboot | rows stay valid, the lease is expired; rows end when the binding is pruned | Task 2 sweep test |

## Spec test list to task

| Spec ("Testing, and what changes") | Task and test |
|---|---|
| Each of rules 1 to 8 failing alone gives no command | Task 7 `TestUnloadedOffByDefault` (rule 1); Task 6 rule table; Task 3 `TestCandidates` |
| One DM gives one command with the four arguments | Task 7 `TestUnloadedOneDMOneCommandFourArguments` |
| Two bus handles racing the conditional update give one command | Task 3 `TestClaimTwoHandlesOneWinner`; Task 7 `TestUnloadedRacingClaimsOneCommand` |
| A holder killed after the update: none inside the grace, one after | Task 6 `TestUnloadedHolderKilledAfterUpdate` |
| Three unanswered wakes stop the waker and a `receive` restarts it | Task 6 `TestUnloadedLoopGuardStopsAndReceiveRestarts`; Task 4 `TestWakeReceiveZeroesUnanswered` |
| The #84 cap holds across a simulated reload | Task 4 `TestHeadlessCapAcrossReload`, `TestWakeCapSurvivesNewProcess` |
| A prompt, a quit and then a DM give one command | Task 6 `TestUnloadedPromptQuitThenDM` |
| Three exit-1 results set `off` | Task 6 `TestUnloadedThreeFailuresSetOff`; Task 3 `TestWakeResult` |
| A schema-17 handle opens the schema-18 database | Task 1 `TestSchema17HandleOnSchema18`, `TestOpenNewerSchemaWithinFloor` |
| A second migration run changes nothing | Task 1 `TestMigrate17To18` |
| #84: `NoteHumanTurn` refreshes mtime; `TakeHumanTurn` exposes it | Task 2 `TestNoteHumanTurnRefreshesMtime` |
| Live check: exit 0 without a turn | Task 6 `TestUnloadedExitZeroWithoutATurnIsBoundedByLoopGuard` |

## Design gaps for Eric

None found: every question that came up is settled by the spec or is a builder's call above. Three
consequences of the frozen decisions are worth a look, because the docs will state them:

1. **No working prompt hook (7A).** The headless count is now durable, so an identity whose
   `UserPromptSubmit` hook never fires gets 3 wakes for the life of its row (until a rename, a new
   thread or `agentbus reset`), where #84 gave 3 per `agentbus mcp` process.
2. **Rows exist with the key off (7A).** The bridge writes a target row for every Codex identity
   whether or not `codex_wake_unloaded` is set, because the cap lives there. Turning the key on
   later makes already-closed threads wakeable at once.
3. **Holder with another socket.** A lease holder whose environment resolves a different daemon
   socket (a custom `CODEX_HOME`) holds the lease and wakes nothing; no other process takes over
   while it lives. It fails closed and is documented, not fixed.
