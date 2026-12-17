package mcpserver

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/codexwake"
	"github.com/ericfitz/agentbus/internal/codexwake/fakecodex"
	"github.com/ericfitz/agentbus/internal/codexwake/fakedaemon"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/procs"
)

// uTable is a procs.Table over pid -> start time; a missing pid is gone.
type uTable map[int]int64

func (uTable) Parent(int) (int, error)  { return 0, procs.ErrGone }
func (uTable) Comm(int) (string, error) { return "", procs.ErrGone }
func (t uTable) StartTime(pid int) (int64, error) {
	s, ok := t[pid]
	if !ok {
		return 0, procs.ErrGone
	}
	return s, nil
}

// uQ is the Queuer double for the outliving waker. It does not touch the
// daemon: the waker never reads the thread again after a fire.
type uQ struct {
	mu    sync.Mutex
	calls []wakeCall
	fn    func(n int) (codexwake.Result, error) // nil: queued, confirmed
}

func (q *uQ) Queue(_ context.Context, thread, text string) (codexwake.Result, error) {
	q.mu.Lock()
	n := len(q.calls)
	q.calls = append(q.calls, wakeCall{thread, text})
	q.mu.Unlock()
	if q.fn != nil {
		return q.fn(n)
	}
	return codexwake.Result{Outcome: codexwake.OutcomeQueued, Confirmed: true}, nil
}

func (q *uQ) count() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.calls)
}

func (q *uQ) call(i int) wakeCall {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.calls[i]
}

const (
	uKey2 = "00000000-0000-7000-8000-000000000002"
	// uWake is the wake text for one DM to Sam.
	uWake = "Agentbus: 1 new message(s) for Sam. Call receive (ack the previous batch) and handle what concerns you."
)

var uBase = time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)

// uTarget is one Codex identity: its owner handle, name and thread.
type uTarget struct {
	name, key string
	b         *bus.Bus
}

// uEnv is the outliving waker's rig: a fake daemon, an owner handle per
// identity, a peer (Kim), a holder handle and one waker on the holder.
type uEnv struct {
	t      *testing.T
	cfg    config.Config
	d      *fakedaemon.Daemon
	sam    *uTarget
	peer   *bus.Bus
	holder *bus.Bus
	q      *uQ
	logs   *wakeLog
	table  uTable
	now    atomic.Int64 // Unix ms, the clock of every handle
	w      *unloadedWaker
	// onSleep runs inside the waker's settle sleep.
	onSleep func()
	sleeps  atomic.Int64
}

func (e *uEnv) clock() time.Time { return time.UnixMilli(e.now.Load()).UTC() }

func (e *uEnv) advance(d time.Duration) { e.now.Add(d.Milliseconds()) }

func (e *uEnv) open() *bus.Bus {
	e.t.Helper()
	b, err := bus.Open(e.cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		e.t.Fatal(err)
	}
	b.Now = e.clock
	e.t.Cleanup(func() { _ = b.Close() })
	return b
}

func newUnloaded(t *testing.T, mod func(*unloadedTiming)) *uEnv {
	t.Helper()
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.StatusStaleMinutes = 0
	e := &uEnv{t: t, cfg: cfg, d: fakedaemon.Start(t), q: &uQ{}, logs: &wakeLog{},
		table: uTable{500: 50}}
	e.now.Store(uBase.UnixMilli())
	e.peer = e.open()
	if _, err := e.peer.Register("Kim", "", "", false); err != nil {
		t.Fatal(err)
	}
	e.holder = e.open()
	tm := defaultUnloadedTiming()
	if mod != nil {
		mod(&tm)
	}
	e.sam = e.addTarget("Sam", wakeKey1)
	e.w = e.waker(e.holder, tm)
	return e
}

func (e *uEnv) waker(holder *bus.Bus, tm unloadedTiming) *unloadedWaker {
	return &unloadedWaker{
		b: holder, cfg: e.cfg, log: slog.New(e.logs), q: e.q, socket: e.d.SocketPath(), t: tm, table: e.table,
		sleep: func(context.Context, time.Duration) error {
			e.sleeps.Add(1)
			if e.onSleep != nil {
				e.onSleep()
			}
			return nil
		},
		flags: map[string]bool{},
	}
}

// addTarget registers name on its own handle under key as a Codex identity,
// makes the thread loaded and idle in the daemon, and arms the row.
func (e *uEnv) addTarget(name, key string) *uTarget {
	e.t.Helper()
	tg := &uTarget{name: name, key: key, b: e.open()}
	tg.b.SetHarness(procs.Ref{Pid: 500, Start: 50})
	e.register(tg, key)
	e.d.AddThread(key, "idle")
	if err := tg.b.ArmCodexWakeTarget(name, key, e.d.SocketPath()); err != nil {
		e.t.Fatal(err)
	}
	return tg
}

func (e *uEnv) register(tg *uTarget, key string) {
	e.t.Helper()
	if _, err := tg.b.RegisterSession(bus.RegisterOptions{Name: tg.name, Context: "repo", Resume: true,
		SessionKey: key, Harness: codexClientName}); err != nil {
		e.t.Fatal(err)
	}
}

// quitTarget ends the owner's sessions and unloads the thread.
func (e *uEnv) quitTarget(tg *uTarget) {
	e.t.Helper()
	if err := tg.b.EndSessions(); err != nil {
		e.t.Fatal(err)
	}
	if err := e.d.RemoveThread(tg.key); err != nil {
		e.t.Fatal(err)
	}
}

func (e *uEnv) quit() { e.t.Helper(); e.quitTarget(e.sam) }

func (e *uEnv) dm(to string) {
	e.t.Helper()
	if _, err := e.peer.Send("Kim", bus.SendInput{Channel: bus.DMChannel(to), Content: "hello"}); err != nil {
		e.t.Fatal(err)
	}
}

// ready is the baseline: the owner quit and a DM waits.
func (e *uEnv) ready() { e.t.Helper(); e.quit(); e.dm("Sam") }

func (e *uEnv) pass() (int, string) {
	e.t.Helper()
	return e.w.pass(context.Background(), func() bool { return true })
}

// mustPass runs a pass and fails unless it fired want commands and kept on.
func (e *uEnv) mustPass(want int) {
	e.t.Helper()
	n, off := e.pass()
	if n != want || off != "" {
		e.t.Fatalf("pass fired %d (off %q), want %d; logs:\n%s", n, off, want, e.logs.all())
	}
}

func (e *uEnv) row(name string) bus.CodexWakeTarget {
	e.t.Helper()
	r, ok, err := e.holder.CodexWakeTargetFor(name)
	if err != nil || !ok {
		e.t.Fatalf("row %s: %v %v", name, ok, err)
	}
	return r
}

func (e *uEnv) samRow() bus.CodexWakeTarget { e.t.Helper(); return e.row("Sam") }

func TestUnloadedOneDMOneCommand(t *testing.T) {
	e := newUnloaded(t, nil)
	e.ready()
	e.mustPass(1)
	if e.q.count() != 1 {
		t.Fatalf("calls = %d", e.q.count())
	}
	if c := e.q.call(0); c.thread != wakeKey1 || c.text != uWake {
		t.Fatalf("call = %+v", c)
	}
	r := e.samRow()
	if r.LastWakeAt != e.now.Load() || r.HeadlessWakes != 1 || r.WakesUnanswered != 1 || r.FailedWakes != 0 {
		t.Fatalf("row = %+v", r)
	}
	if e.logs.count("codex unloaded wake queued") != 1 {
		t.Fatalf("logs:\n%s", e.logs.all())
	}
	// A second run at the same instant fires nothing.
	e.mustPass(0)
	if e.q.count() != 1 || e.samRow() != r {
		t.Fatalf("second run changed something: %d calls, row %+v", e.q.count(), e.samRow())
	}
}

func TestUnloadedEachRuleFailingAloneGivesNoCommand(t *testing.T) {
	armedAt := func(e *uEnv, sock string) {
		if err := e.sam.b.ArmCodexWakeTarget("Sam", wakeKey1, sock); err != nil {
			e.t.Fatal(err)
		}
	}
	handoff := func(e *uEnv, h procs.Ref) {
		if err := e.holder.PutHookHandoff(bus.HookHandoff{SessionKey: wakeKey1, AuthorizedRoot: e.t.TempDir(), SuggestedName: "Sam", Harness: h}); err != nil {
			e.t.Fatal(err)
		}
	}
	claims := func(e *uEnv, n int) {
		for range n {
			ok, err := e.holder.ClaimCodexWake(e.samRow(), 1000, 1000)
			if err != nil || !ok {
				e.t.Fatalf("claim: %v %v", ok, err)
			}
			e.advance(time.Second)
		}
	}
	cases := []struct {
		name             string
		pre              func(e *uEnv) // the owner is live
		skipQuit, skipDM bool
		post             func(e *uEnv) // the owner quit and the DM waits
		noConn           bool          // no daemon connection may be opened
	}{
		// Rule 2.
		{name: "rule 2: off", noConn: true, post: func(e *uEnv) {
			for range 3 {
				if _, err := e.holder.NoteCodexWakeResult("Sam", wakeKey1, true); err != nil {
					e.t.Fatal(err)
				}
			}
		}},
		{name: "rule 2: another socket", noConn: true, pre: func(e *uEnv) { armedAt(e, filepath.Join(e.t.TempDir(), "other.sock")) }},
		// Rule 3.
		{name: "rule 3: the owner did not quit", noConn: true, skipQuit: true},
		// Rule 4.
		{name: "rule 4: listed and active", post: func(e *uEnv) { e.d.AddThread(wakeKey1, "active") }},
		{name: "rule 4: listed and systemError", post: func(e *uEnv) { e.d.AddThread(wakeKey1, "systemError") }},
		{name: "rule 4: listed and weird", post: func(e *uEnv) { e.d.AddThread(wakeKey1, "weird") }},
		{name: "rule 4: listed and notLoaded", post: func(e *uEnv) { e.d.AddThread(wakeKey1, "notLoaded") }},
		{name: "rule 4: unlisted but idle", post: func(e *uEnv) { e.d.AddThread(wakeKey1, "idle"); e.d.Unlist(wakeKey1) }},
		{name: "rule 4: thread unknown to the daemon", post: func(e *uEnv) {
			e.d.FailRead(&fakedaemon.RPCError{Code: -32600, Message: "thread not found"})
		}},
		{name: "rule 4: idle then active across the settle", post: func(e *uEnv) {
			e.d.AddThread(wakeKey1, "idle")
			e.onSleep = func() { setStatus(e.t, e.d, wakeKey1, "active") }
		}},
		{name: "rule 4: unloaded, handoff from another live process", post: func(e *uEnv) {
			e.table[700] = 70
			handoff(e, procs.Ref{Pid: 700, Start: 70})
		}},
		{name: "rule 4: unloaded, stale daemon pid and a handoff from the new daemon", post: func(e *uEnv) {
			delete(e.table, 500)
			e.table[800] = 80
			handoff(e, procs.Ref{Pid: 800, Start: 80})
		}},
		// Rule 5.
		{name: "rule 5: no message", noConn: true, skipDM: true},
		{name: "rule 5: a channel message only", noConn: true, skipDM: true,
			pre: func(e *uEnv) {
				if _, err := e.peer.CreateChannel("Kim", "general", "ordinary"); err != nil {
					e.t.Fatal(err)
				}
				if err := e.sam.b.Subscribe("Sam", "general", "now"); err != nil {
					e.t.Fatal(err)
				}
				if _, err := e.peer.Send("Kim", bus.SendInput{Channel: "general", Content: "hi"}); err != nil {
					e.t.Fatal(err)
				}
			}},
		{name: "rule 5: Sam's own message", noConn: true, skipDM: true,
			pre: func(e *uEnv) {
				if _, err := e.sam.b.Send("Sam", bus.SendInput{Channel: bus.DMChannel("Kim"), Content: "x"}); err != nil {
					e.t.Fatal(err)
				}
			}},
		{name: "rule 5: a coordinator DM only", noConn: true, skipDM: true,
			pre: func(e *uEnv) {
				if _, _, err := e.holder.StartDrain("1"); err != nil {
					e.t.Fatal(err)
				}
				if _, _, err := e.holder.CancelDrain(); err != nil {
					e.t.Fatal(err)
				}
			}},
		{name: "rule 5: a DM in an unacked batch", noConn: true, skipDM: true,
			pre: func(e *uEnv) {
				e.dm("Sam")
				if res, err := e.sam.b.Receive("Sam", bus.ReceiveInput{}); err != nil || len(res.Messages) != 1 {
					e.t.Fatalf("%+v %v", res, err)
				}
			}},
		// Rule 7.
		{name: "rule 7: headless_wakes at the cap", noConn: true, post: func(e *uEnv) {
			for range 3 {
				if err := e.holder.CountCodexBridgeWake("Sam"); err != nil {
					e.t.Fatal(err)
				}
			}
		}},
		{name: "rule 7: wakes_unanswered at the cap", noConn: true, post: func(e *uEnv) {
			claims(e, 3)
			if err := e.sam.b.NoteHumanTurn("Sam"); err != nil {
				e.t.Fatal(err)
			}
			if !e.holder.TakeCodexHumanTurn("Sam") {
				e.t.Fatal("no marker")
			}
			e.advance(time.Hour)
			if r := e.samRow(); r.HeadlessWakes != 0 || r.WakesUnanswered != 3 {
				e.t.Fatalf("setup: %+v", r)
			}
		}},
		{name: "rule 7: last wake 89 s ago", noConn: true, post: func(e *uEnv) {
			claims(e, 1)
			e.advance(89*time.Second - time.Second)
		}},
		// Rule 8.
		{name: "rule 8: draining", noConn: true, post: func(e *uEnv) {
			if _, _, err := e.holder.StartDrain("1"); err != nil {
				e.t.Fatal(err)
			}
			if st, _ := e.holder.DrainStatus(); st.Phase != bus.DrainDraining {
				e.t.Fatalf("setup: phase %q", st.Phase)
			}
		}},
		{name: "rule 8: a drain starts during the settle", post: func(e *uEnv) {
			e.onSleep = func() {
				if _, _, err := e.holder.StartDrain("1"); err != nil {
					e.t.Error(err)
				}
			}
		}},
		{name: "rule 8: final", noConn: true, post: func(e *uEnv) {
			if _, _, err := e.holder.StartDrain("1"); err != nil {
				e.t.Fatal(err)
			}
			if st, err := e.holder.ForceDrain(); err != nil || st.Phase != bus.DrainFinal {
				e.t.Fatalf("setup: %+v %v", st, err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newUnloaded(t, nil)
			if tc.pre != nil {
				tc.pre(e)
			}
			if !tc.skipQuit {
				e.quit()
			}
			if !tc.skipDM {
				e.dm("Sam")
			}
			if tc.post != nil {
				tc.post(e)
			}
			before := e.samRow()
			e.mustPass(0)
			if e.q.count() != 0 {
				t.Fatalf("a command ran: %+v", e.q.call(0))
			}
			if after := e.samRow(); after != before {
				t.Fatalf("a claim changed the row: before %+v, after %+v", before, after)
			}
			if tc.noConn && e.d.Connections() != 0 {
				t.Fatalf("a daemon connection was opened (%d)", e.d.Connections())
			}
		})
	}
}

// Rule 2: a session key that is a valid session key but not a Codex thread id.
func TestUnloadedKeyThatIsNotAThreadIDGivesNoCommand(t *testing.T) {
	e := newUnloaded(t, nil)
	pat := e.addTarget("Pat", "not-a-uuid")
	e.quitTarget(pat)
	e.quitTarget(e.sam)
	e.dm("Pat")
	before := e.row("Pat")
	e.mustPass(0)
	if e.q.count() != 0 || e.row("Pat") != before || e.d.Connections() != 0 {
		t.Fatalf("calls %d, conns %d", e.q.count(), e.d.Connections())
	}
}

func TestUnloadedRule4Fires(t *testing.T) {
	put := func(e *uEnv, h procs.Ref) {
		if err := e.holder.PutHookHandoff(bus.HookHandoff{SessionKey: wakeKey1, AuthorizedRoot: e.t.TempDir(), SuggestedName: "Sam", Harness: h}); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name string
		post func(e *uEnv)
	}{
		{"listed and idle with no session row, handoff from another live process", func(e *uEnv) {
			e.d.AddThread(wakeKey1, "idle")
			e.table[700] = 70
			put(e, procs.Ref{Pid: 700, Start: 70})
		}},
		{"unloaded, handoff from the row's daemon", func(e *uEnv) { put(e, procs.Ref{Pid: 500, Start: 50}) }},
		{"unloaded, handoff from a dead process", func(e *uEnv) { put(e, procs.Ref{Pid: 700, Start: 70}) }},
		{"unloaded, no handoff", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newUnloaded(t, nil)
			e.ready()
			if tc.post != nil {
				tc.post(e)
			}
			e.mustPass(1)
			if e.q.count() != 1 {
				t.Fatalf("calls = %d", e.q.count())
			}
			if e.sleeps.Load() != 1 {
				t.Fatalf("settle sleeps = %d, want 1", e.sleeps.Load())
			}
		})
	}
}

// Rule 6 was dropped: an old human_seen_at never blocks.
func TestUnloadedOldHumanSeenAtDoesNotBlock(t *testing.T) {
	e := newUnloaded(t, nil)
	e.ready()
	e.advance(30 * 24 * time.Hour)
	e.mustPass(1)
}

func TestUnloadedLoopGuardStopsAndReceiveRestarts(t *testing.T) {
	e := newUnloaded(t, func(tm *unloadedTiming) { tm.MaxHeadless = 1000 })
	e.ready()
	for i := range 3 {
		e.mustPass(1)
		if e.q.count() != i+1 {
			t.Fatalf("after pass %d: %d commands", i+1, e.q.count())
		}
		e.advance(90 * time.Second)
	}
	for range 2 {
		e.mustPass(0)
		e.advance(90 * time.Second)
	}
	if e.q.count() != 3 {
		t.Fatalf("commands = %d, want 3", e.q.count())
	}
	if n := e.logs.count("waiting for the agent to receive"); n != 1 {
		t.Fatalf("loop guard logged %d times, want 1; logs:\n%s", n, e.logs.all())
	}
	if err := e.holder.NoteCodexWakeReceive("Sam"); err != nil {
		t.Fatal(err)
	}
	e.mustPass(1)
	if e.q.count() != 4 {
		t.Fatalf("commands = %d, want 4", e.q.count())
	}
}

func TestUnloadedExitZeroWithoutATurnIsBoundedByLoopGuard(t *testing.T) {
	refused := func(n int) (codexwake.Result, error) {
		return codexwake.Result{
			Outcome: codexwake.OutcomeQueued, ExitCode: 0, Confirmed: true,
			Stdout: "Queued message abc\nWarning: message was queued, but could not resume thread " + wakeKey1 +
				": thread/resume failed: thread " + wakeKey1 + " already has an active writer (code -32600)",
		}, nil
	}
	threeThenStop := func(e *uEnv) {
		for i := range 3 {
			e.mustPass(1)
			if e.q.count() != i+1 {
				t.Fatalf("after pass %d: %d commands", i+1, e.q.count())
			}
			e.advance(90 * time.Second)
		}
		for range 4 {
			e.mustPass(0)
			e.advance(24 * time.Hour)
		}
		if e.q.count() != 3 {
			t.Fatalf("commands = %d, want 3", e.q.count())
		}
	}
	t.Run("raised headless cap: a receive allows one more", func(t *testing.T) {
		e := newUnloaded(t, func(tm *unloadedTiming) { tm.MaxHeadless = 1000 })
		e.q.fn = refused
		e.ready()
		threeThenStop(e)
		if err := e.holder.NoteCodexWakeReceive("Sam"); err != nil {
			t.Fatal(err)
		}
		e.mustPass(1)
	})
	t.Run("default caps: only a human turn restarts it", func(t *testing.T) {
		e := newUnloaded(t, nil)
		e.q.fn = refused
		e.ready()
		threeThenStop(e)
		if err := e.holder.NoteCodexWakeReceive("Sam"); err != nil {
			t.Fatal(err)
		}
		e.mustPass(0) // headless_wakes is still 3
		if err := e.sam.b.NoteHumanTurn("Sam"); err != nil {
			t.Fatal(err)
		}
		e.mustPass(1)
	})
}

func TestUnloadedCapSharedWithBridge(t *testing.T) {
	e := newUnloaded(t, nil)
	e.ready()
	for range 2 {
		if err := e.holder.CountCodexBridgeWake("Sam"); err != nil {
			t.Fatal(err)
		}
	}
	e.mustPass(1)
	e.advance(90 * time.Second)
	e.mustPass(0)
	if r := e.samRow(); r.HeadlessWakes != 3 || e.q.count() != 1 {
		t.Fatalf("row %+v, %d commands", r, e.q.count())
	}
}

func TestUnloadedPromptQuitThenDM(t *testing.T) {
	setup := func(t *testing.T) *uEnv {
		e := newUnloaded(t, nil)
		for range 3 {
			if err := e.holder.CountCodexBridgeWake("Sam"); err != nil {
				t.Fatal(err)
			}
		}
		return e
	}
	t.Run("with the marker", func(t *testing.T) {
		e := setup(t)
		if err := e.sam.b.NoteHumanTurn("Sam"); err != nil {
			t.Fatal(err)
		}
		marked := e.now.Load()
		e.quit()
		e.advance(10 * time.Second)
		e.dm("Sam")
		e.mustPass(1)
		r := e.samRow()
		if r.HeadlessWakes != 1 || r.HumanSeenAt != marked {
			t.Fatalf("row %+v, marker at %d", r, marked)
		}
	})
	t.Run("without the marker", func(t *testing.T) {
		e := setup(t)
		e.ready()
		e.mustPass(0)
	})
}

func TestUnloadedThreeFailuresSetOff(t *testing.T) {
	e := newUnloaded(t, func(tm *unloadedTiming) { tm.MaxHeadless, tm.MaxUnanswered = 1000, 1000 })
	e.q.fn = func(int) (codexwake.Result, error) {
		return codexwake.Result{Outcome: codexwake.OutcomeFailed, ExitCode: 1, Stderr: "boom"}, nil
	}
	e.ready()
	for i := range 3 {
		e.mustPass(1)
		if e.q.count() != i+1 {
			t.Fatalf("after pass %d: %d commands", i+1, e.q.count())
		}
		e.advance(90 * time.Second)
	}
	r := e.samRow()
	if !r.Off || r.FailedWakes != 3 || r.HeadlessWakes != 3 || r.WakesUnanswered != 3 {
		t.Fatalf("row %+v", r)
	}
	if n := e.logs.count("off for this identity"); n != 1 {
		t.Fatalf("off logged %d times; logs:\n%s", n, e.logs.all())
	}
	e.mustPass(0)
	if err := e.holder.NoteCodexWakeReceive("Sam"); err != nil {
		t.Fatal(err)
	}
	e.advance(90 * time.Second)
	e.mustPass(0)
	if e.q.count() != 3 {
		t.Fatalf("commands = %d, want 3", e.q.count())
	}
	// The next bridge: the owner registers again and arms.
	e.q.fn = nil
	before := e.samRow()
	e.register(e.sam, wakeKey1)
	if err := e.sam.b.ArmCodexWakeTarget("Sam", wakeKey1, e.d.SocketPath()); err != nil {
		t.Fatal(err)
	}
	after := e.samRow()
	if after.Off || after.FailedWakes != 0 || after.HeadlessWakes != before.HeadlessWakes || after.WakesUnanswered != before.WakesUnanswered {
		t.Fatalf("arm: before %+v, after %+v", before, after)
	}
	e.quit()
	e.mustPass(1)
	if e.q.count() != 4 {
		t.Fatalf("commands = %d, want 4", e.q.count())
	}
}

func TestUnloadedRejectedReturnsOff(t *testing.T) {
	e := newUnloaded(t, nil)
	e.q.fn = func(int) (codexwake.Result, error) {
		return codexwake.Result{Outcome: codexwake.OutcomeRejected, ExitCode: 2, Stderr: "usage"}, nil
	}
	e.ready()
	n, off := e.pass()
	if n != 1 || off != "codex queue rejected the arguments" {
		t.Fatalf("pass = %d, %q", n, off)
	}
	if r := e.samRow(); r.FailedWakes != 0 || r.Off {
		t.Fatalf("a rejection must not mark the row: %+v", r)
	}
}

func TestUnloadedUnknownOutcomeCountsAndIsNotRetried(t *testing.T) {
	e := newUnloaded(t, nil)
	e.q.fn = func(int) (codexwake.Result, error) {
		return codexwake.Result{Outcome: codexwake.OutcomeUnknown, ExitCode: -1}, nil
	}
	e.ready()
	e.mustPass(1)
	r := e.samRow()
	if r.HeadlessWakes != 1 || r.WakesUnanswered != 1 || r.FailedWakes != 0 || r.Off {
		t.Fatalf("row %+v", r)
	}
	if e.logs.count("result unknown") != 1 {
		t.Fatalf("logs:\n%s", e.logs.all())
	}
	e.advance(89 * time.Second)
	e.mustPass(0)
	if e.q.count() != 1 {
		t.Fatalf("commands = %d", e.q.count())
	}
}

func TestUnloadedRefusedInputRecordsNothingMore(t *testing.T) {
	e := newUnloaded(t, nil)
	e.q.fn = func(int) (codexwake.Result, error) { return codexwake.Result{}, codexwake.ErrInvalidText }
	e.ready()
	e.mustPass(1)
	r := e.samRow()
	if r.HeadlessWakes != 1 || r.FailedWakes != 0 || r.Off {
		t.Fatalf("row %+v", r)
	}
}

func TestUnloadedHolderKilledAfterUpdate(t *testing.T) {
	e := newUnloaded(t, nil)
	e.ready()
	// The dead holder's claim: counted, no command.
	if ok, err := e.holder.ClaimCodexWake(e.samRow(), 3, 3); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	next := e.waker(e.open(), defaultUnloadedTiming())
	run := func() int {
		n, off := next.pass(context.Background(), func() bool { return true })
		if off != "" {
			t.Fatalf("off %q", off)
		}
		return n
	}
	e.advance(89 * time.Second)
	if n := run(); n != 0 || e.q.count() != 0 {
		t.Fatalf("inside the grace: %d fired, %d commands", n, e.q.count())
	}
	e.advance(time.Second)
	if n := run(); n != 1 || e.q.count() != 1 {
		t.Fatalf("after the grace: %d fired, %d commands", n, e.q.count())
	}
}

func TestUnloadedConnectionOnlyWithQualifyingMessage(t *testing.T) {
	e := newUnloaded(t, nil)
	e.quit()
	e.mustPass(0)
	if e.d.Connections() != 0 {
		t.Fatalf("connections = %d with no message", e.d.Connections())
	}
	e.dm("Sam")
	e.mustPass(1)
	if e.d.Connections() != 1 {
		t.Fatalf("connections = %d, want 1", e.d.Connections())
	}
	eventually(t, "the connection to close", func() bool { return e.d.Open() == 0 })
}

func TestUnloadedSendsOnlyReadMethods(t *testing.T) {
	e := newUnloaded(t, nil)
	e.ready()
	e.mustPass(1)
	allowed := []string{"initialize", "initialized", "thread/loaded/list", "thread/read"}
	got := e.d.Methods()
	for _, m := range got {
		if !slices.Contains(allowed, m) {
			t.Fatalf("method %q sent; all: %v", m, got)
		}
	}
	for _, m := range []string{"thread/loaded/list", "thread/read"} {
		if !slices.Contains(got, m) {
			t.Fatalf("%q never sent; all: %v", m, got)
		}
	}
	if len(e.d.Replies()) != 0 {
		t.Fatalf("the waker answered the server: %v", e.d.Replies())
	}
}

func TestUnloadedTwoTargets(t *testing.T) {
	e := newUnloaded(t, nil)
	pat := e.addTarget("Pat", uKey2)
	e.quitTarget(e.sam)
	e.quitTarget(pat)
	e.dm("Sam")
	e.dm("Pat")
	// One blocked target does not stop the other. Pat sorts before Sam.
	e.d.AddThread(uKey2, "active")
	e.mustPass(1)
	if e.q.count() != 1 || e.q.call(0).thread != wakeKey1 {
		t.Fatalf("calls: %d, first %+v", e.q.count(), e.q.call(0))
	}
	// hold false ends the pass.
	e.d.AddThread(uKey2, "idle")
	if err := e.d.RemoveThread(uKey2); err != nil {
		t.Fatal(err)
	}
	e.advance(time.Hour)
	if err := e.holder.NoteCodexWakeReceive("Sam"); err != nil {
		t.Fatal(err)
	}
	asked := 0
	n, off := e.w.pass(context.Background(), func() bool { asked++; return asked == 1 })
	if n != 1 || off != "" || e.q.count() != 2 || e.q.call(1).thread != uKey2 {
		t.Fatalf("hold: fired %d, %d commands, asked %d", n, e.q.count(), asked)
	}
	if asked != 2 {
		t.Fatalf("hold asked %d times, want 2", asked)
	}
}

func TestUnloadedDaemonUnreachable(t *testing.T) {
	e := newUnloaded(t, nil)
	e.ready()
	e.d.Stop()
	before := e.samRow()
	e.mustPass(0)
	e.advance(unloadedBackoffMax)
	e.mustPass(0)
	if e.q.count() != 0 || e.samRow() != before {
		t.Fatalf("a claim or command happened: %d, %+v", e.q.count(), e.samRow())
	}
	if n := e.logs.count("unreachable"); n != 1 {
		t.Fatalf("unreachable logged %d times; logs:\n%s", n, e.logs.all())
	}
}

// A result from a fire must not land on a row that was re-armed under another
// thread while the command ran.
func TestUnloadedResultIgnoredWhenRowRearmedUnderAnotherThread(t *testing.T) {
	e := newUnloaded(t, nil)
	e.ready()
	e.q.fn = func(int) (codexwake.Result, error) {
		// The agent comes back under another thread while the command runs.
		e.register(e.sam, uKey2)
		if err := e.sam.b.ArmCodexWakeTarget("Sam", uKey2, e.d.SocketPath()); err != nil {
			t.Error(err)
		}
		return codexwake.Result{Outcome: codexwake.OutcomeFailed, ExitCode: 1}, nil
	}
	e.mustPass(1)
	r := e.samRow()
	if r.ThreadID != uKey2 || r.FailedWakes != 0 || r.Off {
		t.Fatalf("the old fire's result landed on the new row: %+v", r)
	}
}

// ---- the loop, probes and lease (Task 7) ----

// uSeams are the probe seams of one test: how often each ran, and what they
// return.
type uSeams struct {
	lookups, finds   atomic.Int64
	sockErr, findErr error
}

// seams installs the probe seams for e's daemon. With realFind the default
// wakeFindCodex stays (the test installs fakecodex on PATH).
func (e *uEnv) seams(realFind bool) *uSeams {
	e.t.Helper()
	s := &uSeams{}
	oldGOOS, oldSock, oldFind, oldTiming := wakeGOOS, wakeSocketPath, wakeFindCodex, unloadedTimingFor
	e.t.Cleanup(func() {
		wakeGOOS, wakeSocketPath, wakeFindCodex, unloadedTimingFor = oldGOOS, oldSock, oldFind, oldTiming
	})
	wakeGOOS = "linux"
	wakeSocketPath = func(context.Context) (string, error) {
		s.lookups.Add(1)
		if s.sockErr != nil {
			return "", s.sockErr
		}
		return e.d.SocketPath(), nil
	}
	if !realFind {
		wakeFindCodex = func(context.Context) (codexwake.Queuer, error) {
			s.finds.Add(1)
			if s.findErr != nil {
				return nil, s.findErr
			}
			return e.q, nil
		}
	}
	return s
}

// loopWaker is a waker on holder that has run no probe yet, so tick resolves
// the socket and the Queuer through the seams.
func (e *uEnv) loopWaker(holder *bus.Bus) *unloadedWaker {
	w := e.waker(holder, e.w.t)
	w.socket, w.q = "", nil
	return w
}

func (e *uEnv) tick(w *unloadedWaker) string {
	e.t.Helper()
	return w.tick(context.Background())
}

func TestUnloadedOffByDefault(t *testing.T) {
	for _, tc := range []struct {
		name string
		mod  func(*config.Config)
		goos string
	}{
		{"default config", func(c *config.Config) { c.CodexWake, c.CodexWakeUnloaded = true, false }, "linux"},
		{"codex_wake false", func(c *config.Config) { c.CodexWake = false; c.CodexWakeUnloaded = true }, "linux"},
		{"windows", func(c *config.Config) { c.CodexWakeUnloaded = true }, "windows"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fk := fakecodex.Install(t)
			t.Setenv("PATH", fk.Dir())
			t.Setenv("CODEX_HOME", t.TempDir())
			e := newUnloaded(t, nil)
			s := e.seams(true)
			wakeGOOS = tc.goos
			unloadedTimingFor = func() unloadedTiming {
				tm := defaultUnloadedTiming()
				tm.Poll = 2 * time.Millisecond
				return tm
			}
			cfg := e.cfg
			tc.mod(&cfg)
			e.ready()
			stop := StartUnloadedWaker(context.Background(), e.holder, cfg, slog.New(e.logs))
			steady(t, "nothing happening", func() bool { return s.lookups.Load() == 0 })
			stop()
			stop() // idempotent
			if len(fk.Calls()) != 0 {
				t.Fatalf("codex was called: %q", fk.Calls())
			}
			if e.d.Connections() != 0 {
				t.Fatalf("daemon connections = %d", e.d.Connections())
			}
			if e.holder.HoldsCodexWakeLease() {
				t.Fatal("the lease is held")
			}
			if e.logs.count("codex unloaded") != 0 || e.logs.all() != "" {
				t.Fatalf("log lines:\n%s", e.logs.all())
			}
		})
	}
}

func TestUnloadedProbeFailureDoesNotCompete(t *testing.T) {
	e := newUnloaded(t, nil)
	s := e.seams(false)
	s.sockErr = codexwake.ErrNoSocket
	w := e.loopWaker(e.holder)
	if off := e.tick(w); off != "" {
		t.Fatalf("off %q", off)
	}
	if e.holder.HoldsCodexWakeLease() || s.lookups.Load() != 1 || e.logs.count(`codex unloaded wake off reason="no daemon socket"`) != 1 {
		t.Fatalf("lookups %d; logs:\n%s", s.lookups.Load(), e.logs.all())
	}
	e.tick(w) // the same instant: nothing probed
	e.advance(59 * time.Second)
	e.tick(w)
	if s.lookups.Load() != 1 {
		t.Fatalf("lookups = %d before the retry is due", s.lookups.Load())
	}
	e.advance(time.Second) // 60 s on, still no socket: one probe, no second line
	e.tick(w)
	if s.lookups.Load() != 2 || e.logs.count("codex unloaded wake off") != 1 {
		t.Fatalf("lookups %d; logs:\n%s", s.lookups.Load(), e.logs.all())
	}
	s.sockErr = nil
	e.advance(60 * time.Second)
	e.tick(w)
	if !e.holder.HoldsCodexWakeLease() {
		t.Fatalf("not holding after the probes passed; logs:\n%s", e.logs.all())
	}
}

func TestUnloadedProbeReasons(t *testing.T) {
	for _, tc := range []struct {
		name       string
		sock, find error
		want       string
	}{
		{name: "no socket", sock: codexwake.ErrNoSocket, want: "no daemon socket"},
		{name: "other socket error", sock: errors.New("boom"), want: "no daemon socket"},
		{name: "codex missing", find: codexwake.ErrCodexNotFound, want: "codex not found"},
		{name: "queue unsupported", find: codexwake.ErrQueueUnsupported, want: "codex queue not supported"},
		{name: "lookup failed", find: errors.New("boom"), want: "codex lookup failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUnloaded(t, nil)
			s := e.seams(false)
			s.sockErr, s.findErr = tc.sock, tc.find
			w := e.loopWaker(e.holder)
			e.tick(w)
			if e.holder.HoldsCodexWakeLease() || e.logs.count(`codex unloaded wake off reason="`+tc.want+`"`) != 1 {
				t.Fatalf("logs:\n%s", e.logs.all())
			}
		})
	}
}

func TestUnloadedOneDMOneCommandFourArguments(t *testing.T) {
	fk := fakecodex.Install(t)
	t.Setenv("PATH", fk.Dir())
	t.Setenv("CODEX_HOME", t.TempDir())
	e := newUnloaded(t, nil)
	e.seams(true)
	e.ready()
	w := e.loopWaker(e.holder)
	queued := func() [][]string {
		var out [][]string
		for _, c := range fk.Calls() {
			if len(c) > 1 && c[0] == "queue" && c[1] != "--help" {
				out = append(out, c)
			}
		}
		return out
	}
	if off := e.tick(w); off != "" {
		t.Fatalf("off %q; logs:\n%s", off, e.logs.all())
	}
	want := []string{"queue", "--thread=" + wakeKey1, "--message=" + uWake, "--resume"}
	if got := queued(); len(got) != 1 || strings.Join(got[0], "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("queue calls = %q, want one of %q", got, want)
	}
	e.advance(60 * time.Second) // inside the grace
	e.tick(w)
	if len(queued()) != 1 {
		t.Fatalf("a tick inside the grace ran a command: %q", queued())
	}
}

func TestUnloadedTwoProcessesOneCommand(t *testing.T) {
	e := newUnloaded(t, nil)
	e.seams(false)
	e.ready()
	a, b := e.loopWaker(e.holder), e.loopWaker(e.open())
	e.tick(a)
	e.tick(b)
	e.tick(a)
	e.tick(b)
	if e.q.count() != 1 {
		t.Fatalf("commands = %d, want 1; logs:\n%s", e.q.count(), e.logs.all())
	}
	if !a.b.HoldsCodexWakeLease() || b.b.HoldsCodexWakeLease() {
		t.Fatal("exactly the first process must hold the lease")
	}
}

func TestUnloadedRacingClaimsOneCommand(t *testing.T) {
	e := newUnloaded(t, func(tm *unloadedTiming) { tm.MaxHeadless, tm.MaxUnanswered = 1000, 1000 })
	e.ready()
	a, b := e.waker(e.holder, e.w.t), e.waker(e.open(), e.w.t)
	always := func() bool { return true }
	for round := 1; round <= 20; round++ {
		var wg sync.WaitGroup
		for _, w := range []*unloadedWaker{a, b} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, off := w.pass(context.Background(), always); off != "" {
					t.Errorf("off %q", off)
				}
			}()
		}
		wg.Wait()
		if e.q.count() != round {
			t.Fatalf("round %d: commands = %d", round, e.q.count())
		}
		e.advance(e.w.t.Grace + time.Second)
	}
}

func TestUnloadedTakeoverAfterHolderDies(t *testing.T) {
	e := newUnloaded(t, nil)
	e.seams(false)
	a, b := e.loopWaker(e.holder), e.loopWaker(e.open())
	e.tick(a) // A holds the lease, nothing to wake yet
	if !e.holder.HoldsCodexWakeLease() {
		t.Fatal("A must hold")
	}
	e.ready()
	// A's claim counted, its command never ran, and it never ticks again.
	if ok, err := e.holder.ClaimCodexWake(e.samRow(), 3, 3); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	e.tick(b)
	if e.q.count() != 0 || b.b.HoldsCodexWakeLease() {
		t.Fatalf("B acted while A's lease was live: %d commands", e.q.count())
	}
	e.advance(149 * time.Second)
	e.tick(b)
	if b.b.HoldsCodexWakeLease() || e.q.count() != 0 {
		t.Fatalf("B acted at +149 s: holds %v, %d commands", b.b.HoldsCodexWakeLease(), e.q.count())
	}
	e.advance(2 * time.Second) // 151 s in all
	e.tick(b)
	if !b.b.HoldsCodexWakeLease() || e.q.count() != 1 {
		t.Fatalf("B holds %v, commands %d; logs:\n%s", b.b.HoldsCodexWakeLease(), e.q.count(), e.logs.all())
	}
}

func TestUnloadedCleanStopReleases(t *testing.T) {
	e := newUnloaded(t, nil)
	e.seams(false)
	unloadedTimingFor = func() unloadedTiming {
		tm := defaultUnloadedTiming()
		tm.Poll = 5 * time.Millisecond
		return tm
	}
	cfg := e.cfg
	cfg.CodexWakeUnloaded = true
	stop := StartUnloadedWaker(context.Background(), e.holder, cfg, slog.New(e.logs))
	eventually(t, "A to hold the lease", e.holder.HoldsCodexWakeLease)
	b := e.loopWaker(e.open())
	e.tick(b)
	if b.b.HoldsCodexWakeLease() {
		t.Fatal("B holds while A runs")
	}
	stop()
	if e.holder.HoldsCodexWakeLease() {
		t.Fatal("stop left the lease")
	}
	e.tick(b)
	if !b.b.HoldsCodexWakeLease() {
		t.Fatal("B did not take the released lease")
	}
}

func TestUnloadedNewerBuildTakesLease(t *testing.T) {
	e := newUnloaded(t, nil)
	e.seams(false)
	e.holder.SetLeaseIdentity(bus.LeaseKindMCP, "1.23.0")
	nb := e.open()
	nb.SetLeaseIdentity(bus.LeaseKindMCP, "1.24.0")
	a, b := e.loopWaker(e.holder), e.loopWaker(nb)
	e.tick(a)
	e.tick(b)
	if !nb.HoldsCodexWakeLease() || e.holder.HoldsCodexWakeLease() {
		t.Fatal("the newer build must take the lease")
	}
	e.ready()
	e.tick(a)
	if e.q.count() != 0 || e.logs.count("another process holds the lease") != 1 {
		t.Fatalf("the older build acted: %d commands; logs:\n%s", e.q.count(), e.logs.all())
	}
	e.tick(b)
	if e.q.count() != 1 {
		t.Fatalf("commands = %d", e.q.count())
	}
}

func TestUnloadedTUIOutranksEqualMCP(t *testing.T) {
	e := newUnloaded(t, nil)
	e.seams(false)
	e.holder.SetLeaseIdentity(bus.LeaseKindMCP, "1.23.0")
	tui := e.open()
	tui.SetLeaseIdentity(bus.LeaseKindTUI, "1.23.0")
	a, b := e.loopWaker(e.holder), e.loopWaker(tui)
	e.tick(a)
	e.tick(b)
	if !tui.HoldsCodexWakeLease() || e.holder.HoldsCodexWakeLease() {
		t.Fatal("the TUI must outrank an equal MCP")
	}
	e.tick(a)
	if e.holder.HoldsCodexWakeLease() {
		t.Fatal("the MCP took it back")
	}
}

func TestUnloadedStepsBackWhenAgentRegisters(t *testing.T) {
	e := newUnloaded(t, nil)
	e.seams(false)
	w := e.loopWaker(e.holder)
	var sam2 *uTarget
	// The command's effect: the agent registers on a new handle and the
	// thread loads, idle (the reload).
	e.q.fn = func(int) (codexwake.Result, error) {
		sam2 = &uTarget{name: "Sam", key: wakeKey1, b: e.open()}
		sam2.b.SetHarness(procs.Ref{Pid: 500, Start: 50})
		e.register(sam2, wakeKey1)
		e.d.AddThread(wakeKey1, "idle")
		return codexwake.Result{Outcome: codexwake.OutcomeQueued, Confirmed: true}, nil
	}
	e.ready()
	e.tick(w)
	if e.q.count() != 1 {
		t.Fatalf("commands = %d; logs:\n%s", e.q.count(), e.logs.all())
	}
	e.advance(91 * time.Second)
	e.dm("Sam")
	e.tick(w)
	if e.q.count() != 1 {
		t.Fatalf("a registered agent was woken again (%d commands)", e.q.count())
	}
	// Session ends and the agent received once: a DM wakes again. The fn
	// re-registers each time, so each later fire is again followed by a quit.
	round := func(want int) {
		t.Helper()
		e.quitTarget(sam2)
		if err := e.holder.NoteCodexWakeReceive("Sam"); err != nil {
			t.Fatal(err)
		}
		e.advance(91 * time.Second)
		e.tick(w)
		if e.q.count() != want {
			t.Fatalf("commands = %d, want %d; row %+v; logs:\n%s", e.q.count(), want, e.samRow(), e.logs.all())
		}
	}
	round(2)
	round(3)
	if r := e.samRow(); r.HeadlessWakes != 3 {
		t.Fatalf("row %+v", r)
	}
	round(3) // three wakes in all: the headless cap holds
	if e.logs.count("waiting for a person to prompt the thread") != 1 {
		t.Fatalf("logs:\n%s", e.logs.all())
	}
	// A person prompts the thread (the marker) and quits: the cap lifts.
	if err := sam2.b.NoteHumanTurn("Sam"); err != nil {
		t.Fatal(err)
	}
	e.quitTarget(sam2)
	e.advance(91 * time.Second)
	e.tick(w)
	if e.q.count() != 4 {
		t.Fatalf("commands = %d, want 4 after a human turn", e.q.count())
	}
}

// uBlockQ blocks in Queue until its context ends.
type uBlockQ struct {
	entered chan struct{}
	ctxDone atomic.Bool
	once    sync.Once
}

func (q *uBlockQ) Queue(ctx context.Context, _, _ string) (codexwake.Result, error) {
	q.once.Do(func() { close(q.entered) })
	<-ctx.Done()
	q.ctxDone.Store(true)
	return codexwake.Result{}, ctx.Err()
}

func TestUnloadedStopKillsCommand(t *testing.T) {
	e := newUnloaded(t, nil)
	e.seams(false)
	q := &uBlockQ{entered: make(chan struct{})}
	wakeFindCodex = func(context.Context) (codexwake.Queuer, error) { return q, nil }
	unloadedTimingFor = func() unloadedTiming {
		tm := defaultUnloadedTiming()
		tm.Poll, tm.Settle = 5*time.Millisecond, time.Millisecond
		return tm
	}
	e.ready()
	cfg := e.cfg
	cfg.CodexWakeUnloaded = true
	stop := StartUnloadedWaker(context.Background(), e.holder, cfg, slog.New(e.logs))
	select {
	case <-q.entered:
	case <-time.After(5 * time.Second):
		t.Fatalf("the command never started; logs:\n%s", e.logs.all())
	}
	done := make(chan struct{})
	go func() { stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not return")
	}
	if !q.ctxDone.Load() {
		t.Fatal("the command did not see its context end")
	}
	if e.holder.HoldsCodexWakeLease() {
		t.Fatal("the lease is still held")
	}
}

func TestUnloadedRejectedStopsCompeting(t *testing.T) {
	e := newUnloaded(t, nil)
	s := e.seams(false)
	e.q.fn = func(int) (codexwake.Result, error) {
		return codexwake.Result{Outcome: codexwake.OutcomeRejected, ExitCode: 2}, nil
	}
	e.ready()
	w := e.loopWaker(e.holder)
	if off := e.tick(w); off != offRejectedUnloaded {
		t.Fatalf("off = %q", off)
	}
	if e.holder.HoldsCodexWakeLease() {
		t.Fatal("the lease is still held")
	}
	e.advance(time.Hour)
	e.q.fn = nil // a process that takes over is not rejected
	if off := e.tick(w); off != offRejectedUnloaded || s.lookups.Load() != 1 || e.q.count() != 1 {
		t.Fatalf("a stopped waker kept going: off %q, lookups %d, commands %d", off, s.lookups.Load(), e.q.count())
	}
	if other := e.loopWaker(e.open()); e.tick(other) != "" || !other.b.HoldsCodexWakeLease() {
		t.Fatal("another process must be able to take the lease")
	}
}

// breakDrain makes only the drain read fail: it renames the upgrade_drain
// table through a raw handle, so every other read the pass makes still works.
func breakDrain(e *uEnv) {
	e.t.Helper()
	dsn, err := bus.SQLiteDSN(e.cfg.DataDirectory)
	if err != nil {
		e.t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.Exec("ALTER TABLE upgrade_drain RENAME TO upgrade_drain_gone"); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.holder.DrainStatus(); err == nil {
		e.t.Fatal("setup: the drain read still works")
	}
	if _, err := e.holder.CodexWakeCandidates(); err != nil {
		e.t.Fatalf("setup: the candidate read broke too: %v", err)
	}
}

// Rule 8: an unreadable drain (the branch an unknown phase takes) gives no
// command, at the first read and at the one before the claim.
func TestUnloadedUnreadableDrainGivesNoCommand(t *testing.T) {
	for _, atRecheck := range []bool{false, true} {
		name := "first read"
		if atRecheck {
			name = "read before the claim"
		}
		t.Run(name, func(t *testing.T) {
			e := newUnloaded(t, nil)
			e.ready()
			if atRecheck {
				e.onSleep = func() { breakDrain(e) }
			} else {
				breakDrain(e)
			}
			before := e.samRow()
			e.mustPass(0)
			if e.q.count() != 0 || e.samRow() != before {
				t.Fatalf("calls %d, row %+v", e.q.count(), e.samRow())
			}
			if !atRecheck && e.d.Connections() != 0 {
				t.Fatalf("connections = %d", e.d.Connections())
			}
		})
	}
}

// Overlap: another process claims between the settle reads and our claim.
func TestUnloadedLosingClaimFiresNothing(t *testing.T) {
	e := newUnloaded(t, nil)
	e.ready()
	other := e.open()
	e.onSleep = func() {
		if ok, err := other.ClaimCodexWake(e.samRow(), 3, 3); err != nil || !ok {
			e.t.Errorf("rival claim: %v %v", ok, err)
		}
	}
	e.mustPass(0)
	if e.q.count() != 0 {
		t.Fatalf("a command ran after a lost claim: %+v", e.q.call(0))
	}
	if r := e.samRow(); r.HeadlessWakes != 1 || r.WakesUnanswered != 1 {
		t.Fatalf("only the rival's claim may count: %+v", r)
	}
}

// The row is re-armed under another thread between the candidate read and the
// target's turn: the candidate is stale and nothing fires for either thread.
func TestUnloadedCandidateRearmedBeforeItsTurn(t *testing.T) {
	e := newUnloaded(t, nil)
	e.ready()
	e.d.AddThread(uKey2, "idle")
	if err := e.d.RemoveThread(uKey2); err != nil {
		t.Fatal(err)
	}
	hold := func() bool {
		e.register(e.sam, uKey2)
		if err := e.sam.b.ArmCodexWakeTarget("Sam", uKey2, e.d.SocketPath()); err != nil {
			t.Error(err)
		}
		if err := e.sam.b.EndSessions(); err != nil {
			t.Error(err)
		}
		return true
	}
	n, off := e.w.pass(context.Background(), hold)
	if n != 0 || off != "" || e.q.count() != 0 {
		t.Fatalf("fired %d (off %q), %d commands", n, off, e.q.count())
	}
}

// An RPC error for one target (a thread the daemon does not know) skips that
// target only.
func TestUnloadedRPCErrorSkipsTargetNotPass(t *testing.T) {
	e := newUnloaded(t, nil)
	// Pat sorts before Sam; the daemon has never heard of Pat's thread.
	pat := &uTarget{name: "Pat", key: uKey2, b: e.open()}
	pat.b.SetHarness(procs.Ref{Pid: 500, Start: 50})
	e.register(pat, uKey2)
	if err := pat.b.ArmCodexWakeTarget("Pat", uKey2, e.d.SocketPath()); err != nil {
		t.Fatal(err)
	}
	if err := pat.b.EndSessions(); err != nil {
		t.Fatal(err)
	}
	e.quit()
	e.dm("Pat")
	e.dm("Sam")
	e.mustPass(1)
	if e.q.count() != 1 || e.q.call(0).thread != wakeKey1 {
		t.Fatalf("calls: %d", e.q.count())
	}
}

func TestUnloadedWarnsOncePerState(t *testing.T) {
	t.Run("socket mismatch", func(t *testing.T) {
		e := newUnloaded(t, nil)
		if err := e.sam.b.ArmCodexWakeTarget("Sam", wakeKey1, filepath.Join(t.TempDir(), "other.sock")); err != nil {
			t.Fatal(err)
		}
		e.ready()
		for range 3 {
			e.mustPass(0)
		}
		if n := e.logs.count("another daemon socket"); n != 1 {
			t.Fatalf("logged %d times; logs:\n%s", n, e.logs.all())
		}
	})
	t.Run("headless cap", func(t *testing.T) {
		e := newUnloaded(t, nil)
		e.ready()
		for range 3 {
			if err := e.holder.CountCodexBridgeWake("Sam"); err != nil {
				t.Fatal(err)
			}
		}
		for range 3 {
			e.mustPass(0)
		}
		if n := e.logs.count("waiting for a person to prompt"); n != 1 {
			t.Fatalf("logged %d times; logs:\n%s", n, e.logs.all())
		}
	})
}

// A waker that does not hold the lease logs why: another holder and an
// unreadable lease row are different states with different reasons.
func TestUnloadedLogsWhyTheLeaseIsNotHeld(t *testing.T) {
	e := newUnloaded(t, nil)
	e.seams(false)
	a, b := e.loopWaker(e.holder), e.loopWaker(e.open())
	e.tick(a)
	e.tick(b)
	if n := e.logs.count(`not holding the lease reason="another process holds the lease"`); n != 1 {
		t.Fatalf("other-holder lines = %d; logs:\n%s", n, e.logs.all())
	}
	e.tick(b) // no change, no second line
	dsn, err := bus.SQLiteDSN(e.cfg.DataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.Exec("DELETE FROM leases WHERE name='codex-wake'"); err != nil {
		t.Fatal(err)
	}
	e.tick(b)
	if n := e.logs.count(`not holding the lease reason="the lease row could not be read"`); n != 1 {
		t.Fatalf("unreadable lines = %d; logs:\n%s", n, e.logs.all())
	}
	if n := e.logs.count(`reason="another process holds the lease"`); n != 1 {
		t.Fatalf("other-holder lines after the change = %d; logs:\n%s", n, e.logs.all())
	}
}

// A thread the daemon does not know (deleted) and a thread in systemError get
// no command and one log line each, repeated passes included. The line is
// logged again after the thread was readable in between.
func TestUnloadedLogsDeletedAndSystemErrorThreads(t *testing.T) {
	const gone = `the daemon does not know the thread`
	const sysErr = `the thread is in systemError`
	e := newUnloaded(t, nil)
	e.ready()
	e.d.FailRead(&fakedaemon.RPCError{Code: -32600, Message: "thread not found"})
	e.mustPass(0)
	e.advance(unloadedBackoffMax)
	e.mustPass(0)
	if n := e.logs.count(gone); n != 1 {
		t.Fatalf("deleted-thread lines = %d; logs:\n%s", n, e.logs.all())
	}
	e.d.FailRead(nil)
	e.d.AddThread(wakeKey1, "systemError")
	e.advance(unloadedBackoffMax)
	e.mustPass(0)
	e.advance(unloadedBackoffMax)
	e.mustPass(0)
	if n := e.logs.count(sysErr); n != 1 || e.q.count() != 0 {
		t.Fatalf("systemError lines = %d, commands %d; logs:\n%s", n, e.q.count(), e.logs.all())
	}
}

// A list-level RPC error is not a deleted thread: no command, and the log
// does not name a thread as unknown.
func TestUnloadedListRPCErrorIsNotADeletedThread(t *testing.T) {
	e := newUnloaded(t, nil)
	p := &unloadedPass{w: e.w}
	got, err := p.rpc(&codexwake.RPCError{Code: -32600, Message: "list refused"}, "")
	if got != readOther || err != nil {
		t.Fatalf("rpc = %q, %v", got, err)
	}
	if e.logs.count("does not know the thread") != 0 || e.logs.count("refused the loaded-thread list") != 1 {
		t.Fatalf("logs:\n%s", e.logs.all())
	}
}

// systemError logs once per episode: again after the thread was active.
func TestUnloadedSystemErrorLogsPerEpisode(t *testing.T) {
	const sysErr = `the thread is in systemError`
	e := newUnloaded(t, nil)
	e.ready()
	for i, status := range []string{"systemError", "active", "systemError"} {
		e.d.AddThread(wakeKey1, status)
		e.advance(unloadedBackoffMax)
		e.mustPass(0)
		e.advance(unloadedBackoffMax)
		e.mustPass(0)
		want := 1
		if i == 2 {
			want = 2
		}
		if n := e.logs.count(sysErr); n != want {
			t.Fatalf("after %s: lines = %d, want %d", status, n, want)
		}
	}
}

// listLoaded is the number of attempts the daemon has seen: a target whose
// thread is active reads the loaded list once per attempt.
func (e *uEnv) listLoaded() int { return len(e.d.Requests("thread/loaded/list")) }

// A thread that stays active is tried at 0, 5, 15, 35, 75, 155, 315 and 615
// seconds (gaps 5, 10, 20, 40, 80, 160, 300) and every 300 s after.
func TestUnloadedBackoffDoublesToFiveMinutes(t *testing.T) {
	e := newUnloaded(t, nil)
	e.ready()
	e.d.AddThread(wakeKey1, "active")
	var at []int
	last := 0
	for s := 0; s <= 1300; s++ {
		e.mustPass(0)
		if n := e.listLoaded(); n != last {
			if n != last+1 {
				t.Fatalf("second %d: %d attempts in one pass", s, n-last)
			}
			last = n
			at = append(at, s)
		}
		e.advance(time.Second)
	}
	want := []int{0, 5, 15, 35, 75, 155, 315, 615, 915, 1215}
	if !slices.Equal(at, want) {
		t.Fatalf("attempts at %v, want %v", at, want)
	}
}

func TestUnloadedBackoffResetsOnSuccess(t *testing.T) {
	e := newUnloaded(t, nil)
	e.ready()
	e.d.AddThread(wakeKey1, "active")
	e.mustPass(0) // delay 5 s
	e.advance(5 * time.Second)
	e.mustPass(0) // delay 10 s
	e.advance(9 * time.Second)
	if err := e.d.RemoveThread(wakeKey1); err != nil {
		t.Fatal(err)
	}
	e.mustPass(0) // still backing off
	if e.q.count() != 0 {
		t.Fatal("woke inside the backoff")
	}
	e.advance(time.Second)
	e.mustPass(1) // the next allowed attempt
	if _, ok := e.w.backoff["Sam"]; ok {
		t.Fatalf("state kept after a passed attempt: %+v", e.w.backoff)
	}
	if err := e.holder.NoteCodexWakeReceive("Sam"); err != nil {
		t.Fatal(err)
	}
	e.advance(time.Hour)
	e.d.AddThread(wakeKey1, "active")
	e.mustPass(0)
	if got := e.w.backoff["Sam"].delay; got != unloadedBackoffMin {
		t.Fatalf("delay after a later failure = %v, want %v", got, unloadedBackoffMin)
	}
}

func TestUnloadedBackoffIsPerTarget(t *testing.T) {
	e := newUnloaded(t, func(tm *unloadedTiming) { tm.Grace = time.Second })
	pat := e.addTarget("Pat", uKey2)
	e.quitTarget(e.sam)
	e.quitTarget(pat)
	e.dm("Sam")
	e.dm("Pat")
	e.d.AddThread(uKey2, "active")
	e.mustPass(1) // Pat fails and backs off; Sam wakes
	if got := e.w.backoff["Pat"].delay; got != unloadedBackoffMin {
		t.Fatalf("Pat delay = %v", got)
	}
	if err := e.holder.NoteCodexWakeReceive("Sam"); err != nil {
		t.Fatal(err)
	}
	e.advance(2 * time.Second) // past the grace, inside Pat's 5 s
	e.mustPass(1)              // Sam wakes again; Pat is skipped
	if got := e.w.backoff["Pat"].delay; got != unloadedBackoffMin {
		t.Fatalf("Pat was tried again inside its backoff: delay %v", got)
	}
}

func TestUnloadedBackoffClearsWhenNothingIsWaiting(t *testing.T) {
	e := newUnloaded(t, nil)
	e.ready()
	e.d.AddThread(wakeKey1, "active")
	e.mustPass(0)
	if _, ok := e.w.backoff["Sam"]; !ok {
		t.Fatal("no backoff state after a failed attempt")
	}
	e.register(e.sam, wakeKey1)
	if res, err := e.sam.b.Receive("Sam", bus.ReceiveInput{}); err != nil || len(res.Messages) != 1 {
		t.Fatalf("receive: %+v %v", res, err)
	}
	if err := e.sam.b.EndSessions(); err != nil {
		t.Fatal(err)
	}
	e.mustPass(0)
	if _, ok := e.w.backoff["Sam"]; ok {
		t.Fatal("state kept with no DM waiting")
	}
	if err := e.d.RemoveThread(wakeKey1); err != nil {
		t.Fatal(err)
	}
	e.dm("Sam")
	e.mustPass(1) // no clock step: a new DM is tried at once
}

func TestUnloadedBackoffAfterDialFailure(t *testing.T) {
	e := newUnloaded(t, nil)
	e.ready()
	e.d.Stop()
	e.mustPass(0) // one dial: delay 5 s
	if got := e.w.backoff["Sam"].delay; got != unloadedBackoffMin {
		t.Fatalf("delay after the first dial = %v", got)
	}
	e.advance(4 * time.Second)
	e.mustPass(0) // no dial
	if got := e.w.backoff["Sam"].delay; got != unloadedBackoffMin {
		t.Fatalf("dialed again inside the backoff: delay %v", got)
	}
	e.advance(time.Second)
	e.mustPass(0) // dial at 5 s
	if got := e.w.backoff["Sam"].delay; got != 2*unloadedBackoffMin {
		t.Fatalf("delay after the second dial = %v", got)
	}
}

// The list-RPC warning is logged again once the list worked in between, even
// when the thread read after it failed.
func TestUnloadedListRPCErrorLogsAgainAfterTheListRecovers(t *testing.T) {
	const refused = "refused the loaded-thread list"
	listErr := &codexwake.RPCError{Code: -32600, Message: "list refused"}
	e := newUnloaded(t, nil)
	e.ready()
	p := &unloadedPass{w: e.w}
	if _, err := p.rpc(listErr, ""); err != nil {
		t.Fatal(err)
	}
	if n := e.logs.count(refused); n != 1 {
		t.Fatalf("first list error: %d lines", n)
	}
	e.d.FailRead(&fakedaemon.RPCError{Code: -32600, Message: "thread not found"})
	e.mustPass(0) // the list works, the thread read fails
	e.d.FailRead(nil)
	e.advance(unloadedBackoffMax)
	if _, err := p.rpc(listErr, ""); err != nil {
		t.Fatal(err)
	}
	if n := e.logs.count(refused); n != 2 {
		t.Fatalf("list error after the list recovered: %d lines, want 2; logs:\n%s", n, e.logs.all())
	}
}
