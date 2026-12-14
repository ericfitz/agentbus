# Claude Code Stop hook format Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Claude Code wakes use `hookSpecificOutput.additionalContext` instead of `decision:block`, so Claude Code stops labeling them "Stop hook reported a problem".

**Architecture:** A new `-format claude` envelope on `agentbus stop-hook` sharing all logic with the plain hook; the Claude Code harness entry installs it, and install/uninstall treat the old plain command in the Claude hook file as a replaced command.

**Tech Stack:** Go (pure), standard library `encoding/json`, existing `internal/cli` test helpers.

**Spec:** `docs/superpowers/specs/2026-12-14-claude-stop-hook-format-design.md`

## Global Constraints

- Envelope exactly `{"hookSpecificOutput":{"hookEventName":"Stop","additionalContext":<reason>}}`; nothing printed when the reason is empty.
- Same input handling, `stop_hook_active` guard, fail-open behavior and `stopReason(b, cfg, as, true)` text as the plain hook. Always exit 0.
- Codex, Grok and Antigravity output unchanged; only the Claude Code hook file is migrated.
- Replaced-command match is exact after `strings.TrimSpace` (never substring), so the new command is never mistaken for the old one.
- Done gate: `make verify`.

## Review Focus

- Claude settings.json with the old plain `agentbus stop-hook` inside an entry that also holds a user hook: install rewrites only that inner hook; the user hook stays.
- A settings.json holding both the old and new commands (hand edit): install ends with exactly one, the new one.
- Uninstall on a settings.json written by an older agentbus (plain command only): the old Stop hook is removed.
- A user's own hook whose command merely contains `agentbus stop-hook` plus other text (for example `agentbus stop-hook -config /x`): not rewritten by install (exact match only); uninstall's existing substring behavior for it is unchanged.
- Codex and Grok files containing the plain command: untouched by install's migration (the replace list lives only on the Claude spec).

---

### Task 1: `-format claude` envelope

**Files:**
- Modify: `internal/cli/stophook.go`, `main.go` (stop-hook `-format` switch and its flag help text: `antigravity, claude`)
- Test: `internal/cli/stophook_test.go`

**Interfaces:**
- Produces: `func StopHookClaude(cfg config.Config, in io.Reader, out, warn io.Writer)` in `internal/cli/stophook.go`; `StopHook` keeps its signature. Both call one unexported helper that takes the envelope encoder, so the two differ only in the JSON written.

- [ ] **Step 1: Write the failing tests** in `stophook_test.go`, reusing the setup of `TestStopHookBlocksOnlyForUnseenMessages`:
  - `TestStopHookClaudeUsesAdditionalContext`: with an unseen message, output decodes to `{"hookSpecificOutput":{"hookEventName":"Stop","additionalContext":R}}` where R equals the `reason` the plain `StopHook` prints for the same state (run plain first on a copy of the state or compare against `stopReason`); the decoded object has no `decision` key.
  - `TestStopHookClaudeSilentWhenNothingNew`: no unseen messages → empty output.
  - `TestStopHookClaudeHonorsStopHookActive`: input `{"stop_hook_active":true,...}` with unseen messages → empty output.
- [ ] **Step 2: Run** `go test ./internal/cli -run 'TestStopHookClaude' -count=1`. Expected: FAIL (undefined `StopHookClaude`).
- [ ] **Step 3: Implement** `StopHookClaude` and the shared helper; add `case "claude":` in `main.go` calling `cli.StopHookClaude(cfg, os.Stdin, os.Stdout, os.Stderr)`.
- [ ] **Step 4: Run** `go test ./internal/cli -run 'TestStopHook' -count=1` and `go build ./...`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(stop-hook): -format claude emits additionalContext instead of a block`.

### Task 2: install and uninstall migrate the Claude Code Stop hook

**Files:**
- Modify: `internal/cli/harnesses.go` (hookSpec gains `replaces []string`; Claude Stop spec becomes `{event: "Stop", command: "agentbus stop-hook -format claude", replaces: []string{stopHookCommand}}`; update the other literals to keyed or 4-field form), `internal/cli/init.go` (`hooks`), `internal/cli/uninstall.go` (`stripHookCommands`), `docs/install.md` (Claude Code snippet near line 629, reference near line 972, and the hook list near 300/394: say Claude Code gets `-format claude` and why; re-run `agentbus install` after upgrading to switch an existing install)
- Test: `internal/cli/init_test.go`, `internal/cli/uninstall_test.go`

**Interfaces:**
- Consumes: Task 1's `-format claude` command string.
- Produces: `hookSpec.replaces []string`; helper `isReplacedCommand(cmd string, hk hookSpec) bool` (exact match after `strings.TrimSpace`).

- [ ] **Step 1: Write the failing tests**:
  - `TestInstallMigratesClaudeStopHook`: Claude settings.json with Stop entry `[{hooks:[{type:command,command:"agentbus stop-hook"},{type:command,command:"my-hook"}]}]`; after install, that entry's inner hooks are `agentbus stop-hook -format claude` and `my-hook` in that order, and no other Stop entry was added. A second install leaves the file byte-identical.
  - `TestInstallClaudeStopHookBothFormsKeepsNewOnly`: settings.json with one entry for the old command and one for the new; after install exactly one inner hook in Stop runs an agentbus stop-hook command, and it is the new one.
  - `TestInstallDoesNotRewriteSimilarCommand`: a Stop inner hook `agentbus stop-hook -config /x` is left as is (install adds the new hook in its own entry).
  - `TestInstallLeavesCodexPlainStopHook`: Codex hooks.json keeps `agentbus stop-hook` exactly.
  - `TestUninstallRemovesOldClaudeStopHook`: Claude settings.json holding only the old plain Stop hook (as an older agentbus wrote it) → uninstall removes it.
  - Update `TestInstallConfiguresDetectedHarnessesAndIsIdempotent` / `TestUninstallReversesInstallForEveryHarness` expectations if they pin the Claude Stop command.
- [ ] **Step 2: Run** `go test ./internal/cli -run 'TestInstall|TestUninstall' -count=1`. Expected: the new tests FAIL.
- [ ] **Step 3: Implement**: in `hooks()`, before the presence check, for each spec with `replaces`, walk the event's entries: an inner hook whose command `isReplacedCommand` is rewritten to the spec command if the new command is not already present anywhere in that event, else removed (drop the outer entry if it empties); mark the file changed. In `stripHookCommands`, an inner hook also matches when `isReplacedCommand` for any spec.
- [ ] **Step 4: Run** `make verify`. Expected: all steps pass.
- [ ] **Step 5: Commit** `feat(install): Claude Code Stop hook uses -format claude; migrate the old entry`.
