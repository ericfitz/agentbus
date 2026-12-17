package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/procs"
)

// UpgradeOptions configures Upgrade.
type UpgradeOptions struct {
	Config  config.Config
	Mode    string // "" (start or attach), "status", "force", "cancel"
	Build   string // mcpserver.Version; main passes it (cli cannot import mcpserver)
	OS      string // runtime.GOOS; tests set it
	Install InstallMechanism
	Poll    time.Duration // 1 s in main

	beforePoll          func() // test seam: called before each DrainStatus poll
	betweenStatusAndCap func() // test seam: called after Status, before CapDeadline (--force)
	beforeControl       func() // test seam: called after the refused Open, before OpenDrainControl
}

// ErrNoDrain is returned by --force when no drain is running (main exits 2).
// --cancel with no drain is not an error.
var ErrNoDrain = errors.New("no upgrade drain is in progress; run agentbus upgrade to start one")

// ErrDetached is returned when ctx is canceled (Ctrl-C, SIGTERM) while the
// drain is still running; main exits 130 so `agentbus upgrade && <install>`
// does not go on. The drain itself continues.
var ErrDetached = errors.New("detached")

// ErrDrainCanceled is returned by an attached upgrade whose drain was
// canceled, or replaced by another drain; main exits 6 so
// `agentbus upgrade && <install>` does not go on.
var ErrDrainCanceled = errors.New("upgrade drain canceled")

// ErrCancelBelowFloor is returned by --cancel when this build's Open is
// refused by the floor guard: a cancel cannot tell the agents without the
// database migrating, and there is no cancel that sends no notice.
var ErrCancelBelowFloor = errors.New("cannot cancel from this build while the upgrade is still draining")

const noDrainLine = "no upgrade drain in progress"

// sticky remembers the first write error so the output code stays linear.
type sticky struct {
	w   io.Writer
	err error
}

func (s *sticky) printf(format string, args ...any) {
	if s.err == nil {
		_, s.err = fmt.Fprintf(s.w, format, args...)
	}
}

// DrainLine is one participant row of the drain view: `<state>  <sender>`,
// then two spaces and the participant's reply when it has one. The TUI's
// upgrade overlay uses it too, so both views read alike.
func DrainLine(p bus.DrainParticipant, phase bus.DrainPhase) string {
	l := p.State(phase) + "  " + p.Sender
	if p.Reply != "" {
		l += "  " + p.Reply
	}
	return l
}

// WriteDrainTable writes one DrainLine per participant to w.
func WriteDrainTable(w io.Writer, st bus.DrainStatus) error {
	for _, p := range st.Participants {
		if _, err := fmt.Fprintln(w, DrainLine(p, st.Phase)); err != nil {
			return err
		}
	}
	return nil
}

// DrainProgress counts participants that no longer hold the drain up: in
// draining those that replied or are gone, afterwards those whose old
// process has stopped. n is the participant count.
func DrainProgress(st bus.DrainStatus) (done, n int) {
	for _, p := range st.Participants {
		if st.Phase == bus.DrainDraining {
			if p.Ready || !p.Live {
				done++
			}
		} else if !p.Old {
			done++
		}
	}
	return done, len(st.Participants)
}

// DrainRemaining is the time until the deadline, never negative, rounded to
// whole seconds.
func DrainRemaining(st bus.DrainStatus, now time.Time) time.Duration {
	d := time.UnixMilli(st.DeadlineAt).Sub(now).Round(time.Second)
	return max(d, 0)
}

// DrainDeadline is `deadline in <duration>` while the drain is draining and
// empty otherwise: in final the deadline has passed or been forced and means
// nothing.
func DrainDeadline(st bus.DrainStatus, now time.Time) string {
	if st.Phase != bus.DrainDraining {
		return ""
	}
	return "deadline in " + DrainRemaining(st, now).String()
}

// DrainSummary is `<done> of <n> done; deadline in <duration>`; in final it
// is `<done> of <n> done`.
func DrainSummary(st bus.DrainStatus, now time.Time) string {
	done, n := DrainProgress(st)
	s := fmt.Sprintf("%d of %d done", done, n)
	if d := DrainDeadline(st, now); d != "" {
		s += "; " + d
	}
	return s
}

// liveWaits counts pidfiles under <dataDir>/wait that name a live process.
func liveWaits(dataDir string) int {
	ents, err := os.ReadDir(filepath.Join(dataDir, "wait"))
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".pid") {
			continue
		}
		if rec, ok := readPidfile(filepath.Join(dataDir, "wait", e.Name())); ok && procs.Alive(procs.System, rec.Self) {
			n++
		}
	}
	return n
}

// Upgrade runs `agentbus upgrade` in the mode o.Mode names. With no mode it
// starts a drain or attaches to the one running, shows it until it ends, and
// returns nil when it ends, ErrDrainCanceled when its drain is canceled or
// replaced, and ErrDetached when ctx is canceled (the drain continues).
func Upgrade(ctx context.Context, o UpgradeOptions, out io.Writer) error {
	b, err := bus.Open(o.Config, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		var de *bus.DrainOpenError
		if !errors.As(err, &de) || !errors.Is(err, bus.ErrUpgradeDraining) {
			return err
		}
		return upgradeBelowFloor(ctx, o, out, err, de)
	}
	defer func() { _ = b.Close() }()
	return upgradeOpen(ctx, b, o, out)
}

// upgradeOpen runs the mode on an opened bus.
func upgradeOpen(ctx context.Context, b *bus.Bus, o UpgradeOptions, out io.Writer) error {
	s := &sticky{w: out}
	var err error
	switch o.Mode {
	case "status":
		err = upgradeStatus(b, o, s)
	case "force":
		err = upgradeForce(b, s)
	case "cancel":
		err = upgradeCancel(b, s)
	case "":
		err = upgradeRun(ctx, b, o, s)
	default:
		return fmt.Errorf("unknown upgrade mode %q", o.Mode)
	}
	if err != nil {
		return err
	}
	return s.err
}

// upgradeBelowFloor handles Open's refusal under the floor guard (ADR 0037
// ruling 17): --status and --force read and shorten the drain without
// migrating the database; --cancel is refused because only a migrated build
// can send the cancellation notice; everything else gets the refusal.
func upgradeBelowFloor(ctx context.Context, o UpgradeOptions, out io.Writer, refusal error, de *bus.DrainOpenError) error {
	switch o.Mode {
	case "cancel":
		//nolint:staticcheck // the closing period is the specified wording (ADR 0037 ruling 17)
		return fmt.Errorf("%w: it cannot tell the agents before it migrates the database. Wait for the deadline (%s) or run agentbus upgrade --force; the agentbus processes still running then send the restart message.",
			ErrCancelBelowFloor, time.UnixMilli(de.DeadlineAt).Format("15:04:05"))
	case "status", "force":
	default:
		return refusal // "" and any unknown mode
	}
	if o.beforeControl != nil {
		o.beforeControl()
	}
	moved, err := upgradeControl(o, out)
	if err != nil || !moved {
		return err
	}
	// The drain left draining while this build looked: the ordinary path
	// runs once, and its Open error, if any, is the answer.
	b, err := bus.Open(o.Config, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		return err
	}
	defer func() { _ = b.Close() }()
	return upgradeOpen(ctx, b, o, out)
}

// upgradeControl runs --status or --force on the drain-control handle. moved
// is true when the drain is not draining (any more), so the caller runs the
// ordinary path.
func upgradeControl(o UpgradeOptions, out io.Writer) (moved bool, err error) {
	c, err := bus.OpenDrainControl(o.Config)
	if err != nil {
		return false, err
	}
	defer func() { _ = c.Close() }()
	st, err := c.Status()
	if err != nil {
		return false, err
	}
	if st.Phase != bus.DrainDraining {
		return true, nil
	}
	s := &sticky{w: out}
	if o.Mode == "force" {
		if o.betweenStatusAndCap != nil {
			o.betweenStatusAndCap()
		}
		if err := c.CapDeadline(context.Background(), st.ID, time.Now()); errors.Is(err, bus.ErrDrainMoved) {
			return true, nil
		} else if err != nil {
			return false, err
		}
		s.printf("upgrade drain #%d: deadline brought forward to now; running agents get the restart message within seconds\n", st.ID)
		return false, s.err
	}
	s.printf("upgrade drain #%d: %s, started by build %s, %s\n", st.ID, st.Phase, st.StartedBuild, DrainDeadline(st, time.Now()))
	if s.err == nil {
		s.err = WriteDrainTable(s.w, st)
	}
	s.printf("read without migrating the database: this build opens it when the drain reaches final\n")
	return false, s.err
}

// windowsWaiting reports whether a Windows drain still holds the old
// program open. The attached coordinator (allRows) counts every live session
// row, as ADR 0037 ruling 15 says; the status view counts only an Old participant
// row (opened before final_at) or a live wait pidfile, so a finished drain
// whose agents restarted does not report waiting forever.
func windowsWaiting(st bus.DrainStatus, o UpgradeOptions, allRows bool) (pending bool, line string) {
	if o.OS != "windows" || st.FinalAt == 0 {
		return false, ""
	}
	w := liveWaits(o.Config.DataDirectory)
	sessions := st.LiveSessions
	if !allRows {
		sessions = 0
		for _, p := range st.Participants {
			if p.Old {
				sessions++
			}
		}
	}
	if sessions == 0 && w == 0 {
		return false, ""
	}
	return true, fmt.Sprintf("waiting for %d session(s) and %d wait(s) to exit", sessions, w)
}

func upgradeStatus(b *bus.Bus, o UpgradeOptions, s *sticky) error {
	st, err := b.DrainStatus()
	if err != nil {
		return err
	}
	pending, wline := windowsWaiting(st, o, false)
	if st.Phase == bus.DrainNone && !pending {
		s.printf("%s\n", noDrainLine)
		return nil
	}
	phase := st.Phase
	if phase == bus.DrainNone {
		phase = bus.DrainFinal
	}
	line := fmt.Sprintf("upgrade drain #%d: %s, started by build %s", st.ID, phase, st.StartedBuild)
	if d := DrainDeadline(st, b.Now()); d != "" {
		line += ", " + d
	}
	s.printf("%s\n", line)
	if s.err == nil {
		s.err = WriteDrainTable(s.w, st)
	}
	if pending {
		s.printf("%s\n", wline)
	}
	return nil
}

func upgradeForce(b *bus.Bus, s *sticky) error {
	before, err := b.DrainStatus()
	if err != nil {
		return err
	}
	if before.Phase == bus.DrainNone {
		return ErrNoDrain
	}
	st, err := b.ForceDrain()
	var be *bus.Error
	if errors.As(err, &be) && be.Code == "validation" {
		return ErrNoDrain // the drain ended between the two reads
	}
	if err != nil {
		return err
	}
	if before.Phase == bus.DrainFinal {
		s.printf("upgrade drain #%d is already final; nothing to force\n", st.ID)
		return nil
	}
	s.printf("upgrade drain #%d: final (forced)\n", st.ID)
	return nil
}

func upgradeCancel(b *bus.Bus, s *sticky) error {
	st, canceled, err := b.CancelDrain()
	if err != nil {
		return err
	}
	if !canceled {
		s.printf("%s; nothing to cancel\n", noDrainLine)
		return nil
	}
	s.printf("upgrade drain #%d canceled\n", st.ID)
	return nil
}

func upgradeRun(ctx context.Context, b *bus.Bus, o UpgradeOptions, s *sticky) error {
	st, started, err := b.StartDrain(o.Build)
	if err != nil {
		return err
	}
	windows := o.OS == "windows"
	id := st.ID
	if started {
		s.printf("upgrade drain #%d started; deadline %s (%dm)\n", id, time.UnixMilli(st.DeadlineAt).Format("15:04:05"), o.Config.UpgradeDrainMinutes)
	} else {
		s.printf("attached to upgrade drain #%d (%s)\n", id, st.Phase)
	}
	if windows {
		s.printf("Do not install yet: Windows cannot replace a running program. The install command is printed once every old process has exited.\n")
	} else {
		s.printf("Install the new version now, while agents pause: %s\n", o.Install.Hint())
	}
	poll := o.Poll
	if poll <= 0 {
		poll = time.Second
	}
	tick := time.NewTicker(poll)
	defer tick.Stop()
	seen := map[string]string{}
	lastWait, announced := "", false
	for first := true; ; first = false {
		if !first {
			select {
			case <-ctx.Done():
				s.printf("detached; the drain continues. agentbus upgrade attaches again; agentbus upgrade --cancel stops it.\n")
				return ErrDetached
			case <-tick.C:
			}
			if o.beforePoll != nil {
				o.beforePoll()
			}
			if st, err = b.DrainStatus(); err != nil {
				return err
			}
		}
		if st.ID != id || (st.Phase == bus.DrainNone && st.FinalAt == 0) {
			s.printf("upgrade drain #%d was canceled\n", id)
			return ErrDrainCanceled
		}
		changed := first
		for _, p := range st.Participants {
			if l := DrainLine(p, st.Phase); seen[p.Sender] != l {
				seen[p.Sender] = l
				s.printf("%s\n", l)
				changed = true
			}
		}
		if st.Phase == bus.DrainFinal && !announced {
			announced = true
			s.printf("final: restart instructions sent\n")
			changed = true
		}
		pending, wline := windowsWaiting(st, o, true)
		if pending && wline != lastWait {
			lastWait = wline
			s.printf("%s\n", wline)
			changed = true
		}
		if changed {
			s.printf("%s\n", DrainSummary(st, b.Now()))
		}
		switch {
		case windows && st.FinalAt > 0 && !pending:
			s.printf("Every agentbus process with a session has exited (best effort: a process with no session row, such as a hook in mid-run, is not tracked). Install now: %s. Then restart your agents and agentbus tui.\n", o.Install.Hint())
			return nil
		case !windows && st.Phase == bus.DrainNone:
			restarted, exited := 0, 0
			for _, p := range st.Participants {
				if p.State(st.Phase) == "restarted" {
					restarted++
				} else {
					exited++
				}
			}
			s.printf("upgrade drain #%d finished: %d restarted, %d exited.\n", id, restarted, exited)
			return nil
		}
		if s.err != nil {
			return s.err
		}
	}
}
