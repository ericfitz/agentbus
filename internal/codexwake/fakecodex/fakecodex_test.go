package fakecodex

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const testThread = "00000000-0000-7000-8000-000000000001"

// run executes the fake with args and returns stdout, stderr and the exit
// code. It fails the test when the process cannot be started or waited on.
func run(t *testing.T, path string, args ...string) (string, string, int) {
	t.Helper()
	var out, errb bytes.Buffer
	cmd := exec.Command(path, args...)
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("run %v: %v", args, err)
	}
	return out.String(), errb.String(), code
}

func queueArgs(thread, msg string) []string {
	return []string{"queue", "--thread=" + thread, "--message=" + msg, "--resume"}
}

func TestFakeHelpIsRecorded(t *testing.T) {
	f := Install(t)
	want, err := os.ReadFile("testdata/queue-help-0.177.3.txt")
	if err != nil {
		t.Fatal(err)
	}
	out, _, code := run(t, f.Path(), "queue", "--help")
	if code != 0 || out != string(want) {
		t.Fatalf("exit %d, stdout matches fixture: %v", code, out == string(want))
	}
	for _, flag := range []string{"--thread", "--message", "--resume"} {
		if !strings.Contains(out, flag) {
			t.Errorf("help lacks %s", flag)
		}
	}
	f.SetHelp("x", 3)
	out, _, code = run(t, f.Path(), "queue", "--help")
	if code != 3 || out != "x" {
		t.Fatalf("after SetHelp: exit %d stdout %q", code, out)
	}
}

func TestFakeQueueDefault(t *testing.T) {
	f := Install(t)
	msg := "Agentbus: 2 new message(s) for codex-a on #general, #-x. Call receive (ack the previous batch) and handle what concerns you."
	out, errb, code := run(t, f.Path(), queueArgs(testThread, msg)...)
	if code != 0 || errb != "" || out != fmt.Sprintf(StdoutQueued, testThread) {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errb)
	}
	calls := f.QueueCalls()
	if len(calls) != 1 || calls[0].Thread != testThread || calls[0].Message != msg {
		t.Fatalf("QueueCalls = %#v", calls)
	}
	if got := f.Calls(); len(got) != 1 || len(got[0]) != 4 || got[0][2] != "--message="+msg {
		t.Fatalf("Calls = %#v", got)
	}
}

func TestFakeScriptedOutcomes(t *testing.T) {
	f := Install(t)
	f.SetQueue(1, "", fmt.Sprintf(StderrNoRollout, testThread))
	out, errb, code := run(t, f.Path(), queueArgs(testThread, "Agentbus: x")...)
	if code != 1 || out != "" || errb != fmt.Sprintf(StderrNoRollout, testThread) {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errb)
	}
	f.SetQueue(0, "", "warning: resume failed\n")
	out, errb, code = run(t, f.Path(), queueArgs(testThread, "Agentbus: x")...)
	if code != 0 || out != "" || errb != "warning: resume failed\n" {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errb)
	}
	// Literal percent signs that are not %s pass through untouched.
	f.SetQueue(0, "100% done %d\n", "")
	out, _, _ = run(t, f.Path(), queueArgs(testThread, "Agentbus: x")...)
	if out != "100% done %d\n" {
		t.Fatalf("stdout = %q", out)
	}
}

func TestFakeRejectsUnknownShapes(t *testing.T) {
	cases := map[string][]string{
		"no arguments":    {},
		"queue only":      {"queue"},
		"no resume":       {"queue", "--thread=x", "--message=y"},
		"space forms":     {"queue", "--thread", "x", "--message", "y", "--resume"},
		"extra flag":      {"queue", "--thread=x", "--message=y", "--resume", "--remote=z"},
		"exec resume":     {"exec", "resume", "--last"},
		"wrong order":     {"queue", "--message=y", "--thread=x", "--resume"},
		"help extra":      {"queue", "--help", "--resume"},
		"top-level help":  {"--help"},
		"resume wrong":    {"queue", "--thread=x", "--message=y", "--resumed"},
		"missing command": {"--thread=x", "--message=y", "--resume"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			f := Install(t)
			out, errb, code := run(t, f.Path(), args...)
			if code != 2 || out != "" || errb != StderrUsage {
				t.Fatalf("exit %d stdout %q stderr %q", code, out, errb)
			}
			if got := f.Calls(); len(got) != 1 || strings.Join(got[0], "|") != strings.Join(args, "|") {
				t.Fatalf("Calls = %#v, want one entry %v", got, args)
			}
			if got := f.QueueCalls(); len(got) != 0 {
				t.Fatalf("QueueCalls = %#v", got)
			}
		})
	}
}

func TestFakeDelayAndKill(t *testing.T) {
	f := Install(t)
	f.SetQueueDelay(5 * time.Second)
	cmd := exec.Command(f.Path(), queueArgs(testThread, "Agentbus: x")...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	// The delayed call is the sleep itself: no shell is left holding a
	// child. Poll until the shell has recorded its pid and exec'd sleep.
	var pids []int
	deadline := time.Now().Add(3 * time.Second)
	for {
		pids = f.Pids()
		if len(pids) == 1 {
			comm, err := exec.Command("ps", "-o", "comm=", "-p", fmt.Sprint(pids[0])).Output()
			if err == nil && strings.Contains(string(comm), "sleep") {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no recorded pid running sleep within 3s; Pids = %v", pids)
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case err := <-done:
		t.Fatalf("returned early: %v", err)
	default:
	}
	if n := f.Running(); n != 1 {
		t.Fatalf("Running = %d, want 1", n)
	}
	start := time.Now()
	f.KillAll()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("kill did not end the call within 1s")
	}
	if time.Since(start) > time.Second {
		t.Fatal("slow kill")
	}
	if n := f.Running(); n != 0 {
		t.Fatalf("Running after kill = %d", n)
	}
}

func TestFakeDelayThenExit(t *testing.T) {
	f := Install(t)
	f.SetQueue(1, "", "boom\n")
	f.SetQueueDelay(100 * time.Millisecond)
	start := time.Now()
	_, errb, code := run(t, f.Path(), queueArgs(testThread, "Agentbus: x")...)
	if code != 1 || errb != "boom\n" || time.Since(start) < 100*time.Millisecond {
		t.Fatalf("exit %d stderr %q after %v", code, errb, time.Since(start))
	}
}

func TestFakeMaxConcurrent(t *testing.T) {
	f := Install(t)
	f.SetQueueDelay(300 * time.Millisecond)
	if n := f.MaxConcurrent(); n != 0 {
		t.Fatalf("MaxConcurrent before any call = %d", n)
	}
	for range 2 {
		run(t, f.Path(), queueArgs(testThread, "Agentbus: x")...)
	}
	if n := f.MaxConcurrent(); n != 1 {
		t.Fatalf("sequential MaxConcurrent = %d, want 1", n)
	}

	g := Install(t)
	g.SetQueueDelay(300 * time.Millisecond)
	var cmds []*exec.Cmd
	for range 2 {
		c := exec.Command(g.Path(), queueArgs(testThread, "Agentbus: x")...)
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, c)
	}
	for _, c := range cmds {
		if err := c.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	if n := g.MaxConcurrent(); n != 2 {
		t.Fatalf("overlapping MaxConcurrent = %d, want 2", n)
	}
}

func TestFakeInstallManaged(t *testing.T) {
	f := Install(t)
	home := t.TempDir()
	managed := f.InstallManaged(home)
	if !strings.HasSuffix(managed, "/packages/app-server-daemon/current/bin/codex") || !strings.HasPrefix(managed, home) {
		t.Fatalf("managed path %q", managed)
	}
	if _, _, code := run(t, managed, queueArgs(testThread, "Agentbus: x")...); code != 0 {
		t.Fatalf("managed copy exit %d", code)
	}
	run(t, f.Path(), "queue", "--help")
	if got := f.Calls(); len(got) != 2 {
		t.Fatalf("Calls = %#v, want both copies recorded", got)
	}
	if got := f.QueueCalls(); len(got) != 1 {
		t.Fatalf("QueueCalls = %#v", got)
	}
	// Control files are shared: scripting through f changes the managed copy.
	f.SetQueue(7, "", "")
	if _, _, code := run(t, managed, queueArgs(testThread, "Agentbus: x")...); code != 7 {
		t.Fatalf("managed copy exit %d, want 7", code)
	}
}

func TestFakeReadsStdinOnlyWhenAsked(t *testing.T) {
	f := Install(t)
	f.SetQueueReadsStdin(true)
	// An open pipe with no writer closing would hang a reader; the null
	// device (Stdin nil) returns at once.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, f.Path(), queueArgs(testThread, "Agentbus: x")...).Run(); err != nil {
		t.Fatalf("reader on null stdin: %v", err)
	}
}

func TestFakeCallsEmptyBeforeUse(t *testing.T) {
	f := Install(t)
	if len(f.Calls()) != 0 || len(f.QueueCalls()) != 0 || len(f.Pids()) != 0 || f.Running() != 0 {
		t.Fatal("a fresh fake reports activity")
	}
}

func TestFakeLeavesChild(t *testing.T) {
	f := Install(t)
	f.SetQueueLeavesChild(30 * time.Second)
	// Discarded output (the null device) means Run does not wait for the
	// child, which holds no pipe of ours: it returns when the script exits.
	cmd := exec.Command(f.Path(), queueArgs(testThread, "Agentbus: x")...)
	if err := cmd.Run(); err != nil {
		t.Fatalf("run: %v", err)
	}
	pids := f.Pids()
	if len(pids) != 2 {
		t.Fatalf("Pids = %v, want the script and its child", pids)
	}
	script, child := pids[0], pids[1]
	if script == child {
		t.Fatalf("child pid %d equals the script pid", child)
	}
	if !alive(child) {
		t.Fatalf("child %d did not outlive the call", child)
	}
	if got := f.Running(); got != 1 {
		t.Fatalf("Running = %d, want 1 (the child)", got)
	}
	f.KillAll()
	deadline := time.Now().Add(5 * time.Second)
	for alive(child) {
		if time.Now().After(deadline) {
			t.Fatalf("child %d survived KillAll", child)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestFakeZeroDelayIsFastPath(t *testing.T) {
	f := Install(t)
	f.SetHelpDelay(time.Second)
	f.SetQueueDelay(time.Second)
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(f.ctl, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if got := read("help.delay"); got != "1.000" {
		t.Fatalf("help.delay = %q, want 1.000", got)
	}
	f.SetHelpDelay(0)
	f.SetQueueDelay(0)
	for _, name := range []string{"help.delay", "queue.delay"} {
		if got := read(name); got != "0" {
			t.Errorf("%s = %q after a zero delay, want 0 (the script's fast path)", name, got)
		}
	}
	if _, _, code := run(t, f.Path(), "queue", "--help"); code != 0 {
		t.Fatalf("help exit %d", code)
	}
	if n := len(f.Pids()); n != 1 || f.Running() != 0 {
		t.Fatalf("pids %v running %d: a zero delay must leave no sleeper", f.Pids(), f.Running())
	}
}

// TestAliveExcludesZombie: an exited child that nobody has waited on still
// answers signal 0, but it is not alive.
func TestAliveExcludesZombie(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no zombies on Windows")
	}
	if _, err := exec.LookPath("ps"); err != nil {
		t.Skip("ps is not installed")
	}
	cmd := exec.Command("sh", "-c", "exit 0")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			_ = cmd.Wait()
		}
	}()
	pid := cmd.Process.Pid
	deadline := time.Now().Add(5 * time.Second)
	for {
		out, err := exec.Command("ps", "-o", "stat=", "-p", fmt.Sprint(pid)).Output()
		if err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "Z") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pid %d never became a zombie (last ps: %q, %v)", pid, out, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if alive(pid) {
		t.Fatalf("alive(%d) = true for an unreaped zombie", pid)
	}
	waited = true
	_ = cmd.Wait()
	if alive(pid) {
		t.Fatalf("alive(%d) = true after Wait", pid)
	}
}

// TestAliveWhenPsFails: only "no such process" (ps exit status 1) reads as
// not alive; any other ps failure leaves the signal answer, which for this
// running test process is alive.
func TestAliveWhenPsFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("alive does not run ps on Windows")
	}
	if _, err := exec.LookPath("ps"); err != nil {
		t.Skip("ps is not installed")
	}
	exit1 := exec.Command("sh", "-c", "exit 1").Run() // a real *exec.ExitError, status 1
	exit2 := exec.Command("sh", "-c", "exit 2").Run()
	old := psStat
	t.Cleanup(func() { psStat = old })
	pid := os.Getpid()
	for _, tc := range []struct {
		name string
		out  string
		err  error
		want bool
	}{
		{"running", "S\n", nil, true},
		{"zombie", "Z+\n", nil, false},
		{"no such process", "", exit1, false},
		{"ps exits with another status", "", exit2, true},
		{"ps cannot start", "", errors.New("fork/exec ps: resource temporarily unavailable"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			psStat = func(int) ([]byte, error) { return []byte(tc.out), tc.err }
			if got := alive(pid); got != tc.want {
				t.Fatalf("alive = %v, want %v", got, tc.want)
			}
		})
	}
	// A real ps agrees on the "no such process" status.
	psStat = old
	cmd := exec.Command("sh", "-c", "exit 0")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if _, err := psStat(cmd.Process.Pid); err == nil {
		t.Skip("pid was reused")
	} else if ee := (*exec.ExitError)(nil); !errors.As(err, &ee) || ee.ExitCode() != 1 {
		t.Fatalf("ps for a gone pid: %v, want exit status 1", err)
	}
}
