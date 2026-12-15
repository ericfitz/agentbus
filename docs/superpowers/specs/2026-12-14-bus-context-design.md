# Cancelable bus contexts: design

Issue: #79. Status: approved, 2026-12-14. Every choice began as an agent ruling (architect, then the
whole-branch review); Eric confirmed rulings 1-8 on 2026-12-14, so they are now human decisions.

## Why

A caller that meets a held write lock waits about 15 s (three 5 s attempts at `Begin`). No `Bus` method
takes a context, so a hook, a TUI key press or an abandoned MCP tool call cannot stop waiting.

## Facts

- `busyretry.go:18-26`: three attempts of `busyTimeoutMs` (5000) plus 50 and 150 ms pauses. `retry` (`:88`)
  selects on `ctx.Done()` in a pause but returns the busy error, and no caller has a cancelable ctx: `b.db`
  has 27 `Begin`, 19 `Query`, 28 `QueryRow` and 22 `Exec` sites. A lone `Exec` is not retried (`:134`): 5 s.
- **modernc honors ctx inside the busy wait.** `modernc.org/sqlite` v1.63.0 (`go.mod:16`): `tx.exec`
  (`tx.go:82-107`) calls `interruptOnDone` (`sqlite.go:83`), which installs `busyHandler` (`sqlite.go:110-111`,
  `busy.go:34,52`); its sleep selects on `ctx.Done()` and gives up (`busy.go:83`). The call returns
  `ctx.Err()` (`tx.go:104`), not SQLITE_BUSY, so `retry` stops at `!isBusy`. The wait ends through the busy
  handler; `sqlite3_interrupt` (`sqlite.go:122`) only stops a running statement. Query, Exec and Prepare
  do the same (`conn.go:1271-1295`); a ctx with no `Done` channel sleeps as before (`busy.go:76-78`). Added in
  v1.61.0 (`CHANGELOG.md:29,38`), the new go.mod floor. So a ctx alone cuts all 15 s short.
- `database/sql` binds `BeginTx`'s ctx to the whole transaction: `Tx.awaitDone` rolls back when it ends
  and `Commit` returns `ctx.Err()` (local toolchain go1.27.5, `sql.go:1874,2214,2292`; go.mod pins `toolchain go1.27.4`, not changed here).
- Live probe (scratch build, temp data dir, `sqlite3` holding `BEGIN IMMEDIATE`): `agentbus stop-hook` took
  0.017 s with the lock free and 5.09 s with it held, printing `schema: database is locked (5)
  (SQLITE_BUSY)`. A hook blocks first in `bus.Open`, at `db.Exec(schema)` (`bus.go:352`).
- Hooks have no deadline in code (`hookInputWait`, `park.go:109`, bounds stdin only): the brief's "existing
  deadline" does not exist. MCP: 22 tool handlers get the request ctx (the `mcp.AddTool` handlers in `internal/mcpserver/server.go`),
  only `receive` used it, and the SDK cancels it on `notifications/cancelled` (go-sdk v1.8.0 `mcp/transport.go:260`). TUI:
  four bus calls run on the UI goroutine (`tags.go:93`, `compose.go:124,151`, `tasks.go:111`), the rest in
  `tea.Cmd` closures. The TUI calls about 35 `Bus` methods, MCP about 30.

## Approaches

1. **`...Context` variants plus `b.beginTx(ctx)`** (the brief's example). The callers use nearly every
   public method: about 40 new exported methods, each threading ctx into its pre-transaction reads. That
   is the refactor the issue rules out, and a subset leaves most calls uncovered.
2. **A context-bound view (chosen).** `b.WithContext(ctx)` returns a second `*Bus` over the same state
   whose `db` handle carries ctx: no method signature changes, and all 96 statement sites observe ctx
   unedited. Cost: a ctx kept in a struct (as `http.Request.WithContext` does) and the traps in Task 1.
3. **A shorter busy budget per process.** Enough for hooks, but the TUI and MCP server share one `Bus`
   between background loops and requests, and nothing becomes cancelable. Rejected.

## Design

`Bus` becomes `struct { *core; db ctxDB }`: `core` is today's struct (mutexes by value, so not copyable; its
field renamed `sqldb`), and `ctxDB` is `struct { db *sql.DB; ctx context.Context }` with `Begin`, `Query`,
`QueryRow` and `Exec`, so every `b.db.X(...)` call compiles unchanged.

1. **ctx bounds the wait for the write lock, not the transaction.** `ctxDB.Begin` calls `BeginTx` with a
   lock ctx that `context.AfterFunc(d.ctx, cancel)` cancels, and calls `stop()` when `BeginTx` returns; if
   `stop()` reports the cancel already ran, it rolls back and returns `d.ctx.Err()`. A begun transaction is
   exactly today's: binding all of it (`sql.go:2214`) would let a 3 s timeout roll back a slow, healthy
   write on every try and make each statement in it a new failure point.
2. **Standalone statements run under ctx** (`QueryContext`, `QueryRowContext`, `ExecContext`): one
   statement is atomic, and a canceled read reports through `rows.Err()`.
3. **Background is unchanged:** `d.ctx.Done() == nil` takes `d.db.Begin()`, as today.
4. **One error.** `retry` returns `ctx.Err()` when ctx ends in a pause. `ctxDB`'s `Begin`, `Query` and `Exec`
   and `OpenContext` map a ctx error to `&Error{Code: "internal", Retryable: true}`, as SQLITE_BUSY is
   today, with the message `gave up waiting for the agentbus database: <ctx error>; try again`. The
   mapping is not in `internal()` (317 call sites), which would relabel an embedding HTTP timeout; a ctx
   error from `QueryRow().Scan` or `rows.Err()` stays `internal: context deadline exceeded`, except at the sites
   that apply `waitErr` themselves: `auth`, `scanDrainRow` and `readWake` (rulings 6 and 12).
5. **One view per bus call.** A deadline covers one call, never a sequence: an action that makes two calls
   (`compose.go:102-106`, create then subscribe) takes a fresh view for each, and a step that follows a
   committed write keeps Background (MCP `TouchMemoryAccess`, called after `search` and `get_memory`). A
   per-function awk finds no `b.db` statement after a `Commit` except in `Reset` (`admin.go:247`, not
   wired) and the detached `embedSoon`, but across helpers several methods run more than one transaction:
   `StartDrain`, `CancelDrain` and `ForceDrain` (a commit, then a `DrainStatus` read; `ForceDrain` may
   also `flipFinal` first), and `tryFixUpAbandoned` inside `TaskGet` and `TaskList` (a write, then a reload;
   a give-up there only logs). Ruling 8: the drain wrappers run that trailing `DrainStatus` on Background
   (`trailingDrainStatus`), so a deadline that ends after the commit cannot report a failure for a drain
   that took effect. Elsewhere a call that returns the wait error stopped between whole transactions, as
   when SQLITE_BUSY ends it today.
6. `embedSoon` (`maintenance.go:535`) switches to a Background view before its `go`. `ReceiveContext` binds
   its ctx through a view when ctx is cancelable (implemented; it was missed in the first pass) and still
   returns a bare `ctx.Err()`; the MCP `receive` handler maps that to the retryable `internal` envelope
   (ruling 7), since an unmapped error would surface as `validation`. `WithContext(nil)` panics. `OpenContext` runs Open's
   statements under ctx and returns the Background view; `Open` delegates. A canceled Open may leave a
   prefix of the `IF NOT EXISTS` schema applied; the next Open runs all of it again.

Callers, and what the user sees when ctx fires:
- **Hooks** (stop-hook, identity, park, unpark, subagent hook): one deadline, new `hookBusWait = 3 s`, from
  `OpenContext` to the last call. A hook that prints errors today prints `agentbus stop-hook:
  {"code":"internal","message":"gave up waiting ..."}` on stderr; all fail open, after 3 s, not 5 to 15, except
  the SessionStart drain check (ruling 9): a give-up after a successful `Open` registers nothing. The harness
  lookup runs before the deadline starts (ruling 10).
- **MCP**: 20 of the 22 tool handlers call `b.WithContext(ctx)`; `receive` binds its ctx through
  `ReceiveContext`; `register` stays on the base bus. `register` runs several
  transactions (`RegisterSession`, then default subscriptions, in the `register` handler); canceled between them
  it would leave a session without subscriptions, so it and the middleware unpark keep Background.
- **TUI**: `actionWait = 3 s` per bus call of a key-driven action, derived from `c.ctx`: every write, and
  the UI-goroutine read at `tasks.go:111`. The toast reads `delete: internal: gave up waiting for the
  agentbus database ...`; the waiting statement did not run, and steps a multi-transaction call (a chunked
  delete) had committed stay, as today. Periodic reads and `receiveLoop` are unchanged: in WAL mode
  (`bus.go:250`) a writer does not block readers (sqlite.org/wal.html; not measured here).

Residual waits, by ruling: `migrate` (stays on Background; so does the one-time `auto_vacuum` conversion,
which a deadline-bound `Open` skips, ruling 11), MCP `register` and `TouchMemoryAccess`,
one-shot CLI commands, `Wait`/`WaitAbove`. Hooks are the exception to Design 5: one deadline spans their
calls, and they give up on any error without blocking, as they do when SQLITE_BUSY ends a call today (a failed SessionStart drain check does not admit: ruling 9 of the #85 plan, ADR 0037 ruling 18). State: nothing
persistent is added; a `Begin` that ctx ends leaves no transaction.

## Plan

Tasks 2 and 3 need Task 1 and touch disjoint files. Each ends with `make verify`; Task 1 also runs `make
test-race`. A test's lock holder is a second `*sql.DB` on the same file (`tasks_test.go:118`), never the
bus's pool. Context tests keep `busyTimeoutMs` at 5000 and cancel 50 ms after the call starts (a ctx done
beforehand never reaches the busy handler); a return takes about 50 ms and the tests assert under 500 ms.

### Task 1: Context-bound view in internal/bus
**Files:** new `internal/bus/ctxdb.go`, `ctxdb_test.go`; `bus.go`, `busyretry.go`, `channels.go`, `wake.go`, `wait.go`,
`tasks_reclaim.go`, `admin.go`, `maintenance.go`, `busyretry_test.go`; 7 test sites (below). The branch review
added `receive.go`, `sessions.go` and `upgrade.go` (rulings 6 to 8).
- `func (b *Bus) WithContext(ctx context.Context) *Bus`; `func OpenContext(ctx context.Context, cfg
  config.Config, log *slog.Logger) (*Bus, error)`; `func (d ctxDB) Begin() (*sql.Tx, error)`.
- Traps: `recordWake` and `noteClock` switch on `q.(*sql.DB)` (`wake.go:62,111`; make it `ctxDB`); the seams
  `fixUpBegin` and `tickBegin` are `(*sql.DB).Begin` (`tasks_reclaim.go:140,171`); `listChannels` takes
  `*sql.DB` (`admin.go:122`); `Close` (`bus.go:402`) and 7 test sites call `b.db.Conn`, `.Close` or `.Ping`
  (use `b.sqldb`). Confirm
  each of the 32 `for rows.Next()` loops checks `rows.Err()`. Rewrite the `busyretry.go:18-23` comment.
- `TestViewBeginEndsWithContext`: lock held; `b.WithContext(ctx).Send(...)` returns in under 500 ms with
  code `internal` and the "gave up waiting" message; no message row once the lock is freed.
- `TestViewBackgroundStillRetries`: `busyTimeoutMs = 50`, lock held; `b.Send` fails with a message
  containing `SQLITE_BUSY`, and `busyRetries` grows by `busyAttempts-1`.
- `TestViewContextAfterBeginKeepsTx`: `Begin` on a view, cancel, then `Exec` and `Commit` succeed and the
  row is there. `TestEmbedSoonDetachesFromView`: `embedSoon` on a canceled view still embeds the row.
- `TestViewStandaloneExecEndsWithContext` (`PutHookHandoff` on a view) and `TestOpenContextEndsWithContext`
  (an existing database): lock held, the mapped error in under 500 ms.
- `TestWaitErrMapsContextErrors`: both ctx errors, bare and wrapped, map as in Design 4; a busy error and
  `sql.ErrNoRows` pass unchanged. `TestBusyRetryStopsOnContext` now expects `context.Canceled`.

### Task 2: Hooks and MCP handlers
**Files:** `internal/cli/identity.go`, `stophook.go`, `park.go`, `subagenthook.go` and their tests;
`internal/cli/antigravity.go`; `internal/mcpserver/server.go`, `server_test.go`.
- `var hookBusWait = 3 * time.Second`; `func hookBus(cfg config.Config) (b *bus.Bus, done func(), err
  error)` opens through the `openHookBus` seam (now `bus.OpenContext`) and returns `b.WithContext(ctx)`;
  `done` closes, then cancels. Every hook entry point uses it.
- `TestStopHookGivesUpOnHeldLock`: `hookBusWait = 100ms`, lock held; `stopHook` returns in under 1 s,
  writes nothing to `out`, and `warn` contains "gave up waiting for the agentbus database".
  `TestUnparkHookGivesUpOnHeldLock`: same setup; `UnparkHook` returns in under 1 s and the park is kept.
- `TestToolCallStopsWaitingWhenCanceled`: lock held (`server_test.go:189`); `send` with a ctx canceled
  after 50 ms, lock freed 300 ms later: `History` shows no message; with an uncanceled ctx it shows one.

### Task 3: TUI actions
**Files:** `internal/tui/client.go`, `compose.go`, `tags.go`, `tasks.go`, `memories.go`, `upgrade.go`,
`client_test.go`. The branch review added `model.go` (automatic subscribes stay on the base bus).
- `var actionWait = 3 * time.Second`; `func (c *client) acting() (*bus.Bus, context.CancelFunc)` returns
  `c.b.WithContext(ctx)` under `context.WithTimeout(c.ctx, actionWait)`; every key-driven write and
  `tasks.go:111` take one per bus call and cancel it when that call returns.
- `TestDeleteChannelGivesUpOnHeldLock` (UI goroutine): `actionWait = 100ms`, lock held; the confirm key
  returns in under 1 s, the toast starts `delete: internal: gave up waiting for the agentbus database`,
  and the channel is still listed and subscribed.
- `TestSendToastOnHeldLock` (Cmd path): the toast starts `send: internal: gave up waiting`; once the lock
  is freed the channel has no new message.

## Rulings (architect, 2026-12-14; confirmed by Eric 2026-12-14, now human decisions; 1 and 4 are architectural)

1. The view (approach 2), not the brief's `...Context` variants; a ctx is kept in a struct.
2. ctx bounds lock waits and standalone statements, never a transaction that has begun.
3. `hookBusWait` and `actionWait` are 3 s. A hook that gives up fails open: a stop-hook emits no wake
   instruction, and an unpark leaves the park until the next tool call. A SessionStart hook whose `Open`
   gives up prints the keyless line (Eric kept this on 2026-12-15); one whose drain check gives up after a
   successful `Open` does not admit: it prints the drain-unknown line (ruling 9).
4. A timeout keeps error code `internal`, retryable; the MCP contract gains no code.
5. MCP `register`, `migrate` and the TUI's periodic reads are not wired.

Rulings from the whole-branch review (controller, 2026-12-14; confirmed by Eric 2026-12-14):

6. A ctx already done (or ending) during a public method's first `QueryRow` maps to the same "gave up
   waiting" error: `auth` and `OpenContext`'s `ensureDefaults` path apply `waitErr`. This amends Design 4 for
   those two call sites only; other `QueryRow().Scan` ctx errors stay unmapped.
7. `ReceiveContext` binds its ctx through a view (Design 6), returns the bare `ctx.Err()` when ctx is done,
   and the MCP `receive` handler reports that as the retryable `internal` give-up, not `validation`.
8. A drain wrapper whose commit succeeded does not report failure because its trailing `DrainStatus` read hit
   the deadline: that read runs on Background.

## Rulings (architect, 2026-12-15; agent rulings until Eric confirms them)

11. A deadline-bound `Open` (`ctx.Done() != nil`) does not convert `auto_vacuum`: `openBus` skips the PRAGMA
    and the `VACUUM`, so a hook cannot run past its deadline on a large legacy database. The next Background
    `Open` converts (`agentbus mcp`, the agentbus TUI, and the commands that call `bus.Open`, such as `status`,
    `wait` and `upgrade`; not the hook commands or `park`, which open through `hookBus`). Only `PRAGMA
    incremental_vacuum` in `maintenance.go` depends on the mode, and no hook runs maintenance. An interrupted
    `VACUUM` leaves nothing (one transaction); a hook that overlaps a running `VACUUM` waits at the schema
    statement and gives up after 3 s as before.
9. A drain check that fails does not admit: `drainRefuses` returns the error, `identity` prints it on stderr
   and `drainUnknownLine` (run `agentbus upgrade --status`, register only on "no upgrade drain in progress"),
   and writes no handoff; the Antigravity adapter injects nothing. A give-up inside `Open` still prints the
   keyless line (ruling 3).
10. The harness lookup runs before the hook's deadline starts: each hook entry point calls `findHarness` once,
    before `hookBus`, and passes the result to `hookSessionIdentity` and `parkIdentity`. `park` and `unpark`
    with `-as` do not look it up.
12. Design 4 is amended for two more sites: `scanDrainRow` and `readWake` map a ctx error with `waitErr`, as
    `auth` does (ruling 6). They are the first statement of `DrainStatus`, `ForceDrain`, `StartDrain`,
    `DrainAdmitsHook`, `SessionLive`, `HarnessSession` and `IdentityForHarness`. Other standalone
    `QueryRow().Scan` sites keep the unmapped text when ctx ends between statements.
14. No code change for `ReceiveContext`: once ctx is done the bare `ctx.Err()` replaces any error, a validation
    or polling refusal included (ruling 7). Its only cancelable caller is a canceled MCP request or a
    draining server, so nobody reads the replaced error. The comment on `ReceiveContext` says so.
