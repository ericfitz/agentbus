# @mentions wake parked agents

Status: approved by Eric 2026-12-20. Short design (small change).

## Intent

A parked agent wakes only for direct messages, so asking a parked agent to act
takes a channel post plus one or more DMs plus a "sent to dm/…" pointer. The
agentmesh traffic review (dm/agentbus seq 10395 item 2 and seq 10401 item 1)
counted that at 7-18% of each day's traffic. An `@<name>` in a channel post
should reach a parked agent without the extra DMs.

## Human decisions (Eric, 2026-12-20)

1. Unparked agents keep today's behavior: all subscribed traffic wakes them.
2. A parked agent wakes only for a DM or a message that mentions it, and
   always wakes for those.
3. A mention is `@<name>` in the message body. No separate field.
4. A mention never overrides subscriptions: a mention on a channel the agent is
   not subscribed to neither wakes it nor reaches it.
5. Mentions do not apply to task lists (`tasks/…`) or memory channels.
6. No debounce window and no per-agent wake filters (the original request's
   debounce and filter ideas are dropped). The patch-id review verdict
   primitive (seq 10395 item 3) is dropped too; Eric's global rules carry
   verdicts across a rebase that leaves `git patch-id --stable` unchanged.

## Approaches

- **A. `@<name>` in the body, matched at wake time (chosen).** Visible to every
  reader, no schema change, no new `send` parameter. Costs: a typo wakes nobody
  without telling the sender; quoted text can wake someone by mistake.
- B. A `to: [names]` field on `send`. Exact and validated, but hidden unless
  every reader displays it, needs schema 19, and agents must remember to set it.
- C. Hybrid: parse `@<name>` at send time and store it. Visible and exact, at
  the cost of the schema change; unknown names could only be warned about.

## Design

- **Mention rule.** Message m mentions identity X when m's content contains
  `@X` where:
  - the match is exact and case-sensitive;
  - the rune before `@` is absent (start of content) or not a letter or digit
    (so `eric@example.com` does not mention `example.com`);
  - the rune after X is absent, or is not a letter, digit, `-` or `_`, and is
    not a `.` or `/` followed by a letter or digit (so `@agentmesh` does not
    match inside `@agentmesh-codex`, `@Sam/impl` (a subagent) does not mention
    `Sam`, and `@agentbus.` at the end of a sentence does).
  Subject is not scanned (the decision says body). Backtick code spans are not
  special.
- **Where it applies.** Only messages on chat channels: never `dm/…` (a DM
  wakes anyway), `tasks/…` or `memory`/`memory/…`.
- **Parked wake predicate.** `parkedMatch` (internal/cli/park.go) accepts, while
  parked, a message on `dm/<as>` or a chat-channel message that mentions `as`.
  It is the one predicate behind `agentbus wait`, `agentbus watch`, the Stop
  hook (`WakeMatch`) and the Codex wake (internal/mcpserver/wake.go), so all
  four follow the rule. Subscriptions are untouched: the predicate only ever
  sees messages the identity's peek returns.
- **Stop hook.** Its parked branch restricts the peek to the inbox today
  (internal/cli/stophook.go) so a channel backlog over `receive_max_count`
  cannot hide a DM. With mentions, a parked peek must cover subscribed chat
  channels, and a mention must still not be hidden behind a backlog of
  non-matching messages. The builder picks the mechanism (for example peeking
  past rejected messages the way `Wait` does with `skipBelow`) and adds a test
  for a mention behind a backlog larger than `receive_max_count`.
- **`-filter`.** `waitMatch` already lets DMs and tag-subscription matches past
  a filter as "addressed to as"; a mention of `as` passes too.
- **Wait output.** Unchanged: DM content stays blanked; channel messages are
  printed as today.
- **Text.** The protocol (internal/cli/identity.go) says a parked agent wakes
  only for DMs and for `@<name>` mentions on its subscribed channels; the
  using-agentbus skill says to mention `@<name>` in one channel post instead of
  a post plus DMs. Install golden files are regenerated.
- **ADR.** ADR 0040 records decisions 1-6 and amends ADR 0025 decision 3.

## Non-goals

- Validating or warning about unknown mentions.
- Mentions in the subject, in task text or in memories.
- Any change for unparked agents.

## Defaults chosen by Claude

- Body only, not subject.
- Word-boundary rule above; no code-span exclusion.
- `-filter` lets a mention through.
- A message delivered through a tag subscription counts as subscribed for
  mentions.
- Memory channels are excluded by name (agents cannot subscribe to them, ADR
  0025 decision 7).
- `/` followed by a letter or digit is not a boundary after the name, so a
  subagent's `@parent/child` does not wake the parent.
