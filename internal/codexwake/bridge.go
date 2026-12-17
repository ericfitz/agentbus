package codexwake

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// Queuer runs one `codex queue` command. *Codex implements it.
type Queuer interface {
	Queue(ctx context.Context, threadID, text string) (Result, error)
}

// Timing holds the bridge's delays. Tests shorten them.
type Timing struct {
	Settle, Poll, WokenPoll, WokenGrace time.Duration
	BackoffMin, BackoffMax              time.Duration // daemon connection
	QueueBackoffMin, QueueBackoffMax    time.Duration // failed commands
	MaxWakes                            int           // loop guard: wakes without a receive
	// MaxHeadlessWakes caps wakes in a row without a human prompt; a receive
	// does not reset it.
	MaxHeadlessWakes int
}

// DefaultTiming returns the production delays.
func DefaultTiming() Timing {
	return Timing{
		Settle:           2 * time.Second,
		Poll:             5 * time.Second,
		WokenPoll:        time.Second,
		WokenGrace:       30 * time.Second,
		BackoffMin:       time.Second,
		BackoffMax:       time.Minute,
		QueueBackoffMin:  5 * time.Second,
		QueueBackoffMax:  10 * time.Minute,
		MaxWakes:         3,
		MaxHeadlessWakes: 3,
	}
}

// withDefaults replaces every zero or negative field with its default, then
// raises each Max to its Min if the Min is the larger.
func (t Timing) withDefaults() Timing {
	def := DefaultTiming()
	for _, f := range []struct {
		v *time.Duration
		d time.Duration
	}{
		{&t.Settle, def.Settle}, {&t.Poll, def.Poll}, {&t.WokenPoll, def.WokenPoll},
		{&t.WokenGrace, def.WokenGrace}, {&t.BackoffMin, def.BackoffMin},
		{&t.BackoffMax, def.BackoffMax}, {&t.QueueBackoffMin, def.QueueBackoffMin},
		{&t.QueueBackoffMax, def.QueueBackoffMax},
	} {
		if *f.v <= 0 {
			*f.v = f.d
		}
	}
	if t.MaxWakes <= 0 {
		t.MaxWakes = def.MaxWakes
	}
	if t.MaxHeadlessWakes <= 0 {
		t.MaxHeadlessWakes = def.MaxHeadlessWakes
	}
	// A partial Timing must not leave a Min above its Max.
	t.BackoffMax = max(t.BackoffMax, t.BackoffMin)
	t.QueueBackoffMax = max(t.QueueBackoffMax, t.QueueBackoffMin)
	return t
}

// Deps is everything the bridge needs from outside the package.
type Deps struct {
	As, ThreadID string
	Find         func(ctx context.Context) (Queuer, error) // codex lookup and probe
	Dial         func(ctx context.Context) (*Client, error)
	// Wait returns nil once a message as would be woken for is unreceived,
	// blocking until then. It must honor ctx: a Wait that ignores it keeps Run
	// from ever returning.
	Wait func(ctx context.Context) error
	// Prompt returns the turn text now, or "" for "do not wake now".
	// coordSeq is the highest seq of an unreceived coordinator message in the
	// wake (0 for none); coordinatorOnly is true when the wake is made up of
	// coordinator messages alone. Each coordinator message exempts one wake: a
	// prompt whose coordSeq is above every seq the bridge has fired an exempt
	// wake for skips the headless cap step, and adds nothing to the headless
	// count when coordinatorOnly. Any other prompt is capped and counted. The
	// loop guard counts every wake.
	Prompt func() (text string, coordSeq int64, coordinatorOnly bool)
	// HumanTurn reports once that a human typed a prompt since it last said so
	// (and consumes that signal). Nil means never. The bridge calls it only
	// after Prompt returned text, so only the identity's owner consumes it.
	HumanTurn func() bool
	// Loaded runs each time ready finds the thread listed and loaded (#82:
	// records the wake target). Nil means nothing. An error is one warning
	// per state change and does not stop the bridge.
	Loaded func() error
	// Headless returns the durable count of wakes since the last human
	// prompt. Nil keeps the count in memory only. The cap compares
	// Headless() plus the in-memory count, which holds only the wakes the
	// durable count does not (failed Counted calls, or all wakes when nil); an
	// error withholds the wake.
	Headless func() (int, error)
	// Counted runs once per counted wake; the in-memory count takes the wake
	// only when this is nil or fails. An error is one warning per state change.
	Counted func() error
	Log     *slog.Logger
	Timing  Timing
}

// Bridge wakes an idle Codex thread with `codex queue`. Create it with New
// and run it once with Run. One goroutine does all the work, so two commands
// never overlap.
type Bridge struct {
	d Deps
	t Timing
	l *slog.Logger

	wakes atomic.Int64  // counted wakes since the last NoteReceive
	recv  chan struct{} // NoteReceive signal, capacity 1

	flags map[string]bool // log keys that are currently set; Run's goroutine only

	// cmdBackoff is the delay after the next failed command. It lives here,
	// not in a session, so a reconnect does not reset the doubling.
	cmdBackoff time.Duration

	// headless counts wakes since the last human turn that the durable count
	// does not hold. Run's goroutine only; it lives here so a reconnect keeps
	// it, and NoteReceive leaves it alone.
	headless int

	// exemptSeq is the highest coordinator seq an exempt wake has fired for.
	// Run's goroutine only.
	// shortcut: the exemption record lives in the bridge's memory, so a new
	// MCP server process, or a new bridge after a re-register, can fire one
	// more exempt wake per unreceived coordinator message; upgrade to a
	// durable column if a field report shows repeated restarts.
	exemptSeq int64
}

// New returns a Bridge. A zero Timing means DefaultTiming.
func New(d Deps) *Bridge {
	t := d.Timing.withDefaults()
	l := d.Log
	if l == nil {
		l = slog.New(slog.DiscardHandler)
	}
	return &Bridge{d: d, t: t, l: l, recv: make(chan struct{}, 1), flags: map[string]bool{}, cmdBackoff: t.QueueBackoffMin}
}

// NoteReceive records that the agent's receive succeeded: it clears the loop
// guard. It is safe to call from any goroutine.
func (b *Bridge) NoteReceive() {
	b.wakes.Store(0)
	select {
	case b.recv <- struct{}{}:
	default:
	}
}

// Reasons Run returns when the bridge turns itself off.
const (
	offBadThread    = "session key is not a Codex thread id"
	offNoCodex      = "codex not found"
	offNoQueue      = "codex queue not supported"
	offLookupFailed = "codex lookup failed"
	offRejected     = "codex queue rejected the arguments"
)

// offError carries an off reason out of the state machine.
type offError string

func (e offError) Error() string { return string(e) }

// errReconnect is returned by a wait when the daemon connection ended.
var errReconnect = errors.New("codex app-server connection ended")

// Run returns "" when ctx is done, or the reason the bridge turned itself
// off. The connection is closed and no command is running when it returns.
func (b *Bridge) Run(ctx context.Context) (off string) {
	if !ValidThreadID(b.d.ThreadID) {
		return offBadThread
	}
	q, err := b.d.Find(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ""
		}
		switch {
		case errors.Is(err, ErrCodexNotFound):
			return offNoCodex
		case errors.Is(err, ErrQueueUnsupported):
			return offNoQueue
		default:
			b.l.Warn("codex lookup failed", "as", b.d.As, "err", err)
			return offLookupFailed
		}
	}

	backoff := b.t.BackoffMin
	for {
		if ctx.Err() != nil {
			return ""
		}
		c, err := b.d.Dial(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ""
			}
			b.clear("connected")
			if b.set("unreachable") {
				b.l.Info("codex app-server unreachable; retrying quietly", "as", b.d.As, "err", err)
			}
			if b.pause(ctx, nil, backoff, false) != nil {
				return ""
			}
			backoff = next(backoff, b.t.BackoffMax)
			continue
		}
		err = b.session(ctx, c, q, &backoff)
		_ = c.Close()
		if ctx.Err() != nil {
			return ""
		}
		var oe offError
		if errors.As(err, &oe) {
			return string(oe)
		}
		b.clear("connected")
		if b.set("lost") {
			b.l.Info("codex app-server connection ended; reconnecting", "as", b.d.As, "err", err)
		}
		if b.pause(ctx, nil, backoff, false) != nil {
			return ""
		}
		backoff = next(backoff, b.t.BackoffMax)
	}
}

// session runs the state machine on one connection. It returns when the
// connection ends (any error but offError), ctx is done, or the bridge turns
// itself off (offError).
func (b *Bridge) session(ctx context.Context, c *Client, q Queuer, backoff *time.Duration) error {
	if err := b.ready(ctx, c); err != nil {
		return err
	}
	*backoff = b.t.BackoffMin
	b.clear("unreachable")
	b.clear("lost")
	if b.set("connected") {
		b.l.Info("codex app-server connected", "as", b.d.As)
	}
	for {
		// 2. Armed.
		if err := b.armed(ctx, c); err != nil {
			return err
		}
		// 3. Settle.
		if err := b.pause(ctx, c, b.t.Settle, false); err != nil {
			return err
		}
		// 4. Evaluate.
		n, err := b.evaluate(ctx, c, q)
		if err != nil {
			return err
		}
		switch n {
		case nextWoken:
			if err := b.woken(ctx, c); err != nil {
				return err
			}
		case nextRecheck:
			if err := b.ready(ctx, c); err != nil {
				return err
			}
		}
	}
}

// ready returns once the thread is in thread/loaded/list and thread/read
// answers for it without an error and without notLoaded. Until then it
// checks again at the doubling connection backoff, or on a status change.
func (b *Bridge) ready(ctx context.Context, c *Client) error {
	wait := b.t.BackoffMin
	for {
		ok, why, err := b.loaded(ctx, c)
		if err != nil {
			return err
		}
		if ok {
			b.clear("notloaded")
			b.noteLoaded()
			return nil
		}
		if b.set("notloaded") {
			b.l.Info("codex thread not loaded; not waking it", "as", b.d.As, "reason", why)
		}
		if err := b.pause(ctx, c, wait, true); err != nil {
			return err
		}
		wait = next(wait, b.t.BackoffMax)
	}
}

// loaded reports whether the thread may be woken. err is a connection error
// (or ctx.Err); a daemon error answer is a "no" with a reason.
func (b *Bridge) loaded(ctx context.Context, c *Client) (ok bool, why string, err error) {
	ids, err := c.LoadedThreads(ctx)
	if err != nil {
		var re *RPCError
		if errors.As(err, &re) {
			return false, err.Error(), nil
		}
		return false, "", err
	}
	if !slices.Contains(ids, b.d.ThreadID) {
		return false, "not in thread/loaded/list", nil
	}
	st, err := c.ThreadStatus(ctx)
	if err != nil {
		var re *RPCError
		if errors.As(err, &re) {
			return false, err.Error(), nil
		}
		return false, "", err
	}
	if st == StatusNotLoaded {
		return false, "status notLoaded", nil
	}
	return true, "", nil
}

// listed reports whether the daemon lists the thread as loaded. err is a
// connection error (or ctx.Err); a daemon error answer is "not listed".
func (b *Bridge) listed(ctx context.Context, c *Client) (bool, error) {
	ids, err := c.LoadedThreads(ctx)
	if err != nil {
		var re *RPCError
		if errors.As(err, &re) {
			b.l.Debug("codex thread/loaded/list refused", "as", b.d.As, "err", err)
			return false, nil
		}
		return false, err
	}
	return slices.Contains(ids, b.d.ThreadID), nil
}

// armed blocks until Wait says a message is unreceived.
func (b *Bridge) armed(ctx context.Context, c *Client) error {
	for {
		wctx, cancel := context.WithCancel(ctx)
		stop := make(chan struct{})
		go func() {
			select {
			case <-c.Done():
				cancel()
			case <-stop:
			}
		}()
		err := b.d.Wait(wctx)
		close(stop)
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		select {
		case <-c.Done():
			return errReconnect
		default:
		}
		if err == nil {
			if b.flags["waitfail"] {
				b.clear("waitfail")
				b.l.Info("codex wake wait recovered", "as", b.d.As)
			}
			return nil
		}
		if b.set("waitfail") {
			b.l.Warn("codex wake wait failed; retrying every poll", "as", b.d.As, "err", err)
		}
		if err := b.pause(ctx, c, b.t.Poll, false); err != nil {
			return err
		}
	}
}

type nextStep int

const (
	nextArm nextStep = iota
	nextWoken
	nextRecheck
)

// guardOK waits while the loop guard is tripped.
func (b *Bridge) guardOK(ctx context.Context, c *Client) error {
	for b.tripped() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.Done():
			return errReconnect
		case <-b.recv:
		}
	}
	b.guardCleared()
	return nil
}

// guardCleared logs once when a tripped guard has been cleared.
func (b *Bridge) guardCleared() {
	if b.flags["guard"] {
		b.clear("guard")
		b.l.Info("codex wake loop guard cleared", "as", b.d.As)
	}
}

func (b *Bridge) tripped() bool { return b.wakes.Load() >= int64(b.t.MaxWakes) }

// evaluate is step 4: decide whether to run the command now.
func (b *Bridge) evaluate(ctx context.Context, c *Client, q Queuer) (nextStep, error) {
	sawActive := false // the thread was active since this evaluation began
	for {
		if b.tripped() {
			return nextArm, b.guardOK(ctx, c)
		}
		b.guardCleared()
		text, coordSeq, coordinatorOnly := b.d.Prompt()
		exempt := coordSeq > b.exemptSeq
		uncounted := exempt && coordinatorOnly
		if text == "" {
			return nextArm, b.pause(ctx, c, b.t.Poll, false)
		}
		if !exempt && b.headlessCapped() {
			return nextArm, b.pause(ctx, c, b.t.Poll, false)
		}
		// Decision 7: only a thread the daemon lists as loaded.
		listed, err := b.listed(ctx, c)
		if err != nil {
			return 0, err
		}
		if !listed {
			return nextRecheck, nil
		}
		// The status read is the last step before the command.
		st, err := c.ThreadStatus(ctx)
		if err != nil {
			var re *RPCError
			if errors.As(err, &re) {
				b.l.Debug("codex thread/read refused", "as", b.d.As, "err", err)
				return nextRecheck, nil
			}
			return 0, err
		}
		if st == StatusIdle || st == StatusActive || st == StatusNotLoaded || st == StatusSystemError {
			b.clearUnknownFlags() // a known status re-arms the unknown-status log
		}
		switch st {
		case StatusIdle:
			b.clear("systemerror")
			if sawActive {
				// Finding 11: the daemon reports idle for a few ms between
				// queued turns. After active, wait Settle and look again
				// (prompt, list and status) before firing.
				sawActive = false
				if err := b.pause(ctx, c, b.t.Settle, false); err != nil {
					return 0, err
				}
				continue
			}
			return b.fire(ctx, c, q, text, uncounted, coordSeq)
		case StatusNotLoaded:
			return nextRecheck, nil
		case StatusActive:
			b.clear("systemerror")
			sawActive = true
		case StatusSystemError:
			if b.set("systemerror") {
				b.l.Warn("codex thread is in systemError; not waking it", "as", b.d.As)
			}
		default:
			if b.set("unknown:" + string(st)) {
				b.l.Warn("codex thread has an unrecognized status; not waking it", "as", b.d.As, "status", string(st))
			}
		}
		if err := b.pause(ctx, c, b.t.Poll, true); err != nil {
			return 0, err
		}
	}
}

// headlessCapped consumes a human-turn signal (resetting the count) and
// reports whether the cap now withholds the wake, logging each change once.
func (b *Bridge) headlessCapped() bool {
	if b.d.HumanTurn != nil && b.d.HumanTurn() {
		b.headless = 0
	}
	wakes := b.headless
	if b.d.Headless != nil {
		n, err := b.d.Headless()
		if err != nil {
			if b.set("countread") {
				b.l.Warn("codex wake count unreadable; not waking", "as", b.d.As, "err", err)
			}
			return true
		}
		b.clear("countread")
		wakes += n
	}
	if wakes < b.t.MaxHeadlessWakes {
		if b.flags["cap"] {
			b.clear("cap")
			b.l.Info("codex headless wake cap cleared", "as", b.d.As)
		}
		return false
	}
	if b.set("cap") {
		b.l.Warn("codex headless wake cap reached; not waking until a prompt is typed",
			"as", b.d.As, "wakes", wakes)
	}
	return true
}

// noteLoaded records the wake target once the thread is loaded.
func (b *Bridge) noteLoaded() {
	if b.d.Loaded == nil {
		return
	}
	if err := b.d.Loaded(); err != nil {
		if b.set("targetrec") {
			b.l.Warn("codex wake target not recorded", "as", b.d.As, "err", err)
		}
		return
	}
	b.clear("targetrec")
}

// fire runs the command and handles its result.
func (b *Bridge) fire(ctx context.Context, c *Client, q Queuer, text string, uncounted bool, coordSeq int64) (nextStep, error) {
	res, err := q.Queue(ctx, b.d.ThreadID, text)
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err != nil {
		if b.set("refused") {
			b.l.Warn("codex queue refused its input; retrying with backoff", "as", b.d.As, "err", err)
		}
		return b.failed(ctx, c)
	}
	b.clear("refused")
	switch res.Outcome {
	case OutcomeQueued:
		b.counted(uncounted, coordSeq)
		b.cmdBackoff = b.t.QueueBackoffMin
		if b.flags["queuefail"] {
			b.clear("queuefail")
			b.l.Info("codex queue recovered", "as", b.d.As)
		}
		b.l.Info("codex wake queued", "as", b.d.As, "exit", res.ExitCode,
			"ms", res.Duration.Milliseconds(), "confirmed", res.Confirmed)
		if !res.Confirmed && b.set("cause:unconfirmed") {
			b.l.Warn("codex queue exited 0 without confirming the message", "as", b.d.As)
		}
		if res.Stderr != "" && b.set("cause:stderr") {
			b.l.Warn("codex queue wrote to stderr", "as", b.d.As, "stderr", res.Stderr)
		}
		return nextWoken, nil
	case OutcomeFailed:
		if b.set("queuefail") {
			b.l.Warn("codex queue failed; retrying with backoff", "as", b.d.As,
				"exit", res.ExitCode, "stderr", res.Stderr)
		}
		return b.failed(ctx, c)
	case OutcomeRejected:
		b.l.Warn("codex queue rejected the arguments; turning the bridge off", "as", b.d.As,
			"exit", res.ExitCode, "stderr", res.Stderr)
		return 0, offError(offRejected)
	default: // OutcomeUnknown and any value this code does not know
		b.counted(uncounted, coordSeq)
		b.l.Warn("codex queue result unknown; the message may be stored, not retrying",
			"as", b.d.As, "outcome", res.Outcome.String(), "exit", res.ExitCode, "stderr", res.Stderr)
		return nextWoken, nil
	}
}

func (b *Bridge) failed(ctx context.Context, c *Client) (nextStep, error) {
	d := b.cmdBackoff
	b.cmdBackoff = next(d, b.t.QueueBackoffMax)
	return nextArm, b.pause(ctx, c, d, false)
}

// counted counts one wake: it trips the loop guard at MaxWakes and, unless
// uncounted, adds to the headless count. The in-memory count takes only a wake
// the durable count did not record. It also records coordSeq as spent, so the
// same coordinator message exempts no further wake.
func (b *Bridge) counted(uncounted bool, coordSeq int64) {
	b.exemptSeq = max(b.exemptSeq, coordSeq)
	if !uncounted {
		var err error
		if b.d.Counted != nil {
			err = b.d.Counted()
		}
		if b.d.Headless == nil || b.d.Counted == nil || err != nil {
			b.headless++
		}
		if err != nil {
			if b.set("countwrite") {
				b.l.Warn("codex wake count not recorded", "as", b.d.As, "err", err)
			}
		} else {
			b.clear("countwrite")
		}
	}
	if b.wakes.Add(1) >= int64(b.t.MaxWakes) && b.set("guard") {
		b.l.Warn("codex wake loop guard tripped; waiting for the agent to receive",
			"as", b.d.As, "wakes", b.t.MaxWakes)
	}
}

// woken is step 5: the idle period is spent. Return once the turn has run
// (active, then not active) or WokenGrace has passed without seeing it.
func (b *Bridge) woken(ctx context.Context, c *Client) error {
	deadline := time.Now().Add(b.t.WokenGrace)
	sawActive := false
	for {
		st, err := c.ThreadStatus(ctx)
		if err != nil {
			var re *RPCError
			if errors.As(err, &re) {
				return nil // step 4 will refuse and re-check
			}
			return err
		}
		switch {
		case st == StatusActive:
			sawActive = true
		case sawActive, !time.Now().Before(deadline):
			return nil
		}
		if err := b.pause(ctx, c, b.t.WokenPoll, true); err != nil {
			return err
		}
	}
}

// pause waits d, ending early on a status change if onChange. It returns
// ctx.Err() when ctx is done and errReconnect when the connection ended. c
// may be nil (no connection).
func (b *Bridge) pause(ctx context.Context, c *Client, d time.Duration, onChange bool) error {
	var done, changed <-chan struct{}
	if c != nil {
		done = c.Done()
		if onChange {
			changed = c.Changed()
		}
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
		return errReconnect
	case <-t.C:
		return nil
	case <-changed:
		return nil
	}
}

func next(d, limit time.Duration) time.Duration {
	if d *= 2; d > limit {
		return limit
	}
	return d
}

// set marks a log key and reports whether it was newly set.
func (b *Bridge) set(k string) bool {
	if b.flags[k] {
		return false
	}
	b.flags[k] = true
	return true
}

func (b *Bridge) clear(k string) { delete(b.flags, k) }

// clearUnknownFlags clears every unknown:<status> log flag.
func (b *Bridge) clearUnknownFlags() {
	for k := range b.flags {
		if strings.HasPrefix(k, "unknown:") {
			delete(b.flags, k)
		}
	}
}
