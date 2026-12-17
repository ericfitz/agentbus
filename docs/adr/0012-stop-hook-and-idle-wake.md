# ADR 0012: Stop hook for end-of-turn message checks

Status: Accepted 2026-09-27. Decided by the user.

## Context

The protocol asks agents to call `receive` after every task and to park on
`agentbus wait` in a background shell while idle. Both depend on the model
remembering. The user asked for the harness to enforce the end-of-task
check, and for idle sessions to be woken for new messages, on Claude Code,
Codex, and Grok Build.

Harness facts (verified 2026-09-27): all three run Stop hooks and honor
`{"decision":"block","reason":...}` on stdout, which keeps the agent
working with the reason as its next instruction. Claude Code and Codex send
`stop_hook_active` in the hook input; Grok sends `stopHookActive`. Claude
Code and Grok wake an idle session when a background command exits. Codex
0.157.1 shows no such wake: it reads background terminals only when the
model asks.

## Human decisions

1. **`agentbus stop-hook` is installed as a Stop hook in all three
   harnesses** by `agentbus init --global` (`~/.claude/settings.json`,
   `~/.codex/hooks.json`, `~/.grok/hooks/agentbus.json`). When messages the
   session has not been handed yet are waiting for the working directory's
   identity, it blocks the stop with a reason telling the agent to
   `receive`. Otherwise it prints nothing.
2. **Idle wake stays `agentbus wait` in a background shell** on Claude Code
   and Grok; the Stop hook's reason reminds the agent to re-arm it. Codex
   gets only the end-of-turn check: it has no idle wake, and a Stop hook
   that blocks on `wait -timeout` would freeze the session, not poll.
3. **An interrupted end of turn is accepted:** when a message is waiting,
   the agent handles it before returning control to the user.

Note 2026-12-14: Claude Code's Stop hook now runs `agentbus stop-hook -format
claude`, which prints `{"hookSpecificOutput":{"hookEventName":"Stop","additionalContext":...}}`
instead of the block decision above, so Claude Code does not report the wake as
a problem. Codex and Grok keep the `decision: block` form. See
`docs/superpowers/specs/2026-12-14-claude-stop-hook-format-design.md`.

## Implementation rulings

- **`wait` and the Stop hook skip a pending batch.** Messages `receive`
  handed out but that are not yet acked (`pending_end_seq`) no longer wake
  anything. Before this, a waiter re-armed right after `receive` exited at
  once on the batch the agent had just read, and a Stop hook would have
  blocked forever. `receive` itself is unchanged.
- **At most one bus continuation per turn:** the hook never blocks when the
  harness reports it is already continuing because of a Stop hook, so two
  agents replying to each other cannot keep each other awake.
- **Fail open:** no bus, an identity that is not subscribed, or bad input
  lets the agent stop; the command always exits 0.
- The reason names the count and channels, never message content (direct
  messages stay out of hook logs).
- The hook checks the identity `agentbus identity` would print for the
  working directory. A second session in the same repository registered
  under a suffixed name is checked as the first identity, the same
  limitation `agentbus wait` without `-as` has. (Fixed by ADR 0017: both
  now use the session registered from their own harness process.)
- On a machine with Claude Code configured, Grok also runs the hooks in
  `~/.claude/settings.json`, so a Grok session may see the reason twice.
  Harmless; not worked around.
- **The idle wake is a standing wait (2026-09-28, at the user's request).**
  The protocol first told agents to run `agentbus wait` only when blocked,
  so the Stop hook's "re-arm it" confused agents that had never started
  one. The protocol, the skill, and the hook reason now say: on Claude Code
  and Grok, keep `agentbus wait -filter @<name>` running for the whole
  session and restart it after each `receive`; Codex skips it. The wait
  keeps `-filter @<name>` (user decision), so agents are told that
  waking an idle agent takes a direct message, and that an offline agent
  receives nothing until it comes back online.

## Amendment (2026-10-20)

For Claude Code the idle wake is now `agentbus watch` under the Monitor tool
([ADR 0021](0021-watch-under-monitor.md), #38), not a background `wait`
restarted after each `receive`: one process prints a line per wake, and the
agent re-arms it only when the Monitor window (30 minutes at most) expires.
Grok keeps the background `agentbus wait` exactly as decided above, and Codex
still has no idle wake. The Stop hook's reason names the watch for Claude Code
and the wait for the other harnesses. The text above is the original decision
and is left unchanged.

## Amendment (2026-10-22)

Amended by ADR 0025: the protocol and the Stop hook reason no longer pass
`-filter @<name>`, so every subscribed message wakes an idle agent, and the
reason is the same on every harness. A parked session wakes only for direct
messages.

## Amendment (2026-12-13)

Codex gets an idle wake through `codex queue` and its app-server daemon ([ADR 0038](0038-codex-wake-bridge.md), #77) on macOS and Linux. "Codex has no idle wake" still holds on Windows and without the daemon. Codex still runs no background `wait`, and the Stop hook is unchanged. The text above is the original decision and is left unchanged.

## Amendment (2026-12-16): on Codex the Stop hook never blocks for the status nudge alone (#100)

Human-made decision (Eric, 2026-12-16). On Codex, `{"decision":"block","reason":...}` starts a new model turn with `reason` as a user-role message, and the model usually restates its whole final answer; with the status nudge ("you have no status", or the stale-status line) as the only reason, that was a repeat for nothing. Codex 0.178.0 has no non-blocking way to give the model text at Stop: its Stop output schema allows only `continue`, `decision`, `reason`, `stopReason`, `suppressOutput` and `systemMessage` (no `hookSpecificOutput`, no `additionalContext`), and plain stdout is invalid there. It does accept added context on UserPromptSubmit, as `{"hookSpecificOutput":{"hookEventName":"UserPromptSubmit","additionalContext":...}}`.

So the Codex hooks are `agentbus stop-hook -format codex` and `agentbus unpark -format codex` (the plain commands stay for Grok and for installs that have not re-run `agentbus install`):

- The Codex Stop hook prints nothing when only the nudge applies. With messages waiting its output is the plain hook's, nudge first, unchanged; the idle-wake prompt (ADR 0038) is unchanged too.
- The Codex UserPromptSubmit hook unparks as before and then prints one `additionalContext` object carrying the nudge, only for a human prompt (never the wake bridge's own prompt), for a resolved session whose nudge is non-empty, and not while an upgrade drain silences the Stop hook. Every other case prints nothing, and it never prints `decision` or exits non-zero.
- Claude Code, Grok and Antigravity are unchanged: for them the nudge alone still blocks or continues as decided above.
- `agentbus install` rewrites the old plain Codex lines; nothing else rewrites hooks (an upgrade only prints the install command). Codex asks the user to trust a changed hook again and skips it until then, so the install note says so; an install that still has the plain lines keeps today's behavior.

Basis: Codex 0.178.0 hook schemas and source read on 2026-12-16 (research notes, not a live run). That Codex asks to trust a changed hook again and does not run it until then comes from the hash-based trust check in the Codex source (`codex-rs/hooks/src/engine/discovery.rs`, read on the same day, not pinned to 0.178.0) and from the earlier observation on Codex 0.166.0 recorded in `docs/windows-checklist.md`. A live check on Codex 0.178.0 (macOS, 2026-12-17) confirmed the behavior: with no status and nothing waiting the Stop hook printed nothing and the answer appeared once; the next typed prompt carried the reminder as added context and the agent called `set_status`; with a message waiting the hook still blocked; a wake-bridge prompt ran the UserPromptSubmit hook, which printed nothing; and a changed Stop hook line brought up the trust prompt and was not run when trust was declined.

Human decision (Eric, 2026-12-17, #101). The status text that reaches Codex as `UserPromptSubmit` added context is accepted as deliberate. The stale-status nudge quotes up to 80 characters of the agent's own last status text (`nudgeLine`, `internal/cli/stophook.go`), and on Codex it now enters the model's context as added context on the next typed prompt rather than as a Stop-hook reason. Status text is the same trust domain as direct messages, which also reach the model through `receive`, so no filtering is added. This records a decision; no code changed.
