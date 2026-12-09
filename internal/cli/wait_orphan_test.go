package cli

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/procs"
)

// orphanEnv is a data directory and a live sleeper standing in for the
// waits' harness (swapTable makes it the harness of this process).
type orphanEnv struct {
	cfg config.Config
	h   procs.Ref
}

func newOrphanEnv(t *testing.T) orphanEnv {
	t.Helper()
	fastWatch(t)
	h, _ := startSleeper(t)
	swapTable(t, parentOf(os.Getpid(), h.Pid))
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	return orphanEnv{cfg: cfg, h: h}
}

// harnessBus opens a bus that stamps h on the sessions it registers.
func harnessBus(t *testing.T, cfg config.Config, h procs.Ref) *bus.Bus {
	t.Helper()
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	b.SetHarness(h)
	t.Cleanup(func() { _ = b.Close() })
	return b
}

func keyedReg(t *testing.T, b *bus.Bus, name, key string, rename bool) {
	t.Helper()
	if _, err := b.RegisterSession(bus.RegisterOptions{Name: name, Context: "c", Resume: true, SessionKey: key, Rename: rename}); err != nil {
		t.Fatal(err)
	}
}

func startWait(t *testing.T, cfg config.Config, as string, out io.Writer) <-chan error {
	t.Helper()
	return startWaitWith(t, WaitOptions{Config: cfg, As: as, IdentitySource: SourceAs}, out)
}

// startWaitWith runs Wait in a goroutine. The cleanup cancels it and waits for
// it to exit, so a wait never outlives its test (it would otherwise race the
// next test's fastWatch on bus.WaitPollInterval).
func startWaitWith(t *testing.T, o WaitOptions, out io.Writer) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	exited := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		defer close(exited)
		done <- Wait(ctx, o, out)
	}()
	t.Cleanup(func() { cancel(); <-exited })
	return done
}

func wakeJSON(as string) string { return `{"wake":"` + sessionWakeLine(as) + `"}` + "\n" }

func stillRunning(t *testing.T, done <-chan error, d time.Duration) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatalf("wait ended early: %v", err)
	case <-time.After(d):
	}
}

func result(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("wait did not end")
		return nil
	}
}

func TestWaitWakesWhenIdentityRenamed(t *testing.T) {
	e := newOrphanEnv(t)
	b := harnessBus(t, e.cfg, e.h)
	keyedReg(t, b, "repo2", "K1", false)
	out := &syncBuf{}
	done := startWait(t, e.cfg, "repo2", out)
	stillRunning(t, done, 300*time.Millisecond)
	keyedReg(t, b, "repo", "K1", true)
	if err := result(t, done); err != nil {
		t.Fatal(err)
	}
	if out.String() != wakeJSON("repo2") {
		t.Fatalf("output = %q, want %q", out.String(), wakeJSON("repo2"))
	}
}

func TestWaitWakesWhenSessionMissing(t *testing.T) {
	e := newOrphanEnv(t)
	b := harnessBus(t, e.cfg, e.h)
	keyedReg(t, b, "repo", "K1", false)
	if err := b.EndSessions(); err != nil {
		t.Fatal(err)
	}
	out := &syncBuf{}
	if err := result(t, startWait(t, e.cfg, "repo", out)); err != nil {
		t.Fatal(err)
	}
	if out.String() != wakeJSON("repo") {
		t.Fatalf("output = %q", out.String())
	}

	// With a DM pending, the DM is the wake, not the session line.
	sam := peerBus(t, e.cfg, "Sam")
	if _, err := sam.Send("Sam", bus.SendInput{Channel: bus.DMChannel("repo"), Content: "hi"}); err != nil {
		t.Fatal(err)
	}
	out = &syncBuf{}
	if err := result(t, startWait(t, e.cfg, "repo", out)); err != nil {
		t.Fatal(err)
	}
	lines := splitLines(out.String())
	if len(lines) != 1 || lines[0] == wakeJSON("repo") || !strings.Contains(lines[0], `"channel":"dm/repo"`) {
		t.Fatalf("output = %q", out.String())
	}
}

func TestWaitExitsWhenRowTakenOver(t *testing.T) {
	for _, withDM := range []bool{false, true} {
		e := newOrphanEnv(t)
		b := harnessBus(t, e.cfg, e.h)
		keyedReg(t, b, "repo", "K1", false)
		other, _ := startSleeper(t)
		out := &syncBuf{}
		if withDM {
			sam := peerBus(t, e.cfg, "Sam")
			if _, err := sam.Send("Sam", bus.SendInput{Channel: bus.DMChannel("repo"), Content: "hi"}); err != nil {
				t.Fatal(err)
			}
		}
		keyedReg(t, harnessBus(t, e.cfg, other), "repo", "K1", false)
		err := result(t, startWait(t, e.cfg, "repo", out))
		if !errors.Is(err, ErrWaitMismatch) || errors.Is(err, ErrWaitReplaced) || errors.Is(err, ErrHarnessGone) {
			t.Fatalf("withDM=%v: err = %v, want ErrWaitMismatch", withDM, err)
		}
		if out.String() != "" {
			t.Fatalf("withDM=%v: output = %q", withDM, out.String())
		}
	}
}

func TestKeyedWaitsSharingHarnessSurvive(t *testing.T) {
	e := newOrphanEnv(t)
	b := harnessBus(t, e.cfg, e.h)
	keyedReg(t, b, "repo-a", "T1", false)
	keyedReg(t, b, "repo-b", "T2", false)
	outA, outB := &syncBuf{}, &syncBuf{}
	doneA, doneB := startWait(t, e.cfg, "repo-a", outA), startWait(t, e.cfg, "repo-b", outB)
	stillRunning(t, doneA, 300*time.Millisecond)
	stillRunning(t, doneB, 0)
	sam := peerBus(t, e.cfg, "Sam")
	if _, err := sam.Send("Sam", bus.SendInput{Channel: bus.DMChannel("repo-a"), Content: "hi"}); err != nil {
		t.Fatal(err)
	}
	if err := result(t, doneA); err != nil {
		t.Fatal(err)
	}
	if n := len(splitLines(outA.String())); n != 1 {
		t.Fatalf("repo-a output = %q", outA.String())
	}
	stillRunning(t, doneB, 200*time.Millisecond)
	if outB.String() != "" {
		t.Fatalf("repo-b output = %q", outB.String())
	}
}

// Review Focus 1: cases where a wait must keep waiting.
func TestWaitKeepsWaiting(t *testing.T) {
	t.Run("row registered without a known harness", func(t *testing.T) {
		e := newOrphanEnv(t)
		b := harnessBus(t, e.cfg, procs.Ref{})
		keyedReg(t, b, "repo", "K1", false)
		out := &syncBuf{}
		err := result(t, startWaitWith(t, WaitOptions{Config: e.cfg, As: "repo", IdentitySource: SourceAs, Timeout: 300 * time.Millisecond}, out))
		if !errors.Is(err, ErrWaitTimeout) || out.String() != "" {
			t.Fatalf("err = %v, output = %q", err, out.String())
		}
	})
	t.Run("no-harness-watch with the row deleted", func(t *testing.T) {
		e := newOrphanEnv(t)
		b := harnessBus(t, e.cfg, e.h)
		keyedReg(t, b, "repo", "K1", false)
		if err := b.EndSessions(); err != nil {
			t.Fatal(err)
		}
		out := &syncBuf{}
		err := result(t, startWaitWith(t, WaitOptions{Config: e.cfg, As: "repo", IdentitySource: SourceAs, NoHarnessWatch: true, Timeout: 300 * time.Millisecond}, out))
		if !errors.Is(err, ErrWaitTimeout) || out.String() != "" {
			t.Fatalf("err = %v, output = %q", err, out.String())
		}
	})
}

func TestWatchWakesWhenIdentityRenamed(t *testing.T) {
	e := newOrphanEnv(t)
	b := harnessBus(t, e.cfg, e.h)
	keyedReg(t, b, "repo2", "K1", false)
	out := &syncBuf{}
	done := make(chan error, 1)
	exited := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		defer close(exited)
		done <- Watch(ctx, WatchOptions{Config: e.cfg, As: "repo2", IdentitySource: SourceAs}, out)
	}()
	t.Cleanup(func() { cancel(); <-exited })
	stillRunning(t, done, 300*time.Millisecond)
	keyedReg(t, b, "repo", "K1", true)
	if err := result(t, done); err != nil {
		t.Fatal(err)
	}
	if out.String() != sessionWakeLine("repo2")+"\n" {
		t.Fatalf("output = %q", out.String())
	}
}

// Watch ends with ErrWaitMismatch when another harness takes the row (exit 3
// and a stderr line in main.go), as Wait does.
func TestWatchExitsWhenRowTakenOver(t *testing.T) {
	e := newOrphanEnv(t)
	b := harnessBus(t, e.cfg, e.h)
	keyedReg(t, b, "repo", "K1", false)
	other, _ := startSleeper(t)
	keyedReg(t, harnessBus(t, e.cfg, other), "repo", "K1", false)
	out := &syncBuf{}
	done := make(chan error, 1)
	exited := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		defer close(exited)
		done <- Watch(ctx, WatchOptions{Config: e.cfg, As: "repo", IdentitySource: SourceAs}, out)
	}()
	t.Cleanup(func() { cancel(); <-exited })
	err := result(t, done)
	if !errors.Is(err, ErrWaitMismatch) || errors.Is(err, ErrWaitReplaced) || errors.Is(err, ErrHarnessGone) {
		t.Fatalf("err = %v, want ErrWaitMismatch", err)
	}
	if out.String() != "" {
		t.Fatalf("output = %q", out.String())
	}
}
