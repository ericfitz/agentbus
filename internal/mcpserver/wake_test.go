package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/cli"
	"github.com/ericfitz/agentbus/internal/codexwake"
	"github.com/ericfitz/agentbus/internal/codexwake/fakecodex"
	"github.com/ericfitz/agentbus/internal/codexwake/fakedaemon"
	"github.com/ericfitz/agentbus/internal/config"
)

const (
	wakeKey1 = "00000000-0000-7000-8000-000000000001"
	wakeKey2 = "00000000-0000-7000-8000-000000000002"
	// never is how long a test watches for a wake that must not happen.
	wakeNever = 400 * time.Millisecond
)

func shortWakeTiming() codexwake.Timing {
	return codexwake.Timing{
		Settle: 20 * time.Millisecond, Poll: 50 * time.Millisecond,
		WokenPoll: 10 * time.Millisecond, WokenGrace: 150 * time.Millisecond,
		BackoffMin: 10 * time.Millisecond, BackoffMax: 40 * time.Millisecond,
		QueueBackoffMin: 30 * time.Millisecond, QueueBackoffMax: 120 * time.Millisecond,
		MaxWakes: 3,
		// High, so tests that take more than three wakes are not capped (#84).
		MaxHeadlessWakes: 1000,
	}
}

// wakeLog records log lines as `msg key="value" ...`.
type wakeLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *wakeLog) Enabled(context.Context, slog.Level) bool { return true }
func (l *wakeLog) Handle(_ context.Context, r slog.Record) error {
	var sb strings.Builder
	sb.WriteString(r.Message)
	r.Attrs(func(a slog.Attr) bool {
		fmt.Fprintf(&sb, " %s=%q", a.Key, a.Value.String())
		return true
	})
	l.mu.Lock()
	l.lines = append(l.lines, sb.String())
	l.mu.Unlock()
	return nil
}
func (l *wakeLog) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *wakeLog) WithGroup(string) slog.Handler      { return l }

func (l *wakeLog) count(sub string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, s := range l.lines {
		if strings.Contains(s, sub) {
			n++
		}
	}
	return n
}

func (l *wakeLog) all() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

type wakeCall struct{ thread, text string }

// wakeQ is the Queuer double. By default a call makes the thread active, as
// a queued turn would.
type wakeQ struct {
	t testing.TB
	d *fakedaemon.Daemon

	leave   bool                          // leave the thread idle
	block   bool                          // block until ctx is done
	outcome func(n int) codexwake.Outcome // nil means queued
	entered chan struct{}                 // closed on the first call
	once    sync.Once
	mu      sync.Mutex
	calls   []wakeCall
	ctxDone atomic.Bool // a blocked call saw its context end
}

// setStatus fails the test if the fake daemon refuses the change (an unknown
// thread). It is safe to call from any goroutine.
func setStatus(t testing.TB, d *fakedaemon.Daemon, id, status string) {
	t.Helper()
	if err := d.SetStatus(id, status); err != nil {
		t.Errorf("SetStatus(%q, %q): %v", id, status, err)
	}
}

func (q *wakeQ) Queue(ctx context.Context, thread, text string) (codexwake.Result, error) {
	q.mu.Lock()
	n := len(q.calls)
	q.calls = append(q.calls, wakeCall{thread, text})
	q.mu.Unlock()
	q.once.Do(func() {
		if q.entered != nil {
			close(q.entered)
		}
	})
	if q.block {
		<-ctx.Done()
		q.ctxDone.Store(true)
		return codexwake.Result{Outcome: codexwake.OutcomeUnknown}, nil
	}
	out := codexwake.OutcomeQueued
	if q.outcome != nil {
		out = q.outcome(n)
	}
	if out == codexwake.OutcomeQueued && !q.leave {
		setStatus(q.t, q.d, thread, "active")
	}
	return codexwake.Result{Outcome: out, Confirmed: out == codexwake.OutcomeQueued}, nil
}

func (q *wakeQ) snapshot() []wakeCall {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]wakeCall(nil), q.calls...)
}

func (q *wakeQ) count() int { return len(q.snapshot()) }

type wakeEnv struct {
	t       *testing.T
	cfg     config.Config
	b       *bus.Bus // the server's bus
	peer    *bus.Bus // a second process: sends messages, administers
	d       *fakedaemon.Daemon
	q       *wakeQ
	logs    *wakeLog
	mgr     *wakeManager
	lookups atomic.Int64 // wakeSocketPath calls
	finds   atomic.Int64 // wakeFindCodex calls
}

type wakeOpts struct {
	cfg      func(*config.Config)
	realFind bool // keep the default wakeFindCodex (the test installs fakecodex)
	timing   func(*codexwake.Timing)
}

func openWakeBus(t *testing.T, cfg config.Config) *bus.Bus {
	t.Helper()
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b
}

func newWakeEnv(t *testing.T, o wakeOpts) *wakeEnv {
	t.Helper()
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.StatusStaleMinutes = 0
	if o.cfg != nil {
		o.cfg(&cfg)
	}
	d := fakedaemon.Start(t)
	d.AddThread(wakeKey1, "idle")
	e := &wakeEnv{t: t, cfg: cfg, d: d, logs: &wakeLog{}, q: &wakeQ{t: t, d: d, entered: make(chan struct{})}}
	e.b = openWakeBus(t, cfg)
	e.peer = openWakeBus(t, cfg)
	if _, err := e.peer.Register("Kim", "", "", false); err != nil {
		t.Fatal(err)
	}

	oldGOOS, oldSock, oldFind, oldTiming := wakeGOOS, wakeSocketPath, wakeFindCodex, wakeTiming
	t.Cleanup(func() { wakeGOOS, wakeSocketPath, wakeFindCodex, wakeTiming = oldGOOS, oldSock, oldFind, oldTiming })
	wakeGOOS = "linux"
	wakeSocketPath = func(context.Context) (string, error) { e.lookups.Add(1); return d.SocketPath(), nil }
	if !o.realFind {
		wakeFindCodex = func(context.Context) (codexwake.Queuer, error) { e.finds.Add(1); return e.q, nil }
	}
	tm := shortWakeTiming()
	if o.timing != nil {
		o.timing(&tm)
	}
	wakeTiming = func() codexwake.Timing { return tm }

	ctx, cancel := context.WithCancel(context.Background())
	e.mgr = newWakeManager(ctx, e.b, cfg, slog.New(e.logs))
	t.Cleanup(func() { e.mgr.stop(); cancel() }) // runs before the seams and buses are restored or closed
	return e
}

// connect returns a client session on a new server that shares e's manager.
func (e *wakeEnv) connect(client string) *mcp.ClientSession {
	e.t.Helper()
	return connectWake(e.t, e.b, e.cfg, e.mgr, slog.New(e.logs), client)
}

func connectWake(t *testing.T, b *bus.Bus, cfg config.Config, mgr *wakeManager, log *slog.Logger, client string) *mcp.ClientSession {
	t.Helper()
	srv := newServer(context.Background(), b, cfg, log, mgr)
	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: client, Version: "0.177.3"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func (e *wakeEnv) register(cs *mcp.ClientSession, name, key string) map[string]any {
	e.t.Helper()
	args := map[string]any{"name": name}
	if key != "" {
		args["session_key"] = key
	}
	out, res := call(e.t, cs, "register", args)
	if res.IsError {
		e.t.Fatalf("register %s: %v", name, out)
	}
	return out
}

func (e *wakeEnv) dm(to, content string) {
	e.t.Helper()
	if _, err := e.peer.Send("Kim", bus.SendInput{Channel: bus.DMChannel(to), Content: content}); err != nil {
		e.t.Fatalf("dm to %s: %v", to, err)
	}
}

func wakeText(as string) string {
	return "Agentbus: 1 new message(s) for " + as + ". Call receive (ack the previous batch) and handle what concerns you."
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// steady fails if cond ever turns false during wakeNever.
func steady(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(wakeNever)
	for time.Now().Before(deadline) {
		if !cond() {
			t.Fatalf("%s did not hold", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestWakeOffReasons(t *testing.T) {
	good := config.Default()
	off := good
	off.CodexWake = false
	const c = "codex-mcp-client"
	for _, tc := range []struct {
		name                       string
		cfg                        config.Config
		goos, client, as, par, key string
		want                       string
	}{
		{"all good", good, "linux", c, "Sam", "", wakeKey1, ""},
		{"all good darwin", good, "darwin", c, "Sam", "", wakeKey1, ""},
		{"config off", off, "linux", c, "Sam", "", wakeKey1, "codex_wake is false"},
		{"windows", good, "windows", c, "Sam", "", wakeKey1, "not supported on windows"},
		{"claude", good, "linux", "claude-code", "Sam", "", wakeKey1, "client is not Codex"},
		{"no client name", good, "linux", "", "Sam", "", wakeKey1, "client is not Codex"},
		{"codex lookalike", good, "linux", "codex-mcp-client2", "Sam", "", wakeKey1, "client is not Codex"},
		{"parent", good, "linux", c, "Sam/x", "Sam", wakeKey1, "subagent identity"},
		{"slash in name", good, "linux", c, "Sam/x", "", wakeKey1, "subagent identity"},
		{"no key", good, "linux", c, "Sam", "", "", "no session key"},
		{"short key", good, "linux", c, "Sam", "", "abc", "session key is not a Codex thread id"},
		{"dash key", good, "linux", c, "Sam", "", "-x", "session key is not a Codex thread id"},
		{"upper-case uuid", good, "linux", c, "Sam", "", "0000000A-0000-7000-8000-00000000000A", "session key is not a Codex thread id"},
		// The order of the reasons: config first, then OS, client, subagent, key.
		{"config before os", off, "windows", "claude-code", "Sam", "", "", "codex_wake is false"},
		{"os before client", good, "windows", "claude-code", "Sam", "", "", "not supported on windows"},
		{"client before subagent", good, "linux", "claude-code", "Sam/x", "Sam", "", "client is not Codex"},
		{"subagent before key", good, "linux", c, "Sam/x", "Sam", "", "subagent identity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := wakeOff(tc.cfg, tc.goos, tc.client, tc.as, tc.par, tc.key); got != tc.want {
				t.Fatalf("wakeOff = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestWakeSubagentOnlyLogsOffOncePerReason(t *testing.T) {
	e := newWakeEnv(t, wakeOpts{})
	if _, err := e.b.Register("Sam", "", "", false); err != nil {
		t.Fatal(err)
	}
	e.mgr.registered("Sam/x", "Sam", wakeKey1, "codex-mcp-client")
	e.mgr.registered("Sam/y", "Sam", wakeKey1, "codex-mcp-client")
	if n := e.logs.count(`reason="subagent identity"`); n != 1 {
		t.Fatalf("subagent off records = %d, want 1, log:\n%s", n, e.logs.all())
	}
	// A different reason still logs once.
	e.mgr.registered("Sam/z", "Sam", wakeKey1, "claude-code")
	e.mgr.registered("Sam/w", "Sam", wakeKey1, "claude-code")
	if n := e.logs.count(`reason="client is not Codex"`); n != 1 {
		t.Fatalf("client off records = %d, want 1, log:\n%s", n, e.logs.all())
	}
}

func TestWakeOffMakesNoConnectionAndNoCommand(t *testing.T) {
	const codex = "codex-mcp-client"
	for _, tc := range []struct {
		name   string
		client string
		key    string
		cfg    func(*config.Config)
		setup  func(e *wakeEnv)
		direct bool // call registered directly with a subagent identity
		reason string
		async  bool // the reason is decided in the bridge goroutine
	}{
		{name: "config off", client: codex, key: wakeKey1, cfg: func(c *config.Config) { c.CodexWake = false }, reason: "codex_wake is false"},
		{name: "not codex", client: "claude-code", key: wakeKey1, reason: "client is not Codex"},
		{name: "subagent", client: codex, key: wakeKey1, direct: true, reason: "subagent identity"},
		{name: "keyless", client: codex, key: "", reason: "no session key"},
		{name: "bad key", client: codex, key: "-x", reason: "session key is not a Codex thread id"},
		{name: "windows", client: codex, key: wakeKey1, setup: func(*wakeEnv) { wakeGOOS = "windows" }, reason: "not supported on windows"},
		{name: "no socket", client: codex, key: wakeKey1, async: true, reason: "no daemon socket",
			setup: func(*wakeEnv) {
				wakeSocketPath = func(context.Context) (string, error) { return "", codexwake.ErrNoSocket }
			}},
		{name: "codex not found", client: codex, key: wakeKey1, async: true, reason: "codex not found",
			setup: func(*wakeEnv) {
				wakeFindCodex = func(context.Context) (codexwake.Queuer, error) { return nil, codexwake.ErrCodexNotFound }
			}},
		{name: "queue unsupported", client: codex, key: wakeKey1, async: true, reason: "codex queue not supported",
			setup: func(*wakeEnv) {
				wakeFindCodex = func(context.Context) (codexwake.Queuer, error) { return nil, codexwake.ErrQueueUnsupported }
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newWakeEnv(t, wakeOpts{cfg: tc.cfg})
			if tc.setup != nil {
				tc.setup(e)
			}
			if tc.direct {
				if _, err := e.b.Register("Sam", "", "", false); err != nil {
					t.Fatal(err)
				}
				e.mgr.registered("Sam/x", "Sam", tc.key, tc.client)
			} else {
				cs := e.connect(tc.client)
				e.register(cs, "Sam", tc.key)
			}
			eventually(t, "the off record", func() bool { return e.logs.count("codex wake off") >= 1 })
			e.dm("Sam", "hello")
			steady(t, "no command, no connection and one off record", func() bool {
				return e.q.count() == 0 && e.d.Connections() == 0 && e.logs.count("codex wake off") == 1
			})
			if got := e.logs.count(`reason="` + tc.reason + `"`); got != 1 {
				t.Fatalf("want one off record with reason %q, log:\n%s", tc.reason, e.logs.all())
			}
		})
	}
}

func TestWakeFiresForDM(t *testing.T) {
	e := newWakeEnv(t, wakeOpts{})
	cs := e.connect("codex-mcp-client")
	e.register(cs, "Sam", wakeKey1)
	e.dm("Sam", "hello")
	eventually(t, "a wake", func() bool { return e.q.count() >= 1 })
	steady(t, "exactly one wake", func() bool { return e.q.count() == 1 })
	if c := e.q.snapshot()[0]; c.thread != wakeKey1 || c.text != wakeText("Sam") {
		t.Fatalf("call = %+v", c)
	}
	// The bridge neither received nor acked: the DM is still there.
	out, _ := call(t, cs, "receive", map[string]any{"as": "Sam"})
	msgs, _ := out["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("receive after a wake: %v", out)
	}
}

func TestWakeRunsCodexQueue(t *testing.T) {
	fk := fakecodex.Install(t)
	t.Setenv("PATH", fk.Dir())
	t.Setenv("CODEX_HOME", t.TempDir())
	e := newWakeEnv(t, wakeOpts{realFind: true, timing: func(tm *codexwake.Timing) { tm.WokenGrace = 3 * time.Second }})
	cs := e.connect("codex-mcp-client")
	e.register(cs, "Sam", wakeKey1)
	e.dm("Sam", "hello")
	eventually(t, "a queue call", func() bool { return len(fk.QueueCalls()) >= 1 })
	setStatus(e.t, e.d, wakeKey1, "active") // the turn the queued message starts
	steady(t, "exactly one queue call", func() bool { return len(fk.QueueCalls()) == 1 })
	var queued [][]string
	for _, c := range fk.Calls() {
		if len(c) > 0 && c[0] == "queue" && len(c) > 1 && c[1] != "--help" {
			queued = append(queued, c)
		}
	}
	if len(queued) != 1 {
		t.Fatalf("calls = %q", fk.Calls())
	}
	want := []string{"queue", "--thread=" + wakeKey1, "--message=" + wakeText("Sam"), "--resume"}
	if strings.Join(queued[0], "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("arguments = %q, want %q", queued[0], want)
	}
}

func TestWakeOwnMessagesNeverFire(t *testing.T) {
	e := newWakeEnv(t, wakeOpts{})
	cs := e.connect("codex-mcp-client")
	e.register(cs, "Sam", wakeKey1)
	call(t, cs, "create_channel", map[string]any{"as": "Sam", "name": "dev", "kind": "ordinary"})
	call(t, cs, "subscribe", map[string]any{"as": "Sam", "channel": "dev"})
	if _, res := call(t, cs, "send", map[string]any{"subject": "s", "as": "Sam", "channel": "dev", "content": "to myself"}); res.IsError {
		t.Fatal("send failed")
	}
	steady(t, "no wake for an own message", func() bool { return e.q.count() == 0 })
	// Control: the same setup does wake for a peer's DM.
	e.dm("Sam", "hello")
	eventually(t, "a wake for the DM", func() bool { return e.q.count() == 1 })
}

func TestWakeParkedOnlyDMs(t *testing.T) {
	e := newWakeEnv(t, wakeOpts{})
	cs := e.connect("codex-mcp-client")
	e.register(cs, "Sam", wakeKey1)
	call(t, cs, "create_channel", map[string]any{"as": "Sam", "name": "dev", "kind": "ordinary"})
	call(t, cs, "subscribe", map[string]any{"as": "Sam", "channel": "dev"})
	if err := e.peer.Park("Sam"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.peer.Send("Kim", bus.SendInput{Channel: "dev", Content: "channel news"}); err != nil {
		t.Fatal(err)
	}
	steady(t, "no wake for a channel message while parked", func() bool { return e.q.count() == 0 })
	e.dm("Sam", "just for you")
	eventually(t, "a wake for the DM", func() bool { return e.q.count() == 1 })
	steady(t, "one wake", func() bool { return e.q.count() == 1 })
	if !e.peer.Parked("Sam") {
		t.Fatal("a wake must leave the park in place")
	}
}

func TestWakeDrainSilences(t *testing.T) {
	e := newWakeEnv(t, wakeOpts{})
	cs := e.connect("codex-mcp-client")
	e.register(cs, "Sam", wakeKey1)
	// Control: before the drain a DM wakes.
	e.dm("Sam", "hello")
	eventually(t, "the control wake", func() bool { return e.q.count() == 1 })
	out, _ := call(t, cs, "receive", map[string]any{"as": "Sam"})
	call(t, cs, "receive", map[string]any{"as": "Sam", "ack": out["batch"]})
	// The drain starts; Sam reads the drain message and replies ready.
	if _, _, err := e.peer.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	out, _ = call(t, cs, "receive", map[string]any{"as": "Sam", "ack": out["batch"]})
	if msgs, _ := out["messages"].([]any); len(msgs) == 0 {
		t.Fatalf("no drain message: %v", out)
	}
	if _, res := call(t, cs, "send", map[string]any{"subject": "s", "as": "Sam", "channel": string(bus.DMChannel(bus.CoordinatorName)), "content": "ready"}); res.IsError {
		t.Fatal("ready reply failed")
	}
	if !e.b.DrainSilencesStop("Sam") {
		t.Fatal("setup: the drain must silence Sam now")
	}
	before := e.q.count()
	setStatus(e.t, e.d, wakeKey1, "idle")
	e.dm("Sam", "after the drain started")
	steady(t, "no wake while the drain silences Sam", func() bool { return e.q.count() == before })
}

func TestWakeReceiveClearsLoopGuard(t *testing.T) {
	e := newWakeEnv(t, wakeOpts{})
	e.q.leave = true // the thread stays idle, so the bridge keeps waking
	cs := e.connect("codex-mcp-client")
	e.register(cs, "Sam", wakeKey1)
	e.dm("Sam", "hello")
	eventually(t, "three wakes", func() bool { return e.q.count() >= 3 })
	steady(t, "the loop guard stops at three", func() bool { return e.q.count() == 3 })

	// A failed receive (a wait longer than the limit) does not clear the guard.
	if _, res := call(t, cs, "receive", map[string]any{"as": "Sam", "wait_seconds": 100000}); !res.IsError {
		t.Fatal("setup: an over-long wait must fail")
	}
	e.dm("Sam", "two")
	steady(t, "no wake after a failed receive", func() bool { return e.q.count() == 3 })

	// A successful receive as a subagent of the process does not either.
	if out, res := call(t, cs, "register", map[string]any{"name": "sub", "parent": "Sam"}); res.IsError || out["as"] != "Sam/sub" {
		t.Fatalf("subagent register: %v", out)
	}
	if _, res := call(t, cs, "receive", map[string]any{"as": "Sam/sub"}); res.IsError {
		t.Fatal("subagent receive failed")
	}
	steady(t, "no wake after a subagent's receive", func() bool { return e.q.count() == 3 })
	if n := e.d.Connections(); n != 1 {
		t.Fatalf("the subagent register changed the bridge: %d connections", n)
	}

	// A successful receive as the bridge's identity does.
	out, res := call(t, cs, "receive", map[string]any{"as": "Sam"})
	if res.IsError {
		t.Fatalf("receive: %v", out)
	}
	e.dm("Sam", "three")
	eventually(t, "wakes resume after Sam's receive", func() bool { return e.q.count() > 3 })
}

func TestWakeReregisterKeepsOneBridge(t *testing.T) {
	e := newWakeEnv(t, wakeOpts{})
	cs := e.connect("codex-mcp-client")
	e.register(cs, "Sam", wakeKey1)
	eventually(t, "the connection", func() bool { return e.d.Connections() == 1 })
	e.register(cs, "Sam", wakeKey1)
	steady(t, "one bridge", func() bool { return e.d.Connections() == 1 && e.lookups.Load() == 1 })
}

func TestWakeRejectedStaysOffOnReregister(t *testing.T) {
	e := newWakeEnv(t, wakeOpts{})
	e.q.outcome = func(n int) codexwake.Outcome {
		if n == 0 {
			return codexwake.OutcomeRejected
		}
		return codexwake.OutcomeQueued
	}
	e.d.AddThread(wakeKey2, "idle")
	cs := e.connect("codex-mcp-client")
	e.register(cs, "Sam", wakeKey1)
	e.dm("Sam", "hello")
	eventually(t, "the off record", func() bool { return e.logs.count(`reason="codex queue rejected the arguments"`) == 1 })
	eventually(t, "the connection closed", func() bool { return e.d.Open() == 0 })
	finds := e.finds.Load()
	e.register(cs, "Sam", wakeKey1)
	steady(t, "a repeat register starts nothing", func() bool {
		return e.d.Open() == 0 && e.finds.Load() == finds && e.logs.count("codex wake off") == 1
	})
	// A new session key starts a new bridge, which wakes thread key2.
	as, _ := e.register(cs, "Sam", wakeKey2)["as"].(string) // a new key is a new conversation: the bus names it Sam2
	if as == "" {
		t.Fatal("no identity")
	}
	e.dm(as, "hello again")
	eventually(t, "a wake on the new thread", func() bool {
		cs := e.q.snapshot()
		if len(cs) >= 2 && cs[len(cs)-1].thread == wakeKey2 {
			return true
		}
		return false
	})
	if e.logs.count("codex wake off") != 1 {
		t.Fatalf("log:\n%s", e.logs.all())
	}
}

func TestWakeRenameRestartsBridge(t *testing.T) {
	e := newWakeEnv(t, wakeOpts{})
	cs := e.connect("codex-mcp-client")
	e.register(cs, "Sam", wakeKey1)
	eventually(t, "the first connection", func() bool { return e.d.Open() == 1 })
	out, res := call(t, cs, "register", map[string]any{"name": "Pat", "rename": true, "session_key": wakeKey1})
	if res.IsError {
		t.Fatalf("rename: %v", out)
	}
	eventually(t, "a second connection", func() bool { return e.d.Connections() == 2 })
	eventually(t, "the first connection closed", func() bool { return e.d.Open() == 1 })
	// A DM to the old name never fires (it may not even be deliverable).
	if _, err := e.peer.Send("Kim", bus.SendInput{Channel: bus.DMChannel("Sam"), Content: "old"}); err != nil {
		t.Fatalf("send to the old name: %v", err)
	}
	steady(t, "no wake for the old name", func() bool { return e.q.count() == 0 })
	e.dm("Pat", "new")
	eventually(t, "a wake for the new name", func() bool { return e.q.count() == 1 })
	if c := e.q.snapshot()[0]; c.text != wakeText("Pat") {
		t.Fatalf("text = %q", c.text)
	}
}

func TestWakeNewSessionKeyRebinds(t *testing.T) {
	e := newWakeEnv(t, wakeOpts{})
	e.d.AddThread(wakeKey2, "idle")
	cs := e.connect("codex-mcp-client")
	e.register(cs, "Sam", wakeKey1)
	eventually(t, "the first connection", func() bool { return e.d.Open() == 1 })
	e.mgr.registered("Sam", "", wakeKey2, "codex-mcp-client")
	eventually(t, "the new connection", func() bool { return e.d.Connections() == 2 && e.d.Open() == 1 })
	e.dm("Sam", "hello")
	eventually(t, "a wake", func() bool { return e.q.count() >= 1 })
	for _, c := range e.q.snapshot() {
		if c.thread != wakeKey2 {
			t.Fatalf("woke %s, want only %s", c.thread, wakeKey2)
		}
	}
}

func TestWakeKeylessReregisterStops(t *testing.T) {
	e := newWakeEnv(t, wakeOpts{})
	cs := e.connect("codex-mcp-client")
	e.register(cs, "Sam", wakeKey1)
	eventually(t, "the connection", func() bool { return e.d.Open() == 1 })
	e.mgr.registered("Sam", "", "", "codex-mcp-client")
	eventually(t, "the connection closed", func() bool { return e.d.Open() == 0 })
	e.dm("Sam", "hello")
	steady(t, "no wake", func() bool { return e.q.count() == 0 })
	if n := e.logs.count(`reason="no session key"`); n != 1 {
		t.Fatalf("want one no-session-key record, log:\n%s", e.logs.all())
	}
	e.mgr.registered("Sam", "", "", "codex-mcp-client") // a repeat logs nothing more
	if n := e.logs.count(`reason="no session key"`); n != 1 {
		t.Fatalf("repeat logged again:\n%s", e.logs.all())
	}
}

func TestWakeSecondProcessDoesNotFire(t *testing.T) {
	e := newWakeEnv(t, wakeOpts{})
	cs := e.connect("codex-mcp-client")
	e.register(cs, "Sam", wakeKey1)
	eventually(t, "the first bridge", func() bool { return e.d.Open() == 1 })

	b2 := openWakeBus(t, e.cfg)
	ctx, cancel := context.WithCancel(context.Background())
	mgr2 := newWakeManager(ctx, b2, e.cfg, slog.New(e.logs))
	t.Cleanup(func() { mgr2.stop(); cancel() })
	cs2 := connectWake(t, b2, e.cfg, mgr2, slog.New(e.logs), "codex-mcp-client")
	e.register(cs2, "Sam", wakeKey1)
	if e.b.Owns("Sam") || !b2.Owns("Sam") {
		t.Fatal("setup: the second process must own Sam now")
	}
	eventually(t, "both bridges connected", func() bool { return e.d.Open() == 2 })
	e.dm("Sam", "hello")
	eventually(t, "a wake", func() bool { return e.q.count() >= 1 })
	steady(t, "one wake in total", func() bool { return e.q.count() == 1 })
}

func TestWakeRegisterDoesNotBlock(t *testing.T) {
	e := newWakeEnv(t, wakeOpts{})
	slow := func(ctx context.Context) {
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
	wakeSocketPath = func(ctx context.Context) (string, error) { slow(ctx); return "", codexwake.ErrNoSocket }
	wakeFindCodex = func(ctx context.Context) (codexwake.Queuer, error) { slow(ctx); return nil, codexwake.ErrCodexNotFound }
	cs := e.connect("codex-mcp-client")
	start := time.Now()
	e.register(cs, "Sam", wakeKey1)
	if d := time.Since(start); d > 300*time.Millisecond {
		t.Fatalf("register took %v", d)
	}
}

func TestWakeToolCallsDoNotWaitOnCommand(t *testing.T) {
	e := newWakeEnv(t, wakeOpts{})
	e.q.block = true
	cs := e.connect("codex-mcp-client")
	e.register(cs, "Sam", wakeKey1)
	e.dm("Sam", "hello")
	select {
	case <-e.q.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the command never started")
	}
	start := time.Now()
	if _, res := call(t, cs, "send", map[string]any{"subject": "s", "as": "Sam", "channel": string(bus.DMChannel("Kim")), "content": "x"}); res.IsError {
		t.Fatal("send failed")
	}
	call(t, cs, "receive", map[string]any{"as": "Sam"})
	if d := time.Since(start); d > 300*time.Millisecond {
		t.Fatalf("tool calls took %v with a command running", d)
	}
}

func TestWakeStopWaits(t *testing.T) {
	e := newWakeEnv(t, wakeOpts{})
	e.q.block = true
	cs := e.connect("codex-mcp-client")
	e.register(cs, "Sam", wakeKey1)
	e.dm("Sam", "hello")
	select {
	case <-e.q.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the command never started")
	}
	e.mgr.mu.Lock()
	run := e.mgr.cur
	e.mgr.mu.Unlock()
	e.mgr.stop()
	if !e.q.ctxDone.Load() {
		t.Fatal("the command's context was not canceled")
	}
	select {
	case <-run.done:
	default:
		t.Fatal("stop returned before the bridge goroutine ended")
	}
	eventually(t, "the connection closed", func() bool { return e.d.Open() == 0 })
	e.mgr.registered("Sam", "", wakeKey1, "codex-mcp-client") // after stop, nothing starts
	steady(t, "no bridge after stop", func() bool { return e.d.Open() == 0 })
}

func TestWakeNilManagerIsInert(t *testing.T) {
	var m *wakeManager
	m.registered("Sam", "", wakeKey1, "codex-mcp-client")
	m.received("Sam")
	m.stop()
}

func TestWakeLookupFailureNotCodexSentinelMessages(t *testing.T) {
	// An unrecognized lookup error is reported as "codex lookup failed".
	e := newWakeEnv(t, wakeOpts{})
	wakeFindCodex = func(context.Context) (codexwake.Queuer, error) { return nil, errors.New("boom") }
	cs := e.connect("codex-mcp-client")
	e.register(cs, "Sam", wakeKey1)
	eventually(t, "the off record", func() bool { return e.logs.count(`reason="codex lookup failed"`) == 1 })
}

func TestWakeHeadlessCap(t *testing.T) {
	e := newWakeEnv(t, wakeOpts{timing: func(tm *codexwake.Timing) { tm.MaxHeadlessWakes = 3 }})
	cs := e.connect("codex-mcp-client")
	e.register(cs, "Sam", wakeKey1)
	for i := 1; i <= 3; i++ {
		e.dm("Sam", "hello")
		eventually(t, "a wake", func() bool { return e.q.count() == i })
		// The wake turn ends after the agent receives, which clears the loop guard.
		if out, res := call(t, cs, "receive", map[string]any{"as": "Sam"}); res.IsError {
			t.Fatalf("receive: %v", out)
		}
		setStatus(e.t, e.d, wakeKey1, "idle")
	}
	e.dm("Sam", "fourth")
	steady(t, "no fourth wake", func() bool { return e.q.count() == 3 })
	eventually(t, "the cap line", func() bool { return e.logs.count("codex headless wake cap reached") == 1 })

	// The bridge's own text is not a human prompt: the hook changes nothing.
	cli.UnparkHook(e.cfg, "Sam", cli.HookInput{Prompt: wakeText("Sam")}, "", io.Discard)
	steady(t, "still capped after a wake prompt", func() bool { return e.q.count() == 3 })

	cli.UnparkHook(e.cfg, "Sam", cli.HookInput{Prompt: "go on"}, "", io.Discard)
	eventually(t, "a wake after a typed prompt", func() bool { return e.q.count() == 4 })
	if n := e.logs.count("codex headless wake cap cleared"); n != 1 {
		t.Fatalf("cap cleared logged %d times:\n%s", n, e.logs.all())
	}
}

func TestWakeSecondProcessLeavesMarker(t *testing.T) {
	// The test holds the bridge's first evaluation at the start of Prompt,
	// takes Sam over on a second bus while it waits there, and then lets it
	// go: evaluate runs in a process that no longer owns Sam (Prompt is
	// empty), which proves the bridge did evaluate. No timing decides the
	// order.
	entered, release := make(chan struct{}), make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	oldHook := wakeBeforePrompt
	t.Cleanup(func() { wakeBeforePrompt = oldHook }) // runs after the env is torn down
	var entries atomic.Int32
	wakeBeforePrompt = func(string) {
		entries.Add(1)
		first := false
		enterOnce.Do(func() { first = true })
		if first {
			close(entered)
			<-release
		}
	}
	e := newWakeEnv(t, wakeOpts{})
	freeHook := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(freeHook) // runs before e.mgr.stop: a failed test must not leave Prompt blocked
	cs := e.connect("codex-mcp-client")
	e.register(cs, "Sam", wakeKey1)
	eventually(t, "the bridge", func() bool { return e.d.Open() == 1 })
	cli.UnparkHook(e.cfg, "Sam", cli.HookInput{Prompt: "go on"}, "", io.Discard)

	e.dm("Sam", "hello") // the bridge's Wait returns and its evaluation starts
	select {
	case <-entered: // evaluate is running, before it has asked who owns Sam
	case <-time.After(5 * time.Second):
		t.Fatal("the bridge never evaluated")
	}
	// Another process takes Sam over, without a bridge of its own.
	b2 := openWakeBus(t, e.cfg)
	if _, err := b2.RegisterSession(bus.RegisterOptions{Name: "Sam", SessionKey: wakeKey1, Resume: true, Harness: "codex-mcp-client"}); err != nil {
		t.Fatal(err)
	}
	if e.b.Owns("Sam") || !b2.Owns("Sam") {
		t.Fatal("setup: the second process must own Sam now")
	}
	freeHook()
	// The held Prompt returned "" and the bridge evaluated again: a second
	// entry into Prompt is the signal that the first evaluation finished, so
	// the steady check below does not pass before the bridge has looked.
	eventually(t, "Prompt returned and the bridge evaluated again", func() bool { return entries.Load() >= 2 })
	steady(t, "the process that does not own Sam does not wake", func() bool { return e.q.count() == 0 })
	if !b2.TakeHumanTurn("Sam") {
		t.Fatal("the process that does not own Sam consumed the marker")
	}
}

// targetRow reads Sam's wake target row from the env's peer handle.
func (e *wakeEnv) targetRow(name string) (bus.CodexWakeTarget, bool) {
	e.t.Helper()
	row, ok, err := e.peer.CodexWakeTargetFor(name)
	if err != nil {
		e.t.Fatal(err)
	}
	return row, ok
}

func TestWakeArmsTargetRow(t *testing.T) {
	e := newWakeEnv(t, wakeOpts{})
	cs := e.connect("codex-mcp-client")
	e.register(cs, "Sam", wakeKey1)
	eventually(t, "the target row", func() bool { _, ok := e.targetRow("Sam"); return ok })
	row, _ := e.targetRow("Sam")
	if row.ThreadID != wakeKey1 || row.SocketPath != e.d.SocketPath() {
		t.Fatalf("row = %+v, want thread %s socket %s", row, wakeKey1, e.d.SocketPath())
	}
	if h := e.b.Harness(); row.Daemon != h {
		t.Fatalf("harness = %+v, want %+v", row.Daemon, h)
	}
}

func TestWakeCapSurvivesNewProcess(t *testing.T) {
	e := newWakeEnv(t, wakeOpts{timing: func(tm *codexwake.Timing) { tm.MaxHeadlessWakes = 3 }})
	cs := e.connect("codex-mcp-client")
	e.register(cs, "Sam", wakeKey1)
	for i := 1; i <= 3; i++ {
		e.dm("Sam", "hello")
		eventually(t, "a wake", func() bool { return e.q.count() == i })
		if out, res := call(t, cs, "receive", map[string]any{"as": "Sam"}); res.IsError {
			t.Fatalf("receive: %v", out)
		}
		setStatus(e.t, e.d, wakeKey1, "idle")
	}
	e.mgr.stop()
	if err := e.b.EndSessions(); err != nil {
		t.Fatal(err)
	}
	if row, ok := e.targetRow("Sam"); !ok || row.HeadlessWakes != 3 {
		t.Fatalf("row after three wakes = %+v ok=%v, want headless 3", row, ok)
	}

	// A second process: its own handle and manager, the same identity.
	b2 := openWakeBus(t, e.cfg)
	ctx, cancel := context.WithCancel(context.Background())
	mgr2 := newWakeManager(ctx, b2, e.cfg, slog.New(e.logs))
	t.Cleanup(func() { mgr2.stop(); cancel() })
	cs2 := connectWake(t, b2, e.cfg, mgr2, slog.New(e.logs), "codex-mcp-client")
	e.register(cs2, "Sam", wakeKey1)
	eventually(t, "the new bridge", func() bool { return e.d.Open() == 1 })
	e.dm("Sam", "again")
	steady(t, "no command from the new process", func() bool { return e.q.count() == 3 })
	eventually(t, "the cap line", func() bool { return e.logs.count("codex headless wake cap reached") >= 1 })

	cli.UnparkHook(e.cfg, "Sam", cli.HookInput{Prompt: "go on"}, "", io.Discard)
	eventually(t, "one command after a typed prompt", func() bool { return e.q.count() == 4 })
	setStatus(e.t, e.d, wakeKey1, "idle")
	if out, res := call(t, cs2, "receive", map[string]any{"as": "Sam"}); res.IsError {
		t.Fatalf("receive: %v", out)
	}
}

func TestWakeReceiveZeroesUnanswered(t *testing.T) {
	e := newWakeEnv(t, wakeOpts{})
	cs := e.connect("codex-mcp-client")
	e.register(cs, "Sam", wakeKey1)
	eventually(t, "the target row", func() bool { _, ok := e.targetRow("Sam"); return ok })
	if err := e.b.EndSessions(); err != nil {
		t.Fatal(err)
	}
	row, _ := e.targetRow("Sam")
	if ok, err := e.peer.ClaimCodexWake(row, 3, 3); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	if row, _ = e.targetRow("Sam"); row.WakesUnanswered != 1 {
		t.Fatalf("wakes_unanswered = %d, want 1", row.WakesUnanswered)
	}
	e.register(cs, "Sam", wakeKey1)
	if out, res := call(t, cs, "receive", map[string]any{"as": "Sam"}); res.IsError {
		t.Fatalf("receive: %v", out)
	}
	if row, _ = e.targetRow("Sam"); row.WakesUnanswered != 0 {
		t.Fatalf("wakes_unanswered after receive = %d, want 0", row.WakesUnanswered)
	}
}

func TestWakeNonCodexRegisterDropsTarget(t *testing.T) {
	e := newWakeEnv(t, wakeOpts{})
	cs := e.connect("codex-mcp-client")
	e.register(cs, "Sam", wakeKey1)
	eventually(t, "the target row", func() bool { _, ok := e.targetRow("Sam"); return ok })
	if err := e.b.EndSessions(); err != nil {
		t.Fatal(err)
	}
	e.mgr.stop() // the old bridge must not re-arm the row
	if _, ok := e.targetRow("Sam"); !ok {
		t.Fatal("setup: the row must outlive the session")
	}
	// A Claude client takes the freed name in a process with its own manager.
	b2 := openWakeBus(t, e.cfg)
	ctx, cancel := context.WithCancel(context.Background())
	mgr2 := newWakeManager(ctx, b2, e.cfg, slog.New(e.logs))
	t.Cleanup(func() { mgr2.stop(); cancel() })
	cs2 := connectWake(t, b2, e.cfg, mgr2, slog.New(e.logs), "claude-code")
	e.register(cs2, "Sam", "")
	if _, ok := e.targetRow("Sam"); ok {
		t.Fatal("the row survived a register by a client that is not Codex")
	}
}

// A client that is not Codex registers while a Codex Sam is live: the bus
// names it Sam2, and Sam's target row stays (the drop uses the resolved name).
func TestWakeNonCodexRegisterBesideLiveCodexKeepsRow(t *testing.T) {
	e := newWakeEnv(t, wakeOpts{})
	cs := e.connect("codex-mcp-client")
	e.register(cs, "Sam", wakeKey1)
	eventually(t, "the target row", func() bool { _, ok := e.targetRow("Sam"); return ok })
	out := e.register(e.connect("claude-code"), "Sam", wakeKey2) // another key: another conversation
	if as, _ := out["as"].(string); as != "Sam2" {
		t.Fatalf("as = %v, want Sam2", out["as"])
	}
	if row, ok := e.targetRow("Sam"); !ok || row.ThreadID != wakeKey1 {
		t.Fatalf("Sam's row = %+v ok=%v, want it kept for thread %s", row, ok, wakeKey1)
	}
	if _, ok := e.targetRow("Sam2"); ok {
		t.Fatal("Sam2 has a target row")
	}
}

// A client that is not Codex takes the freed name under the Codex thread's own
// session key: RegisterSession keeps a row bound to that key, so the manager's
// drop is what removes it.
func TestWakeNonCodexRegisterWithThreadKeyDropsTarget(t *testing.T) {
	e := newWakeEnv(t, wakeOpts{})
	cs := e.connect("codex-mcp-client")
	e.register(cs, "Sam", wakeKey1)
	eventually(t, "the target row", func() bool { _, ok := e.targetRow("Sam"); return ok })
	if err := e.b.EndSessions(); err != nil {
		t.Fatal(err)
	}
	e.mgr.stop()
	e.register(e.connect("claude-code"), "Sam", wakeKey1)
	if _, ok := e.targetRow("Sam"); ok {
		t.Fatal("the row survived a register by a client that is not Codex")
	}
}

func TestWakeCoordinatorMessagesAndTheCap(t *testing.T) {
	e := newWakeEnv(t, wakeOpts{timing: func(tm *codexwake.Timing) { tm.MaxHeadlessWakes = 1 }})
	cs := e.connect("codex-mcp-client")
	e.register(cs, "Sam", wakeKey1)
	ack := ""
	woke := func(want int) {
		t.Helper()
		eventually(t, "a wake", func() bool { return e.q.count() == want })
		args := map[string]any{"as": "Sam"}
		if ack != "" {
			args["ack"] = ack
		}
		out, res := call(t, cs, "receive", args)
		if res.IsError {
			t.Fatalf("receive: %v", out)
		}
		ack, _ = out["batch"].(string)
		setStatus(e.t, e.d, wakeKey1, "idle")
	}
	headless := func(want int) {
		t.Helper()
		// The count is written after the command returns, so wait for it.
		eventually(t, fmt.Sprintf("headless count %d", want), func() bool {
			row, ok := e.targetRow("Sam")
			return ok && row.HeadlessWakes == want
		})
	}

	// Coordinator-only wakes are not counted.
	if _, _, err := e.peer.StartDrain("test"); err != nil {
		t.Fatal(err)
	}
	woke(1)
	headless(0)
	if _, _, err := e.peer.CancelDrain(); err != nil {
		t.Fatal(err)
	}
	woke(2)
	headless(0)

	// A peer DM is counted and reaches the cap of 1.
	e.dm("Sam", "hello")
	woke(3)
	headless(1)

	// At the cap a peer DM waits.
	e.dm("Sam", "capped")
	steady(t, "no command at the cap", func() bool { return e.q.count() == 3 })

	// A drain starting with the peer DM still unread wakes through the cap.
	if _, _, err := e.peer.StartDrain("test"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the mixed wake", func() bool { return e.q.count() == 4 })
	headless(2)
}

// Each coordinator message exempts one wake from the cap, not every later
// wake: an agent that receives without consuming the message does not keep the
// bridge firing (decision 12, amended 2026-12-17).
func TestWakeCoordinatorMessageExemptsOneWake(t *testing.T) {
	recv := func(e *wakeEnv, cs *mcp.ClientSession, args map[string]any) {
		t.Helper()
		out, res := call(t, cs, "receive", args)
		if res.IsError {
			t.Fatalf("receive: %v", out)
		}
		setStatus(e.t, e.d, wakeKey1, "idle")
	}
	t.Run("bare receive", func(t *testing.T) {
		e := newWakeEnv(t, wakeOpts{timing: func(tm *codexwake.Timing) { tm.MaxHeadlessWakes = 1 }})
		cs := e.connect("codex-mcp-client")
		e.register(cs, "Sam", wakeKey1)
		// A peer DM received and not acked puts the count at the cap.
		e.dm("Sam", "hello")
		eventually(t, "wake 1", func() bool { return e.q.count() == 1 })
		recv(e, cs, map[string]any{"as": "Sam"})
		eventually(t, "headless count 1", func() bool { row, ok := e.targetRow("Sam"); return ok && row.HeadlessWakes == 1 })
		if _, _, err := e.peer.StartDrain("test"); err != nil {
			t.Fatal(err)
		}
		// The drain messages wake once, through the cap. A bare receive gets
		// the unacked batch back and consumes neither of them.
		eventually(t, "the exempt wake", func() bool { return e.q.count() == 2 })
		recv(e, cs, map[string]any{"as": "Sam"})
		steady(t, "no further command", func() bool { return e.q.count() == 2 })
		if row, _ := e.targetRow("Sam"); row.HeadlessWakes != 1 {
			t.Fatalf("headless count = %d, want 1", row.HeadlessWakes)
		}
	})
	t.Run("filtered receive", func(t *testing.T) {
		e := newWakeEnv(t, wakeOpts{timing: func(tm *codexwake.Timing) { tm.MaxHeadlessWakes = 1 }})
		cs := e.connect("codex-mcp-client")
		e.register(cs, "Sam", wakeKey1)
		if _, _, err := e.peer.StartDrain("test"); err != nil {
			t.Fatal(err)
		}
		// The agent acks correctly but only ever reads its inbox, so the
		// notice on general stays unreceived.
		ack := ""
		for i := 1; i <= 2; i++ {
			eventually(t, fmt.Sprintf("wake %d", i), func() bool { return e.q.count() == i })
			args := map[string]any{"as": "Sam", "channels": []string{"dm/Sam"}}
			if ack != "" {
				args["ack"] = ack
			}
			out, res := call(t, cs, "receive", args)
			if res.IsError {
				t.Fatalf("receive: %v", out)
			}
			if b, _ := out["batch"].(string); b != "" {
				ack = b
			}
			setStatus(e.t, e.d, wakeKey1, "idle")
		}
		// Wake 1 was exempt; wake 2 is an ordinary one for the leftover
		// notice, counted and so the last one under the cap of 1.
		steady(t, "no command past the cap", func() bool { return e.q.count() == 2 })
	})
}
