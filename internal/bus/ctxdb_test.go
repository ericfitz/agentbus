package bus

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// holdWriteLock takes the database's write lock on a second *sql.DB (never the
// bus's pool) and returns the function that frees it. The cleanup frees it too.
func holdWriteLock(t *testing.T, b *Bus) (release func()) {
	t.Helper()
	dsn, err := SQLiteDSN(b.cfg.DataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	other, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := other.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	var once bool
	release = func() {
		if once {
			return
		}
		once = true
		_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		_ = conn.Close()
		_ = other.Close()
	}
	t.Cleanup(release)
	return release
}

// cancelAfter returns a ctx canceled 50 ms from now: a ctx done before the
// call never reaches the busy handler, so the tests cancel mid-wait.
func cancelAfter(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(d, cancel)
	t.Cleanup(cancel)
	return ctx
}

func wantGaveUp(t *testing.T, err error) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Code != "internal" || !e.Retryable {
		t.Fatalf("err = %v, want a retryable internal *Error", err)
	}
	if !strings.HasPrefix(e.Message, "gave up waiting for the agentbus database: ") || !strings.HasSuffix(e.Message, "; try again") {
		t.Fatalf("message = %q", e.Message)
	}
}

func TestViewBeginEndsWithContext(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	release := holdWriteLock(t, b)
	start := time.Now()
	_, err := b.WithContext(cancelAfter(t, 50*time.Millisecond)).Send(sam, SendInput{Channel: "general", Content: "late"})
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("Send took %v, want under 500ms", d)
	}
	wantGaveUp(t, err)
	release()
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM messages WHERE content='late'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("messages = %d, %v; the canceled send must leave no row", n, err)
	}
}

func TestViewBackgroundStillRetries(t *testing.T) {
	saved := busyTimeoutMs
	busyTimeoutMs = 50
	t.Cleanup(func() { busyTimeoutMs = saved })
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	holdWriteLock(t, b)
	before := busyRetries.Load()
	_, err := b.Send(sam, SendInput{Channel: "general", Content: "x"})
	if err == nil || !strings.Contains(err.Error(), "SQLITE_BUSY") {
		t.Fatalf("err = %v, want SQLITE_BUSY", err)
	}
	if got := busyRetries.Load() - before; got != busyAttempts-1 {
		t.Fatalf("busyRetries grew by %d, want %d", got, busyAttempts-1)
	}
}

func TestViewContextAfterBeginKeepsTx(t *testing.T) {
	b := newTestBus(t)
	ctx, cancel := context.WithCancel(context.Background())
	tx, err := b.WithContext(ctx).db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	time.Sleep(50 * time.Millisecond) // let a bound tx roll back, if it were bound
	if _, err := tx.Exec("INSERT INTO meta(key,value) VALUES('ctxtx','1')"); err != nil {
		t.Fatalf("Exec after cancel: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit after cancel: %v", err)
	}
	var v string
	if err := b.db.QueryRow("SELECT value FROM meta WHERE key='ctxtx'").Scan(&v); err != nil || v != "1" {
		t.Fatalf("row = %q, %v", v, err)
	}
}

func TestViewCanceledBeforeCallReturnsMapped(t *testing.T) {
	b := newTestBus(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	v := b.WithContext(ctx)
	start := time.Now()
	if _, err := v.db.Begin(); err == nil {
		t.Fatal("Begin on a canceled view succeeded")
	} else {
		wantGaveUp(t, err)
	}
	_, err := v.db.Exec("INSERT INTO meta(key,value) VALUES('x','1')")
	wantGaveUp(t, err)
	_, err = v.db.Query("SELECT 1")
	wantGaveUp(t, err)
	if time.Since(start) > 500*time.Millisecond {
		t.Fatal("canceled view calls were not prompt")
	}
}

func TestEmbedSoonDetachesFromView(t *testing.T) {
	srv, _ := recordEmbeddings(t, nil)
	b := newEmbedBus(t, srv.URL)
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "dev", "ordinary")
	// Hold embedMu so Send's own embedSoon no-ops; the view's call is the pass.
	b.embedMu.Lock()
	r, err := b.Send(sam, SendInput{Channel: "dev", Content: "hello"})
	b.embedMu.Unlock() //nolint:staticcheck // SA2001: intentional barrier, not a critical section
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b.WithContext(ctx).embedSoon()
	waitEmbedded(t, b, r.Seq)
	b.waitEmbed()
}

func TestViewStandaloneExecEndsWithContext(t *testing.T) {
	b := newTestBus(t)
	holdWriteLock(t, b)
	start := time.Now()
	err := b.WithContext(cancelAfter(t, 50*time.Millisecond)).PutHookHandoff(goodHandoff())
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("PutHookHandoff took %v, want under 500ms", d)
	}
	wantGaveUp(t, err)
}

func TestOpenContextEndsWithContext(t *testing.T) {
	b := newTestBus(t)
	holdWriteLock(t, b)
	start := time.Now()
	b2, err := OpenContext(cancelAfter(t, 50*time.Millisecond), b.cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("OpenContext took %v, want under 500ms", d)
	}
	if b2 != nil {
		_ = b2.Close()
	}
	wantGaveUp(t, err)
}

func TestViewCloseKeepsSharedDB(t *testing.T) {
	b := newTestBus(t)
	v := b.WithContext(context.Background())
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.sqldb.Ping(); err != nil {
		t.Fatalf("shared db closed by a view's Close: %v", err)
	}
	if _, err := b.Register("Sam", "", "repo", true); err != nil {
		t.Fatalf("base bus unusable after a view's Close: %v", err)
	}
}

func TestViewSharesBusState(t *testing.T) {
	b := newTestBus(t)
	v := b.WithContext(context.Background())
	if v.core != b.core {
		t.Fatal("a view must share the base bus's state")
	}
	defer func() {
		if recover() == nil {
			t.Fatal("WithContext(nil) did not panic")
		}
	}()
	b.WithContext(nil) //nolint:staticcheck // SA1012: the nil is the test
}

func TestWaitErrMapsContextErrors(t *testing.T) {
	for _, in := range []error{
		context.Canceled, context.DeadlineExceeded,
		fmt.Errorf("begin: %w", context.Canceled), fmt.Errorf("x: %w", context.DeadlineExceeded),
	} {
		got := waitErr(in)
		wantGaveUp(t, got)
		want := "context canceled"
		if errors.Is(in, context.DeadlineExceeded) {
			want = "context deadline exceeded"
		}
		if !strings.Contains(got.Error(), want) {
			t.Errorf("%v does not carry %q", got, want)
		}
	}
	if got := waitErr(busyErr); got != error(busyErr) {
		t.Errorf("busy error changed: %v", got)
	}
	if got := waitErr(sql.ErrNoRows); got != sql.ErrNoRows {
		t.Errorf("ErrNoRows changed: %v", got)
	}
	if waitErr(nil) != nil {
		t.Error("nil changed")
	}
}

// The type switch in recordWake and the fixUpBegin seam must treat a view's
// handle like the base bus's.
func TestViewHandleKeepsWakeAndSeams(t *testing.T) {
	b := newTestBus(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	v := b.WithContext(ctx)
	if err := recordWake(v.db, 5, 10); err != nil {
		t.Fatal(err)
	}
	if s, w, err := readWake(b.db); err != nil || s != 5 || w != 10 {
		t.Fatalf("wake = %d,%d, %v; want 5,10", s, w, err)
	}
	saved := fixUpBegin
	t.Cleanup(func() { fixUpBegin = saved })
	var got context.Context
	fixUpBegin = func(d ctxDB) (*sql.Tx, error) { got = d.ctx; return nil, errors.New("stop") }
	_ = v.fixUpAbandoned("Sam", "tasks/work", nil)
	if got != ctx {
		t.Fatalf("fixUpBegin saw ctx %v, want the view's", got)
	}
}

// A ctx already done before a public method starts is mapped like a wait that
// ended mid-call (ruling 6): auth's first statement is a QueryRow.
func TestViewPreCanceledPublicMethodsMapped(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	if _, err := b.CreateChannel(sam, "dev", "ordinary"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	v := b.WithContext(ctx)
	_, err := v.Send(sam, SendInput{Channel: "dev", Content: "hi"})
	wantGaveUp(t, err)
	_, err = v.TaskGet(sam, 1)
	wantGaveUp(t, err)
	_, err = v.ListChannels(sam)
	wantGaveUp(t, err)
}

func TestOpenContextDoneCtxOnExistingDBMapped(t *testing.T) {
	b := newTestBus(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b2, err := OpenContext(ctx, b.cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if b2 != nil {
		_ = b2.Close()
	}
	wantGaveUp(t, err)
}

// ReceiveContext binds its ctx (Design 6): a held write lock plus a cancel
// ends the call promptly with the bare ctx error.
func TestReceiveContextHeldLockCancels(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	holdWriteLock(t, b)
	start := time.Now()
	ctx := cancelAfter(t, 50*time.Millisecond)
	_, err := b.ReceiveContext(ctx, sam, ReceiveInput{WaitSeconds: 5})
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("ReceiveContext took %v, want under 500ms", d)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}
