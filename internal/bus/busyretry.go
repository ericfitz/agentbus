package bus

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync/atomic"
	"time"

	"modernc.org/sqlite"
)

// busyTimeoutMs is the DSN's busy_timeout: how long SQLite itself waits for a
// lock inside one statement. Tests shorten it before Open and restore it.
var busyTimeoutMs = 5000

// A call that met SQLITE_BUSY is attempted busyAttempts times in all, with
// busyPauses between attempts. Each attempt still waits busyTimeoutMs inside
// SQLite, so the worst case before an error is three waits of busyTimeoutMs
// plus the pauses: about 15 s for a Background caller. A caller on a view
// (Bus.WithContext) is cut short by its ctx: it ends the wait inside SQLite
// (modernc's busy handler honors it) and the pause between attempts, and the
// view's ctxDB maps the ctx error to the "gave up waiting" error (ctxdb.go).
const busyAttempts = 3

var busyPauses = [busyAttempts - 1]time.Duration{50 * time.Millisecond, 150 * time.Millisecond}

// busyRetries counts retries taken (for tests).
var busyRetries atomic.Int64

// isBusy reports whether err is SQLITE_BUSY, including its extended codes
// (SQLITE_BUSY_RECOVERY, SQLITE_BUSY_SNAPSHOT, ...), whose low byte is 5.
func isBusy(err error) bool {
	var coder interface{ Code() int }
	return errors.As(err, &coder) && coder.Code()&0xff == 5
}

// openDB opens the database like sql.Open("sqlite", dsn), but wraps every
// connection so that a transient SQLITE_BUSY is retried where nothing has
// happened yet: at Begin and on a standalone read. The wrapper sits below
// database/sql and below the bus's error flattening (internal()), so every
// call site benefits and none can forget it.
func openDB(dsn string) (*sql.DB, error) {
	inner, err := sqlite.NewConnector(dsn)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(&retryConnector{inner: inner}), nil
}

// retryConnector wraps the modernc connector. It implements no
// driver.DriverContext: sql.OpenDB takes the connector directly, so nothing
// calls OpenConnector or db.Driver().
type retryConnector struct{ inner driver.Connector }

func (c *retryConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &retryConn{inner: conn}, nil
}

func (c *retryConnector) Driver() driver.Driver { return c.inner.Driver() }

// retryConn forwards every optional interface the modernc connection
// implements and database/sql probes. database/sql uses one connection from
// one goroutine at a time, so inTx needs no lock.
type retryConn struct {
	inner driver.Conn
	inTx  bool // between a successful BeginTx and Commit or Rollback
}

var (
	_ driver.Conn               = (*retryConn)(nil)
	_ driver.Pinger             = (*retryConn)(nil)
	_ driver.SessionResetter    = (*retryConn)(nil)
	_ driver.Validator          = (*retryConn)(nil)
	_ driver.ConnPrepareContext = (*retryConn)(nil)
	_ driver.ConnBeginTx        = (*retryConn)(nil)
	_ driver.ExecerContext      = (*retryConn)(nil)
	_ driver.QueryerContext     = (*retryConn)(nil)
)

// retry runs fn up to busyAttempts times while it fails with SQLITE_BUSY. It
// returns fn's own last error unchanged, but stops early with ctx.Err() if ctx
// is done during a pause: the caller gave up, so the busy error is not the
// answer.
func retry[T any](ctx context.Context, fn func() (T, error)) (T, error) {
	for attempt := 0; ; attempt++ {
		v, err := fn()
		if err == nil || !isBusy(err) || attempt >= busyAttempts-1 {
			return v, err
		}
		t := time.NewTimer(busyPauses[attempt])
		select {
		case <-ctx.Done():
			t.Stop()
			return v, ctx.Err()
		case <-t.C:
		}
		busyRetries.Add(1)
	}
}

func (c *retryConn) Prepare(query string) (driver.Stmt, error) { return c.inner.Prepare(query) }
func (c *retryConn) Close() error                              { return c.inner.Close() }

//nolint:staticcheck // driver.Conn requires Begin.
func (c *retryConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *retryConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := retry(ctx, func() (driver.Tx, error) {
		if bt, ok := c.inner.(driver.ConnBeginTx); ok {
			return bt.BeginTx(ctx, opts)
		}
		return c.inner.Begin() //nolint:staticcheck // fallback for drivers without ConnBeginTx
	})
	if err != nil {
		return nil, err
	}
	c.inTx = true
	return &retryTx{Tx: tx, conn: c}, nil
}

func (c *retryConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if p, ok := c.inner.(driver.ConnPrepareContext); ok {
		return p.PrepareContext(ctx, query)
	}
	return c.inner.Prepare(query)
}

func (c *retryConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	e, ok := c.inner.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	// Never retried: inside a transaction earlier work cannot be replayed, and
	// a standalone write may be half-way through a multi-statement Exec.
	return e.ExecContext(ctx, query, args)
}

func (c *retryConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q, ok := c.inner.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	if c.inTx {
		return q.QueryContext(ctx, query, args)
	}
	return retry(ctx, func() (driver.Rows, error) { return q.QueryContext(ctx, query, args) })
}

func (c *retryConn) Ping(ctx context.Context) error {
	if p, ok := c.inner.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *retryConn) ResetSession(ctx context.Context) error {
	if r, ok := c.inner.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

func (c *retryConn) IsValid() bool {
	if v, ok := c.inner.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

// retryTx clears the connection's in-transaction flag when the transaction
// ends, whether or not Commit or Rollback succeeds: database/sql discards the
// transaction either way.
type retryTx struct {
	driver.Tx
	conn *retryConn
}

func (t *retryTx) Commit() error {
	t.conn.inTx = false
	return t.Tx.Commit()
}

func (t *retryTx) Rollback() error {
	t.conn.inTx = false
	return t.Tx.Rollback()
}
