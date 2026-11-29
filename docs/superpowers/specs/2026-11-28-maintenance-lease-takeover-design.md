# Maintenance lease takeover and TUI health summary

Status: approved approach (Approach A, chosen by Eric 2026-11-28; human decision); design pending approval.

## Why

One agentbus process at a time holds the maintenance lease and runs the
maintenance tick: session sweep, expiry, capacity eviction, vacuum, memory
hygiene and the embedding backlog. Today any live holder keeps the lease for
as long as it renews, and nothing ever takes it away from a live process.

On 2026-11-28 that stalled embedding. 1.22.0 (#52, ADR 0032) embeds every
message kind, but the lease was held by an MCP server started before the
upgrade, still running the old in-memory code, which embeds only memories.
94 chat, DM and task rows sat in the backlog with no error anywhere. Old MCP
servers only exit when every Claude session is closed, so a stale holder can
persist for days.

The TUI is the process Eric watches, and is usually the first process to run
a new build. Maintenance should run in the newest process, preferably the
TUI, and the TUI should make a stale or failing maintenance holder visible
at a glance.

## Goals

- The newest running agentbus build holds the maintenance lease, within one
  cleanup interval of starting.
- Among equally new builds, a TUI holds it in preference to an MCP server.
- A clean exit hands the lease over promptly instead of after expiry.
- Crash failover keeps working as today (lease expiry).
- The TUI status bar is a one-line health summary; details, including who
  holds maintenance, live on the health page.

## Non-goals

- No change to what a maintenance tick does or how often it runs.
- No cross-machine coordination; the lease stays per data directory.
- No user-facing command to force a takeover or a re-embed.

## Anti-goals

- Lease flapping between processes of equal rank.
- An old binary taking the lease back from a newer one.
- A development build (`go run`, tests) taking maintenance from installed
  releases.
- The short command hints in the status bar changing order.

## Constraints

- Old binaries (schema 15) cannot be changed. Their renew is
  `UPDATE ... WHERE expires_at < now OR owner = me`, so once a newer process
  writes its own owner they stop renewing and never preempt; they can only
  take the lease after it expires. Every rule below relies on that.
- A schema bump makes an old binary refuse to open the store at its next
  start (bus.go: "newer than this binary supports"). Existing old processes
  keep their open handle. This is the established upgrade behavior.
- Maintenance steps are idempotent; a brief overlap of two ticks is harmless.

## Approaches

- **Approach A. Ranked takeover (chosen).** The lease row records the
  holder's version and kind. Each tick a process takes the lease if its
  expired or the process outranks the holder (version first, then TUI over
  MCP). Clean exit releases it. Old binaries yield automatically.
- **Approach B. TUI always wins (rejected).** An old TUI left open would hold
  maintenance against newer servers: today's failure in another process.
- **Approach C. Holder yields voluntarily (rejected).** The holder looks for
  a better live process and steps down. Requires every process to advertise
  its agentbus version (sessions record only the harness version) and does
  nothing about old binaries, which are the actual problem.

## Design

### Rank

A process's rank is (version, kind):

- **version**, compared as follows:
  - Release: `X.Y.Z`.
  - Development build stamped by `make build` from `git describe --tags`:
    `X.Y.Z-N-gSHA` (optionally `-dirty`). Ranks above `X.Y.Z` and below the
    next release; between two such builds of the same tag, higher N wins.
    `-dirty` does not affect rank.
  - Unstamped (the default variable value, used by `go run` and tests):
    ranks below every stamped version. The default changes from the stale
    `"1.17.0"` to `"dev"`; the TUI and `agentbus version` display `dev`.
  - Anything unparseable ranks as unstamped. (Reject-by-default: it never
    outranks a real version.)
- **kind**: `tui` > `mcp`. Other processes that open the bus (CLI commands,
  hooks, `wait`) never tick and never hold the lease.

Equal rank never preempts: the current holder keeps the lease (no flapping).

### Lease row (schema 16)

Add to `leases`, with defaults so the migration is a plain `ALTER TABLE`:

- `holder_version TEXT NOT NULL DEFAULT ''`
- `holder_kind TEXT NOT NULL DEFAULT ''`
- `holder_pid INTEGER NOT NULL DEFAULT 0`
- `last_tick_at INTEGER NOT NULL DEFAULT 0` (unix ms, end of the holder's
  last completed tick)
- `holder_owner TEXT NOT NULL DEFAULT ''`: the owner token that wrote the
  holder fields.

The recorded holder ranks as unstamped when `holder_version` is empty (the
initial row) or when `holder_owner` differs from `owner`. The second case is
a schema 15 binary taking an expired lease: it writes only owner and
expires_at, leaving the previous 1.23 holder's fields behind, which would
otherwise make the old binary look current and unpreemptable. Either way any
1.23+ process outranks it at its next tick. (Builder-check finding; my call.)

`ResetAll` (admin.go) clears the new columns along with owner/expires_at.

### Take, renew, release

`takeLease` becomes one conditional `UPDATE` that succeeds when any of:

1. the lease has expired (`expires_at < now`), or
2. this process already owns it (renew), or
3. this process outranks the recorded holder.

The rank comparison runs in Go: read the row, decide, then `UPDATE ... WHERE
owner = <owner read>` so a concurrent change between read and write makes the
update affect 0 rows (lost race, try next tick). On success it writes owner,
expires_at (now + 2 intervals, as today), holder_version, holder_kind and
holder_pid and holder_owner. `last_tick_at` is written when a tick finishes.

A preempted holder finishes its current tick (if one is running) and fails to
renew at its next one. Two ticks may overlap once; steps are idempotent and
embedding writes are `INSERT OR REPLACE`, so the cost is at most one duplicate
embedding request.

`Bus.Close` releases the lease if this process owns it: `UPDATE leases SET
owner='', expires_at=0, holder_* = defaults WHERE owner = me`. The next
process to tick takes it (within one interval; the first tick is randomized
as today).

The TUI must reach `Close` on SIGHUP (terminal window closed) as well as
SIGINT and SIGTERM; bubbletea handles only the latter two, so the TUI adds a
SIGHUP handler that quits the program normally. A missed release is not
fatal (expiry still applies), but closing the window is the TUI's most common
exit. (Builder-check finding; my call.)

### Ticking from the TUI

Correction found while planning: the TUI already runs the MCP server's tick
loop (`mcpserver.StartBackgroundLoops`, called from `internal/tui/client.go`),
so it already competes for the lease today. Each process declares its kind and
version to the bus; the loop itself does not move. The TUI's bus builds the embedder from config
(env key or key file).

A TUI that cannot embed does not tick at all and never competes for the
lease: when `embedding_endpoint` is set and the resolved key is empty (env
var unset, no key file). MCP servers are unaffected by this rule. A TUI with
no embedding endpoint configured ticks normally (there is nothing to embed).
The health page says why this TUI is not ticking. (Eric's decision,
2026-11-29: option C of three; ranking such processes lowest and warning
only were the alternatives.)

### Status report

`StatusReport` adds a `Maintenance` block: holder kind, version, pid,
expires_at, last_tick_at, and whether this process is the holder.
`agentbus status` prints one line, e.g.
`maintenance: mcp 1.22.0 pid 40818, last tick 21:44:10, lease until 21:46:10`.

### TUI status bar

One line, three parts, left to right:

1. identity: `agentbus v<version>  as <name>`
2. health summary:
   - `● ok`, or
   - `▲ <problem> · h for health` for one problem, or
   - `▲ N problems: <a>, <b> · h for health` for several
3. command hints, fixed order in normal mode:
   `h health · ? help · / search · q quit`. Insert mode keeps its own hints,
   also in a fixed order. The summary truncates before the hints do.

The db, embed and backlog figures move out of the status bar (all already
appear on the health page).

Problems, each with a short name used in the summary:

- `embedding`: the last embedding pass failed, or semantic search is
  unreachable.
- `backlog`: backlog > 0 and it has not decreased for 5 minutes of status
  refreshes. A small, draining backlog is normal and is not a problem.
- `maintenance`: no live holder (lease expired), or the holder's
  `last_tick_at` is older than 3 cleanup intervals. Suppressed for one
  cleanup interval after the TUI starts or after a wake from sleep (detected
  as a status-refresh gap longer than two intervals), so the first randomized
  tick has time to run. (My call.)
- `notice`: a bus notice is set.
- No separate storage problem: a full bus cycles between budget minus
  `cleanup_free_percent` and 100% as normal operation, and real exhaustion
  already sets the capacity notice. The storage bar stays on the health page.
  (Builder-check finding; my call.)
- `status`: the status query failed.
- `receive`: the receive connection is down.

### TUI health page

- New first section, `maintenance`: holder kind, version, pid, "this TUI"
  when it is the holder, lease expiry, last tick time.
- Every active problem is marked with the same `▲` on its line, so the summary
  and the details match.
- Everything else stays as it is.

### Build

`make build` stamps `mcpserver.Version` with
`git describe --tags --dirty`, with the leading `v` stripped, using the same
ldflags variable release.sh uses. release.sh is unchanged (it stamps the
release version).

## State behavior

- Second run / restart: a restarted process ranks as before; if it outranks
  the holder it takes over at its next tick.
- Two processes of equal rank starting together: the conditional update lets
  one win; the other sees an equal-ranked holder and does not preempt.
- After a crash: the lease expires after 2 intervals and is taken as today.
- Migration from schema 15 with old processes running: they keep their
  handle. The first 1.23 process to tick outranks their empty holder_version
  and takes the lease; they stop renewing.

## Testing (to be planned)

- Version parsing and ordering, including dirty, unstamped and garbage
  input (garbage never outranks).
- takeLease: expired, renew, outrank by version, outrank by kind, equal rank
  holds, lost race, schema-15-style row (empty holder fields), old binary
  re-taking an expired lease (holder_owner mismatch ranks unstamped).
- TUI without a key does not tick; TUI without an endpoint does; SIGHUP
  releases the lease.
- Release on Close; Close by a non-holder leaves the lease alone.
- Migration 15 to 16 and ResetAll.
- TUI status bar: ok, one problem, several problems, fixed hint order,
  narrow terminal truncation; backlog-not-draining timing.

## Left to the builder

- Exact Go shape of the shared tick loop and the version comparator.
- Health page layout details beyond the maintenance section.
- ADR 0034 records the decision (Eric's choice of Approach A and the TUI
  priority).
