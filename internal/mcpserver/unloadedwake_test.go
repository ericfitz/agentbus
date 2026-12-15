package mcpserver

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/codexwake"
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
		if err := e.holder.PutHookHandoff(bus.HookHandoff{SessionKey: wakeKey1, AuthorizedRoot: "/r", SuggestedName: "Sam", Harness: h}); err != nil {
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
				if _, err := e.holder.NoteCodexWakeResult("Sam", true); err != nil {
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
		if err := e.holder.PutHookHandoff(bus.HookHandoff{SessionKey: wakeKey1, AuthorizedRoot: "/r", SuggestedName: "Sam", Harness: h}); err != nil {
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

func TestUnloadedUnreadableDrainGivesNoCommand(t *testing.T) {
	e := newUnloaded(t, nil)
	e.ready()
	// An unreadable drain is the same branch as an unknown phase (the read
	// rejects it): close the holder's database so the read fails.
	if err := e.holder.Close(); err != nil {
		t.Fatal(err)
	}
	e.mustPass(0)
	if e.q.count() != 0 || e.d.Connections() != 0 {
		t.Fatalf("calls %d, conns %d", e.q.count(), e.d.Connections())
	}
}
