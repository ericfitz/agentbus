package bus

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"testing"
	"time"
)

// fakeCodeErr stands in for *sqlite.Error, which cannot be built outside its
// package.
type fakeCodeErr struct{ code int }

func (e *fakeCodeErr) Error() string { return fmt.Sprintf("fake error %d", e.code) }
func (e *fakeCodeErr) Code() int     { return e.code }

type fakeTx struct{ commits, rollbacks int }

func (t *fakeTx) Commit() error   { t.commits++; return nil }
func (t *fakeTx) Rollback() error { t.rollbacks++; return nil }

// fakeConn fails each call kind with errs[kind] for its first fail[kind]
// calls (or always when fail is negative), counting inner calls.
type fakeConn struct {
	err   error
	fail  map[string]int
	calls map[string]int
}

func newFakeConn(err error, fail map[string]int) *fakeConn {
	return &fakeConn{err: err, fail: fail, calls: map[string]int{}}
}

func (f *fakeConn) hit(kind string) error {
	f.calls[kind]++
	if n := f.fail[kind]; n < 0 || f.calls[kind] <= n {
		return f.err
	}
	return nil
}

func (f *fakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (f *fakeConn) Close() error                        { return nil }
func (f *fakeConn) Begin() (driver.Tx, error)           { return nil, errors.New("unused") }
func (f *fakeConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	if err := f.hit("begin"); err != nil {
		return nil, err
	}
	return &fakeTx{}, nil
}
func (f *fakeConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	if err := f.hit("exec"); err != nil {
		return nil, err
	}
	return driver.ResultNoRows, nil
}
func (f *fakeConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	if err := f.hit("query"); err != nil {
		return nil, err
	}
	return nil, nil
}

func fastPauses(t *testing.T) {
	t.Helper()
	saved := busyPauses
	busyPauses = [busyAttempts - 1]time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { busyPauses = saved })
}

var busyErr = &fakeCodeErr{code: 5}

func TestBusyRetryBeginSucceedsOnThirdAttempt(t *testing.T) {
	fastPauses(t)
	f := newFakeConn(busyErr, map[string]int{"begin": 2})
	c := &retryConn{inner: f}
	before := busyRetries.Load()
	tx, err := c.BeginTx(context.Background(), driver.TxOptions{})
	if err != nil || tx == nil {
		t.Fatalf("BeginTx = %v, %v", tx, err)
	}
	if f.calls["begin"] != 3 {
		t.Fatalf("inner calls = %d, want 3", f.calls["begin"])
	}
	if got := busyRetries.Load() - before; got != 2 {
		t.Fatalf("pauses taken = %d, want 2", got)
	}
}

func TestBusyRetryGivesUp(t *testing.T) {
	fastPauses(t)
	f := newFakeConn(busyErr, map[string]int{"begin": -1})
	c := &retryConn{inner: f}
	_, err := c.BeginTx(context.Background(), driver.TxOptions{})
	if err != error(busyErr) {
		t.Fatalf("err = %v, want the inner error unchanged", err)
	}
	if f.calls["begin"] != busyAttempts {
		t.Fatalf("inner calls = %d, want %d", f.calls["begin"], busyAttempts)
	}
	if c.inTx {
		t.Fatal("inTx set after a failed BeginTx")
	}
}

func TestBusyRetryStandaloneQuery(t *testing.T) {
	fastPauses(t)
	f := newFakeConn(busyErr, map[string]int{"query": 2})
	c := &retryConn{inner: f}
	if _, err := c.QueryContext(context.Background(), "select 1", nil); err != nil {
		t.Fatal(err)
	}
	if f.calls["query"] != 3 {
		t.Fatalf("inner calls = %d, want 3", f.calls["query"])
	}
}

func TestBusyRetryNotInsideTx(t *testing.T) {
	fastPauses(t)
	f := newFakeConn(busyErr, map[string]int{"query": -1, "exec": -1})
	c := &retryConn{inner: f}
	tx, err := c.BeginTx(context.Background(), driver.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !c.inTx {
		t.Fatal("inTx not set after BeginTx")
	}
	ctx := context.Background()
	if _, err := c.QueryContext(ctx, "select 1", nil); !isBusy(err) {
		t.Fatalf("query err = %v", err)
	}
	if _, err := c.ExecContext(ctx, "update", nil); !isBusy(err) {
		t.Fatalf("exec err = %v", err)
	}
	if f.calls["query"] != 1 || f.calls["exec"] != 1 {
		t.Fatalf("inner calls query=%d exec=%d, want 1 each inside a tx", f.calls["query"], f.calls["exec"])
	}
	if err := tx.Commit(); err != nil || c.inTx {
		t.Fatalf("after Commit: err=%v inTx=%v", err, c.inTx)
	}
	// Standalone again: the query is retried.
	f.calls["query"] = 0
	if _, err := c.QueryContext(ctx, "select 1", nil); !isBusy(err) {
		t.Fatalf("query err after Commit = %v, want busy", err)
	}
	if f.calls["query"] != busyAttempts {
		t.Fatalf("query calls after Commit = %d, want %d", f.calls["query"], busyAttempts)
	}
	tx, err = c.BeginTx(ctx, driver.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil || c.inTx {
		t.Fatalf("after Rollback: err=%v inTx=%v", err, c.inTx)
	}
}

func TestBusyRetryNotStandaloneExec(t *testing.T) {
	fastPauses(t)
	f := newFakeConn(busyErr, map[string]int{"exec": -1})
	c := &retryConn{inner: f}
	if _, err := c.ExecContext(context.Background(), "update", nil); !isBusy(err) {
		t.Fatalf("err = %v", err)
	}
	if f.calls["exec"] != 1 {
		t.Fatalf("inner calls = %d, want 1", f.calls["exec"])
	}
}

func TestBusyRetryOtherErrorsPass(t *testing.T) {
	fastPauses(t)
	for _, e := range []error{&fakeCodeErr{code: 19}, errors.New("no code")} {
		f := newFakeConn(e, map[string]int{"begin": -1, "query": -1})
		c := &retryConn{inner: f}
		if _, err := c.BeginTx(context.Background(), driver.TxOptions{}); err != e {
			t.Fatalf("begin err = %v, want %v", err, e)
		}
		if _, err := c.QueryContext(context.Background(), "select 1", nil); err != e {
			t.Fatalf("query err = %v, want %v", err, e)
		}
		if f.calls["begin"] != 1 || f.calls["query"] != 1 {
			t.Fatalf("%v: inner calls begin=%d query=%d, want 1 each", e, f.calls["begin"], f.calls["query"])
		}
	}
}

func TestBusyRetryStopsOnContext(t *testing.T) {
	saved := busyPauses
	busyPauses = [busyAttempts - 1]time.Duration{time.Hour, time.Hour}
	t.Cleanup(func() { busyPauses = saved })
	f := newFakeConn(busyErr, map[string]int{"begin": -1})
	c := &retryConn{inner: f}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	start := time.Now()
	_, err := c.BeginTx(ctx, driver.TxOptions{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if f.calls["begin"] != 1 {
		t.Fatalf("inner calls = %d, want 1", f.calls["begin"])
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("retry did not stop when the context ended")
	}
}

func TestIsBusy(t *testing.T) {
	for code, want := range map[int]bool{5: true, 5 | 1<<8: true, 5 | 2<<8: true, 6: false, 19: false, 0: false} {
		if got := isBusy(&fakeCodeErr{code: code}); got != want {
			t.Errorf("isBusy(%d) = %v, want %v", code, got, want)
		}
	}
	if isBusy(nil) {
		t.Error("isBusy(nil) = true")
	}
	if !isBusy(fmt.Errorf("wrapped: %w", &fakeCodeErr{code: 261})) {
		t.Error("a wrapped busy error must be busy")
	}
}

// The wrapper must not hide the real driver's optional interfaces or its
// connection setup (DSN pragmas run in the driver's Open).
func TestRetryConnKeepsDriverInterfaces(t *testing.T) {
	b := newTestBus(t)
	var bt int
	if err := b.db.QueryRow("PRAGMA busy_timeout").Scan(&bt); err != nil || bt != 5000 {
		t.Fatalf("busy_timeout = %d, %v; want 5000", bt, err)
	}
	var jm string
	if err := b.db.QueryRow("PRAGMA journal_mode").Scan(&jm); err != nil || jm != "wal" {
		t.Fatalf("journal_mode = %q, %v", jm, err)
	}
	var fk int
	if err := b.db.QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("foreign_keys = %d, %v", fk, err)
	}
	if err := b.sqldb.Ping(); err != nil {
		t.Fatal(err)
	}
}

// TestReceiveAbsorbsBusy forces a real SQLITE_BUSY: another connection holds
// the write lock for longer than busy_timeout, then lets go.
func TestReceiveAbsorbsBusy(t *testing.T) {
	saved := busyTimeoutMs
	busyTimeoutMs = 50
	t.Cleanup(func() { busyTimeoutMs = saved })

	b, pat := twoAgents(t)
	if err := b.Subscribe("Sam", "general", "oldest"); err != nil {
		t.Fatal(err)
	}
	if _, err := pat.Send("Pat", SendInput{Channel: "general", Content: "hello"}); err != nil {
		t.Fatal(err)
	}

	dsn, err := SQLiteDSN(b.cfg.DataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	other, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	conn, err := other.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	before := busyRetries.Load()
	// Release the lock once Receive has taken a retry: the contention is
	// observed, not timed. The goroutine ends when the test does.
	stop := make(chan struct{})
	released := make(chan struct{})
	go func() {
		defer close(released)
		for busyRetries.Load() <= before {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
		}
		_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
	}()
	t.Cleanup(func() { close(stop); <-released })
	type recvResult struct {
		r   ReceiveResult
		err error
	}
	done := make(chan recvResult, 1)
	go func() {
		r, err := b.Receive("Sam", ReceiveInput{})
		done <- recvResult{r, err}
	}()
	var res recvResult
	select {
	case res = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Receive did not return within 10s of the lock being held")
	}
	r, err := res.r, res.err
	if err != nil {
		t.Fatalf("Receive: %v", err)
	}
	if len(r.Messages) != 1 || r.Messages[0].Content != "hello" {
		t.Fatalf("messages = %+v", r.Messages)
	}
	if busyRetries.Load() <= before {
		t.Fatal("no retry was taken; the lock was not contended")
	}
}
