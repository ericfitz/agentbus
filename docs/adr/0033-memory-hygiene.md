# ADR 0033: memory hygiene: serve counter, memory_feedback, soft pruning

Status: Accepted (Eric, 2026-11-27). Human decision, recorded by Claude.

Amends ADR 0013 items 6 and 7 (memory expiry and what counts as access).

## Context

ADR 0013 gives each memory a last-accessed time that only `get_memory` and a
`search` hit update (item 6), and a maintenance tick removes a memory not
accessed for a year (item 7). A memory that matches unrelated searches but never helps
therefore lives forever, and a wrong memory is never demoted. Nothing records
whether a memory was useful. The live bus held 583 memories after seven
weeks, and under the 1-year rule nothing expires before October 2027.

The design is in `docs/superpowers/specs/2026-11-27-memory-hygiene-design.md`
(issue #53). Approaches considered: A, extend `memory_access`; B, a `pruned`
column on `messages`; C, an archive table.

## Decision (Eric, 2026-11-27)

Human decisions, as the spec records them:

1. **Pruning is the noise rule, advisory only.** A memory served at least N
   times with zero `USED`, past a grace period, is marked pruned rather than
   deleted, and behaves as deleted for agents.
2. **Pruned memories are hidden from agents, visible to the human.** MCP
   `search`, `get_memory`, `history`, `edit_memory`, `delete_memory` and
   `memory_feedback` treat a pruned memory as nonexistent. The TUI shows it
   dimmed and labeled pruned, with actions to restore it or delete it for
   real. The CLI can export pruned rows for analysis.
3. **The ADR 0013 1-year rule stays a hard delete.** Only the new rules
   soft-prune.
4. **INCORRECT handling.** A flagged memory is marked on search hits and
   ranked last. It becomes eligible for soft-pruning (reason `incorrect`)
   only when all hold: at least 336 hours since the flag; served in more
   than 5 MCP calls since the flag; no `USED` since the flag; not corrected
   (an `edit_memory` clears the flag). A flagged memory no search returns is
   not pruned by this rule; it lives until the 1-year rule, giving people and
   agents time to notice.
5. **Pruned memories follow the same 1-year rule.** No exemption and no
   separate purge setting: a pruned memory is hard-deleted when its
   `accessed_at` is older than `memory_expiry_hours`, like any other.
6. **Approach A** (see the spec): extend `memory_access`.

Proposals Eric approved ("lgtm"):

7. "Served" means a memory appears in the result of an MCP `search` (a hit)
   or `get_memory`, counted once per memory per call. `history`, the TUI and
   CLI reads do not count.
8. Noise rule settings in hours: `memory_noise_grace_hours` (default 720,
   measured from the memory's grace start, see below) and
   `memory_noise_serves` (default 20). Either at 0 disables the rule.
9. INCORRECT settings: `memory_incorrect_prune_hours` (default 336) and
   `memory_incorrect_prune_serves` (default 5; "more than 5" means served
   count since the flag > 5). Either at 0 disables the rule.
10. `memory_feedback` takes a list of `{memory_id, verdict}` pairs, validates
    every item before applying any, and rejects unknown verdicts, unknown,
    deleted or pruned ids, and task or chat ids with an error naming each bad
    item. `USED` from the memory's own author counts.
11. `edit_memory` clears the INCORRECT flag and restarts the noise grace
    period; the counters carry over (they are keyed by `memory_id`).
12. A TUI restore clears the pruned state and restarts the grace period.
13. The TUI shows served and used counts and the flag on the memory's
    metadata line. Agents see the flag on hits (`incorrect: true`), not the
    counts.
14. Agents are told to send feedback through the using-agentbus skill, the
    register instructions and the SessionStart hook text. No nudge in
    search or receive results.

Orchestrator's calls during planning (2026-11-27). These are not human
decisions; they are recorded so the spec and the plan agree:

15. **The noise rule counts serves since the grace start.** `memory_access`
    gains `grace_served_base`, set to `served_count` whenever `grace_from`
    is set (create, edit, TUI restore, migration backfill). The noise rule
    compares `served_count - grace_served_base` with `memory_noise_serves`,
    so a restored or edited memory needs that many new serves, not only a
    new grace period, before it can be pruned again. Refines items 8, 11
    and 12.
16. **`get_memory` carries the flag.** Its result has `incorrect: true` when
    the memory is flagged (omitted otherwise), the same JSON field as search
    hits. Extends item 13.
17. **Accepted as they are, for a follow-up issue:** `list_channels` message
    counts include pruned memories; `send` with `reply_to` naming a pruned
    memory's seq still succeeds; `memory_feedback`, restore and clear-flag
    do not run the inspection hook (the TUI delete does); the flagged-last
    ordering applies within text search's existing 1000-candidate ceiling.
    (Superseded by items 20 to 22 in the 2026-11-29 amendment below.)

Human decision during execution (Eric, 2026-11-27):

18. **TUI markers are an icon plus the word.** The pruned and incorrect
    markers in memory headers and search hits are icons from the TUI icon
    system, followed by the word: a trash can for pruned and a red X for
    incorrect, in both the emoji and Nerd Font sets, under new icon names
    `memory_pruned` and `memory_incorrect` that `icon_map` can override.
    State markers come before the counts so a narrow pane keeps them
    (orchestrator's call during execution).

## Consequences

- The database schema moves to version 15 (`memory_access` gains ten
  columns); every running session restarts after the upgrade, as with every
  migration, and an older binary refuses the file.
- Agents see no counts. A flagged memory carries `incorrect: true` on search
  hits and `get_memory`; a pruned memory answers `not_found` exactly as a
  deleted one, so an agent can neither see nor revive it.
- A `USED` report now also refreshes `accessed_at`, so it counts as an access
  for the 1-year rule (a change to ADR 0013 item 6).
- Pruning is soft: a pruned memory keeps its row, its embedding and its
  full-text row, so a TUI restore needs no re-embed. The 1-year rule still
  hard-deletes a pruned memory, counted from its last access or restore.
- The human gets restore (`R`), clear-flag (`f`) and delete (`x`) in the TUI,
  and `agentbus export-memories` for later analysis of which memories pay off.
- Known gaps accepted for a follow-up issue are listed in item 17 above
  (superseded by items 20 to 22 in the amendment below).

## Amendment (2026-11-29): pre-1.23.0 fixes

Human decisions (Eric, 2026-11-29), from
`docs/superpowers/specs/2026-11-29-pre-1.23-fixes-design.md`. Numbering
continues the list above.

19. **Human decision (Eric, 2026-11-29; decision 1): restore refreshes
    `accessed_at`.** A TUI restore also sets `accessed_at` to now, so a
    restored memory gets a full ADR 0013 expiry period instead of being
    hard-deleted on the next tick. Item 12 in full: a TUI restore clears the
    pruned state and the INCORRECT flag, restarts the grace period (item 15)
    and refreshes `accessed_at`. Clearing the flag was in the spec's design
    section and missing from item 12.

20. **Human decision (Eric, 2026-11-29; decision 4): the inspection hook runs
    on feedback, restore and clear-flag.** `memory_feedback` (operation
    `memory_feedback`), TUI restore (`restore_memory`) and TUI clear-flag
    (`clear_memory_incorrect`) all run the configured inspection hook before
    writing; a denial aborts the write, like the TUI delete. Supersedes the
    third clause of item 17.

21. **Human decisions (Eric, 2026-11-29): `reply_to` a pruned memory is
    rejected; pruned memories leave agent counts only.** (a) Decision 3:
    **`reply_to` a pruned memory is rejected.** `send` treats a pruned memory
    like a missing seq: `not_found`, same message text as a missing seq, so it
    reveals nothing. A restored memory is a valid target again. Supersedes the
    second clause of item 17. (b) Decision 7: **Pruned memories leave agent
    counts only.** MCP `list_channels` excludes pruned memories from message
    counts; the human counts (`StatusReport`: TUI header, `agentbus status`,
    the channel-delete prompt) keep them. Supersedes the first clause of item
    17.

22. **Human decisions (Eric, 2026-11-29; decisions 5 and 8): flagged-last is
    applied before the candidate ceiling in every mode.** Text, tags-only and
    semantic search all order flagged memories last before the `searchPageMax`
    (1000) cut, so flagged rows never displace unflagged ones; `both` mode
    inherits it. Supersedes the fourth clause of item 17.

23. **Human decisions (Eric, 2026-11-29; decisions 2 and 9): TUI `R` and `f`
    both confirm.** Restore (`R`) and clear the INCORRECT flag (`f`) ask for
    confirmation the same way delete (`x`) does. On a memory that is not
    pruned (`R`) or not flagged (`f`), the TUI shows the error at once and
    does not prompt.

24. **Human decision (Eric, 2026-11-30; #63): `reply_to` refuses a deleted
    memory too.** `send` treats a memory with no live, unpruned revision (a
    pruned one, a deleted one awaiting tombstone purge, or one pruned and then
    deleted) like a missing seq: the same `not_found`, so a reply cannot tell
    pruned from deleted. Amends item 21(a). The rule covers memories only: a
    task (which shares `memory_id` but is never pruned) and an ordinary
    message are valid `reply_to` targets exactly as before, including a task
    deleted with `task_update` delete. A restored (formerly pruned) memory is
    a valid target again, and an older (replaced) revision's seq of a live,
    unpruned memory is still accepted; once the memory is deleted every one
    of its revision seqs is `not_found`.

Implementation notes (not human decisions):

- The maintenance tick backfills `memory_access` rows with `grace_from=0`.
- Deleting a channel removes its memories' `memory_access` rows.
- Implementation note (not a human decision, #61): rows orphaned by channel
  deletes before 1.23.0 are removed by a maintenance-tick sweep rather than a
  schema migration (no schema bump). An orphan is a `memory_access` row whose
  `memory_id` has no message at all; a memory whose message is only tombstoned
  or pruned is not an orphan. A read-only existence check runs first, so an
  idle tick takes no write lock; the delete is chunked and idempotent.
- Hook payloads: `memory_feedback` sends `{"items": [...]}`, `restore_memory`
  sends `{"restore": id}`, `clear_memory_incorrect` sends `{"clear_incorrect":
  id}` (the shape follows `delete_memory`'s `{"delete": id}`).
- `memory_feedback` validates first, then runs the hook, then charges the rate
  limit; it echoes at most 64 runes of a rejected verdict.
