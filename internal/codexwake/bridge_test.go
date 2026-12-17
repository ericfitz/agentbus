package codexwake

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/codexwake/fakedaemon"
)

var testTiming = Timing{
	Settle: 20 * time.Millisecond, Poll: 50 * time.Millisecond,
	WokenPoll: 10 * time.Millisecond, WokenGrace: 150 * time.Millisecond,
	BackoffMin: 10 * time.Millisecond, BackoffMax: 40 * time.Millisecond,
	QueueBackoffMin: 30 * time.Millisecond, QueueBackoffMax: 120 * time.Millisecond,
	MaxWakes: 3,
	// High, so tests that take more than three wakes are not capped. The
	// headless cap tests set their own.
	MaxHeadlessWakes: 1000,
}

const never = 10 * 20 * time.Millisecond // 10 x Settle

// logRec captures log records.
type logRec struct {
	mu   sync.Mutex
	recs []rec
}

type rec struct {
	level slog.Level
	msg   string
}

func (l *logRec) Enabled(context.Context, slog.Level) bool { return true }
func (l *logRec) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.recs = append(l.recs, rec{r.Level, r.Message})
	return nil
}
func (l *logRec) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *logRec) WithGroup(string) slog.Handler      { return l }

// count returns the records whose message contains sub, at exactly level (use
// -100 for any level).
func (l *logRec) count(level slog.Level, sub string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, r := range l.recs {
		if strings.Contains(r.msg, sub) && (level == -100 || r.level == level) {
			n++
		}
	}
	return n
}

// qcall is one recorded Queue call.
type qcall struct {
	thread, text string
	start, end   time.Time
}

// fakeQ is the Queuer double. It records calls and, for a queued or unknown
// result, makes the fake daemon's thread active as a queued turn would.
type fakeQ struct {
	t        testing.TB
	d        *fakedaemon.Daemon
	leave    bool // leave the thread's status alone
	fn       func(ctx context.Context, n int) (Result, error)
	mu       sync.Mutex
	calls    []qcall
	inflight int
	overlap  bool
	// readsAtActive is the thread/read count right after the thread was made
	// active by the last call.
	readsAtActive atomic.Int64
}

// setStatus fails the test if the fake daemon refuses the change (an unknown
// thread). It is safe to call from any goroutine.
func setStatus(t testing.TB, d *fakedaemon.Daemon, id, status string) {
	t.Helper()
	if err := d.SetStatus(id, status); err != nil {
		t.Errorf("SetStatus(%q, %q): %v", id, status, err)
	}
}

func (q *fakeQ) Queue(ctx context.Context, threadID, text string) (Result, error) {
	q.mu.Lock()
	q.inflight++
	if q.inflight > 1 {
		q.overlap = true
	}
	n := len(q.calls)
	q.calls = append(q.calls, qcall{thread: threadID, text: text, start: time.Now()})
	q.mu.Unlock()

	res, err := Result{Outcome: OutcomeQueued, Confirmed: true}, error(nil)
	if q.fn != nil {
		res, err = q.fn(ctx, n)
	}
	if err == nil && (res.Outcome == OutcomeQueued || res.Outcome == OutcomeUnknown) && !q.leave {
		setStatus(q.t, q.d, tid, "active")
		q.readsAtActive.Store(int64(len(q.d.Requests("thread/read"))))
	}

	q.mu.Lock()
	q.inflight--
	q.calls[n].end = time.Now()
	q.mu.Unlock()
	return res, err
}

func (q *fakeQ) count() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.calls)
}

func (q *fakeQ) snapshot() []qcall {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Clone(q.calls)
}

// rig wires a bridge to the fake daemon and the doubles.
type rig struct {
	t        *testing.T
	d        *fakedaemon.Daemon
	q        *fakeQ
	b        *Bridge
	log      *logRec
	pending  atomic.Int64
	waitCall atomic.Int64
	waitFail atomic.Bool // Wait returns an error until cleared
	// promptOff makes Prompt return "" (this process does not own the
	// identity); promptCalls counts every Prompt call, so a test can wait for
	// an evaluation to have finished.
	promptOff   atomic.Bool
	promptCalls atomic.Int64
	// promptUncapped and promptUncounted are the Prompt flags (rule 12).
	promptUncapped, promptUncounted atomic.Bool
	waitRet                         chan struct{} // a token each time Wait returned nil
	dials                           atomic.Int64
	finds                           atomic.Int64
	mu                              sync.Mutex
	clients                         []*Client
	cancel                          context.CancelFunc
	done                            chan string
	result                          string
	stopped                         bool
	exited                          bool // Run's result has been read from done
}

type rigOpts struct {
	status   string // initial status; "" means idle; "-" means no thread
	threadID string
	find     func(ctx context.Context) (Queuer, error)
	timing   Timing
	// humanTurn is Deps.HumanTurn; nil leaves it unset.
	humanTurn func() bool
	// loaded, headless and counted are the #82 Deps; nil leaves them unset.
	loaded   func() error
	headless func() (int, error)
	counted  func() error
}

func newRig(t *testing.T, o rigOpts) *rig {
	t.Helper()
	d := fakedaemon.Start(t)
	if o.status == "" {
		o.status = "idle"
	}
	if o.status != "-" {
		d.AddThread(tid, o.status)
	}
	if o.threadID == "" {
		o.threadID = tid
	}
	if o.timing == (Timing{}) {
		o.timing = testTiming
	}
	r := &rig{t: t, d: d, q: &fakeQ{t: t, d: d}, log: &logRec{}, waitRet: make(chan struct{}, 64), done: make(chan string, 1)}
	find := o.find
	if find == nil {
		find = func(context.Context) (Queuer, error) { return r.q, nil }
	}
	r.b = New(Deps{
		As: "tester", ThreadID: o.threadID,
		Find: func(ctx context.Context) (Queuer, error) {
			r.finds.Add(1)
			return find(ctx)
		},
		Dial: func(ctx context.Context) (*Client, error) {
			r.dials.Add(1)
			c, err := Dial(ctx, DialOptions{SocketPath: d.SocketPath(), Version: "test", ThreadID: o.threadID})
			if err == nil {
				r.mu.Lock()
				r.clients = append(r.clients, c)
				r.mu.Unlock()
			}
			return c, err
		},
		Wait: func(ctx context.Context) error {
			r.waitCall.Add(1)
			if r.waitFail.Load() {
				return errors.New("bus read failed")
			}
			tick := time.NewTicker(2 * time.Millisecond)
			defer tick.Stop()
			for {
				if r.pending.Load() > 0 {
					select {
					case r.waitRet <- struct{}{}:
					default:
					}
					return nil
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-tick.C:
				}
			}
		},
		Prompt: func() (string, bool, bool) {
			r.promptCalls.Add(1)
			if r.promptOff.Load() {
				return "", false, false
			}
			if n := r.pending.Load(); n > 0 {
				return fmt.Sprintf("Agentbus: wake %d", n), r.promptUncapped.Load(), r.promptUncounted.Load()
			}
			return "", false, false
		},
		HumanTurn: o.humanTurn,
		Loaded:    o.loaded,
		Headless:  o.headless,
		Counted:   o.counted,
		Log:       slog.New(r.log),
		Timing:    o.timing,
	})
	t.Cleanup(func() { r.stop() })
	return r
}

// start runs the bridge in the background.
func (r *rig) start() {
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	go func() { r.done <- r.b.Run(ctx) }()
}

// stop cancels Run (if running), waits for it and checks the invariants
// every test shares. It returns Run's result.
func (r *rig) stop() string {
	if r.stopped {
		return r.result
	}
	r.stopped = true
	if r.cancel != nil && !r.exited {
		r.cancel()
		select {
		case r.result = <-r.done:
		case <-time.After(2 * time.Second):
			r.t.Error("Run did not return after cancel")
		}
	}
	allowed := []string{"initialize", "initialized", "thread/loaded/list", "thread/read"}
	for _, m := range r.d.Methods() {
		if !slices.Contains(allowed, m) {
			r.t.Errorf("bridge sent forbidden method %q", m)
		}
	}
	if n := len(r.d.Replies()); n != 0 {
		r.t.Errorf("bridge answered a server frame %d times", n)
	}
	r.q.mu.Lock()
	overlap := r.q.overlap
	r.q.mu.Unlock()
	if overlap {
		r.t.Error("two Queue calls overlapped")
	}
	return r.result
}

// waitResult waits for Run to return on its own and returns its value.
func (r *rig) waitResult() string {
	r.t.Helper()
	select {
	case s := <-r.done:
		r.result, r.exited = s, true
		r.cancel()
		return s
	case <-time.After(2 * time.Second):
		r.t.Fatal("Run did not return")
		return ""
	}
}

func (r *rig) calls(n int) func() bool { return func() bool { return r.q.count() >= n } }

func (r *rig) noMoreThan(t *testing.T, n int) {
	t.Helper()
	time.Sleep(never)
	if got := r.q.count(); got > n {
		t.Fatalf("Queue called %d times, want at most %d", got, n)
	}
}

// evaluated waits until Prompt has been called twice more than it had been
// at start: the first evaluation has then returned (an evaluation that finds
// no prompt pauses and returns before the next one calls Prompt).
func (r *rig) evaluated(t *testing.T, from int64) {
	t.Helper()
	eventually(t, "two evaluations", func() bool { return r.promptCalls.Load() >= from+2 })
}

func (r *rig) closed(i int) bool {
	r.mu.Lock()
	c := r.clients[i]
	r.mu.Unlock()
	select {
	case <-c.Done():
		return true
	default:
		return false
	}
}

func TestWakesOnceForIdleThread(t *testing.T) {
	r := newRig(t, rigOpts{})
	r.start()
	r.pending.Store(1)
	eventually(t, "a wake", r.calls(1))
	c := r.q.snapshot()[0]
	if c.text != "Agentbus: wake 1" || c.thread != tid {
		t.Fatalf("call = %+v", c)
	}
	r.noMoreThan(t, 1)
}

func TestSecondWakeNeedsActiveThenIdle(t *testing.T) {
	r := newRig(t, rigOpts{})
	r.start()
	r.pending.Store(1)
	eventually(t, "first wake", r.calls(1))
	// calls(1) is true as soon as the call is recorded; the double then makes
	// the thread active and stores readsAtActive. Wait for it to have returned.
	eventually(t, "the Queue call to return", func() bool {
		c := r.q.snapshot()
		return len(c) > 0 && !c[0].end.IsZero()
	})
	r.noMoreThan(t, 1)
	// The thread is active; wait for a read of it after that, then go idle.
	eventually(t, "a read of the active thread", func() bool {
		return int64(len(r.d.Requests("thread/read"))) > r.q.readsAtActive.Load()
	})
	setStatus(r.t, r.d, tid, "idle")
	eventually(t, "second wake", r.calls(2))
}

func TestBurstGivesOneTurn(t *testing.T) {
	r := newRig(t, rigOpts{})
	r.start()
	r.pending.Store(1)
	r.pending.Store(2)
	r.pending.Store(3)
	eventually(t, "a wake", r.calls(1))
	r.noMoreThan(t, 1)
	if c := r.q.snapshot()[0]; c.text != "Agentbus: wake 3" {
		t.Fatalf("text = %q", c.text)
	}
}

func TestNoFireWhileActiveThenFiresOnIdle(t *testing.T) {
	r := newRig(t, rigOpts{status: "active"})
	r.start()
	r.pending.Store(1)
	r.noMoreThan(t, 0)
	setStatus(r.t, r.d, tid, "idle")
	eventually(t, "a wake", r.calls(1))
}

func TestNoFireWhenThreadTurnsActiveDuringSettle(t *testing.T) {
	slow := testTiming
	slow.Settle = 100 * time.Millisecond // a wide window between the token and the read
	r := newRig(t, rigOpts{timing: slow})
	r.start()
	eventually(t, "armed", func() bool { return r.waitCall.Load() >= 1 })
	reads := len(r.d.Requests("thread/read"))
	r.pending.Store(1)
	<-r.waitRet
	setStatus(r.t, r.d, tid, "active")
	// The evaluate read comes after Settle; wait for it, then give a wrong
	// fire the full never window to show up.
	eventually(t, "the post-settle status read", func() bool { return len(r.d.Requests("thread/read")) > reads })
	r.noMoreThan(t, 0)
}

func TestNoFireWhenPromptEmptyAfterSettle(t *testing.T) {
	r := newRig(t, rigOpts{})
	r.start()
	r.promptOff.Store(true) // before the token, so no evaluation can see a prompt
	r.pending.Store(1)
	<-r.waitRet
	r.evaluated(t, 0)
	if n := r.q.count(); n != 0 {
		t.Fatalf("Queue called %d times with an empty prompt, want 0", n)
	}
	r.promptOff.Store(false)
	eventually(t, "a wake", r.calls(1))
}

func TestSystemErrorNeverWoken(t *testing.T) {
	r := newRig(t, rigOpts{status: "systemError"})
	r.start()
	r.pending.Store(1)
	r.noMoreThan(t, 0)
	if n := r.log.count(-100, "systemError"); n != 1 {
		t.Fatalf("systemError log records = %d, want 1", n)
	}
	setStatus(r.t, r.d, tid, "idle")
	eventually(t, "a wake", r.calls(1))
}

func TestUnknownStatusNeverWoken(t *testing.T) {
	r := newRig(t, rigOpts{status: "weird"})
	r.start()
	r.pending.Store(1)
	r.noMoreThan(t, 0)
	if n := r.log.count(-100, "unrecognized status"); n != 1 {
		t.Fatalf("unknown status log records = %d, want 1", n)
	}
}

func TestUnknownStatusLogsAgainAfterKnown(t *testing.T) {
	r := newRig(t, rigOpts{status: "weird"})
	r.start()
	r.pending.Store(1)
	eventually(t, "the first log", func() bool { return r.log.count(-100, "unrecognized status") == 1 })
	setStatus(r.t, r.d, tid, "active") // a known status clears the flag
	// Two reads after the change: the bridge is sequential, so the first has
	// been processed (and the flag cleared) when the second arrives.
	base := len(r.d.Requests("thread/read"))
	eventually(t, "two reads of the known status", func() bool { return len(r.d.Requests("thread/read")) >= base+2 })
	if n := r.log.count(-100, "unrecognized status"); n != 1 {
		t.Fatalf("logs while known = %d, want 1", n)
	}
	setStatus(r.t, r.d, tid, "weird")
	eventually(t, "the second log", func() bool { return r.log.count(-100, "unrecognized status") == 2 })
	r.noMoreThan(t, 0)
}

func TestNotLoadedNeverQueues(t *testing.T) {
	r := newRig(t, rigOpts{})
	r.start()
	eventually(t, "armed", func() bool { return r.waitCall.Load() >= 1 })
	if err := r.d.RemoveThread(tid); err != nil {
		t.Fatal(err)
	}
	r.pending.Store(1)
	r.noMoreThan(t, 0)
	r.d.AddThread(tid, "idle")
	eventually(t, "a wake", r.calls(1))
}

// Decision 7: a thread the daemon does not list as loaded is never woken,
// even when thread/read still says idle.
func TestUnlistedIdleThreadNeverQueues(t *testing.T) {
	r := newRig(t, rigOpts{})
	r.start()
	eventually(t, "armed", func() bool { return r.waitCall.Load() >= 1 })
	r.d.Unlist(tid)
	r.pending.Store(1)
	r.noMoreThan(t, 0)
	if len(r.d.Requests("thread/read")) == 0 {
		t.Fatal("setup: the thread was never read")
	}
	r.d.AddThread(tid, "idle")
	eventually(t, "a wake", r.calls(1))
}

// Finding 11: the daemon reports idle for a few ms between queued turns. An
// idle blip shorter than Settle, then active again, must not fire. Codex
// 0.178.0 showed an 11 ms gap (idle, then active) between a queued turn and
// the next, far under the default Settle of 2 s
// (testdata/spike-0.178.0-queue-status.jsonl, lines 2 and 3).
func TestIdleBlipAfterActiveNeverFires(t *testing.T) {
	slow := testTiming
	slow.Settle = 200 * time.Millisecond
	slow.Poll = 10 * time.Millisecond
	r := newRig(t, rigOpts{status: "active", timing: slow})
	r.d.Notify(false) // the bridge learns of changes only by polling
	r.start()
	r.pending.Store(1)
	<-r.waitRet
	time.Sleep(slow.Settle + 50*time.Millisecond) // evaluate is polling the active thread
	setStatus(r.t, r.d, tid, "idle")
	time.Sleep(60 * time.Millisecond) // long enough to be polled, shorter than Settle
	setStatus(r.t, r.d, tid, "active")
	r.noMoreThan(t, 0)
	// A real idle that outlasts Settle still fires.
	setStatus(r.t, r.d, tid, "idle")
	eventually(t, "a wake after a lasting idle", r.calls(1))
}

func TestThreadReadErrorNeverQueues(t *testing.T) {
	r := newRig(t, rigOpts{})
	r.d.FailRead(&fakedaemon.RPCError{Code: -32603, Message: "no rollout"})
	r.start()
	r.pending.Store(1)
	r.noMoreThan(t, 0)
	r.d.FailRead(nil)
	eventually(t, "a wake", r.calls(1))
}

func TestThreadNotLoadedBacksOffAndRecovers(t *testing.T) {
	r := newRig(t, rigOpts{status: "-"})
	r.start()
	r.pending.Store(1)
	r.noMoreThan(t, 0)
	if n := r.d.Connections(); n != 1 {
		t.Fatalf("Connections = %d, want 1", n)
	}
	if n := r.log.count(-100, "not loaded"); n != 1 {
		t.Fatalf("not-loaded log records = %d, want 1", n)
	}
	r.d.AddThread(tid, "idle")
	eventually(t, "a wake", r.calls(1))
}

func TestPollOnlyMode(t *testing.T) {
	r := newRig(t, rigOpts{status: "active"})
	r.d.Notify(false)
	r.start()
	r.pending.Store(1)
	eventually(t, "a poll", func() bool { return len(r.d.Requests("thread/read")) >= 3 })
	setStatus(r.t, r.d, tid, "idle")
	eventually(t, "a wake", r.calls(1))
}

func TestWokenGraceRearms(t *testing.T) {
	r := newRig(t, rigOpts{})
	r.q.leave = true
	r.start()
	r.pending.Store(1)
	eventually(t, "three wakes", r.calls(3))
	cs := r.q.snapshot()
	for i := 1; i < 3; i++ {
		if gap := cs[i].start.Sub(cs[i-1].start); gap < testTiming.WokenGrace {
			t.Fatalf("gap %d = %v, want at least %v", i, gap, testTiming.WokenGrace)
		}
	}
	r.noMoreThan(t, 3)
}

func TestWokenGraceEndsEarlyOnActiveThenIdle(t *testing.T) {
	tm := testTiming
	tm.WokenGrace = 5 * time.Second // far above the test's budget
	r := newRig(t, rigOpts{timing: tm})
	r.start()
	r.pending.Store(1)
	eventually(t, "first wake", r.calls(1))
	// The call is recorded before it makes the thread active; wait for its end.
	eventually(t, "the first Queue call to end", func() bool { return !r.q.snapshot()[0].end.IsZero() })
	// Two reads: the first may still be unanswered when the test sees it, and
	// answering it after SetStatus(idle) would hide the active status.
	eventually(t, "two reads of the active thread", func() bool {
		return int64(len(r.d.Requests("thread/read"))) >= r.q.readsAtActive.Load()+2
	})
	setStatus(r.t, r.d, tid, "idle")
	eventually(t, "second wake", r.calls(2))
	cs := r.q.snapshot()
	if gap := cs[1].start.Sub(cs[0].start); gap >= tm.WokenGrace/2 {
		t.Fatalf("second wake after %v; the grace (%v) did not end on active then idle", gap, tm.WokenGrace)
	}
}

func TestLoopGuardStopsAndResumes(t *testing.T) {
	r := newRig(t, rigOpts{})
	r.start()
	r.pending.Store(1)
	for i := 1; i <= 3; i++ {
		eventually(t, fmt.Sprintf("wake %d", i), r.calls(i))
		// Let the bridge see the turn as active before it ends.
		eventually(t, "a read of the active thread", func() bool {
			return int64(len(r.d.Requests("thread/read"))) > r.q.readsAtActive.Load()
		})
		setStatus(r.t, r.d, tid, "idle")
	}
	r.noMoreThan(t, 3)
	if n := r.log.count(slog.LevelWarn, "loop guard"); n != 1 {
		t.Fatalf("guard warnings = %d, want 1", n)
	}
	r.b.NoteReceive()
	eventually(t, "a fourth wake", r.calls(4))
}

func TestQueueFailedBacksOff(t *testing.T) {
	r := newRig(t, rigOpts{})
	r.q.fn = func(_ context.Context, n int) (Result, error) {
		if n < 2 {
			return Result{Outcome: OutcomeFailed, ExitCode: 1, Stderr: "boom"}, nil
		}
		return Result{Outcome: OutcomeQueued, Confirmed: true}, nil
	}
	r.start()
	r.pending.Store(1)
	eventually(t, "three calls", r.calls(3))
	eventually(t, "the wake counted", func() bool { return r.b.wakes.Load() == 1 })
	cs := r.q.snapshot()
	if gap := cs[1].start.Sub(cs[0].end); gap < testTiming.QueueBackoffMin {
		t.Fatalf("first retry after %v, want at least %v", gap, testTiming.QueueBackoffMin)
	}
	if gap := cs[2].start.Sub(cs[1].end); gap < 2*testTiming.QueueBackoffMin {
		t.Fatalf("second retry after %v, want at least %v", gap, 2*testTiming.QueueBackoffMin)
	}
	if n := r.log.count(slog.LevelWarn, "queue failed"); n != 1 {
		t.Fatalf("failure warnings = %d, want 1", n)
	}
	if n := r.log.count(slog.LevelInfo, "queue recovered"); n != 1 {
		t.Fatalf("recovery lines = %d, want 1", n)
	}
}

func TestQueueFailedForeverIsQuiet(t *testing.T) {
	r := newRig(t, rigOpts{})
	r.q.fn = func(context.Context, int) (Result, error) {
		return Result{Outcome: OutcomeFailed, ExitCode: 1}, nil
	}
	r.start()
	r.pending.Store(1)
	time.Sleep(500 * time.Millisecond)
	if n := r.q.count(); n < 2 || n > 6 {
		t.Fatalf("Queue called %d times, want 2 to 6", n)
	}
	if n := r.log.count(slog.LevelWarn, ""); n != 1 {
		t.Fatalf("warnings = %d, want 1", n)
	}
	if r.b.wakes.Load() != 0 {
		t.Fatal("a failed command counted as a wake")
	}
}

func TestQueueRejectedTurnsBridgeOff(t *testing.T) {
	r := newRig(t, rigOpts{})
	r.q.fn = func(context.Context, int) (Result, error) {
		return Result{Outcome: OutcomeRejected, ExitCode: 2, Stderr: "usage"}, nil
	}
	r.start()
	r.pending.Store(1)
	if got := r.waitResult(); got != "codex queue rejected the arguments" {
		t.Fatalf("Run = %q", got)
	}
	if n := r.q.count(); n != 1 {
		t.Fatalf("calls = %d, want 1", n)
	}
	if !r.closed(0) {
		t.Fatal("connection still open")
	}
}

func TestQueueUnknownCountsAsWake(t *testing.T) {
	r := newRig(t, rigOpts{})
	r.q.leave = true
	r.q.fn = func(context.Context, int) (Result, error) {
		return Result{Outcome: OutcomeUnknown, ExitCode: -1}, nil
	}
	r.start()
	r.pending.Store(1)
	eventually(t, "three calls", r.calls(3))
	cs := r.q.snapshot()
	for i := 1; i < 3; i++ {
		if gap := cs[i].start.Sub(cs[i-1].start); gap < testTiming.WokenGrace {
			t.Fatalf("gap %d = %v, want at least %v", i, gap, testTiming.WokenGrace)
		}
	}
	r.noMoreThan(t, 3)
	if n := r.log.count(slog.LevelWarn, "loop guard"); n != 1 {
		t.Fatalf("guard warnings = %d, want 1", n)
	}
}

func TestUnrecognizedOutcomeCountsAsWake(t *testing.T) {
	for _, o := range []Outcome{0, 99} {
		t.Run(o.String(), func(t *testing.T) {
			r := newRig(t, rigOpts{})
			r.q.leave = true
			r.q.fn = func(context.Context, int) (Result, error) { return Result{Outcome: o}, nil }
			r.start()
			r.pending.Store(1)
			eventually(t, "a wake counted", func() bool { return r.b.wakes.Load() == 1 })
			if n := r.q.count(); n != 1 {
				t.Fatalf("calls = %d, want 1 (no retry inside the grace period)", n)
			}
			if n := r.log.count(slog.LevelWarn, "unknown"); n != 1 {
				t.Fatalf("unknown warnings = %d, want 1", n)
			}
		})
	}
}

func TestUnconfirmedQueueLogsWarning(t *testing.T) {
	cases := map[string]Result{
		"unconfirmed": {Outcome: OutcomeQueued, Confirmed: false},
		"stderr":      {Outcome: OutcomeQueued, Confirmed: true, Stderr: "warning: x"},
	}
	for name, res := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, rigOpts{})
			r.q.fn = func(context.Context, int) (Result, error) { return res, nil }
			r.start()
			r.pending.Store(1)
			eventually(t, "a wake counted", func() bool { return r.b.wakes.Load() == 1 })
			if n := r.log.count(slog.LevelWarn, ""); n != 1 {
				t.Fatalf("warnings = %d, want 1", n)
			}
		})
	}
}

func TestRefusedTextNeverRuns(t *testing.T) {
	r := newRig(t, rigOpts{})
	r.q.fn = func(context.Context, int) (Result, error) { return Result{}, ErrInvalidText }
	r.start()
	r.pending.Store(1)
	eventually(t, "two attempts", r.calls(2))
	cs := r.q.snapshot()
	if gap := cs[1].start.Sub(cs[0].end); gap < testTiming.QueueBackoffMin {
		t.Fatalf("retry after %v, want at least %v", gap, testTiming.QueueBackoffMin)
	}
	if n := r.log.count(slog.LevelWarn, ""); n != 1 {
		t.Fatalf("warnings = %d, want 1", n)
	}
	if r.b.wakes.Load() != 0 {
		t.Fatal("a refused text counted as a wake")
	}
}

func TestInvalidThreadIDTurnsBridgeOff(t *testing.T) {
	for _, id := range []string{"my-thread", "--resume", "0000000A-0000-7000-8000-000000000001"} {
		t.Run(id, func(t *testing.T) {
			r := newRig(t, rigOpts{threadID: id})
			r.start()
			if got := r.waitResult(); got != "session key is not a Codex thread id" {
				t.Fatalf("Run = %q", got)
			}
			if r.finds.Load() != 0 || r.d.Connections() != 0 || r.dials.Load() != 0 {
				t.Fatalf("finds=%d dials=%d connections=%d, want none", r.finds.Load(), r.dials.Load(), r.d.Connections())
			}
		})
	}
}

func TestFindFailureTurnsBridgeOff(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{ErrCodexNotFound, "codex not found"},
		{fmt.Errorf("wrapped: %w", ErrQueueUnsupported), "codex queue not supported"},
		{errors.New("probe exploded"), "codex lookup failed"},
	}
	for _, c := range cases {
		t.Run(c.want, func(t *testing.T) {
			r := newRig(t, rigOpts{find: func(context.Context) (Queuer, error) { return nil, c.err }})
			r.start()
			if got := r.waitResult(); got != c.want {
				t.Fatalf("Run = %q, want %q", got, c.want)
			}
			if r.d.Connections() != 0 || r.dials.Load() != 0 {
				t.Fatal("dialed after a failed lookup")
			}
		})
	}
}

func TestReconnectAfterDrop(t *testing.T) {
	r := newRig(t, rigOpts{})
	r.start()
	eventually(t, "armed", func() bool { return r.waitCall.Load() >= 1 })
	r.d.DropConnections()
	eventually(t, "a second connection", func() bool { return r.d.Connections() >= 2 })
	eventually(t, "re-armed", func() bool { return r.waitCall.Load() >= 2 })
	r.pending.Store(1)
	eventually(t, "a wake", r.calls(1))
}

func TestDaemonDownBacksOffQuietly(t *testing.T) {
	r := newRig(t, rigOpts{})
	r.d.Stop()
	r.start()
	r.pending.Store(1)
	time.Sleep(300 * time.Millisecond)
	if n := r.dials.Load(); n > 12 || n < 2 {
		t.Fatalf("dial attempts = %d, want 2 to 12", n)
	}
	if n := r.log.count(-100, "unreachable"); n != 1 {
		t.Fatalf("unreachable records = %d, want 1", n)
	}
	if err := r.d.Restart(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a wake", r.calls(1))
}

func TestInitializeFailureBacksOffQuietly(t *testing.T) {
	r := newRig(t, rigOpts{})
	r.d.FailInitialize("unsupported")
	r.start()
	r.pending.Store(1)
	time.Sleep(300 * time.Millisecond)
	if n := r.dials.Load(); n > 12 || n < 2 {
		t.Fatalf("dial attempts = %d, want 2 to 12", n)
	}
	if n := r.log.count(-100, "unreachable"); n != 1 {
		t.Fatalf("unreachable records = %d, want 1", n)
	}
	r.d.FailInitialize("")
	eventually(t, "a wake", r.calls(1))
}

func TestRunStopsOnCancel(t *testing.T) {
	within := func(t *testing.T, r *rig) {
		t.Helper()
		r.cancel()
		select {
		case got := <-r.done:
			r.result, r.exited = got, true
			if got != "" {
				t.Fatalf("Run = %q, want empty", got)
			}
		case <-time.After(time.Second):
			t.Fatal("Run did not return within 1s")
		}
		r.mu.Lock()
		n := len(r.clients)
		r.mu.Unlock()
		for i := range n {
			if !r.closed(i) {
				t.Fatalf("connection %d still open", i)
			}
		}
	}
	t.Run("armed", func(t *testing.T) {
		r := newRig(t, rigOpts{})
		r.start()
		eventually(t, "armed", func() bool { return r.waitCall.Load() >= 1 })
		within(t, r)
	})
	t.Run("settling", func(t *testing.T) {
		r := newRig(t, rigOpts{timing: func() Timing { x := testTiming; x.Settle = time.Hour; return x }()})
		r.start()
		r.pending.Store(1)
		<-r.waitRet
		within(t, r)
	})
	t.Run("woken", func(t *testing.T) {
		r := newRig(t, rigOpts{timing: func() Timing { x := testTiming; x.WokenGrace = time.Hour; return x }()})
		r.q.leave = true
		r.start()
		r.pending.Store(1)
		eventually(t, "a wake", r.calls(1))
		within(t, r)
	})
	t.Run("disconnected", func(t *testing.T) {
		r := newRig(t, rigOpts{timing: func() Timing { x := testTiming; x.BackoffMin, x.BackoffMax = time.Hour, time.Hour; return x }()})
		r.d.Stop()
		r.start()
		eventually(t, "a dial", func() bool { return r.dials.Load() >= 1 })
		within(t, r)
	})
	t.Run("inside Queue", func(t *testing.T) {
		r := newRig(t, rigOpts{})
		var sawCancel atomic.Bool
		r.q.fn = func(ctx context.Context, _ int) (Result, error) {
			<-ctx.Done()
			sawCancel.Store(true)
			return Result{Outcome: OutcomeUnknown, ExitCode: -1}, nil
		}
		r.start()
		r.pending.Store(1)
		eventually(t, "a call", r.calls(1))
		within(t, r)
		if !sawCancel.Load() {
			t.Fatal("the blocked Queue call did not see its context canceled")
		}
	})
}

func TestTimingDefaults(t *testing.T) {
	def := DefaultTiming()
	if got := (Timing{}).withDefaults(); got != def {
		t.Fatalf("zero Timing = %+v, want defaults", got)
	}
	got := Timing{Settle: 5 * time.Millisecond, Poll: -1, MaxWakes: -2, MaxHeadlessWakes: -1}.withDefaults()
	want := def
	want.Settle = 5 * time.Millisecond
	if got != want {
		t.Fatalf("partial Timing = %+v, want %+v", got, want)
	}
	if New(Deps{}).t != def {
		t.Fatal("New with zero Timing did not use the defaults")
	}
	// A nil Log must not panic.
	b := New(Deps{ThreadID: tid, Find: func(context.Context) (Queuer, error) { return nil, errors.New("x") }})
	if got := b.Run(context.Background()); got != "codex lookup failed" {
		t.Fatalf("Run = %q", got)
	}
}

func TestTimingDefaultMaxHeadlessWakes(t *testing.T) {
	if got := DefaultTiming().MaxHeadlessWakes; got != 3 {
		t.Fatalf("default MaxHeadlessWakes = %d, want 3", got)
	}
	for _, v := range []int{0, -1} {
		if got := (Timing{MaxHeadlessWakes: v}).withDefaults().MaxHeadlessWakes; got != 3 {
			t.Fatalf("MaxHeadlessWakes %d became %d, want 3", v, got)
		}
	}
	if got := (Timing{MaxHeadlessWakes: 7}).withDefaults().MaxHeadlessWakes; got != 7 {
		t.Fatalf("MaxHeadlessWakes 7 became %d", got)
	}
}

func TestTimingPartialKeepsMinBelowMax(t *testing.T) {
	def := DefaultTiming()
	big := 2 * def.QueueBackoffMax
	got := Timing{QueueBackoffMin: big, BackoffMin: 2 * def.BackoffMax}.withDefaults()
	if got.QueueBackoffMax < got.QueueBackoffMin {
		t.Fatalf("QueueBackoffMax %v below Min %v", got.QueueBackoffMax, got.QueueBackoffMin)
	}
	if got.BackoffMax < got.BackoffMin {
		t.Fatalf("BackoffMax %v below Min %v", got.BackoffMax, got.BackoffMin)
	}
	if got.QueueBackoffMin != big || got.BackoffMin != 2*def.BackoffMax {
		t.Fatalf("Min values changed: %+v", got)
	}
	// An explicit Max below the Min is raised to it too.
	got = Timing{QueueBackoffMin: time.Second, QueueBackoffMax: time.Millisecond}.withDefaults()
	if got.QueueBackoffMax != time.Second {
		t.Fatalf("QueueBackoffMax = %v, want 1s", got.QueueBackoffMax)
	}
}

func TestPartialTimingStillWakes(t *testing.T) {
	partial := testTiming
	partial.MaxWakes = 0 // would block every wake if taken literally
	r := newRig(t, rigOpts{timing: partial})
	r.start()
	r.pending.Store(1)
	eventually(t, "a wake", r.calls(1))
}

func TestWaitFailureWarnsOnce(t *testing.T) {
	r := newRig(t, rigOpts{})
	r.waitFail.Store(true)
	r.start()
	eventually(t, "several failed waits", func() bool { return r.waitCall.Load() >= 3 })
	if n := r.log.count(slog.LevelWarn, "wait failed"); n != 1 {
		t.Fatalf("wait warnings = %d, want 1", n)
	}
	r.waitFail.Store(false)
	r.pending.Store(1)
	eventually(t, "a wake", r.calls(1))
	if n := r.log.count(slog.LevelWarn, "wait failed"); n != 1 {
		t.Fatalf("wait warnings after recovery = %d, want 1", n)
	}
	if n := r.log.count(slog.LevelInfo, "wait recovered"); n != 1 {
		t.Fatalf("recovery lines = %d, want 1", n)
	}
}

func TestQueueBackoffSurvivesReconnect(t *testing.T) {
	r := newRig(t, rigOpts{})
	r.q.fn = func(context.Context, int) (Result, error) {
		return Result{Outcome: OutcomeFailed, ExitCode: 1}, nil
	}
	r.start()
	r.pending.Store(1)
	eventually(t, "three failed commands", r.calls(3))
	r.d.DropConnections()
	eventually(t, "a fifth call", r.calls(5))
	cs := r.q.snapshot()
	if n := r.d.Connections(); n < 2 {
		t.Fatalf("Connections = %d, want a reconnect", n)
	}
	// Failures 1 to 3 doubled the backoff to its 120 ms cap; a reconnect must
	// not reset it to 30 ms.
	if gap := cs[4].start.Sub(cs[3].end); gap < testTiming.QueueBackoffMax {
		t.Fatalf("retry after the reconnect came after %v, want at least %v", gap, testTiming.QueueBackoffMax)
	}
}

func TestLoopGuardSurvivesReconnect(t *testing.T) {
	r := newRig(t, rigOpts{})
	r.q.leave = true
	r.start()
	r.pending.Store(1)
	eventually(t, "three wakes", r.calls(3))
	r.d.DropConnections()
	eventually(t, "a second connection", func() bool { return r.d.Connections() >= 2 })
	r.noMoreThan(t, 3)
	r.b.NoteReceive()
	eventually(t, "a fourth wake", r.calls(4))
}

func TestThreadReadErrorMidSessionRechecks(t *testing.T) {
	r := newRig(t, rigOpts{})
	r.start()
	eventually(t, "armed after a successful ready check", func() bool { return r.waitCall.Load() >= 1 })
	r.d.FailRead(&fakedaemon.RPCError{Code: -32603, Message: "no rollout"})
	r.pending.Store(1)
	r.noMoreThan(t, 0)
	if n := r.d.Connections(); n != 1 {
		t.Fatalf("Connections = %d, want 1 (a daemon error is not a lost connection)", n)
	}
	if n := r.log.count(-100, "not loaded"); n != 1 {
		t.Fatalf("not-loaded records = %d, want 1", n)
	}
	r.d.FailRead(nil)
	eventually(t, "a wake", r.calls(1))
}

// capTiming is testTiming with a headless cap of n.
func capTiming(n int) Timing {
	t := testTiming
	t.MaxHeadlessWakes = n
	return t
}

// wakeAndReceive waits for call number n, then reports a receive so that the
// loop guard never trips and only the headless cap is in play.
func wakeAndReceive(t *testing.T, r *rig, n int) {
	t.Helper()
	eventually(t, fmt.Sprintf("wake %d", n), r.calls(n))
	r.b.NoteReceive()
}

// humanTurns is a HumanTurn double: it reports true once per take() and
// counts its calls.
type humanTurns struct {
	pending atomic.Int64
	calls   atomic.Int64
}

func (h *humanTurns) take() { h.pending.Add(1) }

func (h *humanTurns) fn() bool {
	h.calls.Add(1)
	for {
		n := h.pending.Load()
		if n <= 0 {
			return false
		}
		if h.pending.CompareAndSwap(n, n-1) {
			return true
		}
	}
}

func TestHeadlessCapStopsAtMax(t *testing.T) {
	h := &humanTurns{}
	r := newRig(t, rigOpts{timing: capTiming(2), humanTurn: h.fn})
	r.q.leave = true
	r.start()
	r.pending.Store(1)
	wakeAndReceive(t, r, 1)
	wakeAndReceive(t, r, 2)
	r.noMoreThan(t, 2)
	if n := r.log.count(slog.LevelWarn, "headless wake cap reached"); n != 1 {
		t.Fatalf("cap warnings = %d, want 1", n)
	}
	r.b.NoteReceive() // a receive does not reset the headless count
	r.noMoreThan(t, 2)
	if n := r.log.count(slog.LevelWarn, "headless wake cap reached"); n != 1 {
		t.Fatalf("cap warnings after a receive = %d, want 1", n)
	}
	if n := h.calls.Load(); n > 30 {
		t.Fatalf("HumanTurn called %d times while capped: the bridge is busy-looping", n)
	}
}

func TestHeadlessCapHumanTurnResets(t *testing.T) {
	h := &humanTurns{}
	r := newRig(t, rigOpts{timing: capTiming(2), humanTurn: h.fn})
	r.q.leave = true
	r.start()
	r.pending.Store(1)
	wakeAndReceive(t, r, 1)
	wakeAndReceive(t, r, 2)
	r.noMoreThan(t, 2)
	h.take()
	wakeAndReceive(t, r, 3)
	if n := r.log.count(slog.LevelInfo, "headless wake cap cleared"); n != 1 {
		t.Fatalf("cap cleared logs = %d, want 1", n)
	}
	wakeAndReceive(t, r, 4)
	r.noMoreThan(t, 4)
	if n := r.log.count(slog.LevelWarn, "headless wake cap reached"); n != 2 {
		t.Fatalf("cap warnings = %d, want 2", n)
	}
}

func TestHeadlessCapMarkerBeforeFirstWake(t *testing.T) {
	h := &humanTurns{}
	h.take()
	r := newRig(t, rigOpts{timing: capTiming(2), humanTurn: h.fn})
	r.q.leave = true
	r.start()
	r.pending.Store(1)
	wakeAndReceive(t, r, 1)
	wakeAndReceive(t, r, 2)
	r.noMoreThan(t, 2)
	if n := r.log.count(slog.LevelInfo, "headless wake cap cleared"); n != 0 {
		t.Fatalf("cap cleared logs = %d, want 0 (it was never capped)", n)
	}
}

func TestHeadlessCapNilHumanTurn(t *testing.T) {
	r := newRig(t, rigOpts{timing: capTiming(2)})
	r.q.leave = true
	r.start()
	r.pending.Store(1)
	wakeAndReceive(t, r, 1)
	wakeAndReceive(t, r, 2)
	r.noMoreThan(t, 2)
	if n := r.log.count(slog.LevelWarn, "headless wake cap reached"); n != 1 {
		t.Fatalf("cap warnings = %d, want 1", n)
	}
}

func TestHeadlessCapSurvivesReconnect(t *testing.T) {
	r := newRig(t, rigOpts{timing: capTiming(2)})
	r.q.leave = true
	r.start()
	r.pending.Store(1)
	wakeAndReceive(t, r, 1)
	wakeAndReceive(t, r, 2)
	r.d.DropConnections()
	eventually(t, "a second connection", func() bool { return r.d.Connections() >= 2 })
	r.noMoreThan(t, 2)
}

func TestHeadlessCapCountsUnknownOutcome(t *testing.T) {
	r := newRig(t, rigOpts{timing: capTiming(2)})
	r.q.leave = true
	r.q.fn = func(context.Context, int) (Result, error) {
		return Result{Outcome: OutcomeUnknown, ExitCode: -1}, nil
	}
	r.start()
	r.pending.Store(1)
	wakeAndReceive(t, r, 1)
	wakeAndReceive(t, r, 2)
	r.noMoreThan(t, 2)
	if n := r.log.count(slog.LevelWarn, "headless wake cap reached"); n != 1 {
		t.Fatalf("cap warnings = %d, want 1", n)
	}
}

func TestHeadlessCapNotConsumedWhenPromptEmpty(t *testing.T) {
	h := &humanTurns{}
	h.take()
	r := newRig(t, rigOpts{timing: capTiming(2), humanTurn: h.fn})
	r.start()
	r.promptOff.Store(true) // Prompt() is "": this process does not own the identity
	r.pending.Store(1)
	<-r.waitRet
	r.evaluated(t, 0) // the first evaluation has finished
	if n := r.q.count(); n != 0 {
		t.Fatalf("Queue called %d times with an empty prompt, want 0", n)
	}
	if n := h.calls.Load(); n != 0 {
		t.Fatalf("HumanTurn called %d times with an empty prompt, want 0", n)
	}
	if h.pending.Load() != 1 {
		t.Fatal("the marker was consumed")
	}
}

// ledger is the durable headless count the three #82 Deps share, as the
// target row is in the real wiring.
type ledger struct {
	n         atomic.Int64
	readErr   atomic.Bool // headless reads fail
	countErr  atomic.Bool // counted fails
	loadedErr atomic.Bool // loaded fails
	reads     atomic.Int64
	loads     atomic.Int64
}

func (l *ledger) opts(o rigOpts) rigOpts {
	o.loaded = func() error {
		l.loads.Add(1)
		if l.loadedErr.Load() {
			return errors.New("arm failed")
		}
		return nil
	}
	o.headless = func() (int, error) {
		l.reads.Add(1)
		if l.readErr.Load() {
			return 0, errors.New("read failed")
		}
		return int(l.n.Load()), nil
	}
	o.counted = func() error {
		if l.countErr.Load() {
			return errors.New("write failed")
		}
		l.n.Add(1)
		return nil
	}
	return o
}

// humanTurn reports one human turn and zeroes the ledger, as
// TakeCodexHumanTurn does for the row.
func (l *ledger) humanTurn(h *humanTurns) func() bool {
	return func() bool {
		if h.fn() {
			l.n.Store(0)
			return true
		}
		return false
	}
}

func TestHeadlessCapUsesDurableCount(t *testing.T) {
	l := &ledger{}
	l.n.Store(2)
	r := newRig(t, l.opts(rigOpts{timing: capTiming(3)}))
	r.q.leave = true
	r.start()
	r.pending.Store(1)
	wakeAndReceive(t, r, 1)
	r.noMoreThan(t, 1)
	if got := l.n.Load(); got != 3 {
		t.Fatalf("ledger = %d, want 3", got)
	}
	if n := r.log.count(slog.LevelWarn, "headless wake cap reached"); n != 1 {
		t.Fatalf("cap warnings = %d, want 1", n)
	}
}

func TestHeadlessCapAcrossReload(t *testing.T) {
	l := &ledger{}
	h := &humanTurns{}
	r1 := newRig(t, l.opts(rigOpts{timing: capTiming(3), humanTurn: l.humanTurn(h)}))
	r1.q.leave = true
	r1.start()
	r1.pending.Store(1)
	wakeAndReceive(t, r1, 1)
	wakeAndReceive(t, r1, 2)
	r1.stop() // the first process ends; only the ledger remains

	r2 := newRig(t, l.opts(rigOpts{timing: capTiming(3), humanTurn: l.humanTurn(h)}))
	r2.q.leave = true
	r2.start()
	r2.pending.Store(1)
	wakeAndReceive(t, r2, 1)
	r2.noMoreThan(t, 1) // 2 + 1 reaches the cap
	if got := l.n.Load(); got != 3 {
		t.Fatalf("ledger = %d, want 3", got)
	}
	h.take()
	wakeAndReceive(t, r2, 2)
	wakeAndReceive(t, r2, 3)
	wakeAndReceive(t, r2, 4)
	r2.noMoreThan(t, 4)
}

func TestHeadlessCapLedgerErrorWithholds(t *testing.T) {
	l := &ledger{}
	l.readErr.Store(true)
	r := newRig(t, l.opts(rigOpts{timing: capTiming(3)}))
	r.q.leave = true
	r.start()
	r.pending.Store(1)
	r.noMoreThan(t, 0)
	eventually(t, "the unreadable warning", func() bool {
		return r.log.count(slog.LevelWarn, "codex wake count unreadable; not waking") == 1
	})
	time.Sleep(never)
	if n := r.log.count(slog.LevelWarn, "codex wake count unreadable; not waking"); n != 1 {
		t.Fatalf("unreadable warnings = %d, want 1 (one per state change)", n)
	}
	l.readErr.Store(false)
	eventually(t, "a wake once the count reads", r.calls(1))
}

func TestCountedErrorStillCapsInMemory(t *testing.T) {
	l := &ledger{}
	l.countErr.Store(true)
	r := newRig(t, l.opts(rigOpts{timing: capTiming(2)}))
	r.q.leave = true
	r.start()
	r.pending.Store(1)
	wakeAndReceive(t, r, 1)
	wakeAndReceive(t, r, 2)
	r.noMoreThan(t, 2)
	if got := l.n.Load(); got != 0 {
		t.Fatalf("ledger = %d, want 0 (writes fail)", got)
	}
	if n := r.log.count(slog.LevelWarn, "codex wake count not recorded"); n != 1 {
		t.Fatalf("count write warnings = %d, want 1", n)
	}
}

func TestLoadedCalledOnReady(t *testing.T) {
	l := &ledger{}
	l.loadedErr.Store(true)
	r := newRig(t, l.opts(rigOpts{}))
	r.start()
	eventually(t, "loaded called", func() bool { return l.loads.Load() == 1 })
	eventually(t, "armed", func() bool { return r.waitCall.Load() >= 1 }) // an error does not stop the bridge
	if n := r.log.count(slog.LevelWarn, "codex wake target not recorded"); n != 1 {
		t.Fatalf("not-recorded warnings = %d, want 1", n)
	}
	l.loadedErr.Store(false)
	r.d.DropConnections()
	eventually(t, "loaded again after a reconnect", func() bool { return l.loads.Load() == 2 })
	r.pending.Store(1)
	eventually(t, "a wake", r.calls(1))
}

func TestHeadlessCapLiftsWhenTheDurableCountIsZeroed(t *testing.T) {
	l := &ledger{}
	r := newRig(t, l.opts(rigOpts{timing: capTiming(2)}))
	r.q.leave = true
	r.start()
	r.pending.Store(1)
	wakeAndReceive(t, r, 1)
	wakeAndReceive(t, r, 2)
	r.noMoreThan(t, 2)
	if n := r.log.count(slog.LevelWarn, "headless wake cap reached"); n != 1 {
		t.Fatalf("cap warnings = %d, want 1", n)
	}
	l.n.Store(0) // another process took the human turn; no signal reaches this bridge
	wakeAndReceive(t, r, 3)
	if n := r.log.count(slog.LevelInfo, "headless wake cap cleared"); n != 1 {
		t.Fatalf("cap cleared logs = %d, want 1", n)
	}
}

func TestCoordinatorOnlyWakeIsNotCounted(t *testing.T) {
	l := &ledger{}
	r := newRig(t, l.opts(rigOpts{timing: capTiming(2)}))
	r.q.leave = true
	r.promptUncapped.Store(true)
	r.promptUncounted.Store(true)
	r.start()
	r.pending.Store(1)
	for i := 1; i <= 4; i++ {
		wakeAndReceive(t, r, i)
	}
	if got := l.n.Load(); got != 0 {
		t.Fatalf("ledger = %d, want 0", got)
	}
	if n := r.log.count(slog.LevelWarn, "headless wake cap reached"); n != 0 {
		t.Fatalf("cap warnings = %d, want 0", n)
	}
	r.promptUncapped.Store(false)
	r.promptUncounted.Store(false)
	wakeAndReceive(t, r, 5)
	if got := l.n.Load(); got != 1 {
		t.Fatalf("ledger = %d, want 1", got)
	}
}

func TestCoordinatorOnlyWakeStillTripsLoopGuard(t *testing.T) {
	r := newRig(t, rigOpts{timing: capTiming(2)})
	r.q.leave = true
	r.promptUncapped.Store(true)
	r.promptUncounted.Store(true)
	r.start()
	r.pending.Store(1)
	limit := r.b.t.MaxWakes
	eventually(t, "wakes up to the guard", r.calls(limit))
	r.noMoreThan(t, limit)
	if n := r.log.count(slog.LevelWarn, "wake loop guard tripped"); n != 1 {
		t.Fatalf("guard warnings = %d, want 1", n)
	}
}

func TestCoordinatorWakeFiresAtCap(t *testing.T) {
	l := &ledger{}
	h := &humanTurns{}
	r := newRig(t, l.opts(rigOpts{timing: capTiming(2), humanTurn: l.humanTurn(h)}))
	r.q.leave = true
	r.start()
	r.pending.Store(1)
	wakeAndReceive(t, r, 1)
	wakeAndReceive(t, r, 2)
	r.noMoreThan(t, 2)
	capped := r.log.count(slog.LevelWarn, "headless wake cap reached")
	if capped != 1 {
		t.Fatalf("cap warnings = %d, want 1", capped)
	}
	// Uncapped and uncounted: fires, the ledger stays, the marker is not taken.
	h.pending.Store(1)
	r.promptUncapped.Store(true)
	r.promptUncounted.Store(true)
	wakeAndReceive(t, r, 3)
	if got := l.n.Load(); got != 2 {
		t.Fatalf("ledger = %d, want 2", got)
	}
	if h.pending.Load() != 1 {
		t.Fatal("HumanTurn consumed the marker for an uncapped wake")
	}
	if n := r.log.count(slog.LevelInfo, "headless wake cap cleared"); n != 0 {
		t.Fatalf("cap cleared logs = %d, want 0", n)
	}
	h.pending.Store(0)
	// The mixed case: uncapped but counted.
	r.promptUncounted.Store(false)
	wakeAndReceive(t, r, 4)
	if got := l.n.Load(); got != 3 {
		t.Fatalf("ledger = %d, want 3", got)
	}
	// An unreadable count does not withhold an uncapped wake.
	l.readErr.Store(true)
	wakeAndReceive(t, r, 5)
	l.readErr.Store(false)
	// An ordinary prompt is still withheld.
	r.promptUncapped.Store(false)
	r.noMoreThan(t, 5)
}
