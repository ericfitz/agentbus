package mcpserver

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/cli"
	"github.com/ericfitz/agentbus/internal/codexwake"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/procs"
)

// unloadedTiming holds the outliving waker's delays and caps (ADR 0039).
// Tests shorten the delays and raise the caps.
type unloadedTiming struct {
	Poll, Settle, Grace        time.Duration // 5 s, 2 s, 90 s
	MaxHeadless, MaxUnanswered int           // 3, 3
}

func defaultUnloadedTiming() unloadedTiming {
	return unloadedTiming{
		Poll: 5 * time.Second, Settle: 2 * time.Second, Grace: 90 * time.Second,
		MaxHeadless: 3, MaxUnanswered: 3,
	}
}

// unloadedProbeRetry is how long a process whose probes failed waits before it
// probes again; it does not compete for the lease meanwhile (builder's call 5).
const unloadedProbeRetry = 60 * time.Second

// unloadedTimingFor is a seam: tests shorten the loop's Poll.
var unloadedTimingFor = defaultUnloadedTiming

// leaseHeld is the unloadedWaker.lease state while this process holds the lease.
const leaseHeld = "held"

// offRejectedUnloaded is the reason the waker turns itself off on exit 2.
const offRejectedUnloaded = "codex queue rejected the arguments"

// Per-target backoff after an attempt that did not pass the daemon checks.
const (
	unloadedBackoffMin = 5 * time.Second
	unloadedBackoffMax = 5 * time.Minute
)

// unloadedBackoff is one sender's current delay and earliest next attempt.
type unloadedBackoff struct {
	delay time.Duration
	next  time.Time
}

// unloadedWaker wakes Codex threads whose own agentbus mcp has exited. One
// pass checks every candidate row once; the loop, probes and lease around it
// belong to the caller.
type unloadedWaker struct {
	b      *bus.Bus
	cfg    config.Config
	log    *slog.Logger
	q      codexwake.Queuer
	socket string // the daemon socket this process resolved
	t      unloadedTiming
	table  procs.Table
	sleep  func(context.Context, time.Duration) error
	// flags marks log keys already logged, so a state logs once until it
	// changes (the bridge's set/clear pattern).
	flags map[string]bool
	// backoff is the per-sender retry state of target, in memory and never
	// pruned (it holds the few names this process has seen).
	backoff map[string]unloadedBackoff

	// Loop state, used by tick only: whether the probes passed, when to
	// probe next, whether (and why not) this process held the lease at the
	// last tick, and whether the waker has ended for this process.
	probed    bool
	nextProbe time.Time
	lease     string // "held", or why the lease was not held, at the last tick
	ended     string
}

func newUnloadedWaker(b *bus.Bus, cfg config.Config, log *slog.Logger, t unloadedTiming) *unloadedWaker {
	return &unloadedWaker{b: b, cfg: cfg, log: log, t: t, table: procs.System, sleep: sleepCtx, flags: map[string]bool{}}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	tm := time.NewTimer(d)
	defer tm.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-tm.C:
		return nil
	}
}

// StartUnloadedWaker starts the waker for this process and returns a func that
// cancels it, waits for it (a running codex queue is killed) and releases the
// lease. It starts nothing, and the func does nothing, when codex_wake or
// codex_wake_unloaded is false or on Windows. The config is read once, here.
func StartUnloadedWaker(ctx context.Context, b *bus.Bus, cfg config.Config, log *slog.Logger) (stop func()) {
	if !cfg.CodexWake || !cfg.CodexWakeUnloaded || wakeGOOS == "windows" || runtime.GOOS == "windows" {
		return func() {}
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	ctx, cancel := context.WithCancel(ctx)
	w := newUnloadedWaker(b, cfg, log, unloadedTimingFor())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if w.tick(ctx) != "" {
				return
			}
			if sleepCtx(ctx, w.t.Poll) != nil {
				return
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			<-done
			b.ReleaseCodexWakeLease()
			log.Debug("codex unloaded wake stopped")
		})
	}
}

// probe runs the socket lookup and the codex lookup once. It returns the
// reason for a failure, or "" and sets socket and q.
func (w *unloadedWaker) probe(ctx context.Context) string {
	sock, err := wakeSocketPath(ctx)
	if err != nil {
		w.log.Debug("codex unloaded wake: socket lookup failed", "err", err)
		return "no daemon socket"
	}
	q, err := wakeFindCodex(ctx)
	if err != nil {
		w.log.Debug("codex unloaded wake: codex lookup failed", "err", err)
		switch {
		case errors.Is(err, codexwake.ErrCodexNotFound):
			return "codex not found"
		case errors.Is(err, codexwake.ErrQueueUnsupported):
			return "codex queue not supported"
		}
		return "codex lookup failed"
	}
	w.socket, w.q = sock, q
	return ""
}

// tick is one iteration: probes, lease, pass. A non-empty off means the waker
// has ended for this process; the lease is released.
func (w *unloadedWaker) tick(ctx context.Context) (off string) {
	if w.ended != "" {
		return w.ended
	}
	if ctx.Err() != nil {
		return ""
	}
	if !w.probed {
		now := w.b.Now()
		if now.Before(w.nextProbe) {
			return ""
		}
		reason := w.probe(ctx)
		if ctx.Err() != nil {
			return ""
		}
		if reason != "" {
			w.nextProbe = now.Add(unloadedProbeRetry)
			if w.set("probe:" + reason) {
				w.log.Info("codex unloaded wake off", "reason", reason)
			}
			return ""
		}
		w.probed = true
	}
	hold, why := w.b.TakeCodexWakeLeaseWhy()
	state := why
	if hold {
		state = leaseHeld
	}
	if state != w.lease {
		w.lease = state
		if hold {
			w.log.Info("codex unloaded wake: this process holds the lease")
		} else {
			w.log.Info("codex unloaded wake: not holding the lease", "reason", why)
		}
	}
	if !hold {
		return ""
	}
	_, off = w.pass(ctx, w.b.TakeCodexWakeLease)
	if off != "" {
		w.log.Info("codex unloaded wake off", "reason", off)
		w.b.ReleaseCodexWakeLease()
		w.ended = off
	}
	return off
}

func (w *unloadedWaker) set(k string) bool {
	if w.flags == nil {
		w.flags = map[string]bool{}
	}
	if w.flags[k] {
		return false
	}
	w.flags[k] = true
	return true
}

func (w *unloadedWaker) clear(k string) { delete(w.flags, k) }

// Reads the daemon can give for one thread (builder's call 7).
const (
	readLoaded   = "loaded"   // listed and idle
	readUnloaded = "unloaded" // not listed and notLoaded
	readOther    = ""         // anything else: no command
)

// pass checks every candidate once. hold is asked before each candidate; false
// ends the pass. off is non-empty when this process's waker must stop (exit 2).
// Any failed step skips the target; a failed drain read, a failed candidate
// read and a lost daemon connection end the pass.
func (w *unloadedWaker) pass(ctx context.Context, hold func() bool) (fired int, off string) {
	if !w.drainNone() {
		return 0, ""
	}
	cands, err := w.b.CodexWakeCandidates()
	if err != nil {
		if w.set("candidates") {
			w.log.Warn("codex unloaded wake: reading the targets failed", "err", err)
		}
		return 0, ""
	}
	w.clear("candidates")
	p := &unloadedPass{w: w}
	defer p.close()
	for _, t := range cands {
		if ctx.Err() != nil || !hold() {
			break
		}
		n, o, end := p.target(ctx, t)
		fired += n
		if o != "" {
			return fired, o
		}
		if end {
			break
		}
	}
	return fired, ""
}

// drainNone is rule 8: the upgrade drain is readable and in phase none. An
// unknown phase is a read error and gives false.
func (w *unloadedWaker) drainNone() bool {
	st, err := w.b.DrainStatus()
	if err != nil {
		if w.set("drain") {
			w.log.Warn("codex unloaded wake: reading the upgrade drain failed", "err", err)
		}
		return false
	}
	w.clear("drain")
	return st.Phase == bus.DrainNone
}

// unloadedPass is the state of one pass: the daemon connection, dialed once
// and only for a target that already has a qualifying message.
type unloadedPass struct {
	w *unloadedWaker
	c *codexwake.Client
}

func (p *unloadedPass) close() {
	if p.c != nil {
		_ = p.c.Close()
		p.c = nil
	}
}

// conn returns the connection, dialing it on first use. A dial failure logs
// once and ends the pass.
func (p *unloadedPass) conn(ctx context.Context) (*codexwake.Client, bool) {
	if p.c != nil {
		return p.c, true
	}
	c, err := codexwake.Dial(ctx, codexwake.DialOptions{SocketPath: p.w.socket, Version: Version, Log: p.w.log})
	if err != nil {
		if ctx.Err() == nil && p.w.set("daemon") {
			p.w.log.Warn("codex unloaded wake: the Codex daemon is unreachable", "err", err)
		}
		return nil, false
	}
	p.w.clear("daemon")
	p.c = c
	return c, true
}

// read is one look at the thread: loaded and idle, not loaded, or anything
// else. An RPC error (a thread the daemon does not know) is readOther with a
// nil error; any other error means the connection is gone.
func (p *unloadedPass) read(ctx context.Context, c *codexwake.Client, threadID string) (string, error) {
	ids, err := c.LoadedThreads(ctx)
	if err != nil {
		return p.rpc(err, "")
	}
	p.w.clear("listrpc")
	st, err := c.StatusOf(ctx, threadID)
	if err != nil {
		return p.rpc(err, threadID)
	}
	p.w.clear("rpc:" + threadID)
	if st != codexwake.StatusSystemError {
		p.w.clear("systemerror:" + threadID)
	}
	listed := slices.Contains(ids, threadID)
	switch {
	case listed && st == codexwake.StatusIdle:
		return readLoaded, nil
	case !listed && st == codexwake.StatusNotLoaded:
		return readUnloaded, nil
	}
	switch st {
	case codexwake.StatusSystemError:
		if p.w.set("systemerror:" + threadID) {
			p.w.log.Warn("codex unloaded wake: the thread is in systemError; no command", "thread", threadID)
		}
	case codexwake.StatusIdle, codexwake.StatusActive, codexwake.StatusNotLoaded:
	default:
		if p.w.set("unknown:" + string(st)) {
			p.w.log.Warn("codex unloaded wake: unknown thread status; no command", "status", string(st))
		}
	}
	return readOther, nil
}

// rpc maps an error of one read. An RPC error is readOther; threadID is the
// thread a thread-level read named, or "" for the daemon's loaded-thread list,
// whose failure says nothing about one thread.
func (p *unloadedPass) rpc(err error, threadID string) (string, error) {
	var re *codexwake.RPCError
	if errors.As(err, &re) {
		if threadID == "" {
			if p.w.set("listrpc") {
				p.w.log.Warn("codex unloaded wake: the daemon refused the loaded-thread list; no command", "err", err)
			}
			return readOther, nil
		}
		if p.w.set("rpc:" + threadID) {
			p.w.log.Warn("codex unloaded wake: the daemon does not know the thread (deleted?); no command", "thread", threadID, "err", err)
		}
		return readOther, nil
	}
	return readOther, err
}

// target runs rules 2 to 8 for one candidate. end is true when the pass must
// stop (a lost connection, a canceled context).
func (p *unloadedPass) target(ctx context.Context, t bus.CodexWakeTarget) (fired int, off string, end bool) {
	w := p.w
	as := t.Sender
	// Rule 2.
	if !codexwake.ValidThreadID(t.ThreadID) {
		return 0, "", false
	}
	if t.SocketPath != w.socket {
		if w.set("socket:" + as) {
			w.log.Warn("codex unloaded wake: this process resolves another daemon socket; not waking", "as", as)
		}
		return 0, "", false
	}
	w.clear("socket:" + as)
	// Rule 5. No daemon connection exists before this passes.
	text := cli.UnloadedWakePrompt(w.b, w.cfg, as)
	if text == "" {
		delete(w.backoff, as)
		return 0, "", false
	}
	// A human prompt in the thread since the last read zeroes the headless
	// count; read the row after taking it.
	w.b.TakeCodexHumanTurn(as)
	row, ok, err := w.b.CodexWakeTargetFor(as)
	if err != nil || !ok || row.ThreadID != t.ThreadID || row.Off {
		return 0, "", false
	}
	// Rule 7.
	switch {
	case row.WakesUnanswered >= w.t.MaxUnanswered:
		if w.set("loop:" + as) {
			w.log.Warn("codex unloaded wake stopped; waiting for the agent to receive", "as", as)
		}
		return 0, "", false
	case row.HeadlessWakes >= w.t.MaxHeadless:
		if w.set("cap:" + as) {
			w.log.Warn("codex unloaded wake stopped; waiting for a person to prompt the thread", "as", as)
		}
		return 0, "", false
	}
	w.clear("loop:" + as)
	w.clear("cap:" + as)
	if row.LastWakeAt != 0 && w.b.Now().UnixMilli()-row.LastWakeAt < w.t.Grace.Milliseconds() {
		return 0, "", false
	}
	// Backoff: every way out of rule 4 below is a failed attempt, so the
	// attempt is stamped once, before the dial.
	now := w.b.Now()
	bo := w.backoff[as]
	if now.Before(bo.next) {
		return 0, "", false
	}
	bo.delay = min(max(2*bo.delay, unloadedBackoffMin), unloadedBackoffMax)
	bo.next = now.Add(bo.delay)
	if w.backoff == nil {
		w.backoff = map[string]unloadedBackoff{}
	}
	w.backoff[as] = bo
	w.log.Debug("codex unloaded wake: attempt started; the next one waits this long if it fails", "as", as, "delay", bo.delay)
	// Rule 4.
	c, ok := p.conn(ctx)
	if !ok {
		return 0, "", true
	}
	first, err := p.read(ctx, c, row.ThreadID)
	if err != nil {
		return 0, "", true
	}
	if first == readOther {
		return 0, "", false
	}
	if err := w.sleep(ctx, w.t.Settle); err != nil {
		return 0, "", true
	}
	second, err := p.read(ctx, c, row.ThreadID)
	if err != nil {
		return 0, "", true
	}
	if second != first {
		return 0, "", false
	}
	if first == readUnloaded {
		hosted, err := w.b.CodexWakeHosted(row, w.table)
		if err != nil || hosted {
			return 0, "", false
		}
	}
	delete(w.backoff, as)
	// Rule 8 again: the last read before the claim.
	if !w.drainNone() {
		return 0, "", false
	}
	claimed, err := w.b.ClaimCodexWake(row, w.t.MaxHeadless, w.t.MaxUnanswered)
	if err != nil {
		if w.set("claim:" + as) {
			w.log.Warn("codex unloaded wake: claiming the wake failed", "as", as, "err", err)
		}
		return 0, "", false
	}
	w.clear("claim:" + as)
	if !claimed {
		return 0, "", false
	}
	off = p.fire(ctx, row, text, first == readLoaded)
	return 1, off, ctx.Err() != nil
}

// fire runs the command for a claimed row and records how it ended.
func (p *unloadedPass) fire(ctx context.Context, row bus.CodexWakeTarget, text string, loaded bool) (off string) {
	w := p.w
	as := row.Sender
	res, err := w.q.Queue(ctx, row.ThreadID, text)
	if ctx.Err() != nil {
		return ""
	}
	if err != nil {
		if w.set("refused:" + as) {
			w.log.Warn("codex queue refused its input", "as", as, "err", err)
		}
		return ""
	}
	w.clear("refused:" + as)
	switch res.Outcome {
	case codexwake.OutcomeQueued:
		w.log.Info("codex unloaded wake queued", "as", as, "exit", res.ExitCode,
			"ms", res.Duration.Milliseconds(), "confirmed", res.Confirmed, "loaded", loaded)
		w.clear("queuefail:" + as) // a queued run ends a failure streak
		w.record(row, false)
	case codexwake.OutcomeFailed:
		if w.set("queuefail:" + as) {
			w.log.Warn("codex unloaded wake: codex queue failed", "as", as, "exit", res.ExitCode, "stderr", res.Stderr)
		}
		if w.record(row, true) {
			w.log.Warn("codex unloaded wake off for this identity after repeated failures; it resumes when the agent registers again", "as", as)
		}
	case codexwake.OutcomeRejected:
		w.log.Warn("codex queue rejected the arguments; turning the unloaded waker off", "as", as,
			"exit", res.ExitCode, "stderr", res.Stderr)
		return offRejectedUnloaded
	default: // OutcomeUnknown and any value this code does not know
		w.log.Warn("codex queue result unknown; the message may be stored, not retrying",
			"as", as, "outcome", res.Outcome.String(), "exit", res.ExitCode, "stderr", res.Stderr)
	}
	return ""
}

// record stores how a fire ended. The bus applies it only while the row is
// still bound to the thread fired at, so a result from an old thread cannot
// land on a row re-armed under another. It reports whether the row is now off.
func (w *unloadedWaker) record(fired bus.CodexWakeTarget, failed bool) (off bool) {
	off, err := w.b.NoteCodexWakeResult(fired.Sender, fired.ThreadID, failed)
	if err != nil {
		w.log.Warn("codex unloaded wake: recording the result failed", "as", fired.Sender, "err", err)
		return false
	}
	return off
}
