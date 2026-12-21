# Traffic metrics in the agentbus TUI (#108)

Status: the three decisions below were ruled by Eric on 2026-12-20; everything under "Builder
calls" is Claude's and open to veto. Issue #108; requested by agentmesh (dm/agentbus seq 10395
item 4). No ADR: no architectural decision is made (no new state, transport, tool or config).

## Intent

Make chat overload visible before it hurts: per channel and per identity, how many messages a
day, which tags dominate them, and how long agents wait for leases (#107). Today nothing counts
traffic. Every number can be computed from rows the bus already keeps: `messages` (indexed on
`created_at`), `message_tags`, #107's grant notices and its two lease tables. The change is one
read-only aggregate in `internal/bus` and one overlay in `internal/tui`. Use case: one person,
one machine, a few agents per repo; the window is whatever chat retention holds
(`message_retention_hours`, default 168), a few thousand messages.

Non-goals: an agent-facing metrics tool, a CLI command or export, history beyond the retention
window (no rollup table), graphs or sparklines, a configurable tag set, thresholds or warnings,
interactive sorting, lease management from the agentbus TUI.

## Decisions (human-made, Eric, 2026-12-20)

1. The metrics are a new overlay opened with `m` (like health on `h`): a per-channel table, a
   per-identity table, lease waits and the live lease queue. No existing view changes.
2. Each row shows the top three tags by share of that row's messages (for example
   `review 58% started 26% lock 1%`), with no fixed tag set.
3. Numbers only: the agentbus TUI does not flag overload. `shortcut: no overload threshold or
   warning, add one once a week of these metrics shows what overload is.`

## Builder calls (Claude, open to veto)

Data:

- Window: the retention window, `now - message_retention_hours`, applied as a `created_at`
  filter so a lagging cleanup does not stretch it. Columns: today, yesterday, and average per
  day over the window.
- Average per day (changed after the complexity review): `Window / max(retentionHours, 24) * 24`,
  computed in the agentbus TUI from its config; the section heading reads
  `last <ShortAge(retention)>`. A bus younger than the retention shows averages that are too low
  until it has run a full window; that costs nothing once it has, and drops a span field, a
  `MIN(created_at)` column and its fold. (The first draft divided by the span since the oldest
  retained message.)
- Days start at local midnight, in the location of the bus clock (`b.Now()`, local time in
  production); yesterday is `AddDate(0, 0, -1)` so a DST day is 23 or 25 hours.
- Chat only: `memory_id IS NULL`, the same filter the retention cleanup uses
  (`deleteOrdinaryChunk`). That leaves out memories and task revisions (both carry a
  `memory_id`).
- Channel table: every chat message in the channel, system senders included (they are part of
  the channel's traffic). All DM inboxes are one `dm/*` row: the agentbus TUI is the observer and
  could show each inbox, but per-inbox rows are not asked for. Full channel names
  (`general/agentmesh`), not the rail's shortened ones.
- Identity table: the sender, with a subagent (`parent/child`) counted under its parent; senders
  for which the bus's `reservedName` holds (`agentbus-upgrade`, `agentbus-lease`) are left out.
- Tags: counts over the whole window (not today), top three by count, ties by tag name; the
  share is the count as a percentage of the row's window messages, rounded.
- Lease waits: from grant notices only, matched on sender `agentbus-lease` AND type
  `lease_granted` (#107 section 9; a type match alone is never counted). Per grantee (the owner
  of the `dm/` inbox, folded to its parent like the identity table): the number of queued grants
  in the window and the longest `wait_ms`. An immediate grant writes no notice, so it is not
  counted. A notice whose metadata does not parse is skipped.
- Live queue: the agentbus TUI calls `bus.LeaseList(c.as)`. Its identity is a session registered
  in the same process (`newClient` registers it), so `auth` passes. LeaseList settles lapsed
  leases in a write transaction when any lease row exists; that is the same transaction every
  `lease_list` call and the maintenance tick already take, it runs only while the overlay is open
  and at most every status refresh (5 s). LeaseList commits its settle, so opening the overlay
  can hand a lapsed lease on (handoff, grant or lost notice, dead waiters dropped), exactly as
  `lease_list` does, and it shows the queue as it is now rather than a lapsed holder until the next tick. A read-only copy of the lease query would be a second
  mechanism that can disagree with `lease_list`.
- The traffic read (`bus.Traffic`) needs no `as`: it is an admin read like `StatusReport`,
  reachable only in-process; no MCP tool or CLI command calls it. It returns counts and tag names
  only, never content.
- No transaction around the traffic reads: the DSN sets `_txlock=immediate`, so any `Begin`
  takes the write lock. Three plain reads on `b.db`, as `StatusReport` does; a message landing
  between them can leave a share off by one until the next refresh.

Display:

- Refresh: on open, and on each status tick (5 s) while the overlay is open; no other timer. The
  newest result to arrive wins (no request numbering): a late result shows numbers at most one
  refresh old.
- Rows sorted by today, then window count, both highest first, then name. Lease waits by
  longest wait, highest first, then identity. Leases by name (LeaseList's order).
- Durations (longest wait, held for, waited so far) use `bus.ShortAge` (`0m` under a minute).
- Lines are cut to the overlay's width with the existing `cut` helper, not wrapped, so columns
  stay aligned; `↑`/`↓` scroll, clamped like health; `esc` or `m` closes; `?` opens help.
- An error shows as an `unavailable: <error>` line and the previous numbers stay. Until the
  first result arrives the tables are empty and the lease sections say `none` (no separate
  loading state).
- Border in the existing `tag` theme color; no new theme key.
- The status bar keeps its hints (it is one row and already full); `m` is listed in the help
  overlay and in `docs/install.md`'s key list.

Cuts (from the decision memo, kept): an agent-facing metrics tool; a daily rollup table; graphs,
a configurable tag set, per-channel thresholds.

## Approaches considered

1. One read-only aggregate in `internal/bus`: counts grouped by `(channel, sender)` with today,
   yesterday and window sums; tag counts grouped by `(channel, sender, tag)`; the grant notices'
   metadata; folded in Go into the two tables. Chosen: no new state, a few hundred grouped rows
   at most, and the SQL stays in the package that owns the schema.
2. Counters or a daily rollup table updated on every send: a migration, a write per send and a
   second record of what `messages` already holds, for a window retention already bounds.
   Rejected.
3. Read raw messages into the agentbus TUI and count there: every retained message, content
   included, every 5 s, and SQL outside `internal/bus`. Rejected.

## State

No persistent change: no table, column, migration or config key. The only write is
LeaseList's existing settle (#107's state notes cover its second run and overlapping runs).
Running the overlay twice, or in two agentbus TUIs at once, reads the same rows.

## Left to the builder

Go names beyond the Interfaces in the plan, the SQL text, column widths and test layout.
