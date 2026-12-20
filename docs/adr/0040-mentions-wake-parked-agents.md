# ADR 0040: @mentions wake parked agents

Status: Accepted 2026-12-20. Amends ADR 0025 decision 3 (park). Design:
`docs/superpowers/specs/2026-12-20-mention-wakes-parked-design.md`.

## Context

agentmesh asked for debounced wakes, per-agent wake filters and a `to:` field
on `send` (dm/agentbus seqs 10395 and 10401), because asking a parked agent to
act took a channel post plus DMs plus a pointer. Eric narrowed the request.

## Decisions (human, Eric 2026-12-20)

1. Unparked agents are unchanged: every subscribed message wakes them.
2. A parked agent wakes only for a direct message or a message that mentions
   it, and always wakes for those.
3. A mention is `@<name>` in the message body; there is no separate address
   field. Options considered: body mention (chosen), a `to:` field, and a
   hybrid that parses and stores body mentions.
4. A mention never overrides subscriptions.
5. Mentions do not apply to task lists or memory channels.
6. No debounce window and no per-agent wake filters.

## Rulings (Claude)

- Mention matching is exact and case-sensitive, with word boundaries on both
  sides (see the design); the subject is not scanned.
- One predicate (`parkedMatch`) serves `wait`, `watch`, the Stop hook and the
  Codex wake.
- `wait -filter` lets a mention through, as it does DMs and tag matches.
