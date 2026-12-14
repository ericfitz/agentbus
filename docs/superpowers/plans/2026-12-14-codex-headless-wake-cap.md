# Codex headless wake cap (#84) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task.

**Goal:** Cap headless Codex wakes at 3 in a row until a human (non-agentbus) prompt is seen.

**Architecture:** The Codex UserPromptSubmit hook (`agentbus unpark`) writes a per-identity marker file for human prompts; the bridge consumes it before each fire and resets a per-process headless counter.

**Tech Stack:** Go, existing codexwake fake daemon / fake codex test rigs.

**Spec:** `docs/superpowers/specs/2026-12-14-codex-headless-wake-cap-design.md` (read its Design section and Controller rulings; the tasks below are its Plan section).

## Global Constraints

- Cap default `MaxHeadlessWakes` = 3 in `Timing`; no config key. `NoteReceive` never resets the headless counter.
- Marker: `<data dir>/humanturn/<parkFileName(as)>`, empty file, dir mode 0700; no schema change, no compat floor.
- `humanPrompt`: true only when `AgentType == ""` and trimmed prompt non-empty, not starting with `Agentbus: `, not containing `wakeHeadEnd`.
- Log lines exactly: Warn `codex headless wake cap reached; not waking until a prompt is typed` (as, wakes); Info `codex headless wake cap cleared`.
- Hooks print nothing extra and fail open. Done gate: `make verify`.

## Review Focus

- A capped bridge must not busy-loop: it pauses `Poll` between checks.
- A process that does not own the identity (`Prompt()` == "") must never consume the marker.
- The existing loop guard (MaxWakes, reset by receive) behavior is unchanged.
- Existing tests needing >3 wakes keep passing (rig timing sets the cap high).
- Docs claims match code (install.md "Codex idle wake").

---


Start after the in-flight edits to `stophook.go`, `main.go`, `harnesses.go`, `init.go` and
`uninstall.go` land; this plan touches none of them. TDD; `make verify` is the done gate.

### Task 1: marker and hook

Files: new `internal/bus/humanturn.go` and `humanturn_test.go`;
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

### Task 2: bridge

Files: `internal/codexwake/bridge.go`, `bridge_test.go`. The rig's default
timing sets `MaxHeadlessWakes` high so tests that take more than 3 wakes keep passing.
- `TestHeadlessCapStopsAtMax`: cap 2, `NoteReceive` after each wake: exactly 2 queue calls, one
  Warn containing `headless wake cap reached`, and a further `NoteReceive` adds none.
- `TestHeadlessCapHumanTurnResets`: then `HumanTurn` reports true once: a third call, one Info
  `cap cleared`, and the cap is reached again 2 wakes later.
- `TestHeadlessCapMarkerBeforeFirstWake`: true once before wake 1 still gives exactly 2 calls.
- `TestHeadlessCapNilHumanTurn` (stops at the cap), `TestHeadlessCapSurvivesReconnect`,
  `TestHeadlessCapCountsUnknownOutcome`, `TestHeadlessCapNotConsumedWhenPromptEmpty`.
- `TestTimingDefaults`: zero and negative `MaxHeadlessWakes` become 3.

### Task 3: wiring and docs

Files: `internal/mcpserver/wake.go` (`HumanTurn: func() bool { return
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

