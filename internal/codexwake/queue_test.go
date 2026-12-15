package codexwake

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/codexwake/fakecodex"
)

const (
	goodMsg = "Agentbus: 2 new message(s) for codex-a on #general, #-x. Call receive (ack the previous batch) and handle what concerns you."
)

// newCodex installs the fake as the only codex on PATH, points CODEX_HOME at
// an empty directory, and returns the fake with a runner found through
// FindCodex. The real codex and the real Codex home are never reached.
func newCodex(t *testing.T) (*fakecodex.Fake, *Codex) {
	t.Helper()
	f := fakecodex.Install(t)
	t.Setenv("PATH", f.Dir())
	t.Setenv("CODEX_HOME", t.TempDir())
	c, err := FindCodex(context.Background())
	if err != nil {
		t.Fatalf("FindCodex: %v", err)
	}
	return f, c
}

func setVar[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

var badThreadIDs = []string{
	"00000000-0000-7000-8000-00000000000A",  // upper-case hex
	"00000000-0000-7000-8000-00000000001",   // 35 characters
	"00000000-0000-7000-8000-0000000000011", // 37 characters
	"00000000000070008000000000000001",      // no hyphens
	"0000000-00000-7000-8000-000000000001",  // hyphen in the wrong place
	"",
	"-",
	"--resume",
	"my-thread",
	"00000000-0000-7000-8000-000000000001\n",
	"00000000-0000-7000-8000-000000000001 ",
	"g0000000-0000-7000-8000-000000000001", // not hex
}

func TestValidThreadID(t *testing.T) {
	for _, id := range []string{tid, "00000000-0000-7000-8000-0123456789ab", "ffffffff-ffff-ffff-ffff-ffffffffffff"} {
		if !ValidThreadID(id) {
			t.Errorf("ValidThreadID(%q) = false", id)
		}
	}
	for _, id := range badThreadIDs {
		if ValidThreadID(id) {
			t.Errorf("ValidThreadID(%q) = true", id)
		}
	}
}

func TestQueueArgv(t *testing.T) {
	f, c := newCodex(t)
	res, err := c.Queue(context.Background(), tid, goodMsg)
	if err != nil || res.Outcome != OutcomeQueued {
		t.Fatalf("Queue = %+v, %v", res, err)
	}
	var queueCalls [][]string
	for _, call := range f.Calls() {
		if len(call) > 0 && call[0] == "queue" && call[1] != "--help" {
			queueCalls = append(queueCalls, call)
		}
	}
	want := []string{"queue", "--thread=" + tid, "--message=" + goodMsg, "--resume"}
	if len(queueCalls) != 1 || fmt.Sprintf("%q", queueCalls[0]) != fmt.Sprintf("%q", want) {
		t.Fatalf("queue calls = %q, want one %q", queueCalls, want)
	}
	if qc := f.QueueCalls(); len(qc) != 1 || qc[0].Thread != tid || qc[0].Message != goodMsg {
		t.Fatalf("QueueCalls = %#v", qc)
	}
}

func TestQueueRefusesBadInput(t *testing.T) {
	f, c := newCodex(t)
	before := len(f.Calls())
	for _, id := range badThreadIDs {
		res, err := c.Queue(context.Background(), id, goodMsg)
		if !errors.Is(err, ErrInvalidThreadID) || res.Outcome != 0 {
			t.Errorf("thread %q: res %+v err %v", id, res, err)
		}
	}
	texts := map[string]string{
		"empty":           "",
		"hello":           "hello",
		"no space":        "Agentbus:no space",
		"lower-case":      "agentbus: x",
		"newline":         "Agentbus: a\nb",
		"carriage return": "Agentbus: a\rb",
		"tab":             "Agentbus: a\tb",
		"nul":             "Agentbus: a\x00b",
		"delete":          "Agentbus: a\x7fb",
		"4097 bytes":      "Agentbus: " + strings.Repeat("a", 4097-len("Agentbus: ")),
		"invalid utf-8":   "Agentbus: \xff\xfe",
	}
	for name, text := range texts {
		res, err := c.Queue(context.Background(), tid, text)
		if !errors.Is(err, ErrInvalidText) || res.Outcome != 0 {
			t.Errorf("text %s: res %+v err %v", name, res, err)
		}
	}
	// The boundary is accepted: exactly 4096 bytes.
	atLimit := "Agentbus: " + strings.Repeat("a", 4096-len("Agentbus: "))
	if res, err := c.Queue(context.Background(), tid, atLimit); err != nil || res.Outcome != OutcomeQueued {
		t.Errorf("4096 bytes refused: %+v %v", res, err)
	}
	if got := f.Calls()[before:]; len(got) != 1 {
		t.Fatalf("calls after refusals = %q, want only the boundary call", got)
	}
}

func TestQueueOutcomes(t *testing.T) {
	cases := []struct {
		name      string
		exit      int
		stdout    string
		stderr    string
		want      Outcome
		confirmed bool
	}{
		{"queued", 0, fakecodex.StdoutQueued, "", OutcomeQueued, true},
		{"queued unconfirmed", 0, "ok\n", "", OutcomeQueued, false},
		{"queued with warning", 0, fakecodex.StdoutQueued, "warning: resume failed\n", OutcomeQueued, true},
		{"no rollout", 1, "", fakecodex.StderrNoRollout, OutcomeFailed, false},
		{"rejected", 2, "", fakecodex.StderrUsage, OutcomeRejected, false},
		{"exit 3", 3, "", "", OutcomeFailed, false},
		{"exit 127", 127, "", "", OutcomeFailed, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, c := newCodex(t)
			stdout, stderr := tc.stdout, tc.stderr
			if strings.Contains(stdout, "%s") {
				stdout = fmt.Sprintf(stdout, tid)
			}
			if strings.Contains(stderr, "%s") {
				stderr = fmt.Sprintf(stderr, tid)
			}
			f.SetQueue(tc.exit, tc.stdout, tc.stderr)
			res, err := c.Queue(context.Background(), tid, goodMsg)
			if err != nil {
				t.Fatal(err)
			}
			if res.Outcome != tc.want || res.ExitCode != tc.exit || res.Confirmed != tc.confirmed {
				t.Fatalf("res = %+v", res)
			}
			if res.Stdout != stdout || res.Stderr != stderr {
				t.Fatalf("stdout %q stderr %q, want %q %q", res.Stdout, res.Stderr, stdout, stderr)
			}
			if res.Duration <= 0 {
				t.Fatalf("Duration = %v", res.Duration)
			}
		})
	}
}

func TestQueueStartFailure(t *testing.T) {
	f, c := newCodex(t)
	if err := os.Remove(f.Path()); err != nil {
		t.Fatal(err)
	}
	res, err := c.Queue(context.Background(), tid, goodMsg)
	if err != nil || res.Outcome != OutcomeFailed || res.ExitCode != -1 {
		t.Fatalf("res = %+v err %v", res, err)
	}
}

func waitRunning(t *testing.T, f *fakecodex.Fake, n int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for f.Running() != n {
		if time.Now().After(deadline) {
			t.Fatalf("Running = %d, want %d", f.Running(), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestQueueTimeoutIsUnknown(t *testing.T) {
	f, c := newCodex(t)
	setVar(t, &queueTimeout, 100*time.Millisecond)
	f.SetQueueDelay(5 * time.Second)
	start := time.Now()
	res, err := c.Queue(context.Background(), tid, goodMsg)
	if err != nil || res.Outcome != OutcomeUnknown || res.ExitCode != -1 {
		t.Fatalf("res = %+v err %v", res, err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("took %v", time.Since(start))
	}
	if n := f.Running(); n != 0 {
		t.Fatalf("%d fake process(es) left", n)
	}
}

func TestQueueCancelKillsChild(t *testing.T) {
	f, c := newCodex(t)
	f.SetQueueDelay(5 * time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type out struct {
		res Result
		err error
	}
	ch := make(chan out, 1)
	go func() {
		r, err := c.Queue(ctx, tid, goodMsg)
		ch <- out{r, err}
	}()
	waitRunning(t, f, 1)
	cancel()
	select {
	case o := <-ch:
		if o.err != nil || o.res.Outcome != OutcomeUnknown {
			t.Fatalf("res = %+v err %v", o.res, o.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Queue did not return within 3s of cancel")
	}
	if n := f.Running(); n != 0 {
		t.Fatalf("%d fake process(es) left", n)
	}
}

func TestQueueOutputCapped(t *testing.T) {
	f, c := newCodex(t)
	big := strings.Repeat("x", 1<<20)
	f.SetQueue(0, big, big)
	res, err := c.Queue(context.Background(), tid, goodMsg)
	if err != nil || res.Outcome != OutcomeQueued {
		t.Fatalf("res %+v err %v", res, err)
	}
	if len(res.Stdout) != 1024 || len(res.Stderr) != 1024 {
		t.Fatalf("stdout %d stderr %d bytes, want 1024 each", len(res.Stdout), len(res.Stderr))
	}
}

func TestQueueChildGetsNoStdin(t *testing.T) {
	f, c := newCodex(t)
	f.SetQueueReadsStdin(true)
	done := make(chan Result, 1)
	go func() {
		r, _ := c.Queue(context.Background(), tid, goodMsg)
		done <- r
	}()
	select {
	case r := <-done:
		if r.Outcome != OutcomeQueued {
			t.Fatalf("res = %+v", r)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a child reading stdin did not see end of file")
	}
}

func TestQueueSerializes(t *testing.T) {
	f, c := newCodex(t)
	f.SetQueueDelay(100 * time.Millisecond)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if res, err := c.Queue(context.Background(), tid, goodMsg); err != nil || res.Outcome != OutcomeQueued {
				t.Errorf("res %+v err %v", res, err)
			}
		}()
	}
	wg.Wait()
	if n := f.MaxConcurrent(); n != 1 {
		t.Fatalf("MaxConcurrent = %d, want 1", n)
	}
	if n := len(f.QueueCalls()); n != 2 {
		t.Fatalf("%d queue calls, want 2", n)
	}
}

func TestFindCodexOnPath(t *testing.T) {
	f, c := newCodex(t)
	if c.Path() != f.Path() {
		t.Fatalf("Path = %q, want %q", c.Path(), f.Path())
	}
}

func TestFindCodexManagedFallback(t *testing.T) {
	f := fakecodex.Install(t)
	home := t.TempDir()
	managed := f.InstallManaged(home)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("CODEX_HOME", home)
	c, err := FindCodex(context.Background())
	if err != nil || c.Path() != managed {
		t.Fatalf("Path = %v, err %v, want %q", c, err, managed)
	}
}

func TestFindCodexDefaultHome(t *testing.T) {
	f := fakecodex.Install(t)
	home := t.TempDir()
	managed := f.InstallManaged(filepath.Join(home, ".codex"))
	t.Setenv("PATH", t.TempDir())
	t.Setenv("CODEX_HOME", "")
	t.Setenv("HOME", home)
	c, err := FindCodex(context.Background())
	if err != nil || c.Path() != managed {
		t.Fatalf("Path = %v, err %v, want %q", c, err, managed)
	}
}

func TestFindCodexSkipsUnsupportedPathBinary(t *testing.T) {
	onPath := fakecodex.Install(t)
	onPath.SetHelp("Usage: codex queue --thread <T> --message <M>\n", 0)
	managedFake := fakecodex.Install(t)
	home := t.TempDir()
	managed := managedFake.InstallManaged(home)
	t.Setenv("PATH", onPath.Dir())
	t.Setenv("CODEX_HOME", home)
	c, err := FindCodex(context.Background())
	if err != nil || c.Path() != managed {
		t.Fatalf("Path = %v, err %v, want %q", c, err, managed)
	}
}

func TestFindCodexNotFound(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	if _, err := FindCodex(context.Background()); !errors.Is(err, ErrCodexNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestFindCodexIgnoresNonExecutable(t *testing.T) {
	fakecodex.Install(t) // skips on Windows
	home := t.TempDir()
	bin := filepath.Join(home, "packages", "app-server-daemon", "current", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\nexit 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	t.Setenv("CODEX_HOME", home)
	if _, err := FindCodex(context.Background()); !errors.Is(err, ErrCodexNotFound) {
		t.Fatalf("non-executable file: err = %v", err)
	}
	// A directory named codex is not a binary either.
	home2 := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home2, "packages", "app-server-daemon", "current", "bin", "codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", home2)
	if _, err := FindCodex(context.Background()); !errors.Is(err, ErrCodexNotFound) {
		t.Fatalf("directory: err = %v", err)
	}
}

func TestFindCodexUnsupported(t *testing.T) {
	cases := []struct {
		name  string
		help  string
		exit  int
		delay time.Duration
	}{
		{"no resume", "--thread <T>\n--message <M>\n", 0, 0},
		{"no thread", "--message <M>\n--resume\n", 0, 0},
		{"no message", "--thread <T>\n--resume\n", 0, 0},
		{"exit 2", "--thread --message --resume\n", 2, 0},
		{"hangs", "--thread --message --resume\n", 0, 5 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := fakecodex.Install(t)
			f.SetHelp(tc.help, tc.exit)
			f.SetHelpDelay(tc.delay)
			setVar(t, &probeTimeout, 300*time.Millisecond)
			t.Setenv("PATH", f.Dir())
			t.Setenv("CODEX_HOME", t.TempDir())
			start := time.Now()
			if _, err := FindCodex(context.Background()); !errors.Is(err, ErrQueueUnsupported) {
				t.Fatalf("err = %v", err)
			}
			if time.Since(start) > 3*time.Second {
				t.Fatalf("took %v", time.Since(start))
			}
			if n := f.Running(); n != 0 {
				t.Fatalf("%d probe process(es) left", n)
			}
		})
	}
}

func TestFindCodexProbeDoesNotQueue(t *testing.T) {
	f, _ := newCodex(t)
	calls := f.Calls()
	if len(calls) != 1 || strings.Join(calls[0], " ") != "queue --help" {
		t.Fatalf("Calls = %q", calls)
	}
	if n := len(f.QueueCalls()); n != 0 {
		t.Fatalf("%d queue calls", n)
	}
}

func TestFindCodexPathAndManagedSameBinaryProbedOnce(t *testing.T) {
	f := fakecodex.Install(t)
	home := t.TempDir()
	managed := f.InstallManaged(home)
	t.Setenv("PATH", filepath.Dir(managed))
	t.Setenv("CODEX_HOME", home)
	c, err := FindCodex(context.Background())
	if err != nil || c.Path() != managed {
		t.Fatalf("Path = %v err %v", c, err)
	}
	if n := len(f.Calls()); n != 1 {
		t.Fatalf("%d probes, want 1", n)
	}
}

// A daemon that codex starts for --resume can keep stdout open after codex
// itself exited 0. The runner must not hang on it, and must still report the
// message as queued.
func TestQueueGrandchildHoldsPipes(t *testing.T) {
	f, c := newCodex(t)
	f.SetQueueLeavesChild(10 * time.Second)
	start := time.Now()
	res, err := c.Queue(context.Background(), tid, goodMsg)
	if err != nil || res.Outcome != OutcomeQueued || res.ExitCode != 0 || !res.Confirmed {
		t.Fatalf("res = %+v err %v", res, err)
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Fatalf("took %v, the pipe holder was waited for", d)
	}
	if f.Running() != 1 {
		t.Fatalf("Running = %d, want the grandchild still alive", f.Running())
	}
	f.KillAll()
}

func TestQueueCanceledBeforeStart(t *testing.T) {
	f, c := newCodex(t)
	before := len(f.Calls())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := c.Queue(ctx, tid, goodMsg)
	if err != nil || res.Outcome != OutcomeUnknown || res.ExitCode != -1 {
		t.Fatalf("res = %+v err %v", res, err)
	}
	if n := len(f.Calls()); n != before {
		t.Fatalf("a canceled context still ran the binary (%d calls)", n-before)
	}
}

func TestQueueLockWaitHonorsCtx(t *testing.T) {
	f, c := newCodex(t)
	f.SetQueueDelay(3 * time.Second)
	holder := make(chan struct{})
	go func() {
		defer close(holder)
		_, _ = c.Queue(context.Background(), tid, goodMsg)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for len(f.QueueCalls()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the first command never started")
		}
		time.Sleep(5 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	res, err := c.Queue(ctx, tid, goodMsg)
	if took := time.Since(start); took > time.Second {
		t.Fatalf("the lock wait ignored the canceled context for %v", took)
	}
	if err != nil || res.Outcome != OutcomeUnknown || res.ExitCode != -1 {
		t.Fatalf("res = %+v err %v", res, err)
	}
	if n := len(f.QueueCalls()); n != 1 {
		t.Fatalf("%d queue calls, want 1: the waiter must not run", n)
	}
	if n := len(c.sem); n != 1 {
		t.Fatalf("len(sem) = %d after the canceled waiter returned, want 1 (the holder keeps the slot)", n)
	}
	f.KillAll()
	<-holder
	if n := len(c.sem); n != 0 {
		t.Fatalf("len(sem) = %d after the holder ended, want 0", n)
	}
	f.SetQueueDelay(0)
	res, err = c.Queue(context.Background(), tid, goodMsg)
	if err != nil || res.Outcome != OutcomeQueued {
		t.Fatalf("a further Queue = %+v, %v; want queued", res, err)
	}
	if n := len(f.QueueCalls()); n != 2 {
		t.Fatalf("%d queue calls, want 2", n)
	}
}

func TestClassifyTimeoutKill(t *testing.T) {
	for _, tc := range []struct {
		name        string
		killExitsOK bool
		ctxDone     bool
		code        int
		want        Outcome
	}{
		{"windows timeout kill (exit 1)", true, true, 1, OutcomeUnknown},
		{"windows ordinary exit 1", true, false, 1, OutcomeFailed},
		{"windows ordinary exit 2", true, true, 2, OutcomeRejected},
		{"unix exit 1 with ctx done is unchanged", false, true, 1, OutcomeFailed},
		{"unix exit 2 with ctx done is unchanged", false, true, 2, OutcomeRejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setVar(t, &killExitsNormally, tc.killExitsOK)
			if got := classifyExit(tc.ctxDone, tc.code); got != tc.want {
				t.Fatalf("classifyExit(ctxDone=%v, %d) = %v, want %v", tc.ctxDone, tc.code, got, tc.want)
			}
		})
	}
}

func TestOutcomeString(t *testing.T) {
	for o, want := range map[Outcome]string{
		OutcomeQueued: "queued", OutcomeFailed: "failed", OutcomeRejected: "rejected",
		OutcomeUnknown: "unknown", Outcome(0): "Outcome(0)", Outcome(99): "Outcome(99)", Outcome(-1): "Outcome(-1)",
	} {
		if got := o.String(); got != want {
			t.Errorf("Outcome(%d).String() = %q, want %q", int(o), got, want)
		}
	}
}
