# A refused hook caps the upgrade drain; the floor rises to 18: design

Issue: #78. Status: design approved by Eric in conversation, 2026-12-17. Amends ADR 0037 (rulings 16 and 17) and ADR 0039
(the "schema 18 is additive" note). Size: a small change.

## Intent

An upgrade must not stall on one busy agent. Today, when a release raises the compatibility
floor and the new build is installed while agents are still pausing (the usual order on macOS
and Linux), the new build's Stop hook and `agentbus wait` are refused by the floor guard and
cannot tell a busy agent about the drain. That agent stays `pending` until it calls `receive`
on its own, `agentbus upgrade --force` is run, or the deadline (30 minutes by default) passes.

## Human decisions (Eric, 2026-12-17)

1. **The goal is that the upgrade does not stall.** A busy agent may be restarted without a
   notice. Telling it (which would widen the #75 read list) is not wanted.
2. **A refused hook shortens the drain.** When the new build's Stop hook or `agentbus wait` is
   refused by the floor guard, it brings the drain's deadline forward to now plus a grace.
3. **The grace is 5 minutes.**
4. **The floor rises to 18 in 1.27.0,** so that this path is exercised by a real upgrade and
   not only by a fixture. Accepted costs: every 1.26.0 process (schema 17) is cut off once
   1.27.0 opens the database (`restart_required` on tool calls, `agentbus wait` exit 5), with
   no warning when the upgrade is not run through `agentbus upgrade`; and there is no way back
   to 1.26.0 short of restoring a database backup. This reverses ADR 0039's choice to keep the
   floor at 17.

## Goals, non-goals, anti-goals

- Goal: after an early install of a floor-raising build, the drain ends at most 5 minutes
  after the first refused Stop hook or `wait`, without anyone running `--force`.
- Non-goal: telling the busy agent. Non-goal: a config key for the grace.
- Anti-goal: a deadline that ever moves later. Anti-goal: any new read or write outside the
  drain-control set of ADR 0037 ruling 17.

## Approaches

1. **The refused hook caps the drain (picked).** Lives entirely in the new build, so it ships
   in the release that makes the problem reachable. Reuses the one write `--force` already
   makes without migrating. Blunt: any session's refused hook triggers it, so an agent that
   was told and is still finishing also gets 5 minutes in place of the rest of the deadline.
2. The attached coordinator forces when only agents that never picked up the drain message
   remain. Precise, but the coordinator is the old build: it must ship one release before the
   floor rises and does nothing when the coordinator was closed.
3. A shorter default `upgrade_drain_minutes`. One line, but it shortens every upgrade and
   still waits the full time on a stuck agent.

Eric picked 1: it needs no earlier release and no wider read list.

## Design

- **One write, not two.** `DrainControl.Force(drainID)` becomes
  `DrainControl.CapDeadline(ctx, drainID, at)`: `deadline_at = min(deadline_at, at)` for the
  draining drain with that id, nothing else written, `ErrDrainMoved` when no row matches. It
  takes a context and uses `ExecContext`, because the connection's busy timeout is 5 seconds
  and a hook must not wait that long on a held write lock.
  `--force` passes now; the refusal path passes now plus `drainRefusalGrace` (5 minutes, a
  constant).
- **Two triggers** (the two callers #78 names): the Stop hook, when its `Open` fails with
  `bus.ErrUpgradeDraining`; and `AwaitDrainGuard` (`agentbus wait` and `watch`), on its first
  refusal. Both call one helper that opens drain control, caps the deadline for the refusal's
  `DrainID`, and closes it. The other hooks (`identity`, `unpark`, `subagent-hook`) do not
  trigger it (agent's call: they would not have delivered the notice either).
- **Fail open.** Any error in the helper is swallowed silently (no stderr line of its own); the hook
  still exits 0 with no block and `wait` keeps retrying as today. `hookBus` has already spent
  and canceled its own context when it returns the refusal, so the Stop hook gives the helper
  a fresh context of `hookBusWait` (3 seconds). The helper does nothing, and opens nothing,
  when the refusal's `DeadlineAt` is already at or before now plus the grace.
- **What the user sees.** The existing refusal line on stderr, which already prints the
  deadline, with the deadline set to the capped time; no new wording. `agentbus upgrade --status` and the attached coordinator already read
  `deadline_at` on every poll, so they show the shorter time.
- **What ends the drain** is unchanged: at the deadline every old process flips the drain to
  `final` and sends the restart message; with no old process left, the guard's deadline
  clause lets the new build open and migrate.
- **Second run, overlapping runs, leftovers.** The `min()` makes the cap idempotent: the first
  refusal sets it and a later one (a later "now plus 5 minutes") changes nothing. Two hooks at
  once write the same or an earlier time. A drain that is `final`, canceled or replaced
  matches no row and nothing is written. Nothing is left behind by a hook that dies.
- **Floor.** `minCompatibleSchema` becomes 18, and both writers of the stored floor must use
  it. Today neither raises it: the schema DDL's upsert has the literal 17
  (`internal/bus/schema.go`), and the 17-to-18 step (`addTables`) writes nothing. The
  17-to-18 step writes the floor inside the migration transaction, where the floor guard is
  checked under the write lock (ADR 0037 human decision 13), as the 16-to-17 step did. The
  DDL upsert takes its value from the constant and keeps `max()`; it is what raises the floor
  on a database already at schema 18 (development builds only). Windows is unaffected by the cap: the install runs
  after `final`, when the guard no longer refuses.

## Part 2: who is told (Eric, 2026-12-17)

Human decisions:

5. **`general` plus a DM is the pattern for start, cancel and finish.** Start and cancel
   already do both. Finish posts to `general` only today; it also sends each participant a DM.
6. **A reminder at 75%.** A participant that has not replied gets one reminder DM when 75% of
   the time from the drain's start to its deadline has passed. The reminder is a DM only.

Design (agent's proposal, accepted by Eric):

- **Finish.** `endFinal` sends `finishedContent` to every row of `upgrade_participants` as a
  DM, in the transaction that posts it to `general`.
- **Reminder.** `advanceDrain`, while the drain is draining and not yet due, sends the
  reminder when now is at or past `started_at + 3/4 * (deadline_at - started_at)`. Recipients
  are the participants whose state is `pending` (not ready and still live). It is sent by
  whichever process advances the drain, as the final DMs are, so it does not depend on
  `agentbus upgrade` staying open.
- **Once per drain, no schema change.** Inside the reminder's transaction (which holds the
  write lock) a participant is skipped when its DM channel already holds a coordinator
  message with the reminder subject and a seq above its `drain_dm_seq`.
- **Text.** Subject `Agentbus upgrade: reminder, pause and reply`; the body says how long is
  left, that the agent will be restarted at the deadline whether or not it has replied, and
  to reply by sending to `dm/agentbus-upgrade`. Any send to that channel already counts as
  the reply (`noteDrainReply`), so a reply to the reminder needs no new code.
- **With the cap.** The 75% point is computed from the deadline as it stands, so when the cap
  or `--force` brings the deadline in past that point the reminder is due at the next check
  (and is skipped when the drain flips to `final` in that same check).
- **Limit.** A 1.26.0 process has no reminder. The finish DM is sent by whichever process
  ends the drain, so in the 1.26.0 to 1.27.0 upgrade the new build sends it; only the
  reminder first appears when upgrading from 1.27.0.
- **Tests.** Reminder: not before 75%; once at 75% to pending participants only (not ready,
  not gone); a second advance and a second process send nothing more; a deadline moved in
  makes it due; none after `final`. Finish: each participant gets the DM and `general` still
  gets its post. Docs: `docs/install.md` upgrade section, ADR 0037, the using-agentbus skill
  if it lists the upgrade messages, and the 1.27.0 notes.

## Tests (Part 1)

- `CapDeadline`: moves an earlier time in, never a later one; repeat succeeds; wrong id,
  `final` and no drain return `ErrDrainMoved`; `--force` behaves as before.
- Stop hook refused by the guard: the stored deadline becomes now plus 5 minutes (injected
  clock), the hook prints no block and exits 0; a deadline already nearer is untouched; a
  helper error changes nothing about the hook's output.
- `AwaitDrainGuard`: caps on the first refusal only and keeps retrying.
- Floor: opening a schema 17 database, and a schema 18 database whose stored floor is 17,
  leaves the stored floor at 18; the guard refuses a 17-to-18 raise during a drain (the
  existing 16-to-17 guard test moves up one version). `TestSchema17HandleOnSchema18`, which
  asserts that schema 18 is additive with a floor of 17, is inverted or deleted. The existing
  test of a floor above this build already covers `restart_required`.

## Docs

ADR 0037 (new human decisions and a ruling; ruling 16 "Consequence" and the #78 sentence),
ADR 0039 (floor note), the code comments that say the floor stays 17 (`internal/bus/schema.go`,
`internal/bus/migrate.go`, `internal/cli/antigravity.go`), `docs/install.md` (the floor-guard paragraph and "No release raises the
floor past schema 17 yet"), `release/notes-v1.27.0.md` Upgrade section: use `agentbus upgrade`,
every session must restart, no downgrade to 1.26.0, and the 5 minute cap after an early
install.

## Left to the builder

Names, the exact stderr wording, where the helper lives, and how the tests inject the clock.

## Before the release (rehearsal approved by Eric, 2026-12-17)

Rehearse the real path in a throwaway home: a released 1.26.0 binary running a registered
agent and an MCP server, `agentbus upgrade` started, the 1.27.0 build swapped in, a Stop hook
fired, and the drain seen to end about 5 minutes later with the restart message delivered.
