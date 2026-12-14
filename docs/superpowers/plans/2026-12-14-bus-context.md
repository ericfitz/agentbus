# Cancelable bus contexts (#79) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task.

**Goal:** Request-scoped callers (hooks, MCP tool handlers, agentbus TUI actions) stop waiting on a held database lock instead of waiting up to 15 s.

**Architecture:** A context-bound view `b.WithContext(ctx)` over the same bus state; its db handle binds ctx to lock waits and standalone statements, never to a begun transaction.

**Tech Stack:** Go, modernc.org/sqlite (>= v1.61.0 busy handler honors ctx).

**Spec:** `docs/superpowers/specs/2026-12-14-bus-context-design.md` (Design and Agent rulings; the rulings are pending Eric). This work is on the stacked branch `bus-context-79` (off `claude-stop-hook-and-followups` at 5d526e3), kept separate because the design departs from the issue's proposal.

## Global Constraints

- Error for a ctx give-up: code `internal`, retryable, message `gave up waiting for the agentbus database: <ctx error>; try again`.
- `hookBusWait = 3 * time.Second`; `actionWait = 3 * time.Second`.
- Background callers behave exactly as today (retry, busy timeout, messages).
- ctx never bounds a transaction that has begun.
- Done gate: `make verify`; Task 1 also `make test-race`.

## Review Focus

- Captured views: every goroutine, timer, AfterFunc or closure in `internal/bus` that captures `b` from a method reachable through a view must detach to Background (spec names `embedSoon`; search `go func|AfterFunc|time.AfterFunc` in internal/bus and check each). Add a test for any found beyond `embedSoon`.
- Identity and Close: anything that keys on or compares `*Bus` identity (maps, ==), and any `Close` reachable through a per-request view, must behave as on the base bus; a view's Close must not close the shared db (test).
- SessionStart `identity` hook give-up path keeps its current stderr text and exit behavior (exit 2 rules in docs/install.md), so a session is never silently left unregistered; test it.
- A ctx canceled before the call starts still returns the mapped error promptly (not only mid-wait).
- The `wake.go` and `tasks_reclaim.go` type switches/seams keep working for both base and view.

---


Tasks 2 and 3 need Task 1 and touch disjoint files. Each ends with `make verify`; Task 1 also runs `make
test-race`. A test's lock holder is a second `*sql.DB` on the same file (`tasks_test.go:118`), never the
bus's pool. Context tests keep `busyTimeoutMs` at 5000 and cancel 50 ms after the call starts (a ctx done
beforehand never reaches the busy handler); a return takes about 50 ms and the tests assert under 500 ms.

### Task 1: Context-bound view in internal/bus

**Files:** new `internal/bus/ctxdb.go`, `ctxdb_test.go`; `bus.go`, `busyretry.go`, `channels.go`, `wake.go`, `wait.go`,
`tasks_reclaim.go`, `admin.go`, `maintenance.go`, `busyretry_test.go`; 7 test sites (below). The branch review
added `receive.go`, `sessions.go` and `upgrade.go`.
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
`client_test.go`; the branch review added `model.go`.
- `var actionWait = 3 * time.Second`; `func (c *client) acting() (*bus.Bus, context.CancelFunc)` returns
  `c.b.WithContext(ctx)` under `context.WithTimeout(c.ctx, actionWait)`; every key-driven write and
  `tasks.go:111` take one per bus call and cancel it when that call returns.
- `TestDeleteChannelGivesUpOnHeldLock` (UI goroutine): `actionWait = 100ms`, lock held; the confirm key
  returns in under 1 s, the toast starts `delete: internal: gave up waiting for the agentbus database`,
  and the channel is still listed and subscribed.
- `TestSendToastOnHeldLock` (Cmd path): the toast starts `send: internal: gave up waiting`; once the lock
  is freed the channel has no new message.

