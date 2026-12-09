# Antigravity research spike and runtime verification findings

Date: 2026-12-08.
Target verified: Google Antigravity CLI (`agy`) `1.5.25` on macOS (Apple Silicon).
Related docs:
- [Hook JSON analysis](2026-12-08-hook-json-analysis.md)
- [Session-key identity and Antigravity harness support (design)](2026-12-08-session-key-and-antigravity-design.md)
- [ADR 0035: session-key identity and workspace scoping](../../adr/0035-session-key-identity-and-workspace-scoping.md)
- [ADR 0036: Antigravity harness support](../../adr/0036-antigravity-harness-support.md)

## Purpose

Before designing Antigravity support for `agentbus`, we ran a non-destructive live verification spike against `agy` 1.5.25 to test every architectural invariant that previously caused Cursor support to be dropped (see [2026-11-04-harness-table-and-uninstall-design.md](2026-11-04-harness-table-and-uninstall-design.md), Decision 3):

1. MCP process lifecycle, `cwd`, `clientInfo`, and tool discovery.
2. Process ancestry (`procs.FindHarness`, ADRs 0014 & 0017) across MCP servers, lifecycle hooks, and background commands.
3. Hook configuration schemas, stdin payloads, and strict protojson stdout contracts.
4. Subagent hook and MCP process sharing behavior (ADR 0016).
5. Idle-wake behavior for background `agentbus wait` and interaction with Antigravity's terminal sandbox.
6. `agy mcp` CLI subcommands (`add`, `remove`, `list`) and plugin vs. global config trade-offs.

All probes ran in an isolated temporary workspace and scratch bus directory (`bus-config.json` + throwaway SQLite DB) and with a temporary `HOME` for `agy mcp` CLI tests, leaving the user's `~/.gemini/config/` and real bus untouched.

## Environment Observed

- Binary: `/Users/efitz/.local/bin/agy`, version `1.5.25`.
- Local directories under `~/.gemini/`:
  - `~/.gemini/antigravity-cli/` (CLI settings and conversation state)
  - `~/.gemini/config/` (shared across Antigravity CLI, Antigravity 2.0, and Antigravity IDE: `config.json`, `mcp_config.json`, `plugins/`, `projects/`, plus optional `hooks.json` and `skills/`)
  - `~/.gemini/sandbox/`
- Antigravity 2.0 desktop app and Antigravity IDE were not installed in `/Applications` on the test machine, so live probes cover `agy` CLI 1.5.25; Desktop/IDE follow-ups are noted in [Remaining Items for Desktop 2.0 and IDE](#remaining-items-for-desktop-20-and-ide).
- Note on Gemini CLI collision: `~/.gemini/` itself is also used by Gemini CLI, so detection must look for Antigravity-specific directories (`~/.gemini/antigravity-cli`, `~/.gemini/antigravity`, `~/.gemini/antigravity-ide`), not `~/.gemini` alone.

## Empirical Findings

### 1. Process Ancestry (`procs.FindHarness`) Matches Out of the Box
Live captures of PIDs and ancestor chains during Probes #1–#3 showed:
- `run_command` shell: `zsh → agy`
- Lifecycle hooks (`SessionStart`, `PreInvocation`, `Stop`): `<hook-cmd> → agy`
- Direct `agentbus mcp`: `agentbus mcp → agy` (`agentbus.log` recorded `harness_pid` equal to the exact `agy` PID)
- Sandboxed `agentbus wait`: Go's `sysctl`-based `procs.FindHarness` on macOS succeeded **even inside Antigravity's macOS seatbelt sandbox**, recording the exact `agy` PID and start time in `wait/<identity>.pid`.

No changes are required to `internal/procs/harness.go`.

### 2. MCP Handshake, `clientInfo`, and Prompts
- Capturing raw JSON-RPC stdin via a stdio proxy revealed that `agy` 1.5.25 speaks stateless MCP protocol version `2026-07-28`:
  - `server/discover`
  - `tools/list`
  - `subscriptions/listen`
  - `notifications/roots/list_changed`
- Every request carries `_meta["io.modelcontextprotocol/clientInfo"]` = `{"name":"antigravity-client","version":"v1.0.0"}` and `_meta["io.modelcontextprotocol/clientCapabilities"]` including `roots: {listChanged: true}`.
- Direct end-to-end `register` + `discover` against `agentbus mcp` confirmed that `github.com/modelcontextprotocol/go-sdk/mcp` extracts `clientInfo` automatically: `discover` returned `"harness":"antigravity-client","harness_version":"v1.0.0"`.
- `agy` never called `prompts/list`, confirming MCP prompts (such as `config`) are not surfaced as slash commands (same as Codex).

### 3. Plugin vs. Global Config (`mcp_config.json`) — Critical Differences
Running both a workspace plugin (`.agents/plugins/spike-mcp/mcp_config.json`) and a non-plugin config (`.agents/mcp_config.json`) side by side revealed two major differences:

| Aspect | Native Plugin (`plugins/<p>/mcp_config.json`) | Standard `mcp_config.json` |
|---|---|---|
| MCP server startup `cwd` | Plugin directory (`.../plugins/<p>`) | Workspace root (`.../spike-ws`) |
| MCP server / tool name prefix | Namespaced as `<plugin>_<server>` (e.g., `spike-mcp_agentbus`; observed `context7_context7` on an installed plugin; changelog 1.5.25 notes `mcp_<plugin>_<server>_` prefix limit) | Unprefixed (`agentbus`) |
| Visible in `agy mcp list` | No (shown under `agy plugin list`) | Yes |

Because `agentbus mcp` currently calls `os.Getwd()` at startup (and users expect unprefixed `agentbus` tools managed via `agy mcp`), **global config files under `~/.gemini/config/` (registered via `agy mcp add`) are strongly preferred over a plugin**. Furthermore, ADR 0035's hook-bound workspace handoff (`hook_handoffs`) plus optional explicit `cwd` on `register` removes startup-`cwd` fragility across all Antigravity surfaces.

### 4. `agy mcp` CLI Behavior
Tested with an isolated `HOME`:
- `agy mcp add agentbus -- agentbus mcp` writes `~/.gemini/config/mcp_config.json`:
  ```json
  {
    "mcpServers": {
      "agentbus": {
        "args": [
          "mcp"
        ],
        "command": "agentbus",
        "disabled": false
      }
    }
  }
  ```
- Notice `"disabled": false` — if a user runs `agy mcp disable agentbus`, `"disabled": true` stays in the file. Agentbus's `mcpPresent` check must verify `!entry.Disabled` so `agentbus install` re-enables a disabled server.
- `agy mcp remove agentbus` removes the `"agentbus"` key cleanly and exits `1` when `"agentbus"` is already absent (`Error: MCP server "agentbus" not found`), matching Claude Code and Grok Build (which `uninstall.go`'s `removeMCP` already treats as non-fatal).

### 5. Lifecycle Hooks — Live Payloads and a Docs-vs-Reality Bug

#### Hook working directory
Every hook process ran with `process_cwd` equal to the **directory containing `hooks.json`** (`.agents/` in our workspace probe, which would be `~/.gemini/config/` for global hooks) — **not** the repository directory. The actual workspace path is passed in stdin JSON as `"cwd"` and `"workspacePaths"`.

#### `SessionStart`
- Stdin fields captured: `conversationId`, `rootConversationId`, `cwd`, `workspacePaths`, `artifactDirectoryPath`, `transcriptPath`, `modelName`, `lastUserInput`, `hookEventName`.
- Returning strict protojson `{"injectSteps":[{"systemMessage":{"systemMessage":"..."}}]}` successfully injected instructions into the model's context (verified by round-tripping a unique token through the model's reply).

#### `Stop` — Live Bug in `continuationActive`
- First `Stop` sent: `executionNum: 0`, `continuationActive: false`, `fullyIdle: true`, `terminationReason: "NO_TOOL_CALL"`, `error: ""`.
- Returning `{"decision":"continue","reason":"..."}` forced a continuation turn as documented, and the model followed the injected reason.
- **Critical finding:** On the second `Stop` (immediately after the forced continuation turn), `agy` 1.5.25 sent:
  ```json
  {
    "executionNum": 1,
    "continuationActive": false,
    "terminationReason": "NO_TOOL_CALL"
  }
  ```
  Although Antigravity's `hooks.md` documents `continuationActive` as `true` whenever `executionNum > 0`, **in live `agy` 1.5.25 it remained `false` while `executionNum` incremented to `1`**. A `Stop` hook that only checked `continuationActive` would loop indefinitely. `agentbus stop-hook` **must check `continuationActive || executionNum > 0`**.
- Empty stdout (`""`) on a no-op `Stop` produced zero errors or warnings in `agy`'s log.

#### `UserPromptSubmit` vs. `PreInvocation`
- A `"UserPromptSubmit"` handler placed in `hooks.json` **never fired** (even though `agy` logs an internal `user_prompt_submit_hooks_latency_ms` metric).
- `PreInvocation` fired before every model call within a turn: `invocationNum: 0` on the initial user prompt, `1` after tool calls returned, and `2` after background task / subagent notifications woke the turn.
- Empty stdout (`""`) on `PreInvocation` produced zero errors or warnings in `agy`'s log.

### 6. Subagents Share the Parent's MCP Process and Fire All Hooks
Launching a `research` subagent via `invoke_subagent` showed:
- **Zero new MCP server processes** were spawned — subagents share the parent's `agentbus mcp` process (same as Claude Code).
- **`SessionStart`, `PreInvocation`, and `Stop` all fired for the subagent** with the **same `agy` parent PID** as the main conversation.
- Stdin cleanly distinguished the subagent from the main conversation:
  - Main conversation: `conversationId == rootConversationId` (`5c3643fa-...`)
  - Subagent: `conversationId != rootConversationId` (`b1565d3b-...` vs `5c3643fa-...`), with `lastUserInput: ""`.

Consequences:
1. Without checking `conversationId != rootConversationId`, a subagent finishing would trigger the parent's `Stop` hook and get blocked by the parent's unread messages, and `SessionStart` would tell every short lookup subagent to register as the parent.
2. Checking `conversationId != rootConversationId` turns `SessionStart` into **both** top-level session start and Antigravity's opt-in `SubagentStart` hook (ADR 0016), with exact parent resolution via `rootConversationId`.

### 7. Idle Wake and Terminal Sandbox
- **Idle wake works:** When a background `run_command` exits after the model ends its turn, `agy` automatically wakes the session and delivers the output as a high-priority system notification. No Codex-style idle-wake exception is needed.
- **Terminal sandbox blocks bus files on disk:** Running `agentbus status` inside the default terminal sandbox failed with:
  ```text
  agentbus: read /Users/efitz/.config/agentbus/config.json: open /Users/efitz/.config/agentbus/config.json: operation not permitted
  ```
  Hooks (`hooks.json`) and `agentbus mcp` run **outside** the terminal sandbox and are unaffected. Only model-invoked shell commands (`agentbus wait`, `agentbus park`, `agentbus config`) hit the sandbox. `agentbus install` leaves Antigravity's terminal sandbox settings untouched; users who want those shell commands under the sandbox can approve `BypassSandbox: true` prompts or add explicit allow rules in `~/.gemini/antigravity-cli/settings.json` (`read_file(~/.config/agentbus/*)` and `write_file(~/.local/share/agentbus/*)`), noting that data-directory write access reaches `agentbus.db` directly.

### 8. Skill Discovery Overlap
In this live `agy` session, Antigravity automatically discovered `~/.agents/skills/using-agentbus/SKILL.md` (currently owned by Codex in `internal/cli/harnesses.go`). Because `TestHarnessTableInvariants` requires no two harnesses to share a file path (so `agentbus uninstall --harness codex` never deletes Antigravity's skill), Antigravity should install its skill at `~/.gemini/config/skills/using-agentbus/SKILL.md`.

## Remaining Items for Desktop 2.0 and IDE

1. **Global `~/.gemini/config/mcp_config.json` startup `cwd` in `agy`:** Verify during implementation that global `mcp_config.json` starts in the workspace root (ADR 0035's hook-bound workspace handoff and explicit `cwd` support make `agentbus` resilient either way).
2. **Antigravity 2.0 Desktop and Antigravity IDE:** When installed, run a targeted check verifying:
   - Whether multiple open conversations/workspaces in one app window spawn separate `agentbus mcp` processes or share one (ADR 0035's `session_key` + `cwd` design supports both cleanly).
   - Whether Desktop/IDE without `agy` on `PATH` should rely on the manual snippet or direct JSON editing of `~/.gemini/config/mcp_config.json`.
   - Default stdio MCP tool timeout vs. `receive_max_wait_seconds` (120s).
