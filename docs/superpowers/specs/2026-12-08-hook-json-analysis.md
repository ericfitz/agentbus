# Hook JSON analysis across supported harnesses

Date: 2026-12-08.
Scope: Claude Code, Codex, Grok Build, and Google Antigravity (`agy` 1.5.25).
Related docs:
- [Antigravity research spike](2026-12-08-antigravity-research-spike.md)
- [Session-key identity and Antigravity harness support (design)](2026-12-08-session-key-and-antigravity-design.md)
- [ADR 0035: session-key identity and workspace scoping](../../adr/0035-session-key-identity-and-workspace-scoping.md)
- [ADR 0036: Antigravity harness support](../../adr/0036-antigravity-harness-support.md)

## Question Analyzed

Should `agentbus` switch all of its hook commands to emit one unified structured JSON format across every harness rather than plain text (for `identity`) plus harness-specific JSON (for `stop-hook` / `subagent-hook`), or would a unified JSON format break existing harnesses?

**Conclusion:** **Do not unify onto one JSON format.** The harnesses define mutually incompatible JSON schemas and enum values, and `agentbus identity` is also consumed as plain text outside hooks. Keep existing default outputs unchanged and select Antigravity's strict protojson format explicitly via `-format antigravity` in `~/.gemini/config/hooks.json`.

---

## 1. Hook Configuration File Schemas

Claude Code, Codex, and Grok Build all share one nested `hooks` layout; Antigravity uses a different schema.

### Claude Code (`~/.claude/settings.json`), Codex (`~/.codex/hooks.json`), Grok Build (`~/.grok/hooks/agentbus.json`)
- Top-level `"hooks"` object keyed by event name (`SessionStart`, `Stop`, `UserPromptSubmit`, `SubagentStart`).
- Every event value is an array of matcher groups `{ "matcher"?: "...", "hooks": [ { "type": "command", "command": "..." } ] }`.

```json
{
  "hooks": {
    "SessionStart": [
      { "hooks": [{ "type": "command", "command": "agentbus identity" }] }
    ],
    "Stop": [
      { "hooks": [{ "type": "command", "command": "agentbus stop-hook" }] }
    ],
    "UserPromptSubmit": [
      { "hooks": [{ "type": "command", "command": "agentbus unpark" }] }
    ]
  }
}
```

### Antigravity (`~/.gemini/config/hooks.json`)
- Top-level keys are **named hook groups** (e.g., `"agentbus"`), not `"hooks"`. Multiple named groups merge sequentially.
- Lifecycle events (`SessionStart`, `PreInvocation`, `PostInvocation`, `Stop`) take **flat arrays of handler objects directly** (no `{matcher, hooks}` wrapper; only `PreToolUse` and `PostToolUse` use the grouped wrapper).
- Hook commands run with process `cwd` set to the directory containing `hooks.json` (`~/.gemini/config/`), not the workspace.

```json
{
  "agentbus": {
    "SessionStart": [
      { "type": "command", "command": "agentbus identity -format antigravity" }
    ],
    "PreInvocation": [
      { "type": "command", "command": "agentbus unpark -format antigravity" }
    ],
    "Stop": [
      { "type": "command", "command": "agentbus stop-hook -format antigravity" }
    ]
  }
}
```

---

## 2. Event Mapping Matrix

| Agentbus Lifecycle Need | Claude Code | Codex | Grok Build | Antigravity |
|---|---|---|---|---|
| Session registration prompt | `SessionStart` | `SessionStart` (`startup\|resume\|clear`) | *None* (ignores stdout; uses `~/.grok/rules/agentbus.md`) | `SessionStart` (when `conversationId == rootConversationId`) |
| Subagent opt-in registration | `SubagentStart` | *None* (separate MCP process per thread) | *None* | `SessionStart` (when `conversationId != rootConversationId`) |
| Unpark on user prompt | `UserPromptSubmit` | `UserPromptSubmit` | `UserPromptSubmit` | `PreInvocation` (when `invocationNum == 0` and top-level) |
| End-of-turn unread check & status nudge | `Stop` | `Stop` | `Stop` | `Stop` (when top-level, `executionNum == 0`, `!continuationActive`, normal termination) |

---

## 3. Stdin Payloads Comparison

| Field Purpose | Claude Code | Codex | Grok Build | Antigravity (live `agy` 1.5.25) |
|---|---|---|---|---|
| Workspace directory | `cwd` | `cwd` | `cwd` | `cwd` (plus `workspacePaths[]`) |
| Conversation / session ID | `session_id` | `session_id` | *(not used via SessionStart)* | `conversationId` + `rootConversationId` |
| SessionStart reason | `source` (`startup`, `resume`, `clear`, `compact`) | `source` | N/A | *(none)* |
| Stop continuation guard | `stop_hook_active` (bool) | `stop_hook_active` (bool) | `stopHookActive` (bool) | `continuationActive` (bool) **and `executionNum` (int)** — see note below |
| Stop termination cause | *(none)* | *(none)* | *(none)* | `terminationReason` (e.g., `"NO_TOOL_CALL"`, `"USER_CANCELED"`, `"ERROR"`, `"MAX_INVOCATIONS"`) |
| PreInvocation turn step | N/A | N/A | N/A | `invocationNum` (`0` at turn start; increments per model call), `initialNumSteps` |
| Subagent indicator | Dedicated `SubagentStart` event (`agent_type`) | N/A | N/A | `conversationId != rootConversationId` on `SessionStart`, `PreInvocation`, and `Stop` |

> **Critical empirical note (`agy` 1.5.25):** Although Antigravity's documentation states `continuationActive` is `true` when `executionNum > 0`, live capture showed `{"executionNum": 1, "continuationActive": false}` on the forced-continuation `Stop` event. Checking `continuationActive || executionNum > 0` is mandatory to prevent infinite continuation loops.

---

## 4. Stdout Contracts and Why One JSON Format Breaks Harnesses

Antigravity parses hook stdout with **strict protojson**: unrecognized top-level keys or plain text fail deserialization and fail open (silently dropping the hook's action). Empty stdout (`""`) on no-op `PreInvocation` and `Stop` was verified to succeed cleanly with no warnings.

| Command | Claude Code / Codex / Grok Stdout | Antigravity Stdout | Compatibility Verdict |
|---|---|---|---|
| `agentbus stop-hook` | **Block/continue:** `{"decision":"block","reason":"..."}`<br>**Allow stop:** empty stdout | **Block/continue:** `{"decision":"continue","reason":"..."}`<br>**Allow stop:** empty stdout | **Mutually incompatible.** Both already use JSON, but `"decision"` values conflict: Antigravity treats `"block"` as "allow stop", while Claude/Codex/Grok do not accept `"continue"`. |
| `agentbus subagent-hook` | `{"hookSpecificOutput":{"hookEventName":"SubagentStart","additionalContext":"..."}}` (Claude only) | Handled via `identity -format antigravity` on `SessionStart` (`injectSteps`) | **Mutually incompatible.** Antigravity has no `SubagentStart` event and rejects `hookSpecificOutput` under strict protojson. |
| `agentbus unpark` | Empty stdout | Empty stdout | **Already identical.** Only stdin filtering (`invocationNum == 0`, top-level guard) differs. |
| `agentbus identity` | **Plain text** (`Agentbus: call the register tool now...`) | `{"injectSteps":[{"systemMessage":{"systemMessage":"..."}}]}` | **Mutually incompatible.** See reasons below. |

### Why `agentbus identity` Must Keep Plain Text as Default
1. **Incompatible JSON envelopes:** Claude Code and Codex accept either plain stdout or `{"hookSpecificOutput":{"hookEventName":"SessionStart","additionalContext":"..."}}`. They do **not** recognize Antigravity's `{"injectSteps":[{"systemMessage":{"systemMessage":"..."}}]}` envelope. Conversely, Antigravity's strict protojson parser rejects `hookSpecificOutput` as an unknown field and injects nothing.
2. **Non-hook callers depend on plain text:**
   - `agentbus config` calls `identity(...)` directly (`internal/cli/init.go`) to display registration instructions to the agent/user.
   - Grok Build has no `SessionStart` hook; `~/.grok/rules/agentbus.md` instructs Grok to execute `agentbus identity` in a shell and follow its plain-text output.
   - Humans invoke `agentbus identity` manually to inspect what identity a directory resolves to.
3. **Zero-breakage upgrades:** Existing installations of Claude Code, Codex, and Grok already have `"command": "agentbus identity"` and `"command": "agentbus stop-hook"` in their hook configs. Keeping defaults unchanged guarantees binary upgrades never break existing harness setups even before a user reruns `agentbus install`.

---

## 5. Recommended Strategy: Explicit `-format` Flag at the CLI Edge

- Add `-format` (default `""` / legacy; accepted value `"antigravity"`) to `agentbus identity`, `agentbus stop-hook`, and `agentbus unpark`.
- Keep all business logic (session lookup, `.local/agentbus.json` loading, unread checks, status nudges, subagent opt-in text, park/unpark) **100% shared** across harnesses.
- Branch **only at the I/O edge** on `-format antigravity`:
  - **Input edge:** Strictly validate `hookEventName`, conversation IDs (`conversationId`, `rootConversationId`), and required fields through the existing hook stdin reader (one JSON object, 500ms `hookInputWait` deadline). Apply Antigravity semantics (`workspacePaths[0]` fallback for `cwd` on `SessionStart`, `conversationId != rootConversationId` subagent detection, live `session_key` binding required with no PID/`cwd` fallback on `Stop`/`PreInvocation`/subagent `SessionStart`, `continuationActive || executionNum > 0` + `terminationReason` on `Stop`, `invocationNum == 0` on `PreInvocation`).
  - **Output edge:** Wrap the `SessionStart` instruction (which names only the validated identity name and `session_key`; the workspace path goes out-of-band via `hook_handoffs`, ADR 0035) in `{"injectSteps":[{"systemMessage":{"systemMessage":...}}]}` via `encoding/json`, and emit `"decision":"continue"` instead of `"decision":"block"` on `stop-hook`.
- Using an explicit `-format antigravity` flag in `~/.gemini/config/hooks.json` avoids brittle stdin-sniffing heuristics and makes CLI behavior deterministic and easy to test.
