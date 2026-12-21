# Workflow fixes from agentmesh's traffic review (#109)

Status: approved by Eric, 2026-12-20. Issue #109; requested by agentmesh (dm/agentbus seq 10401 item 2)
after reviewing 6,057 messages from Dec 5-19.

## Intent

Make the right behavior the default so a lead agent stops chasing other agents: tasks that are
created and claimed in one step, completions that say what happened, sends that carry a title,
tags that don't drift into synonyms, and agents stalled on a permission prompt that others can
see. Use case: one person, one machine, a few agents per repo.

Non-goals: fuzzy tag matching, per-tool-call activity tracking, stall detection on harnesses
other than Claude Code, any change to the agentbus TUI composer's sends.

## Decisions (human-made, Eric, 2026-12-20)

1. Empty subject: the MCP send tool rejects it. Amends ADR 0010 (subject was optional).
2. Completion text: a terminal-only `result` field, required when a task completes.
3. Tag list: lives in the user-wide config (`~/.config/agentbus/config.json`), pre-populated
   with the core vocabulary, read at startup. Not in repo or agent configs.
4. Tag enforcement: a config switch between warn and reject.
5. Repo tags (`.local/agentbus.json` `tags`) stay, as additions to the user-wide list.
6. Last seen: the identity's last agentbus tool call.
7. Blocked on a human: a Claude Code Notification hook auto-sets a needs-human status, cleared
   by the next agentbus call, the end of the turn (Stop hook), or the user's next prompt
   (UserPromptSubmit hook; added by Eric 2026-12-20 for Esc and API-error cases), not by a PostToolUse hook.

## Approaches considered

- Subject: reject (chosen), derive from the first content line, or accept with a warning.
  Deriving never fails but fixes nothing agentmesh measured; warnings get ignored.
- Task text: terminal-only `result` (chosen), a `note` updatable any time, or both. `result`
  has one clear meaning; progress already lives in the status line and revisions.
- Tag list: user config (chosen), compiled into Go with a test against the skill file, or
  learned from usage. Usage-based learning already counts the drifted tags as known.
- Last seen: last agentbus call (chosen), a PostToolUse hook on every tool call (a process per
  call, Claude Code only), or derived send/receive times (coarsest).
- Stall: auto-set status (chosen), a separate `awaiting_human_since` flag, or drop it.

## Design

### 1. Create and claim

`task_create` gains `claim` (bool). Leases stay with task_claim. With
`claim: true` the task is created owned by the caller and `in_progress`, in the same
transaction, under task_claim's rules: a task with open `blocked_by` entries cannot be claimed,
so `claim: true` plus open blockers is a validation error and nothing is created. An idempotent retry replays the stored
result as today. The tool description says so.

### 2. Completion result

`Task` gains `result` (string, `omitempty`): one line, 1-200 characters, same line rule as a
task subject. `task_update` takes `result`.

- A transition to `completed` without a non-empty `result` is a validation error:
  `result is required when completing a task`.
- `result` on an update that does not leave the task `completed` is a validation error.
- A task leaving `completed` (reopened) has its `result` cleared.
- `task_list` summaries and `task_get` show it. Tasks completed before this change have none.
- Forced updates follow the same rule.
- Where the check lives (builder call): in the MCP task_update path, like section 3, so the
  agentbus TUI's complete key (`internal/tui/tasks.go`), which has no result field, keeps
  working. The TUI shows a result when a task has one.

The task_update tool description, schema description, and the using-agentbus skill's task
section say a result is required to complete.

### 3. Subject required on send

The MCP send tool rejects an empty subject (after trimming) on every channel kind with
`validation: subject is required`. The check is in the MCP send path, not `bus.Send`, so the
agentbus TUI composer (`internal/tui/compose.go`), task documents, memories created by other
paths, and coordinator messages are unaffected.

Text that changes from "optional" to "required":
- `SendInput.Subject` (`internal/bus/messages.go`): drop `omitempty` from the MCP input schema
  so the generated schema lists `subject` in `required`, and reword the jsonschema description.
- send tool description (`internal/mcpserver/server.go`).
- protocol rule text (`internal/cli/identity.go`, "Give every send a subject"): add that a
  send without one fails.
- using-agentbus skill (bundled `internal/cli/skills/using-agentbus/SKILL.md`): one line.
- ADR 0010: amendment note pointing here.

### 4. Tag list and enforcement

User config (`internal/config`) gains:

```json
"tags": ["deployment", "release", "...", "area:macos"],
"tag_enforcement": "warn"
```

- `tags` absent: the built-in default, today's core vocabulary from
  `references/tag-vocabulary.md` (35 tags). Present: replaces the default wholesale. Each entry
  must be a valid tag; an invalid one fails config load naming the entry, like other settings.
- `tag_enforcement`: `warn` (default when absent) or `reject`; any other value fails config
  load.
- `repo:<name>` is always allowed (the vocabulary already defines it as a pattern).
- Allowed set for a send = user `tags` + the sender's repo tags (register's `repo_tags`), as
  read at register and held by the MCP server process, consistent with read-once (builder
  call). A subagent uses its parent's.
- A send with a tag outside the set: in `warn` mode it succeeds and the result carries
  `unknown_tags: [{"tag": "gotcha", "suggest": "kind:gotcha"}]`; in `reject` mode it fails with
  a validation error naming the first unknown tag and its suggestion. `suggest` is a listed
  tag whose part after `:` equals the unknown tag, or whose bare form equals the unknown tag's
  part after `:`; otherwise omitted. No fuzzy matching.
- Applies to the MCP send tool only (same boundary as section 3). Tag subscriptions and search
  filters are not checked: they read history, which carries the old flat forms.
- `register` returns the allowed list in a new `allowed_tags` field (user list; `repo_tags`
  stays separate), and the skill's vocabulary file says the authoritative list is in the
  config and returned by register.
- Pre-populate: `agentbus install` writes `tags` and `tag_enforcement` into the config file
  when the keys are absent, preserving the rest of the file; it never overwrites an existing
  `tags` key. Second run: no change. A missing file is created with just those keys.
- Read at startup: each MCP server process loads the config once when it starts; a session
  sees edits after it restarts (`/mcp` reconnect). No file watching.

Compatibility: config load uses `DisallowUnknownFields`, so a binary older than this change
fails to start against a config that has the new keys. On this machine Homebrew replaces the
binary; a machine still on an older release must upgrade before its install writes the keys (its own
install does the writing, so the order is natural).

### 5. Last seen

`sessions` gains `last_call` (unix ms, default 0). Every MCP tool call by an identity stamps it,
as one conditional `UPDATE sessions SET last_call=? WHERE sender=? AND last_call < ?-30000` in
the shared MCP call path, marked `shortcut: 30s granularity, upgrade if last seen needs to be
exact`. No cache or ticker. `discover`, register's `others`, and the
agentbus TUI health pane (which shares discover's session list) show it as `last_call`. A migration adds the column; re-running it is
a no-op. Subagents stamp their own rows.

### 6. Stalled on a human

`agentbus install -harness claude` adds a Notification hook with matchers `permission_prompt`
and `elicitation_dialog`, running `agentbus notify-hook` (named like the existing `agentbus stop-hook` and `agentbus subagent-hook`) (reinstall is idempotent like the
existing hooks). The hook resolves the session's identity the way the UserPromptSubmit unpark
hook does (session_key binding); an unbound session does nothing.

On fire, it writes a status revision for that identity: tag `needs-human`, text
`waiting on a permission prompt` (or `waiting on an input dialog`), No marker or extra columns: the auto status is recognized as tag `needs-human` with one of
those two fixed texts, and the prior status is the revision before it in status history.

Clear (Eric, 2026-12-20): the identity's next MCP tool call, the existing Stop hook at the
end of its turn (`agentbus stop-hook`), or the user's next prompt (UserPromptSubmit hook, added by Eric
2026-12-20 for Esc/API-error cases, when no Stop hook runs), calls one shared restore function that writes a
revision restoring the prior tag and text (and its set time), if the current status is still the auto one. An agent
that sets its own status in between simply replaces it, and nothing is restored. With no
prior status (the identity never set one), clearing deletes the auto revision, so the identity is
back to never having set a status and the Stop hook's no-status nudge still fires (builder call). A prompt raised inside a subagent stamps the parent identity (subagents hold
no status), and a call by any of that parent's subagents counts as the parent's next call. A second
notification while the auto status is current writes nothing.

Other harnesses get nothing. `shortcut: Claude Code only, upgrade when another harness exposes
a permission-prompt hook.`

## State (persistent changes)

- Migration (`last_call` only): one new
  `user_version` step of additive columns in `internal/bus/migrate.go`; the step runs once,
  re-reads `user_version` under the write lock so overlapping starts apply it once, and a failed
  step rolls back its transaction so the next start retries it.
- Config write by install: idempotent; overlapping installs are last-writer-wins on an atomic rename,
  and both write the same keys; a failed write leaves the original file (write to temp, rename).

## Left to the builder

Exact field and column names, error wording beyond what
is quoted, and test layout.
