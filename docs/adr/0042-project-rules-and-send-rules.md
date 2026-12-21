# ADR 0042: Project rules file and per-channel / per-agent send rules

Status: Accepted 2026-12-20. Issue #106. Design:
`docs/superpowers/specs/2026-12-20-rules-106-design.md`. Builds on ADR 0040
(addressing by `@<name>`) and the #109 tag list and enforcement
(`docs/superpowers/specs/2026-12-20-workflow-fixes-109-design.md`).

## Context

agentmesh reviewed 6,057 messages from 2026-12-05 to 2026-12-19 and found only
2-8% carried a finding or decision. About half of `general/agentmesh` in the
retained week was tagged `started` or `succeeded`, because the agentbus protocol
told agents to post when they claim, start and finish. agentmesh wrote stricter
rules into its own working agreement (ericfitz/agentmesh#208), which an agent
reads only if pointed at it, and asked for rules and configuration that attach
to a channel or an agent and that the bus enforces or warns on.

## Decisions (human, Eric 2026-12-20)

1. The generic posting rules replace the old guidance everywhere it is written
   (the SessionStart protocol and the using-agentbus skill). Agents post only
   requests, ready for review, landed, blocked, verdicts, decisions and changes
   others depend on. Start and end posts stay only for a deployment, release or
   migration. Task claims, starts and finishes leave chat; the task list
   carries them. Options not taken: a strict list with no deployment notices,
   and an optional section beside the old text.
2. A project's own rules live in a file in its repository, named by a
   `rules_file` key in `.local/agentbus.json`. `register` returns the file's
   text, at most 8 KiB. The path must stay inside the repository; anything else
   fails closed. Options not taken: a charter stored on the channel in the bus
   and shown in the agentbus TUI, and no project rules in the bus at all.
3. Per-channel and per-agent configuration lives in the user config
   (`~/.config/agentbus/config.json`) as two maps, `channels` keyed by channel
   and `agents` keyed by identity, read once at MCP server start like `tags`.
   An entry may set tags added to the allowed list (through the existing
   `unknown_tags` path), a body line cap, and required tags (each send it
   covers must carry at least one tag from a named set). Each entry is `warn`
   or `reject`, `warn` by default, as `tag_enforcement` is. Not included: who
   may post to a channel (agentbus has no per-channel authorization) and a
   subject length cap.

## Rulings (Claude)

- `rules_file` is relative to the directory that holds `.local/`, which must
  hold the `.git` the walk stopped at. The path must pass `filepath.IsLocal`
  and is opened through `os.OpenInRoot`, so `..` and any symlink that leaves
  the root are refused. A cloned repository can track `.local/agentbus.json`,
  so it may control both the value and the target; containment holds anyway.
  The file must be a regular file, valid UTF-8, at most 8192 bytes (never
  truncated), and free of invisible characters (C0 controls other than tab,
  LF and CR; DEL; C1 controls; bidi formatting; the tag block
  U+E0000-U+E007F). A problem never fails `register`: the result carries
  `ignored_rules` (the value quoted and cut to 256 bytes) instead of `rules`.
- Rules returned by `register` may add to or tighten the bus posting
  conventions. They never relax the secrets rule and never override the
  user's instructions (security review, 2026-12-20). There is one rules text
  per repository and no precedence engine.
- Config keys are ASCII names (`general/<name>` or `<name>` for channels,
  `<name>` for agents, 1-128 characters of `A-Z a-z 0-9 . _ -`), so `dm/`
  inboxes and `tasks/` lists cannot be keyed. Keys and values are checked at
  config load, the one rejection path. An empty entry is accepted and inert;
  an absent `enforcement` warns.
- An agent entry covers its identity and that identity's subagents
  (`<key>/...`). A channel entry covers sends to exactly that channel.
- Every matching entry applies, each with its own enforcement; there is no
  precedence between a channel entry and an agent entry. Required tags are
  always allowed tags.
- The line cap and required set apply to chat sends (channel kind `ordinary`,
  including `dm/` inboxes), never to memories. All checks are in the MCP `send`
  tool only, the #109 boundary; the agentbus TUI composer is unchecked.
- A warning comes back in the send result's `warnings`; a rejection is a
  `validation` error and stores nothing.
- Send rules are a guardrail, not authorization: the agentbus TUI composer
  skips them, another or look-alike identity name escapes an agent entry
  (names are not credentials, ADR 0005), and a body broken with `\r` alone or
  U+2028 counts as one line.
- A binary older than this change refuses a config holding `channels` or
  `agents` (strict decoding); nothing writes those keys automatically.
