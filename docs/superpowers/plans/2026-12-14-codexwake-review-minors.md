# codexwake deferred review minors (#83) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task.

**Goal:** Fix the actionable deferred findings listed in GitHub issue #83 (`gh issue view 83`), and record the rest as not fixed with a reason.

**Architecture:** Small, independent fixes in `internal/codexwake` (bridge, client, queue, fakes) and `internal/cli`/`internal/mcpserver` wake wiring. No behavior change visible to users except log de-duplication and the unknown-status log re-arming.

**Tech Stack:** Go; existing fakedaemon/fakecodex rigs.

**Spec:** GitHub issue #83 is the requirements list; the rulings below are the controller's (agent calls, not human decisions). The bridge design is `docs/superpowers/specs/2026-12-12-codex-wake-bridge-design.md`. The #84 cap (`headlessCapped`, `MaxHeadlessWakes`, `HumanTurn`) landed on this branch: keep it intact.

## Global Constraints

- Every fixed bug gets a test that fails without the fix (show RED). Test-only fixes show the old test could not fail and the new one can (break the code temporarily, report it, restore).
- Reject unknown inputs by default (fake daemon unknown ids are errors, not silent no-ops).
- Done gate: `make verify`; also `go test -race -count=20 ./internal/codexwake/...` once at the end of each task (the issue notes the earlier race run used 10, where 20 was planned).
- Items marked "not fixed" are listed in the task's report with the reason; nothing else is skipped.

## Review Focus

- Clamping a partial `Timing` must not change `DefaultTiming()` values.
- The queue's ctx-aware lock must never let two commands overlap (the bridge relies on serialization).
- Fake daemon Stop must not deadlock while a client dials.
- The once-only "codex wake off" log must still log once per distinct reason.
- Timeout classification change on Windows must not alter Unix outcomes.

---

### Task 1: bridge and wake wiring

**Files:** `internal/codexwake/bridge.go`, `bridge_test.go`, `internal/cli/wakeprompt.go` / `wakeprompt_test.go`, `internal/mcpserver/wake.go`, `wake_test.go`.

- Unknown status flag: clear every `unknown:*` flag when a known status is read, so a recurring unknown status logs again. Test `TestUnknownStatusLogsAgainAfterKnown`.
- Test `TestWokenGraceEndsEarlyOnActiveThenIdle`: `woken()` returns well before `WokenGrace` after active then idle.
- `withDefaults`: after filling, if `QueueBackoffMin > QueueBackoffMax` set `QueueBackoffMax = QueueBackoffMin`; same for `BackoffMin`/`BackoffMax`. Test `TestTimingPartialKeepsMinBelowMax`; `TestTimingDefaults` still equals `DefaultTiming()`.
- Polish: the `count` helper comment ("at or above Info") made accurate; `log/slog` import grouping per gofmt/goimports.
- Test `TestIdleWakePromptStaleStatusNudge` covering the stale-status nudge path in `IdleWakePrompt`.
- A subagent-only register must not log `codex wake off` again on each later subagent register: log it once per process per reason. Test asserts one log line after two subagent registers.
- The "DM to old name never fires" test checks the `Send` error.
- Not fixed (record): the session-key-vs-thread check (bounded by the loop guard and #84 cap); one bridge per process (fine while Codex runs one MCP server per thread); a queue turn over 60 s and a turn never seen active (need live recordings; #84 live check).

### Task 2: status client and fake daemon

**Files:** `internal/codexwake/client.go`, `client_test.go`, `fakedaemon/fakedaemon.go`, `fakedaemon/*_test.go`.

- Failed-Dial test: assert the change in `Connections()` across the failed dial, not the cumulative count.
- `TestDialToleratesEarlyNotification` must be able to fail (prove by breaking the toleration).
- `Dial` doc comment: a cancelled parent ctx also closes the connection.
- `startScripted` reuses the fake daemon's temp-dir helper instead of duplicating `MkdirTemp`.
- `s.nlst` read under its lock (race test).
- `TestLoadedThreadsPageCap`: make the page cap an unexported package variable the test lowers, so it does far fewer round trips; production value unchanged.
- The scripted `thread/read` handler selects on ctx so it cannot block forever.
- Fake daemon: Stop/handshake race with the WaitGroup fixed (test dials during Stop, no deadlock, `-race` clean); `RemoveThread`/`SetStatus` on unknown ids return an error (tests); assert the -32002 code; remove the unused `spike:18`; one overlapping-use test (two clients at once); `Restart` returns a listen error instead of panicking; the ordering test made deterministic; `thread/status/changed` never precedes `remoteControl/status/changed` (test).
- Not fixed (record): thread object fidelity (5 keys vs ~20) and the other leniencies against the real daemon (`limit:100` vs `{}`, opt-out list, `--resume` output, `thread/read` error text, idle flicker): they need new recordings from a real daemon.

### Task 3: queue runner and fake codex

**Files:** `internal/codexwake/queue.go`, `queue_test.go`, `fakecodex/fakecodex.go`, `fakecodex/fakecodex_test.go`.

- Queue's lock wait honors ctx (a channel semaphore with a ctx select); test that a cancelled ctx returns promptly while another command holds the lock, and that two commands never overlap.
- A timeout kill classifies as `OutcomeUnknown` on every OS (today Windows yields Failed); test the classifier with a timeout result.
- Test `Outcome.String` for every value and an unknown value.
- `SetHelpDelay(0)` takes the fast path and writes no "0.000".
- `TestQueueSerializes`: show it fails without the lock (report RED by removing the lock temporarily).
- `TestFakeLeavesChild`: fix the stale comment and assert the child pid.
