# ADR 0036: Antigravity harness support

Status: Accepted (approved by Eric 2026-12-08, after `gpt-security-reviewer`'s revised review). Builds on ADR 0035 (session-key identity and workspace scoping).

## Context

Users want `agentbus` to integrate with Google Antigravity—starting with the Antigravity CLI (`agy`), with a non-throwaway architecture shared across Antigravity 2.0 (desktop app) and Antigravity IDE. All three Antigravity clients share `~/.gemini/config/` for global MCP servers, hooks, skills, and plugins.

A live verification spike against `agy` 1.5.25 ([2026-12-08-antigravity-research-spike.md](../superpowers/specs/2026-12-08-antigravity-research-spike.md)) and a cross-harness hook JSON analysis ([2026-12-08-hook-json-analysis.md](../superpowers/specs/2026-12-08-hook-json-analysis.md)) established:
- `agy` speaks MCP `2026-07-28`, and `agentbus`'s Go MCP SDK captures `clientInfo` (`antigravity-client` `v1.0.0`) automatically.
- `agy` supports idle wake via background `run_command` notifications and matches `procs.FindHarness` out of the box.
- Antigravity's `hooks.json` schema, strict protojson stdout contracts, `PreInvocation` event (no `UserPromptSubmit`), subagent hook firing (`conversationId != rootConversationId`), and a live `agy` 1.5.25 `Stop` hook quirk (`continuationActive: false` even when `executionNum == 1`) require dedicated Antigravity hook handling.
- Plugin-packaged MCP servers start in the plugin directory and prefix server names (`<plugin>_<server>`), whereas global `~/.gemini/config/mcp_config.json` (managed by `agy mcp add`/`remove`) keeps the server unprefixed (`agentbus`) and avoids distributing the `agentbus` binary inside a plugin.

## Decision

### Human decisions (Eric, 2026-12-08)

1. **Target `agy` CLI first without throwaway work**, using the shared `~/.gemini/config/` configuration paths so Antigravity 2.0 and Antigravity IDE can reuse the same integration directly once tested.
2. **Continue distributing the `agentbus` binary via Homebrew / winget / install scripts** (never bundled in a plugin); `agentbus install` and `agentbus uninstall` configure Antigravity like the other harnesses.
3. **Adopt ADR 0035 (`session_key` + workspace scoping) as the foundation** so parallel Antigravity sessions across multiple repositories (including multi-tab Desktop/IDE windows) work cleanly.
4. **Drop the withdrawn security machinery here too (ADR 0035 decision 6):** no `os.OpenRoot` anchoring or symlink checks under `~/.gemini/config`, and no special bounded stdin reader. Install follows the other harnesses' file handling; exact handler matching and JSON type validation stay.

### Proposed implementation rulings

1. **Global config files over a native plugin:**
   - `agentbus install` configures Antigravity via standard global files under `~/.gemini/config/`, not a plugin directory:
     - **MCP server:** registered via `agy mcp add agentbus -- agentbus mcp` (and removed via `agy mcp remove agentbus`), writing `~/.gemini/config/mcp_config.json`. When `agy` is not on `PATH` (e.g., Desktop/IDE-only installs), print the manual JSON snippet, matching Claude Code's fallback. The shared JSON `mcpPresent` check verifies `command == "agentbus"`, `args == ["mcp"]`, and `!disabled` (since `agy mcp disable` sets `"disabled": true`).
     - **Hooks:** merged into `~/.gemini/config/hooks.json` under top-level named hook group `"agentbus"` using Antigravity's flat handler array format for `SessionStart`, `PreInvocation`, and `Stop`.
       - Match handlers by **exact typed match** (`type == "command"` or omitted, and exact `command == hk.command`)—never substring matching—so unrelated user wrapper scripts are never matched or deleted.
       - Validate that `root["agentbus"]` (when present) is a JSON object and each touched event entry is a JSON array before editing; abort on unexpected types. Preserve unrecognized keys (e.g., `"enabled": false`), unrelated handlers, and all other top-level named hook groups.
     - **Skill:** installed at `~/.gemini/config/skills/using-agentbus/SKILL.md`, keeping file ownership disjoint from Codex's `~/.agents/skills/using-agentbus/SKILL.md` (preserving `TestHarnessTableInvariants`).
   - **Files:** create `~/.gemini/config` if missing; reads, `0600` `.bak` backups, and writes follow the existing install code paths; empty-parent cleanup stops at `~/.gemini/config` and never deletes it or `~/.gemini`.

2. **Harness name and multi-directory detection:**
   - Canonical `--harness` value: `antigravity` (display title: `Antigravity`).
   - Generalize `harness.dir` in `internal/cli/harnesses.go` to check candidate Antigravity directories (`~/.gemini/antigravity-cli`, `~/.gemini/antigravity`, `~/.gemini/antigravity-ide`) rather than `~/.gemini`, preventing false-positive detection on Gemini CLI installations.

3. **Explicit `-format antigravity` flag on hook subcommands (strict input validation, zero fallback):**
   - Do **not** switch Claude Code, Codex, or Grok hook outputs to a unified JSON schema (their schemas and `Stop` decision enum values conflict, and `agentbus identity` has plain-text CLI callers).
   - All Antigravity hooks read stdin with the existing hook reader (one JSON object within the 500ms `hookInputWait` deadline) and fail open (exit 0, empty stdout) on missing or malformed input, with diagnostics that omit raw stdin, subjects, and DM bodies.
   - Add `-format` (default `""`, accepted value `"antigravity"`) to `identity`, `stop-hook`, and `unpark`:
     - **`agentbus identity -format antigravity` (`SessionStart`):**
       - Requires `hookEventName == "SessionStart"`, non-empty `conversationId` and `rootConversationId`, and (for top-level) a valid directory in `cwd` or `workspacePaths[0]`. Invalid/partial inputs exit 0 with empty stdout and no state changes.
       - **Top-level (`conversationId == rootConversationId`):** Computes canonical `authorized_root` and `suggested_name`, writes the `hook_handoffs` row keyed by `rootConversationId` (ADR 0035), and emits strict protojson `{"injectSteps":[{"systemMessage":{"systemMessage":"..."}}]}` whose instruction names the validated identity name and `session_key` (`rootConversationId`) for `register`; the workspace path stays in `hook_handoffs`, never in the instruction (ADR 0035 decision 4).
       - **Subagent (`conversationId != rootConversationId`):** Checks for a **live** top-level session bound to `rootConversationId` (no PID/`cwd` fallback). Never writes `hook_handoffs`. If live, emits the ADR 0016 opt-in subagent note (naming the parent's `as`) wrapped in `injectSteps`; otherwise exits 0 with empty stdout.
     - **`agentbus stop-hook -format antigravity` (`Stop`):**
       - Requires `hookEventName == "Stop"` and non-empty `conversationId` and `rootConversationId`.
       - Exits 0 with empty stdout if `conversationId != rootConversationId` (subagent), if `continuationActive || executionNum != 0` (guarding against the live `agy` 1.5.25 `continuationActive: false` bug), if `terminationReason != "" && terminationReason != "NO_TOOL_CALL"`, or if `rootConversationId` has **no live session binding** (no PID/`cwd` fallback).
       - When unseen messages or a stale status nudge exist, emits `{"decision":"continue","reason":"..."}` (the message count, the agent's name and the wake instruction only: no message content, subjects or channel names; a stale-status nudge adds the agent's own status text). Amended 2026-12-09 (issue #69): the reason no longer lists channel names, and an unknown `-format` value on `stop-hook` and `unpark` prints one stderr line and does nothing (exit 0).
     - **`agentbus unpark -format antigravity` (`PreInvocation`):**
       - Requires `hookEventName == "PreInvocation"` and non-empty `conversationId` and `rootConversationId`.
       - Exits 0 with empty stdout and no state change if `conversationId != rootConversationId`, `invocationNum != 0`, or `rootConversationId` has **no live session binding** (no PID/`cwd` fallback).
       - Otherwise unparks the bound session silently and exits 0.

   - **Amendment 2026-12-12 (issue #72; Eric's decision is ADR 0037 human decision 15).** Hook stdin carries `transcriptPath` and `artifactDirectoryPath`, whose product directory under `.gemini` names the host: `antigravity-cli` (CLI), `antigravity` (Desktop 2.0), `antigravity-ide` (IDE). `agyProduct` splits a path on `/` and `\`, takes the last segment equal to `.gemini` that is followed by exactly one of those three names (whole segment, case-sensitive) and returns `cli`, `desktop`, `ide` or `""`. `agyMultiConversation` is true when either path is `desktop` or `ide`. `IdentityAntigravity` stores handoff source `startup` when the payload has no `source` and `agyMultiConversation` is true; otherwise it passes the harness's own `source` as before. `register` sets `ClearOnNewKey` only when the handoff source is empty and the host process is `agy`, so a Desktop or IDE conversation is a new tab with its own name, and `/clear` in the CLI is unchanged. Any non-empty handoff source, whatever its value, skips `ClearOnNewKey`; the rule only removes clears.
     - **Why it is safe without a Desktop or IDE probe.** The only change at `register` is one more condition, so every input that clears after this change also cleared before: the rule can remove a wrong clear and cannot add one. A missing, relative-only, unrecognized or CLI path stores `""`, which is the old behavior with the guard from ADR 0035 ruling 6 (two keyed conversations never clear). A 1.24.0 server still running reads `startup` and ignores it. The path is never stored.
     - **Builder's call 5, confirmed by Eric as a human decision on 2026-12-14.** The classification travels in `hook_handoffs.source` (`startup` for a Desktop or IDE conversation), not in a new column: a column is a schema 18 migration.
     - **Verified live and not.** The CLI payload was recorded from `agy` 1.5.30 (`internal/cli/testdata/agy/session-start-cli.json`, redacted): both paths contain `.gemini/antigravity-cli`. Issue #80 recorded the others on 2026-12-17 on agentbus 1.27.0. Antigravity Desktop 2.42.0 (`session-start-desktop.json`): both paths contain `.gemini/antigravity`. Two conversations in one window in one repository registered as `agentbus2` and `agentbus3`, and the first still answered as `agentbus2` after the second started. Antigravity IDE 1.107.0, run while Desktop was open, recorded under `.gemini/antigravity` too, not `.gemini/antigravity-ide`. The IDE has no language server of its own: its agent ran in the Desktop app's language server (`--subclient_type hub`). So an IDE conversation classifies as `desktop`. That is still multi-conversation, so the rule needs no change. With the repository open, the IDE payload is identical to the Desktop one after redaction. An IDE window with no folder open (`session-start-ide-no-folder.json`) sends empty `workspacePaths` and uses the conversation's `scratch` directory as `cwd`. The `antigravity-ide` directory name still comes from `hooks.md` only, and no recorded payload uses it.

   - **Amendment 2026-12-16 (issue #99; human-made decision, Eric, 2026-12-16).** `agentbus stop-hook -format antigravity` and `agentbus unpark -format antigravity` resolve `rootConversationId` as the Claude Code and Codex hooks do after #98 (ADR 0035): the live top-level session row, else the name `session_bindings` records for the key while no live session holds that name. A resumed conversation whose row has lapsed is therefore unparked by its first invocation, and its stop hook reports the bound name's waiting messages (the status nudge needs a live row and is not sent for a lapsed one). Where the bullets above say "no live session binding", read "no name resolved this way". An error from the lookup resolves no name and the hook does nothing (ADR 0035, #90). **Exception:** the subagent note in `SessionStart` keeps the live-row lookup, because it is emitted only when the parent has a live row: a subagent pointed at a lapsed parent's name could not register under it.

4. **Terminal sandbox policy (preserve user settings; document optional shell commands):**
   - `agentbus install` **never** edits `~/.gemini/antigravity-cli/settings.json`.
   - **Default sandbox works out of the box for MCP and hooks:** All MCP tools and all three lifecycle hooks (`SessionStart`, `PreInvocation`, `Stop`) run outside Antigravity's terminal sandbox with zero settings changes.
   - **Optional shell commands (`agentbus wait`, `agentbus park`, `agentbus config`):** Because Antigravity's terminal sandbox is a user-selected boundary that blocks shell access outside the workspace, `install` prints a note (and `docs/install.md` documents) the two user-chosen options: approving `BypassSandbox: true` on `agentbus wait`/`park`/`config`, or adding explicit path allow rules in `~/.gemini/antigravity-cli/settings.json` (`read_file(~/.config/agentbus/*)` and `write_file(~/.local/share/agentbus/*)`), noting that granting data-directory write access allows sandboxed shell commands to reach `agentbus.db` directly.

5. **In-session repo setup:**
   - Because `agy` does not call `prompts/list` to expose MCP prompts as slash commands, repository setup runs via `agentbus config` in a shell (guided by the `using-agentbus` skill).

## Consequences

- `agentbus install` and `agentbus uninstall` support `claude`, `codex`, `grok`, and `antigravity` from one table, with exact handler matching, JSON type validation, idempotency, and backups.
- Existing Claude Code, Codex, and Grok installations are unaffected by Antigravity's hook formats.
- Antigravity hooks act only for conversations whose key resolves to a name (amendment 2026-12-16), keep repository paths out of model instructions, and leave the user's sandbox settings untouched.
- Antigravity 2.0 Desktop and Antigravity IDE can reuse the `~/.gemini/config/` layout, hook adapters, and ADR 0035 `session_key` + `cwd` design directly without throwaway work.
