# ADR 0034: maintenance lease rank: ranked takeover by version and kind

Status: Accepted (Eric, 2026-11-29). Human decision, recorded by Claude.

## Context

One process per data directory runs the maintenance tick (embedding backfill,
cleanup, expiry), guarded by a lease row. Before this change any process could
take an expired lease, and the first to renew kept it. An old binary, an
unstamped development build or a TUI that could not embed could therefore hold
maintenance for as long as it stayed open and block newer processes. The TUI
already runs the same tick loop as the MCP server
(`mcpserver.StartBackgroundLoops`), so it competes for the lease today.

The design is in `docs/superpowers/specs/2026-11-28-maintenance-lease-takeover-design.md`.
Approaches considered: A, ranked takeover; B, the TUI always wins; C, the holder
yields voluntarily.

## Decision

### Human decisions (Eric)

1. **Approach A, ranked takeover (2026-11-28).** The lease row records the
   holder's version and kind. A process takes the lease when it has expired or
   when the process outranks the holder: version first, then `tui` over `mcp`.
   Equal rank never preempts, so the holder keeps the lease and nothing flaps.
   A clean exit releases the lease.
2. **A TUI that cannot embed does not tick (2026-11-29, option C of three).**
   When `embedding_endpoint` is set and the resolved key is empty (environment
   variable unset, no key file), the TUI does not start the tick goroutine and
   never competes. A TUI with no endpoint ticks normally; MCP servers always
   tick. The alternatives were ranking such processes lowest and warning only.
3. **The status bar is a one-line health summary; maintenance and embedding
   figures move to the health page.** The command hints keep a fixed order in
   normal mode: `h health · ? help · / search · q quit`.

### Claude's calls

1. **Holder fields rank as unstamped** when `holder_version` is empty or
   `holder_owner != owner`. Only `holder_owner != owner` demotes fully: a
   schema 15 binary that takes an expired lease writes only `owner` and
   `expires_at`, leaving the earlier holder's fields behind, which would
   otherwise make the old binary look current and unpreemptable.
2. **Unstamped builds rank lowest.** The `mcpserver.Version` default changes
   from `1.17.0` to `dev`. `dev` and anything unparseable (hand-edited rows,
   future formats such as `2.0.0-rc1`) rank below every stamped version and
   never outrank one. `X.Y.Z-N-gSHA[-dirty]` ranks above `X.Y.Z` and below the
   next release; higher N wins; `-dirty` is ignored.
3. **`make build` stamps `git describe --tags`** into `mcpserver.Version`, so
   local builds carry a comparable version.
4. **Stale-read guard.** Every take reads the row, decides in Go, then writes
   `WHERE owner = <owner read>`; a take from another owner also requires
   `AND expires_at = <expires_at read>`, while a renewal by the current owner
   needs only the owner check. A concurrent change between read and write
   affects 0 rows and the process retries at its next tick.
5. **`Close` releases only a lease it took.** The release is
   `WHERE owner = me`, so a process that lost the lease cannot clear the new
   holder, and a process that never took it writes nothing.
6. **SIGHUP quits the TUI.** bubbletea handles only SIGINT and SIGTERM; closing
   the terminal window is the TUI's most common exit, so `watchHangup` calls
   `p.Quit()` and `c.close()` releases the lease. Unix only; the Windows stub
   is a no-op. A missed release is not fatal: expiry still applies.
7. **With `tick` false the heartbeat still runs**; only the tick goroutine is
   skipped.

### Schema 16: `leases` columns

All have defaults, so the migration is a plain `ALTER TABLE`:

- `holder_version TEXT NOT NULL DEFAULT ''`
- `holder_kind TEXT NOT NULL DEFAULT ''` (`mcp` or `tui`)
- `holder_pid INTEGER NOT NULL DEFAULT 0`
- `last_tick_at INTEGER NOT NULL DEFAULT 0` (unix ms, stamped at the end of
  every tick the holder runs, including one cut short by its deadline)
- `holder_owner TEXT NOT NULL DEFAULT ''` (the owner token that wrote the
  holder fields)

`ResetAll` clears them with `owner` and `expires_at`. Lease expiry stays
`now + 2 * cleanup_interval_seconds`.

## Consequences

- A newer or TUI process takes maintenance from an older or lower-ranked live
  holder at its next tick. Old binaries (schema 15) cannot be changed; their
  renew is `UPDATE ... WHERE expires_at < now OR owner = me`, so once a newer
  process writes its own owner they stop renewing and only take the lease after
  it expires, and any 1.23+ process then outranks them.
- A schema bump makes an old binary refuse to open the store at its next start
  ("newer than this binary supports"); existing old processes keep their open
  handle. This is the established upgrade behavior.
- Two ticks may overlap once during a takeover. Steps are idempotent, so the
  cost is at most one duplicate embedding request.
- A TUI without an embedding key never holds maintenance; the health page says
  why it is not ticking.
- Development builds (`go run`, tests) never take maintenance from installed
  releases. Unstamped ranks below every stamped *holder*, not below a row an
  old schema-15 binary rewrote: such a row has an unranked holder, so a `dev`
  build's kind beats it and the `dev` build takes it.
- Other processes that open the bus (CLI commands, hooks, `wait`) never tick
  and never hold the lease.
