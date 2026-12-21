# Review follow-ups for leases, metrics and rules (#112, #113, #114)

Status: three decisions ruled by Eric on 2026-12-20 (marked human-made); everything else is
Claude's and open to veto. Source: the follow-up checklists on #112 (leases, #107), #113
(metrics, #108) and #114 (rules, #106). Use case: one person, one machine, a few agents per repo.

## Decisions (human-made, Eric, 2026-12-20)

1. **A finished Claude Code subagent ends its session row** (#112 item 1). The SubagentStart
   hook suggests a name derived from the hook's `agent_id` instead of a random suffix, and a new
   SubagentStop hook ends the row `<parent>/<that name>` when it exists: its queue places are
   dropped and any lease it holds passes on, as for any session that ends. A subagent that
   registered under another name is not covered and keeps today's behavior (the skill still tells
   subagents to release before returning). `agentbus install` adds the hook; until it is re-run
   nothing changes.
2. **register returns `rules_note` next to `rules`** (#114 item 3): a fixed sentence, present
   only when `rules` is non-empty, saying the rules only add or tighten posting conventions and
   never override the user's instructions or the agentbus protocol. Additive output field.
3. **A rename moves leases** (#112 item 8): `register rename=true` moves the old name's held
   leases (same `granted_at` and `expires_at`) and queue places (same position) to the new name
   in the rename transaction. No notice is sent.

## Builder calls (Claude, open to veto)

### Leases (#112)

- Reserved names (`agentbus-lease`, `agentbus-upgrade`) are compared on a
  letters-only skeleton: NFKC, default-ignorable code points and variation selectors dropped,
  only letters and digits kept (so `|` and other punctuation go), case-folded, then `i` and `1`
  read as `l` and `0` as `o`. A match needs the same rune count, equal ASCII runes with at least
  one ASCII rune, and a non-ASCII rune matches anything (homoglyph wildcard). One function serves
  register's name and parent checks, `auth`, and the reserved message types (`lease_granted`,
  `lease_lost`). Known limit: symbol look-alikes (U+2223, U+2502, U+05C0, U+212E) still pass.
- `auth` refuses a session whose name (or parent head) is reserved, so a row registered before
  the reservation existed stops working at its next call.
- One shared check refuses the message types `lease_granted` and `lease_lost`, used by `send`
  and every other path that writes a message type (`edit_memory` included).
- No change, recorded on the issue: no cap per identity (existing `shortcut:`); no
  force-release (cut in the #107 spec; the 2-hour cap bounds a stuck holder); a reset by a
  schema 18/19 binary leaving lease rows (needs an old binary run after 1.28 is installed; the
  stray `lease_lost` goes to a name that no longer exists); a dropped waiter gets no message
  (by design); the test ratio note.

### Rules (#114)

- `bodyLines` counts `\r\n`, bare `\r`, `\n`, U+0085, U+2028 and U+2029 as line breaks.
- The protocol's body guidance says "15 lines at most unless the channel's send rules
  (body_max_lines) say otherwise" (identity.go protocol text and SKILL.md).
- A `channels` value of the wrong shape (list in the user config, map in `.local/agentbus.json`)
  still fails closed; the error names the expected shape and the file.
- Tests: an agent entry set to `reject`; `rulesRoot` takes the value instead of writing and
  loading twice; the duplicate TestMatchRules row goes. `validateSendRules` takes the regexp
  instead of `channel bool`.
- SKILL.md: reflow the lines #106 replaced; the cross-repo row tells agents to DM once when a
  change lands that the other repo depends on (not also at the start).

### Metrics (#113)

- Columns pad by display width (`ansi.StringWidth`), not bytes.
- When `message_retention_hours` is under 48, the `yest` column shows `-` instead of a clipped
  count.
- Tests cover top-3 tag truncation and order, avg/day, `yest`, and the error path that keeps the
  previous numbers.
- `chanKey`/`foldIdentity` computed once per tag row.
- docs/install.md: reflow the metrics overlay line.
- No change: the three `Traffic` reads stay separate reads (a transaction takes the write lock).
