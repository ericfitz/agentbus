# Drain cap on refusal, floor 18, finish DM and 75% reminder: Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** An upgrade drain ends at most 5 minutes after the new build's Stop hook or `agentbus wait` is refused by the floor guard; the floor rises to 18; finish also sends a DM; pending participants get one reminder DM at 75%.

**Architecture:** `DrainControl.Force` is generalized to `CapDeadline` and called from one CLI helper on a floor-guard refusal. The stored floor gets two correct writers (the 17-to-18 migration step and the schema DDL). The reminder and the finish DM are sent inside `advanceDrain`'s transitions in `internal/bus/upgrade.go`.

**Tech Stack:** Go, `modernc.org/sqlite`, the repo's own test helpers. Done gate: `make verify`.

**Spec:** `docs/superpowers/specs/2026-12-17-drain-cap-on-refusal-design.md` (read it first; it holds six human decisions that are frozen).

## Global Constraints

- Grace: exactly 5 minutes, a constant `drainRefusalGrace`; no config key.
- A deadline never moves later: every write is `deadline_at = min(deadline_at, ?)`.
- No read or write outside ADR 0037 ruling 17's drain-control set on the refusal path (`upgrade_drain`, `upgrade_participants`, `sessions(sender, heartbeat)`, `meta`).
- Fail open: no error on the refusal path changes a hook's stdout or exit code, or stops `wait` retrying.
- No schema change (no new column or table); `schemaVersion` stays 18; `minCompatibleSchema` becomes 18.
- American English; say "agentbus TUI", never bare "TUI". Work lands on `main`, one commit per task, never `git add -A`.
- Commit trailer on every commit: `Co-Authored-By: Claude Mythos 5.2 <noreply@anthropic.com>` and `Claude-Session: https://claude.ai/code/session_011fnCFuWHES4EKQpk1MCDy3`.

## Review Focus

1. A schema 18 database with stored floor 17 (a development database) opened during a draining drain: the first guard call in `Open` must still refuse; the DDL upsert must not raise the floor behind it. Test in Task 1.
2. `--force` or the cap brings the deadline to `started_at` or earlier: the 75% arithmetic must not divide or go negative, and no reminder is sent once the drain is due. Test in Task 4.
3. A refusal whose drain has already flipped, been canceled or been replaced (`ErrDrainMoved`): the hook is silent about it and behaves as today. Test in Task 3.
4. A held write lock when the Stop hook caps: the helper returns within `hookBusWait`, not the 5 second busy timeout. Test in Task 2 (context deadline honored).
5. A participant whose first drain DM is gone from `messages` (evicted): the reminder still sends once and does not fail the advance. Test in Task 4.

---

### Task 1: The stored floor rises to 18

**Files:**
- Modify: `internal/bus/schema.go` (constant, its comment, the `min_compatible_schema` upsert near line 264), `internal/bus/migrate.go` (the 17-to-18 step, comment near line 24), `internal/cli/antigravity.go` (comment near line 19)
- Test: `internal/bus/floorguard_test.go`, `internal/bus/migrate_test.go`, any test that asserts floor 17 as current

**Interfaces:**
- Produces: `minCompatibleSchema == 18`; a database opened by this build has `meta.min_compatible_schema = 18`.

- [ ] **Step 1: Retarget the existing guard tests so they fail first.** Do not add a second fixture. Change `drainingAtFloor16` (`floorguard_test.go:19`) into a schema 17, floor 17 fixture (rename it `drainingAtFloor17`, including its users in `draincontrol_test.go`) and move the numbers in the tests that use it: `NewFloor` 18, floor 17, `user_version` 17. The existing "covers the upsert without a migration" guard test becomes `user_version` 18 with floor 17 (Review Focus 1: `Open` refuses and the stored floor stays 17). Add one new test, `TestOpenRaisesFloorOnSchema18Floor17`: `user_version` 18, floor 17, no drain: after `Open` the floor is 18. Make sure a test asserts that opening a schema 17 database with no drain ends at `user_version` 18 and floor 18 (extend the existing migration test if one already opens a schema 17 database).
- [ ] **Step 2: Run** `go test ./internal/bus -run 'Floor|Guard|DrainControl|Migrat' -count=1`. Expected: the retargeted and new tests fail.
- [ ] **Step 3: Implement.** Set `minCompatibleSchema = 18`. Build the schema DDL's upsert value from the constant, keeping `max(value, excluded.value)`. Extract the floor upsert in `addSessionKeys` (`migrate.go:385`) into `raiseFloor(tx *sql.Tx) error` and have the 17-to-18 step call it inside the migration transaction; `addTables` stays for steps that write nothing. Update the three comments that say the floor stays 17.
- [ ] **Step 4: Fix what else breaks.** Delete `TestSchema17HandleOnSchema18` (`migrate_test.go:2351`): its premise is reversed, and the floor-above-build tests in `bus_test.go` (near lines 277 and 390) cover `restart_required`. Move every other assertion that names 17 as the current floor to 18 (`rg -n 'floor' internal --glob '*_test.go'`). The CLI fixture at `internal/cli/wait_test.go:319` already refuses under floor 18; leave it.
- [ ] **Step 5: Run** `make verify`. Expected: `verify: OK`.
- [ ] **Step 6: Commit** `feat: raise the compatibility floor to schema 18 (#78)`.

### Task 2: `CapDeadline` replaces `Force`

**Files:**
- Modify: `internal/bus/draincontrol.go`, `internal/cli/upgrade.go` (`upgradeControl`, the one caller, near line 240)
- Test: `internal/bus/draincontrol_test.go`

**Interfaces:**
- Produces: `func (c *DrainControl) CapDeadline(ctx context.Context, drainID int64, at time.Time) error`. Semantics: `UPDATE upgrade_drain SET deadline_at = min(deadline_at, <at ms>) WHERE id=1 AND phase='draining' AND drain_id=?` through `ExecContext`; `ErrDrainMoved` when no row matches; a done context maps through `waitErr`. `Force` is removed.

- [ ] **Step 1: Write failing tests.** Rename the existing `Force` tests (`draincontrol_test.go:136-161` and the others that call `Force`) to call `CapDeadline(context.Background(), id, time.Now())`; in the first, add one assertion that a later call with an `at` after the stored deadline returns nil and changes nothing. Add `TestCapDeadlineHonorsContext` (Review Focus 4): with another connection holding the write lock via `BEGIN IMMEDIATE`, a 200 ms context returns an error in under 2 seconds.
- [ ] **Step 2: Run** `go test ./internal/bus -run 'CapDeadline|DrainControl' -count=1`. Expected: compile failure, then failures.
- [ ] **Step 3: Implement** `CapDeadline`; delete `Force`; `upgradeControl` calls `CapDeadline(context.Background(), st.ID, time.Now())` (it has no context, and `--force` is a user command with no deadline). If `TestCapDeadlineHonorsContext` cannot pass because the driver does not interrupt a busy wait, stop and report it: do not weaken the test.
- [ ] **Step 4: Run** `make verify`. Expected: `verify: OK`.
- [ ] **Step 5: Commit** `refactor: DrainControl.CapDeadline replaces Force, with a context (#78)`.

### Task 3: A refused Stop hook or wait caps the drain

**Files:**
- Modify: `internal/cli/wait.go` (`AwaitDrainGuard`), `internal/cli/stophook.go` (`stopHookWith`), `internal/cli/antigravity.go` (`StopHookAntigravity` and `agyBus`)
- Create: `internal/cli/draincap.go`
- Test: `internal/cli/draincap_test.go`, `internal/cli/stophook_test.go`, the Antigravity hook tests

**Interfaces:**
- Consumes: `(*bus.DrainControl).CapDeadline(ctx, drainID, at)`, `bus.OpenDrainControl(cfg)`, `*bus.DrainOpenError{DrainID, DeadlineAt}`.
- Produces: `const drainRefusalGrace = 5 * time.Minute` and `func capDrainOnRefusal(cfg config.Config, err error, now time.Time)`. When `err` is a `*bus.DrainOpenError`: compute `at = now + drainRefusalGrace`; if `de.DeadlineAt <= at` in milliseconds do nothing and open nothing; otherwise open drain control, `CapDeadline` under its own `context.WithTimeout(context.Background(), hookBusWait)`, close, and on success set `de.DeadlineAt = at` so the caller's existing stderr line prints the capped time. Every error is swallowed (including `ErrDrainMoved`); it returns nothing.

- [ ] **Step 1: Write failing tests** using the existing CLI floor-guard fixture (`wait_test.go:319`).
  - `TestCapDrainOnRefusal`: the stored deadline becomes `now + 5m`; a deadline already nearer is untouched; a non-refusal error does nothing; a drain that has moved to `final` leaves everything unchanged and does not panic (Review Focus 3).
  - Extend `TestStopHookFailsOpenOnFloorGuard` (`stophook_test.go:350`): stdout is still empty, the warn line names the capped deadline, and the stored deadline is capped. One case is enough for plain, `-format claude` and `-format codex`: all three run `stopHookWith`.
  - One Antigravity Stop hook test with the same assertions, and one asserting that the Antigravity identity and unpark hooks, refused by the guard, leave the stored deadline alone.
  - `AwaitDrainGuard`: on a refusal the stored deadline is capped and the refusal is printed once with the capped time.
- [ ] **Step 2: Run** `go test ./internal/cli -run 'CapDrain|StopHook|AwaitDrainGuard|Antigravity' -count=1`. Expected: new assertions fail.
- [ ] **Step 3: Implement.** `stopHookWith`: call the helper on the `hookBus` error before the existing warn line. `AwaitDrainGuard`: call it where `warned` is set, before the print. Antigravity: `agyBus` (`antigravity.go:38`) prints the error itself and returns `(nil, nil)`, and identity and unpark share it; give it a way to let only `StopHookAntigravity` cap before that print (for example a `capOnRefusal bool` parameter), without changing what identity and unpark do. `identity`, `unpark` and `subagent-hook` never cap.
- [ ] **Step 4: Run** `make verify`. Expected: `verify: OK`.
- [ ] **Step 5: Commit** `feat: a Stop hook or wait refused by the floor guard caps the drain at 5 minutes (#78)`.

### Task 4: Finish DM and the 75% reminder

**Files:**
- Modify: `internal/bus/upgrade.go` (`endFinal`, `advanceDrain`, message constants)
- Test: the file that holds the drain tests in `internal/bus`

**Interfaces:**
- Produces: constant `reminderSubject = "Agentbus upgrade: reminder, pause and reply"`; `func reminderContent(left time.Duration) string`, whose text says how long is left (rounded to the minute, "under a minute" below one), that the agent is restarted at the deadline whether or not it has replied, and to reply by sending to `dm/agentbus-upgrade`; `func (b *Bus) remindPending(r drainRow, parts []DrainParticipant) error`.

- [ ] **Step 1: Write failing tests** with the bus's injected clock (`Bus.Now`, `bus.go:105`):
  - `TestDrainReminderAt75`: 30 minute drain, three participants (one ready, one whose session row is gone, one pending). At 74% `DrainStatus` sends nothing. At 75% exactly one message with `reminderSubject` is in the pending participant's DM channel, none in the others' and none in `general`.
  - `TestDrainReminderOnce`: further `DrainStatus` calls, and a second `Bus` on the same database, add no reminder.
  - `TestDrainReminderAfterDeadlineMovedIn`: at 10%, a raw `UPDATE upgrade_drain SET deadline_at=?` moves the deadline in so that 75% has passed but the deadline has not: the next advance sends the reminder. With the deadline at or before now (Review Focus 2) the drain flips to `final` and no reminder is sent.
  - `TestDrainReminderWithoutFirstDM` (Review Focus 5): delete the participant's drain DM from `messages` before 75%: the advance succeeds and one reminder is sent.
  - `TestDrainFinishDMs`: when `final` ends, every participant's DM channel gets `finishedSubject`/`finishedContent` and `general` still gets its post.
- [ ] **Step 2: Run** `go test ./internal/bus -run 'DrainReminder|DrainFinish' -count=1`. Expected: fail.
- [ ] **Step 3: Implement.** In `advanceDrain`'s `DrainDraining` case, when not due and `now >= started_at + 3*(deadline_at-started_at)/4`, call `remindPending` with the participants it already read. `advanceDrain` runs on every wait poll in every process, so `remindPending` must not open a transaction unless a reminder is owed: first, without a transaction, find the pending participants whose DM channel has no coordinator message with `reminderSubject` and a seq above their `drain_dm_seq`; only if there are any, begin a transaction, re-check phase, drain id and that same condition per participant, and `coordinatorSend` with tags `maintenance`, `upgrade`. Send DMs the way `flipFinal` (`upgrade.go:500`) and `cancelDrain` (`:703`) do, with no `ensureOrdinaryChannel` call. Update `advanceDrain`'s doc comment. In `endFinal`, after the `general` post, send `finishedContent` to each participant's DM channel in the same transaction, the same way.
- [ ] **Step 4: Run** `make verify`. Expected: `verify: OK`.
- [ ] **Step 5: Commit** `feat: upgrade drain sends a 75% reminder DM and a finish DM (#78)`.

### Task 5: Docs

**Files:**
- Modify: `docs/adr/0037-coordinated-upgrade.md`, `docs/adr/0039-*.md`, `docs/install.md`, `release/notes-v1.27.0.md`, the using-agentbus skill source and install goldens only if they list the upgrade messages (`rg -n 'agentbus-upgrade' internal/cli`)

- [ ] **Step 1: ADR 0037:** add the six human decisions (Eric, 2026-12-17) from the spec, numbered after the existing ones, and one ruling describing the cap, the reminder and the finish DM; rewrite ruling 16 "Consequence" where it says a busy agent stays pending until the deadline and that this is unreachable; reference #78.
- [ ] **Step 2: ADR 0039:** amend the note that schema 18 is additive and the floor stays 17: the floor is 18 from 1.27.0 by human decision, with the accepted costs.
- [ ] **Step 3: `docs/install.md`:** the floor-guard paragraph (the cap and its 5 minutes), replace "No release raises the floor past schema 17 yet" with the fact that 1.27.0 raises it to 18, and the message list (reminder, finish DM).
- [ ] **Step 4: `release/notes-v1.27.0.md`:** Upgrade section: run `agentbus upgrade` and not the package manager alone; every session must restart; 1.26.0 processes get `restart_required`; no downgrade to 1.26.0 without a database backup; after an early install the drain ends within 5 minutes of the first turn end. Fixes or Changes: the reminder and the finish DM (first seen when upgrading from 1.27.0).
- [ ] **Step 5: Check every claim against the code** (Definition of Done E), regenerate goldens if a skill or tool description changed, run `make verify`. Expected: `verify: OK`.
- [ ] **Step 6: Commit** `docs: #78 drain cap, floor 18, reminder and finish DM`.

### Task 6: Rehearsal (main session, after review; not a subagent task)

In a throwaway `HOME` with a short path: the released 1.26.0 binary runs an MCP server with a registered session and a second idle one; `agentbus upgrade` (1.26.0) starts a drain; the new build replaces the binary; a Stop hook is fired for the busy session. Pass: the hook prints the capped deadline on stderr and no block; `agentbus upgrade --status` (new build) shows about 5 minutes left; at the deadline the 1.26.0 server sends "restart now", the new build then opens and migrates, and the stored floor is 18. Record the result on #78.
