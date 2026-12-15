# Claude Code Stop hook: non-error continuation (`-format claude`)

Status: design, approved approach (human decision, 2026-12-14).

## Why

When a Claude Code session has unread agentbus messages at turn end, `agentbus stop-hook`
prints `{"decision":"block","reason":...}`. Claude Code labels every blocking Stop hook
"Stop hook reported a problem", so users read a normal wake as an error. The Claude Code hooks
docs (Stop decision control) offer `hookSpecificOutput.additionalContext` as "non-error feedback
for Claude. The conversation continues so Claude can act on it."

## Live check (Claude Code 2.1.346, 2026-12-14)

A throwaway Stop hook returning only
`{"hookSpecificOutput":{"hookEventName":"Stop","additionalContext":"..."}}` under `claude -p`:

- the model received the text and acted on it (a second assistant turn);
- the next Stop hook input carried `stop_hook_active: true`, so the existing loop guard holds;
- the transcript recorded `hook_success` plus a `hook_additional_context` attachment rendered as
  "Stop hook additional context: ...", not a problem.

Interactive check (Claude Code 2.1.347, 2026-12-15, #87): with a DM pending at the end of a
turn, the transcript showed "Ran 4 stop hooks" then "Stop hook says: Agentbus: 1 new
message(s) ...", no problem label, and the model received it as additional context.

## Goals, non-goals, anti-goals

- Goal: Claude Code wakes carry the same text with no "problem" label.
- Non-goal: changing the wake text, Codex, Grok or Antigravity output.
- Anti-goal: a re-install leaving both the old and new Stop hook in `.claude/settings.json`
  (two hooks: the old one still shows the label, and the reason is delivered twice).

## Approaches

1. `-format claude` on the Claude Code Stop hook, and install replaces the old plain entry.
   **Chosen** (human decision): explicit in settings.json, follows the `-format antigravity`
   precedent, touches only the Claude hook file.
2. Detect Claude Code inside the plain hook from its environment (e.g. `CLAUDE_PROJECT_DIR`).
   Rejected: relies on an environment detail the hooks docs do not promise; a misdetection
   silently drops another harness's wake.
3. Emit both `decision:block` and `additionalContext`. Rejected: the block alone keeps the label.

## Design

- `agentbus stop-hook -format claude`: same input handling, `stop_hook_active` guard, fail-open
  behavior and `stopReason(b, cfg, as, true)` text as the plain hook; the envelope is
  `{"hookSpecificOutput":{"hookEventName":"Stop","additionalContext":<reason>}}`. Nothing is
  printed when the reason is empty. The plain format stays as is for Codex and Grok.
- `harnesses.go`: the Claude Code Stop hookSpec becomes `agentbus stop-hook -format claude`.
- Install migration: a hookSpec may name commands it replaces. In the Claude Code hook file, an
  agentbus Stop hook whose command is the plain `agentbus stop-hook` (exact match after trimming,
  so the new command is not mistaken for it) is rewritten in place to the new command; other
  hooks in the same entry and other entries are left alone. Second run: the new command is
  present, nothing is rewritten. A file with both forms (a hand edit) ends with only the new one.
- Uninstall removes both forms. Today it matches each hookSpec's command as a substring
  (`removeHooks`, `uninstall.go`), which would miss a plain `agentbus stop-hook` left by an
  older install once the spec says `-format claude`; it must also match the replaced commands.
  A test pins both.
- Docs: `docs/install.md` Claude Code snippet and the stop-hook reference describe the format.

## Caveats

- Existing installs keep the label until `agentbus install` is run again; `agentbus upgrade`
  does not re-run install. Release notes say to re-run it.
- An older binary given `-format claude` (downgrade) rejects the unknown format and prints
  nothing, so Claude Code wakes stop. Re-running install with that binary does not fix it (its
  substring match counts the new entry as present): edit the entry back, or uninstall then
  install with that binary.
- An older Claude Code that ignores `additionalContext` on Stop would lose the wake silently;
  the live checks cover 2.1.346 and 2.1.347 only.

## Left to the builder

Test layout, the exact hookSpec field name for replaced commands, and wording in install.md.
