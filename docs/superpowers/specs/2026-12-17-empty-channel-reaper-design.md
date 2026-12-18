# Empty-channel reaper: reap only never-used channels (#103)

Date: 2026-12-17. Short design (small change).

## Intent

Since #97 the maintenance tick deletes a non-default, non-`dm/` channel that has no messages and no
live subscriber, one hour after it was created (`reapEmptyChannels`, `internal/bus/channels.go`).
Nothing stored is lost (the channel had no messages), but two things go wrong:

1. A quiet channel empties after 7 days of message retention while its agents are offline. It is then
   reaped and every offline agent loses its subscription. An unprefixed custom channel then fails
   every `send` with "does not exist; create it first".
2. A `memory/<project>` channel with no memories yet has no subscribers by design, so it is reaped an
   hour after creation and re-created at every `register`.

The cleanup exists so that a channel somebody created and never used does not stay listed forever.

## Human decision (Eric, 2026-12-17)

Reap only channels that were never used (option B of #103). A channel emptied by retention is kept.
Rejected: never auto-delete (A), keep the rule with a longer grace (C), keep as is (D).

## Approaches

- **B1 (chosen): "never used" means retention never removed a message from it.** Add
  `AND evicted_before_seq = 0` to the reaper's delete. Retention (`deleteOrdinaryChunk`) already
  raises `evicted_before_seq` on every channel it deletes from, so case 1 is kept. No schema change.
- B2: a per-channel "used" marker set whenever a message is inserted. Exact, but a schema migration on
  top of 1.27.0's schema 18, for edge cases only (below).
- B3: compare the channel's `created_seq` with the global sequence. It does not tell which channel
  the later messages went to, so it is wrong.

## Design (B1)

- The reaper's delete gains `evicted_before_seq = 0`. Everything else stays: defaults and `dm/` are
  never reaped, nor is a channel with any message (tombstones included) or with a live subscriber.
  The stale-subscription cleanup in the same step stays.
- The grace becomes 7 days (`emptyChannelGrace`, a constant). That is the agent's call: long enough
  that a channel created for a piece of work and first used days later survives. A never-used
  `memory/<project>` channel is then reaped at most weekly, and `register` re-creates it (prefixed
  names imply their kind).
- `shortcut: a channel emptied only by sender deletes whose tombstones were then purged, or by memory
  expiry, still has evicted_before_seq 0 and counts as never used; upgrade to a per-channel used
  marker (B2) if that is ever reported.` Nothing stored is lost in either case.
- Task lists: the reaper covers an empty `tasks/<effort>` the same way. Their 30-day activity expiry
  (ADR 0013 decision 4) is a separate step and is unchanged.

## Tests

- A channel whose messages retention removed, now empty, unsubscribed and older than the grace, is
  kept (fails today, passes after).
- A never-used channel older than the grace is reaped; one younger than the grace is kept (update the
  #97 tests to the new grace).

## Docs

ADR 0013: a new amendment recording the human decision (B) and the agent's calls (B1, 7 days, the
shortcut), replacing the "awaits confirmation" paragraph's open status. Release notes for 1.27.0 (install.md does not describe the reaper).
