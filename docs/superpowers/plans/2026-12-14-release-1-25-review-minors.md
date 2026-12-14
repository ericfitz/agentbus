# 1.25.0 deferred review minors (#81) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task.

**Goal:** Close the actionable items in GitHub issue #81 (`gh issue view 81`); record the rest as not fixed with a reason.

**Architecture:** Independent small fixes across `internal/bus`, `internal/tui`, `internal/cli`, `internal/mcpserver`, tests and docs. No schema change.

**Tech Stack:** Go.

**Spec:** GitHub issue #81 is the requirements list. The rulings below are the controller's (agent calls, not human decisions).

## Global Constraints

- Every behavior fix gets a test that fails without it (show RED). Test-only fixes show the improved test can fail.
- No schema change, no compatibility-floor change, no change to released wire formats.
- American English; docs and comments wrap at the file's existing width.
- Done gate: `make verify`.
- Items marked "not fixed" are listed in the report with the reason.

## Review Focus

- The TUI stale-status fix must still apply the newest status and its error.
- Hook input: a non-string `transcriptPath`/`artifactDirectoryPath` must not reject an otherwise valid Antigravity event, and must not be read as a product directory.
- Removing `migrate`'s `from` parameter must not change the migration chain.
- Process-group kill in the TUI test must not kill the test runner.

---

### Task 1: code and tests

**Files:** `internal/bus/migrate.go` (+ callers), `internal/bus/migrate_test.go`, `internal/tui/model.go`, `internal/tui/*_test.go`, `internal/cli/hookinput.go`, `internal/cli/hookinput_test.go`, `internal/cli/antigravity_test.go` (or wherever `TestAgyProduct` lives), `internal/mcpserver/server.go`, `internal/cli/upgrade_test.go`, `internal/bus/draincontrol*_test.go`, the tests named below.

- `migrate`: remove the unused `from` parameter; update callers; migration tests unchanged and passing.
- TUI: a stale `statusMsg` (older req than the newest applied) carrying an error must not overwrite `statusErr`. Test `TestStaleStatusErrorIgnored`. The `Init` value-receiver duplicate req 1 is harmless: not fixed (record).
- `hookinput.go:33-34`: a non-string `transcriptPath` or `artifactDirectoryPath` is ignored (treated as absent), not `Partial`. Test: an Antigravity SessionStart with `"transcriptPath": 5` still yields a handoff and no product classification from that field.
- `server.go:525`: inline comment on the `ho.Source == ""` condition pointing to `noSourceSingleConversationCLI`.
- `TestOpenedBeforeFlipWithClockBackIsNotDrained`: drop the no-op stepped-back `b.Now` line (or comment why it stays if removing it changes the test's meaning; say which).
- `internal/cli/upgrade_test.go` fallback status case asserts Sam is listed.
- `TestDrainControlOverlap` closes each handle when done with it.
- `TestNoTerminalQueryInTUI` kill path kills the TUI child too (start `script` in its own process group and kill the group).
- `TestAgyProduct`: case for a path whose last `.gemini` is followed by an unrecognized name while an earlier pair classifies (expected result per the current rule; state it in the test name).
- Test that an unknown phase on the drain-control path is rejected (`readDrainRow`).
- Not fixed (record): `DrainControl.Status` sharing `readDrainStatus`'s three-pass read (the issue says share only if they converge; they have not); `TestUpgradeStopDrainRowReadsPerPhase` exact read counts (brittle by design, per the issue).

### Task 2: docs and comments

**Files:** `docs/adr/0036-*.md`, `internal/cli/skills/using-agentbus/SKILL.md`, `internal/cli/installmech.go`, `docs/install.md`, `release/notes-v1.25.0.md`, `internal/bus/migrate_test.go`, the drain-control DSN site (`rg -n "journal_mode" internal/bus`).

- ADR 0036: say that any non-empty harness source now skips ClearOnNewKey (removal only).
- SKILL.md: rejoin inline code spans split across lines by rewrapping (no content change).
- `installmech.go:112` and `docs/install.md` (~159): wrap to the file's width. `release/notes-v1.25.0.md`: wrap its one long line.
- `migrate_test.go:57-60`: comment says the chain runs to the current version in one transaction, not "stamps user_version 2".
- Comment on the `journal_mode(WAL)` assumption in the drain-control DSN.
- Check each claim against the code before writing it.
