package bus

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ctxDB is the database handle a Bus statement runs on. Its ctx bounds the
// wait for a lock and a standalone statement, never a transaction that has
// begun (Begin). A Bus made by Open carries context.Background(), which
// behaves exactly as a bare *sql.DB did; Bus.WithContext carries a request's
// ctx. It is a value: copying it copies two words, and the *sql.DB is shared.
type ctxDB struct {
	db  *sql.DB
	ctx context.Context
}

// waitErr maps a context error, bare or wrapped, to the retryable internal
// error SQLITE_BUSY gives a caller today. Any other error is returned as is.
func waitErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.DeadlineExceeded):
		err = context.DeadlineExceeded
	case errors.Is(err, context.Canceled):
		err = context.Canceled
	default:
		return err
	}
	return &Error{Code: "internal", Message: fmt.Sprintf("gave up waiting for the agentbus database: %v; try again", err), Retryable: true}
}

// GaveUpWaiting is waitErr for callers outside the package that receive a bare
// ctx error from a bus call (ReceiveContext): the same retryable internal
// "gave up waiting" error, so a canceled call reports like every other.
func GaveUpWaiting(err error) error { return waitErr(err) }

// Begin starts a write transaction. d.ctx ends the wait for the lock only:
// database/sql would bind a BeginTx ctx to the whole transaction (Tx.awaitDone
// rolls back when it ends, and Commit returns its error), so BeginTx gets a
// private lock ctx that d.ctx cancels until BeginTx returns. Once it has, the
// transaction is exactly the one a Background caller gets.
func (d ctxDB) Begin() (*sql.Tx, error) {
	if d.ctx.Done() == nil {
		return d.db.Begin()
	}
	if err := d.ctx.Err(); err != nil {
		return nil, waitErr(err)
	}
	lockCtx, cancel := context.WithCancel(context.Background())
	stop := context.AfterFunc(d.ctx, cancel)
	tx, err := d.db.BeginTx(lockCtx, nil)
	// cancel is never called on success: it would roll the transaction back.
	// lockCtx has no parent to leak from, and database/sql releases its own
	// derived ctx when the transaction ends.
	if !stop() {
		// d.ctx ended while BeginTx ran and cancel has run (or is running):
		// the transaction, if BeginTx won the race, is already doomed.
		if tx != nil {
			_ = tx.Rollback()
		}
		return nil, waitErr(d.ctx.Err())
	}
	if err != nil {
		cancel()
		return nil, waitErr(err)
	}
	return tx, nil
}

func (d ctxDB) Query(query string, args ...any) (*sql.Rows, error) {
	rows, err := d.db.QueryContext(d.ctx, query, args...)
	return rows, waitErr(err)
}

// QueryRow reports a ctx error through Scan, unmapped (Design 4). A caller
// whose statement can be the first one a spent ctx meets maps it with waitErr:
// auth, scanDrainRow and readWake do (rulings 6 and 12).
func (d ctxDB) QueryRow(query string, args ...any) *sql.Row {
	return d.db.QueryRowContext(d.ctx, query, args...)
}

func (d ctxDB) Exec(query string, args ...any) (sql.Result, error) {
	res, err := d.db.ExecContext(d.ctx, query, args...)
	return res, waitErr(err)
}

// WithContext returns a view of b whose statements observe ctx: it ends a wait
// for the write lock and a standalone statement, and never a transaction that
// has begun. The view shares all of b's state, so it is cheap and one per bus
// call is the intended use. A background goroutine started by a method must
// run on a Background view (see embedSoon). Closing a view does nothing: the
// base bus owns the database. WithContext panics on a nil ctx, like
// http.Request.WithContext.
func (b *Bus) WithContext(ctx context.Context) *Bus {
	if ctx == nil {
		panic("bus: WithContext called with a nil context")
	}
	return &Bus{core: b.core, db: ctxDB{db: b.sqldb, ctx: ctx}, view: true}
}

// background returns b's Background view: what a goroutine that outlives the
// call must use.
func (b *Bus) background() *Bus { return b.WithContext(context.Background()) }
