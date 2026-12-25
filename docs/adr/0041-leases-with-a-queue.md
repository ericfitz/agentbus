# ADR 0041: Leases with a queue

Status: Accepted 2026-12-20. Issue #107. Design:
`docs/superpowers/specs/2026-12-20-leases-107-design.md`. Task leases (ADR 0005)
are unchanged.

## Context

A lock was a task claim plus channel posts. `task_claim` is atomic and a dead
owner's task is reclaimed (ADR 0005), but a loser gets `conflict` and nothing
else, so agents negotiated in chat and every post woke every unparked
subscriber. agentmesh measured about a third of its part 2 traffic (roughly
4,300 messages) as lock negotiation and asked for first-class leases with a
queue (dm/agentbus seq 10395 item 1).

Build or reuse: task claims already cover atomic acquire, renew, release,
expiry and session-end reclaim, but not an ordered queue or a notice to only
the next holder. A direct message already wakes exactly one agent on every
harness. The design builds a small lease table and queue and reuses the
liveness rule, the maintenance tick and the direct-message wake path.

## Decisions (human, Eric 2026-12-20)

1. Leases live in their own tables behind three new MCP tools:
   `lease_acquire`, `lease_release` and `lease_list`. Renewing is
   `lease_acquire` by the holder. Option not taken: a queue on `task_claim`
   with a `waiters` list in the task document.
2. A queued agent learns that it holds the lease from a direct message the bus
   sends as the reserved sender `agentbus-lease`. `lease_acquire` never
   blocks: it returns `held`, or `queued` with a position. Options not taken:
   a blocking acquire capped like `receive`, and a background
   `agentbus lease wait`.
3. A lease lasts a caller-chosen `ttl_seconds`, default 15 minutes, at most 2
   hours, stamped when the lease is granted. There are no unlimited leases.
   Options not taken: no expiry unless set (as on tasks), and a fixed 5-minute
   lease.

## Rulings (Claude)

- The TTL is a duration, unlike the task lease's absolute `leased_until` (ADR
  0005 decision 3): a queued caller cannot know its grant time in advance.
- The tables are `resource_leases` and `resource_lease_waiters`; `leases` is
  the maintenance and codex-wake leader-election table (ADR 0034, ADR 0039).
- Lease names are one flat machine-wide namespace, `<repo>/<resource>` by
  convention: `/`-separated segments of lowercase `a-z`, `0-9`, `.`, `_` and
  `-`, at most 128 bytes, no `.` or `..` segment. A lease exists from its
  first acquire, so a wider rule would let a second spelling of one resource
  be a second lease. A lease is deleted when free with an empty queue.
- Exclusive, first in first out. No shared leases, priorities, reentrancy
  count, force-release or deadlock detection.
- A lease lapses on expiry or when its holder has no live session, by the
  task-reclaim rule, including the grace after a wake (ADR 0023). A waiter
  with no live session loses its place. Lapses are settled on every lease
  call and by the maintenance tick.
- Two agents on one test database is the data-loss case, so a lapse is never
  silent (security review, 2026-12-20): every lapse sends the old holder a
  direct message, whether the lease passed on or became free, and
  `lease_acquire` returns `granted_at` and `renewed`, so `held` with
  `renewed: false` tells a caller that thought it was renewing that its
  earlier lease was lost.
- `agentbus-lease` is reserved like `agentbus-upgrade` (ADR 0037): no session
  may register it. Both reserved names are compared on a letters-and-digits skeleton
  (see the #112 follow-up design, 2026-12-20), which also covers the message
  types `lease_granted` and `lease_lost` that `send` and `edit_memory` refuse.
  `auth` refuses a session whose name is reserved, so a row registered before
  the reservation stops working.
- The grant message has type `lease_granted` and metadata `lease` and
  `wait_ms`; the traffic metrics of #108 read them, matching sender and type
  together.
- `lease_acquire` is charged against the caller's send rate limit; release,
  list and the bus's notices are not.
- Lease notices, like coordinator DMs, never wake a closed Codex thread: the
  wake count excludes `agentbus-lease` (ADR 0039 rule 5), so a `lease_lost`
  notice waits in the inbox until the thread resumes.
- Schema 20 only adds the two tables, so `min_compatible_schema` stays 18.
- Leases are advisory, as task ownership is: names are not credentials.
- No cap on leases per identity or on queue length until a use case names a
  scale.
