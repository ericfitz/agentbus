# Codex headless wake cap: design

Issue: #84. Status: design for Eric, 2026-12-14. Follows the bridge spec
(`2026-12-12-codex-wake-bridge-design.md`, decisions 5, 7, 8, 9) and its findings note.

**Human decision (Eric, 2026-12-14):** use a proxy count and no new daemon calls. Count wake turns
since the last turn that did not come from `codex queue` (a human or Codex TUI turn). After 3 such
wakes in a row, stop waking until a non-wake turn happens. The loop guard (`MaxWakes`, cleared by
`receive`) stays as it is; the new counter is not cleared by `receive`.

Why: each headless wake renews the daemon's 60 s unload window (findings, "Live check", step 4), and
each wake turn's `receive` clears the loop guard, so two agents answering each other keep a quit
thread running. The bridge cannot see a TUI; this spec picks how it learns of a non-wake turn.

## Facts

- The bridge learns status only from `thread/read` and a payload-less `Client.Changed()` token; it
  gets no `turn/started` (Finding 4). `woken` returns at the first non-active read after active.
- `agentbus unpark` is already the Codex UserPromptSubmit hook (`harnesses.go`), and `HookInput`
  reads `prompt`, `session_id` and `agent_type`. Upstream Codex source (main, via Context7; not
  checked against 0.177.4) builds that input for every admitted user-input item, with `agent_type`
  on subagent threads. Whether a queued turn fires the hook was not observed (findings, "Live
  check"); the park survived.
- Every text agentbus writes into a turn starts with `Agentbus: ` (wake prompt, Stop reason, status
  nudge, register line); the wake prompt and Stop reason also contain `wakeHeadEnd`.
- A reloaded thread gets a new `agentbus mcp`. A re-register with the same name and key keeps the
  running bridge (`wakeManager.registered`).

## Approaches

1. **Status edges.** Count active starts the bridge did not cause. Rejected: attribution is by
   timing alone. A human turn and the queued turn behind it are 8 ms apart (Finding 11), reads are
   1 s apart, and any self-started turn (goal, a stored queue item) looks human. Its errors reset
   the counter, so the cap fails open exactly when turns are dense.
2. **Prompt hook marker (chosen).** Only the prompt text says who started a turn. The hook records
   a marker for a prompt agentbus did not write; the bridge consumes it. Its errors (hook missing,
   untrusted, no identity) leave the counter alone, so the cap fails closed.
   - **2A, counter in the bridge (chosen).** Smallest change; zero in a new process (see Restart). **Superseded by #82 ([ADR 0039](../../adr/0039-codex-outliving-waker.md), decision 7A): the count moved to `codex_wake_targets`, per identity and durable.**
   - **2B, count in a file keyed by thread id,** added by the bridge and removed by the hook.
     Survives a reload, but the bridge gains a write-failure path and stale files per thread.
3. **`thread/read` fields** (`readState.firstUnread`, `recencyAt`). No new call, but who sets them
   is unknown: a TUI was attached when spike:20 read the spike's own turn as unread.
4. **Rollout `turn_trigger`.** Exact, but reads the transcript in a private, unversioned format.
5. **A bus row.** A schema migration and a database write on every prompt, for advisory state.

## Design

- **Human prompt.** New `humanPrompt(hi HookInput) bool` in `internal/cli/park.go`: true only when
  `hi.AgentType == ""` and the trimmed prompt is not empty, does not start with `Agentbus: ` and
  does not contain `wakeHeadEnd`. It is looser than `isWakePrompt` on purpose: unpark must never
  miss a human prompt, and the cap must never count agentbus text as one. So the cap holds whether
  or not Codex fires the hook for queued turns, Stop continuations or subagent prompts.
- **Marker.** `<data dir>/humanturn/<parkFileName(as)>`, an empty file; existence is the whole
  state, so no schema change and no compatibility floor. `UnparkHook`, after `b.Unpark(name)`,
  calls `b.NoteHumanTurn(name)` when `humanPrompt(hi)`. It prints nothing and ignores errors.
- **Bridge.** `Timing.MaxHeadlessWakes` (default 3, next to `MaxWakes`; no config key) and
  `Deps.HumanTurn func() bool`, which reports once that a marker existed and removes it. The bridge
  keeps `headless int` beside `cmdBackoff` (Run's goroutine only; survives reconnects). `counted()`
  also adds 1 to it, so it counts what the loop guard counts: `OutcomeQueued` and unknown outcomes.
  In `evaluate`, after the loop guard and after `Prompt()` returned text, before any daemon call:
  `HumanTurn()` true sets `headless` to 0; then `headless >= MaxHeadlessWakes` means pause `Poll`
  and re-arm. `Prompt` is "" unless the process owns the identity, so only the owner consumes a
  marker, and it is consumed before every fire: a prompt followed by a quit gives 3 wakes, not 6.
  A nil `HumanTurn` means "never" (the cap still applies). `NoteReceive` leaves `headless` alone.
- **Logging.** Once per state change, with the existing `set`/`clear` flags (key `cap`): Warn
  `codex headless wake cap reached; not waking until a prompt is typed` (`as`, `wakes`) when a wake
  is first withheld, and Info `codex headless wake cap cleared` when a human turn ends it.
- **Restart, rename, new key.** *(Superseded 2026-12-15 by #82: the count is durable per identity and survives a restart; a rename or new key starts a new row.)* The counter is per `Bridge`: 0 in a new `agentbus mcp`, after a
  rename and after a new session key (`/new`, `/clear`). Under decision 5 the only known headless
  restart is the `--resume` race reload, which needs about 60 s of quiet first: a faster loop
  cannot hit it, and each hit costs one more run of 3. A stale marker at start changes nothing.
- **Second run, overlap, leftovers.** `NoteHumanTurn` on an existing marker changes nothing;
  overlapping hooks leave one file; `TakeHumanTurn` is one `os.Remove`, so one caller wins. Claude
  Code and Grok prompts write a marker nobody consumes: one empty file per identity, removed by
  `agentbus reset` with the park files. A capped bridge tries one `os.Remove` every few seconds.

Fail direction and accepted residuals:
- No working hook (removed, untrusted after an install change, old binary): no marker is ever
  written, so the bridge stops after 3 wakes per process, TUI open or not. install.md must say so. *(Superseded 2026-12-15 by #82: 3 wakes per identity for the life of its row.)*
- An attended TUI where nobody types is capped too. That is the proxy Eric chose.
- A human prompt landing between the consume and the command lets one wake through uncounted
  (4 in a row, once). A prompt that starts with `Agentbus: ` does not reset the cap.
- Any other turn whose hook fires resets it: a `goal` or `composer` turn, or someone else's
  `codex queue`. Whether those fire the hook is not known. Of the Codex rollouts checked here, the
  two with `queue` turns hold only `user`, `queue` and `agentbus` triggers.

## Interaction with #82 (draft, undecided)

The outliving-waker draft reloads unloaded threads, so each such wake starts a new process and a
per-process counter restarts at zero; it asks for a durable count per identity. If Eric approves
its decisions 6A and 7A, the count moves into its table and both wakers update it; the marker, the
predicate and the consume point stay, and the marker is the "last human turn" signal it asks for.
Approach 2B is durable now, without a schema change. **Human decision (Eric, 2026-12-14):** 2A now; 2B follows #82 if approved.

## Live check (Eric; not run: it needs wake turns in a real TUI; blocks the release, not the code)

1. Idle registered Codex TUI agent. Type a prompt that needs no tool: a file (the lower-case
   base32 of the agent's name) appears in `humanturn/` in the data directory. (The hook fires on
   0.177.4 with a prompt and a resolvable `session_id`.)
2. DM it from another agent. After the wake turn ends the file is gone and stays gone. (The bridge
   consumed it; the queued turn's hook, if any, and the Stop continuation wrote none.)
3. Without typing, send three more DMs, each after the previous turn ended: two more wakes, the
   third runs nothing, and `agentbus.log` has one `cap reached` line. Type a prompt, send a DM: one
   wake and one `cap cleared` line.
4. Quit the TUI after a typed prompt. Four DMs 40 s apart: three headless turns, then none; the
   `agentbus mcp` exits about 60 s after the third. Optional: note whether a `goal`- or
   `composer`-triggered turn leaves a marker.

## Plan

Start after the in-flight edits to `stophook.go`, `main.go`, `harnesses.go`, `init.go` and
`uninstall.go` land; this plan touches none of them. TDD; `make verify` is the done gate.

**Task 1: marker and hook.** Files: new `internal/bus/humanturn.go` and `humanturn_test.go`;
`internal/bus/admin.go` (`Reset`); `internal/cli/park.go`; `internal/cli/wakeprompt_test.go`.
- `func (b *Bus) NoteHumanTurn(as string) error`: `NameRule`, `MkdirAll` 0700, create if absent.
- `func (b *Bus) TakeHumanTurn(as string) bool`: true only when `os.Remove` removed the file.
- `func (b *Bus) clearHumanTurns() error`, called by `Reset` like `clearParks`.
- `func humanPrompt(hi HookInput) bool`; `UnparkHook` calls `NoteHumanTurn` as above.
- `TestHumanTurnTakeOnce`: note, take is true, take again is false; two notes give one take; a
  note for Sam leaves `TakeHumanTurn("Pat")` false.
- `TestHumanTurnRejectsBadName`: `"Sam/sub"` and `""` give an error from note and false from take.
- `TestResetClearsHumanTurns`; `TestUnparkHookNotesHumanTurn`: prompt `fix the build` gives
  `TakeHumanTurn("Sam")` true.
- `TestUnparkHookAgentbusTextIsNotHuman`: false for the plain and nudged `IdleWakePrompt`, the Stop
  reason with channels, a nudge alone, `""`, spaces, a wake prompt inside other text, and a human
  prompt with `AgentType: "worker"`; the Stop reason and the subagent prompt still unpark.

**Task 2: bridge.** Files: `internal/codexwake/bridge.go`, `bridge_test.go`. The rig's default
timing sets `MaxHeadlessWakes` high so tests that take more than 3 wakes keep passing.
- `TestHeadlessCapStopsAtMax`: cap 2, `NoteReceive` after each wake: exactly 2 queue calls, one
  Warn containing `headless wake cap reached`, and a further `NoteReceive` adds none.
- `TestHeadlessCapHumanTurnResets`: then `HumanTurn` reports true once: a third call, one Info
  `cap cleared`, and the cap is reached again 2 wakes later.
- `TestHeadlessCapMarkerBeforeFirstWake`: true once before wake 1 still gives exactly 2 calls.
- `TestHeadlessCapNilHumanTurn` (stops at the cap), `TestHeadlessCapSurvivesReconnect`,
  `TestHeadlessCapCountsUnknownOutcome`, `TestHeadlessCapNotConsumedWhenPromptEmpty`.
- `TestTimingDefaults`: zero and negative `MaxHeadlessWakes` become 3.

**Task 3: wiring and docs.** Files: `internal/mcpserver/wake.go` (`HumanTurn: func() bool { return
m.b.TakeHumanTurn(name) }`), `wake_test.go` (`shortWakeTiming` sets the cap high; the new test sets
3), and the docs below.
- `TestWakeHeadlessCap`: Sam receives after every wake; a fourth DM gives no fourth command; then
  `cli.UnparkHook(cfg, "Sam", cli.HookInput{Prompt: wakeText("Sam")}, ...)` changes nothing, and
  with `Prompt: "go on"` the next DM wakes.
- `TestWakeSecondProcessLeavesMarker`: the process that does not own Sam does not consume it.
- Docs, each claim checked against the code: `docs/install.md` "Codex idle wake" (the cap replaces
  the "tracked in issue #84" limit; the attended-TUI and no-hook cases; the two log lines; the
  live-check steps); the bridge spec (decision 10, a human decision of 2026-12-14; "When it fires";
  the "no new file" constraint, which the marker directory amends); ADR 0038 (the renewal
  consequence); the findings note (live-check results, once run).

## Controller rulings (2026-12-14 overnight; confirmed by Eric 2026-12-14, now human decisions)

Eric confirmed all three. To ruling 1 he added a wake key in the agentbus TUI: with a Codex
session selected, and not in a dialog or the health or status views, the key writes that agent's
`humanturn/` marker, which resets the cap, and wakes the agent. It is designed separately (see the
follow-up issue).

1. The cap also applies to an agent idling in an open Codex TUI: it follows the proxy rule Eric
   chose ("after 3 headless wakes in a row, stop waking until a non-wake turn happens"), which
   cannot tell an attached-but-idle TUI from a quit one. Cost if wrong: raise or drop the cap.
2. Counter storage: 2A (in the bridge, per process; superseded 2026-12-15 by #82). #82 is spec-only and undecided; 2B can follow
   it. Cost if wrong: a restarted process gets one fresh run of 3.
3. The marker directory amends the bridge spec's "no new long-lived file" constraint (a
   constraint, not a numbered human decision; park files are the precedent). Built on the branch,
   flagged for Eric's approval before merge. Cost if wrong: replace the marker with another signal.
