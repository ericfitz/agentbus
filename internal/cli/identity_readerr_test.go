package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/procs"
)

// breakBus runs stmts on one raw connection with CHECK constraints off, so a
// test can leave the database in a state whose reads fail.
func breakBus(t *testing.T, cfg config.Config, stmts ...string) {
	t.Helper()
	ctx := context.Background()
	conn, err := openRaw(t, cfg).Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	all := append([]string{"PRAGMA ignore_check_constraints=1"}, stmts...)
	for _, q := range all {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// garbleHarness makes name's harness_pid unreadable as an integer, so
// SessionHarness(name) fails its scan while no query by pid matches the row.
func garbleHarness(t *testing.T, cfg config.Config, name string) {
	t.Helper()
	breakBus(t, cfg, "UPDATE sessions SET harness_pid='not-a-pid' WHERE sender='"+name+"'")
}

// closedBus is a bus whose every read fails.
func closedBus(t *testing.T, cfg config.Config) *bus.Bus {
	t.Helper()
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	return b
}

// A failed bus read ends each identity function with no name and an
// ErrIdentityRead: no later rule, no cwd fallback (#90, ADR 0035). A failed
// harness lookup is not a bus read and keeps the cwd rules.
func TestIdentityFunctionsReadErrorGivesNoName(t *testing.T) {
	stranger := procs.Ref{Pid: 300, Start: 3}
	key := "K1"
	type fn func(t *testing.T, cfg config.Config, cwd string) (string, error)
	sessionFor := func(b func(*testing.T, config.Config) *bus.Bus, h procs.Ref, herr error) fn {
		return func(t *testing.T, cfg config.Config, cwd string) (string, error) {
			n, _, err := sessionIdentityFor(b(t, cfg), h, herr, cwd, io.Discard)
			return n, err
		}
	}
	cwdFn := func(b func(*testing.T, config.Config) *bus.Bus, h procs.Ref) fn {
		return func(t *testing.T, cfg config.Config, cwd string) (string, error) {
			n, _, err := cwdIdentity(b(t, cfg), h, nil, cwd, io.Discard)
			return n, err
		}
	}
	hookFn := func(b func(*testing.T, config.Config) *bus.Bus, id string, h procs.Ref) fn {
		return func(t *testing.T, cfg config.Config, cwd string) (string, error) {
			return hookSessionIdentity(b(t, cfg), HookInput{SessionID: id}, h, nil, cwd, io.Discard)
		}
	}
	// live is the bus twoSessions opened before the test broke the database.
	var open *bus.Bus
	live := func(*testing.T, config.Config) *bus.Bus { return open }
	closed := func(t *testing.T, cfg config.Config) *bus.Bus { return closedBus(t, cfg) }
	cases := []struct {
		name    string
		garble  bool // SessionHarness of the cwd name fails its scan
		unbind  bool // the session_bindings table is gone
		run     fn
		wantErr bool
	}{
		{name: "sessionIdentityFor: IdentityForHarness fails", run: sessionFor(closed, stranger, nil), wantErr: true},
		{name: "sessionIdentityFor: cwd SessionHarness fails", garble: true, run: sessionFor(live, stranger, nil), wantErr: true},
		{name: "cwdIdentity: SessionHarness fails", garble: true, run: cwdFn(live, stranger), wantErr: true},
		{name: "hookSessionIdentity keyless: IdentityForHarness fails", run: hookFn(closed, "", stranger), wantErr: true},
		{name: "hookSessionIdentity keyed: SuggestedNameForSessionKey fails", run: hookFn(closed, key, stranger), wantErr: true},
		{name: "hookSessionIdentity keyed: binding read fails", unbind: true, run: hookFn(live, key, stranger), wantErr: true},
		{name: "hookSessionIdentity keyed: cwd SessionHarness fails", garble: true, run: hookFn(live, key, stranger), wantErr: true},
		{name: "sessionIdentityFor: herr is not a bus read", run: func(t *testing.T, cfg config.Config, cwd string) (string, error) {
			n, _, err := sessionIdentityFor(open, procs.Ref{}, procs.ErrGone, cwd, io.Discard)
			return n, err
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var first string
			var cfg config.Config
			var cwd string
			cfg, cwd, first, _, open = twoSessions(t)
			if c.garble {
				garbleHarness(t, cfg, first)
			}
			if c.unbind {
				breakBus(t, cfg, "DROP TABLE session_bindings")
			}
			name, err := c.run(t, cfg, cwd)
			if c.wantErr {
				if name != "" || !errors.Is(err, ErrIdentityRead) {
					t.Fatalf("got %q, %v; want no name and ErrIdentityRead", name, err)
				}
				return
			}
			if err != nil || name != IdentityName(cwd, io.Discard) {
				t.Fatalf("got %q, %v; want the cwd name and no error", name, err)
			}
		})
	}
}

// hookSessionIdentity returns "" and the read error; the caller reports it.
func TestHookSessionIdentityReturnsReadError(t *testing.T) {
	cfg, cwd, _, _, _ := twoSessions(t)
	got, err := hookSessionIdentity(closedBus(t, cfg), HookInput{SessionID: "K1"}, procs.Ref{Pid: 300, Start: 3}, nil, cwd, io.Discard)
	if got != "" || !errors.Is(err, ErrIdentityRead) {
		t.Fatalf("got %q, %v", got, err)
	}
}

// park without -as, from an unregistered session, while the cwd name is live
// under another harness and the bus reads fail: the other session is not
// parked, and the caller is told why (#90).
func TestParkReadErrorDoesNotParkAnotherSession(t *testing.T) {
	cfg, cwd, first, _, b := twoSessions(t)
	setHarness(t, procs.Ref{Pid: 300, Start: 3}, nil)
	spentHookDeadline(t)
	err := Park(cfg, "", cwd, io.Discard, io.Discard)
	if !errors.Is(err, ErrIdentityRead) {
		t.Fatalf("Park = %v, want ErrIdentityRead", err)
	}
	if b.Parked(first) {
		t.Fatalf("%s must not be parked", first)
	}
}

// set-status without -as fails the same way and records nothing.
func TestSetStatusReadErrorWritesNothing(t *testing.T) {
	cfg, cwd, first, _, healthy := twoSessions(t)
	setHarness(t, procs.Ref{Pid: 300, Start: 3}, nil)
	garbleHarness(t, cfg, baseOf(cwd))
	err := SetStatusCmd(cfg, "", cwd, "implementing", "x", "", io.Discard, io.Discard)
	if !errors.Is(err, ErrIdentityRead) {
		t.Fatalf("SetStatusCmd = %v, want ErrIdentityRead", err)
	}
	// Read through the bus handle opened before the database was garbled.
	if hist, _, err := healthy.StatusHistory(first); err != nil || len(hist) != 0 {
		t.Fatalf("status history of %s = %v, %v; want unchanged and empty", first, hist, err)
	}
}

// A failed SuggestedNameForSessionKey read ends the SessionStart bind: no
// handoff is stored under a cwd-derived name.
func TestBindSessionStartReadErrorWritesNoHandoff(t *testing.T) {
	cfg, cwd, _, _, b := twoSessions(t)
	breakBus(t, cfg, "DROP TABLE session_bindings")
	var warn bytes.Buffer
	name, ok := bindSessionStart(b, procs.Ref{Pid: 300, Start: 3}, "K1", cwd, nil, "startup", &warn)
	if ok || name != "" {
		t.Fatalf("bindSessionStart = %q, %v; want not bound", name, ok)
	}
	if !strings.Contains(warn.String(), "could not read the bus") {
		t.Fatalf("warn %q must carry the read error", warn.String())
	}
	if n := handoffCount(t, cfg); n != 0 {
		t.Fatalf("%d handoffs written after a failed read", n)
	}
}

// unpark (UserPromptSubmit) with no valid session key, reads failing: the
// other session stays parked.
func TestUnparkHookReadErrorDoesNotUnparkAnotherSession(t *testing.T) {
	for _, key := range []string{"", "K1"} {
		t.Run("key="+key, func(t *testing.T) {
			cfg, cwd, first, _, b := twoSessions(t)
			if err := b.Park(first); err != nil {
				t.Fatal(err)
			}
			setHarness(t, procs.Ref{Pid: 300, Start: 3}, nil)
			spentHookDeadline(t)
			var warn bytes.Buffer
			UnparkHook(cfg, "", HookInput{SessionID: key, Prompt: "hello"}, cwd, &warn)
			if !b.Parked(first) {
				t.Fatalf("%s must stay parked", first)
			}
			if !strings.Contains(warn.String(), "agentbus: ") || !strings.Contains(warn.String(), "could not read the bus") {
				t.Fatalf("warn = %q, want the read error", warn.String())
			}
		})
	}
}

// WaitIdentitySource with a bus that opens but cannot be read returns no
// name and an ErrIdentityRead. A bus that does not open keeps the cwd
// fallback with no error.
func TestWaitIdentitySourceReadError(t *testing.T) {
	cfg, cwd, _, _, _ := twoSessions(t)
	setHarness(t, procs.Ref{Pid: 300, Start: 3}, nil)
	prev := openWaitBus
	t.Cleanup(func() { openWaitBus = prev })
	openWaitBus = func(c config.Config, _ *slog.Logger) (*bus.Bus, error) { return closedBus(t, c), nil }
	// The deferred Close on an already closed bus is harmless.
	name, src, err := WaitIdentitySource(cfg, cwd, io.Discard)
	if name != "" || src != "" || !errors.Is(err, ErrIdentityRead) {
		t.Fatalf("got %q, %q, %v; want no name and ErrIdentityRead", name, src, err)
	}
	openWaitBus = func(config.Config, *slog.Logger) (*bus.Bus, error) { return nil, errors.New("refused") }
	name, src, err = WaitIdentitySource(cfg, cwd, io.Discard)
	if err != nil || name != IdentityName(cwd, io.Discard) || src != SourceCwd {
		t.Fatalf("open failure: got %q, %q, %v; want the cwd name", name, src, err)
	}
}
