package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/procs"
)

// WaitOptions configures Wait. As defaults to the identity the current
// directory would register as (see Identity). Timeout <= 0 waits forever.
type WaitOptions struct {
	Config     config.Config
	As         string
	Channels   []string
	IncludeOwn bool
	Filter     string // regexp on subject or content; non-matching messages are skipped, except direct messages
	Timeout    time.Duration
	// NoHarnessWatch keeps the wait running after the harness that started it
	// is gone (see ErrHarnessGone).
	NoHarnessWatch bool
	// IdentitySource says how As was chosen: SourceAs, SourceSession or
	// SourceCwd. It is recorded in the wait's pidfile; Wait rejects any other
	// value.
	IdentitySource string
}

// ErrWaitTimeout is returned when no message arrived before Timeout.
var ErrWaitTimeout = fmt.Errorf("timed out waiting for messages")

// ErrWaitReplaced is returned when ctx was canceled before any message
// arrived: a newer wait for the same identity took over (it signals this one),
// or the process was interrupted. Nothing is written to out.
var ErrWaitReplaced = fmt.Errorf("wait replaced")

// ErrWaitMismatch is returned by Wait and Watch when the identity's session
// row belongs to a different harness process than the wait's: unlike a
// replaced wait it is reported (one stderr line from main), exit 3.
var ErrWaitMismatch = errors.New("session belongs to another harness process")

// ErrWaitRestart is returned by Wait and Watch when the database needs a newer
// build than this one (restart_required), or a coordinated upgrade has
// reached final for this identity and nothing is left to deliver: the agent's
// session must be restarted.
var ErrWaitRestart = errors.New("agentbus is upgrading or this build is too old")

// guardOpen is the Open the guard polls with (a test seam).
var guardOpen = bus.Open

// AwaitDrainGuard blocks while Open refuses with bus.ErrUpgradeDraining (the
// floor guard, ADR 0037 ruling 16): it opens and closes the bus every
// bus.WaitPollInterval and prints the refusal to warn once. It returns nil as
// soon as Open succeeds or fails with any other error (the caller's own Open
// reports that one), ErrWaitTimeout when timeout > 0 runs out, and
// ErrWaitReplaced when ctx ends. `agentbus wait` and `watch` call it before
// they resolve an identity, because the identity lookup falls back to the
// cwd name when Open fails. It returns nil at once, without opening the bus,
// when the stored floor is already this build's (bus.FloorCurrent): the guard
// refuses only an Open that would raise the floor and the floor never goes
// down. Below it the guard's own successful Open still does the migration.
func AwaitDrainGuard(ctx context.Context, cfg config.Config, timeout time.Duration, warn io.Writer) error {
	if bus.FloorCurrent(cfg) {
		return nil
	}
	var expired <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		expired = timer.C
	}
	warned := false
	for {
		b, err := guardOpen(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err == nil {
			_ = b.Close()
			return nil
		}
		if !errors.Is(err, bus.ErrUpgradeDraining) {
			return nil
		}
		if !warned {
			warned = true
			capDrainOnRefusal(cfg, err, time.Now())
			_, _ = fmt.Fprintln(warn, "agentbus:", err)
		}
		select {
		case <-ctx.Done():
			return ErrWaitReplaced
		case <-expired:
			return ErrWaitTimeout
		case <-time.After(bus.WaitPollInterval):
		}
	}
}

// Wait blocks until at least one undelivered message is available for the
// identity, writes each as one JSON line to out, and returns. It never
// registers, acks, or advances a cursor: a following MCP receive returns the
// same messages. A direct message (channel dm/*) is printed with its content
// withheld — wait's contract is "wake, then call receive" and its output can
// land in a shell's history or logs, unlike an MCP tool call. Meant for
// `Bash(run_in_background: true)` so an agent is woken once instead of
// polling receive from model turns. Only one wait runs per identity: starting
// a second one signals the first to exit silently (see acquireWaitLock). The
// caller cancels ctx on SIGTERM/SIGINT/SIGHUP, installed before calling so the
// replacement signal is never lost; a canceled ctx returns ErrWaitReplaced.
// A wait also exits with ErrHarnessGone when the harness that started it
// dies (unless NoHarnessWatch), and with ErrWaitMismatch when the identity's
// session row belongs to a different harness process (main prints one stderr
// line). Replaced and harness-gone waits print nothing, even when messages
// were already selected: the replacing wait reports them instead, or nobody
// is left to wake. Without NoHarnessWatch it
// also checks the identity's session row on each poll: when the row is missing
// on two consecutive polls (it lapsed, or the identity was renamed) it prints
// one JSON line {"wake":"agentbus: no live session for <as>; call receive"}
// and returns nil, so the agent calls receive and starts the wait again.
func Wait(ctx context.Context, o WaitOptions, out io.Writer) error {
	match, err := waitMatch(o.Filter, o.As)
	if err != nil {
		return err
	}
	ctx, harness, done, err := startWaiter(ctx, o.Config.DataDirectory, o.As, o.NoHarnessWatch, o.IdentitySource)
	if err != nil {
		return err
	}
	defer done()
	b, err := bus.Open(o.Config, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if errors.Is(err, bus.ErrRestartRequired) {
		return ErrWaitRestart
	}
	if err != nil {
		return err
	}
	defer func() { _ = b.Close() }()
	if !o.NoHarnessWatch {
		b.GuardWaits(harness)
	}
	b.GuardUpgrade()
	msgs, err := b.Wait(ctx, o.As, o.Channels, o.IncludeOwn, parkedMatch(b, o.As, match), o.Timeout)
	if errors.Is(err, context.Canceled) {
		return waitCanceled(ctx)
	}
	if errors.Is(err, bus.ErrHarnessMismatch) {
		return ErrWaitMismatch
	}
	if errors.Is(err, bus.ErrRestartRequired) || errors.Is(err, bus.ErrUpgradeInProgress) {
		return ErrWaitRestart
	}
	if errors.Is(err, bus.ErrSessionMissing) {
		if ctx.Err() != nil {
			return waitCanceled(ctx)
		}
		return json.NewEncoder(out).Encode(map[string]string{"wake": sessionWakeLine(o.As)})
	}
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return waitCanceled(ctx) // replaced or harness gone: print nothing
	}
	if len(msgs) == 0 {
		return ErrWaitTimeout
	}
	enc := json.NewEncoder(out)
	for _, m := range msgs {
		if strings.HasPrefix(m.Channel, bus.DMPrefix) {
			m.Content, m.Subject = "", ""
		}
		if err := enc.Encode(m); err != nil {
			return err
		}
	}
	return nil
}

// waitMatch compiles filter into the wake predicate for identity as; nil when
// filter is empty. A direct message is addressed to as by definition, and a
// tag-subscription match or an @mention of it is addressed to it too, so all wake the waiter even
// when their text does not match the filter.
func waitMatch(filter, as string) (func(bus.Message) bool, error) {
	if filter == "" {
		return nil, nil
	}
	re, err := regexp.Compile(filter)
	if err != nil {
		return nil, fmt.Errorf("filter: %w", err)
	}
	inbox := bus.DMChannel(as)
	return func(m bus.Message) bool {
		return m.Channel == inbox || len(m.MatchedTags) > 0 || mentions(m, as) || re.MatchString(m.Subject) || re.MatchString(m.Content)
	}, nil
}

// processTable is the process table the harness lookup and watch use; a var so
// tests can stand in a harness.
var processTable = procs.System

// startWaiter is the setup `wait` and `watch` share: find the harness, watch
// it, and become the one waiter for identity as (acquireWaitLock). It returns
// a context that is canceled when the harness dies (cause ErrHarnessGone), and
// a done func that stops the harness watch and releases the lock, and the
// harness it found (zero when unknown). When ctx is already canceled or the
// harness is already gone it returns the error that says why
// (ErrWaitReplaced, ErrHarnessGone).
func startWaiter(ctx context.Context, dataDir, as string, noHarnessWatch bool, source string) (context.Context, procs.Ref, func(), error) {
	ctx, cancel := context.WithCancelCause(ctx)
	// The harness is the first non-shell ancestor, not the direct parent:
	// a background shell can outlive it. If it is already gone, exit now.
	// Any other lookup failure (unsupported platform) disables the watch and
	// leaves the harness unrecorded.
	h, herr := procs.FindHarness(processTable, os.Getpid())
	if herr != nil {
		h = procs.Ref{}
	}
	if !noHarnessWatch {
		switch {
		case errors.Is(herr, procs.ErrGone):
			cancel(nil)
			return nil, procs.Ref{}, nil, ErrHarnessGone
		case herr == nil:
			go watchHarness(ctx, processTable, h, cancel)
		}
	}
	if ctx.Err() != nil {
		err := waitCanceled(ctx)
		cancel(nil)
		return nil, procs.Ref{}, nil, err
	}
	release, err := acquireWaitLock(dataDir, as, procs.Self(processTable, os.Getpid()), h, source)
	if err != nil {
		cancel(nil)
		return nil, procs.Ref{}, nil, err
	}
	return ctx, h, func() { release(); cancel(nil) }, nil
}

// waitCanceled maps a canceled ctx to the error that says why.
func waitCanceled(ctx context.Context) error {
	if errors.Is(context.Cause(ctx), ErrHarnessGone) {
		return ErrHarnessGone
	}
	return ErrWaitReplaced
}
