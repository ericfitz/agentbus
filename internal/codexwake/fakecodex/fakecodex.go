// Package fakecodex is a test harness that imitates the `codex queue`
// command. Install writes a /bin/sh script named codex that accepts exactly
// two argument shapes, `queue --help` and
// `queue --thread=<v> --message=<v> --resume`, and refuses everything else
// with the usage error and exit 2, as the real codex did for a missing or
// unknown flag. Every invocation is recorded, refused ones included.
//
// Limits of the imitation: a recorded argument list is one line, so an
// argument containing a newline splits it; and a delayed call that is
// scripted to fail runs its delay as a child process, so killing the script
// leaves that child behind (a delayed success ends in exec sleep and leaves
// none).
//
// It must not import codexwake: that package's tests import this one.
package fakecodex

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// StdoutQueued is the line `codex queue` printed in the spike; %s is the
// thread passed. Codex 0.178.0 printed the same single line, exit 0 and nothing
// on stderr, for `--resume` with the thread loaded and not loaded
// (testdata/queue-resume-0.178.0.txt).
const StdoutQueued = "Queued message 00000000-0000-7000-8000-0000000000aa for thread %s.\n"

// StderrNoRollout is what `codex queue` printed for a thread with no rollout.
const StderrNoRollout = "Error: failed to queue session message: thread/queue/add failed: failed to read thread: invalid thread-store request: no rollout found for thread id %s (code -32603)\n"

// StderrUsage is what the fake prints for an argument shape it does not know.
const StderrUsage = "error: unexpected argument found\n\nUsage: codex queue --thread <THREAD> --message <TEXT>\n"

//go:embed testdata/queue-help-0.177.3.txt
var recordedHelp string

// QueueCall is one accepted queue invocation.
type QueueCall struct{ Thread, Message string }

// Fake is one installed fake codex. Create it with Install.
type Fake struct {
	t    testing.TB
	bin  string // directory holding the codex script
	ctl  string // control and record files, shared by every copy
	code string // the script text
}

// script is the fake. The control directory is substituted for %s (single
// quoted, quotes escaped). The script sets its own PATH so it works when the
// test's PATH holds only the fake's directory.
const script = `#!/bin/sh
PATH=/usr/bin:/bin
CTL=%s
US=$(printf '\037')
rec=
first=1
for a in "$@"; do
  if [ "$first" = 1 ]; then rec=$a; first=0; else rec=$rec$US$a; fi
done
printf '%%s\n' "$rec" >> "$CTL/calls"
printf '%%s\n' "$$" >> "$CTL/pids"
mkdir -p "$CTL/active"
: > "$CTL/active/$$"
trap 'rm -f "$CTL/active/$$"' EXIT
n=0
for f in "$CTL"/active/*; do
  [ -e "$f" ] || continue
  p=${f##*/}
  if kill -0 "$p" 2>/dev/null; then n=$((n+1)); fi
done
printf '%%s\n' "$n" >> "$CTL/conc"

# finish ends the call: after the delay in $1 (seconds), exit with code $2.
finish() {
  d=$(cat "$1")
  if [ "$d" = 0 ]; then exit "$2"; fi
  if [ "$2" = 0 ]; then exec sleep "$d"; fi
  sleep "$d"
  exit "$2"
}

# emit writes a template saved as $1.n pieces, with the thread $2 between
# pieces. Content is never used as a format string.
emit() {
  np=$(cat "$1.n")
  i=0
  while [ "$i" -lt "$np" ]; do
    cat "$1.$i"
    if [ $((i+1)) -lt "$np" ]; then printf '%%s' "$2"; fi
    i=$((i+1))
  done
}

if [ $# -eq 2 ] && [ "$1" = queue ] && [ "$2" = --help ]; then
  cat "$CTL/help.out"
  finish "$CTL/help.delay" "$(cat "$CTL/help.exit")"
fi

if [ $# -eq 4 ] && [ "$1" = queue ] && [ "$4" = --resume ]; then
  case "$2" in --thread=*) ok2=1 ;; *) ok2=0 ;; esac
  case "$3" in --message=*) ok3=1 ;; *) ok3=0 ;; esac
  if [ "$ok2" = 1 ] && [ "$ok3" = 1 ]; then
    thread=${2#--thread=}
    msg=${3#--message=}
    printf '%%s%%s%%s\n' "$thread" "$US" "$msg" >> "$CTL/queue_calls"
    if [ -f "$CTL/read_stdin" ]; then cat > /dev/null; fi
    emit "$CTL/queue.out" "$thread"
    emit "$CTL/queue.err" "$thread" >&2
    if [ -f "$CTL/leave_child" ]; then
      sleep "$(cat "$CTL/leave_child")" &
      printf '%%s\n' "$!" >> "$CTL/pids"
    fi
    finish "$CTL/queue.delay" "$(cat "$CTL/queue.exit")"
  fi
fi

cat "$CTL/usage" >&2
exit 2
`

// Install writes an executable `codex` script into a new temp directory.
// It skips the test on Windows.
func Install(t testing.TB) *Fake {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake codex is a /bin/sh script")
	}
	f := &Fake{t: t, bin: t.TempDir(), ctl: t.TempDir()}
	f.code = fmt.Sprintf(script, shellQuote(f.ctl))
	f.write("usage", StderrUsage)
	f.write("help.out", recordedHelp)
	f.write("help.exit", "0")
	f.write("help.delay", "0")
	f.SetQueue(0, StdoutQueued, "")
	f.write("queue.delay", "0")
	if err := os.WriteFile(filepath.Join(f.bin, "codex"), []byte(f.code), 0o755); err != nil {
		t.Fatalf("fakecodex: %v", err)
	}
	t.Cleanup(f.KillAll) // a test that fails early leaves no sleeper behind
	return f
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// write replaces a control file atomically, so a running script never reads
// half of it.
func (f *Fake) write(name, content string) {
	f.t.Helper()
	p := filepath.Join(f.ctl, name)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		f.t.Fatalf("fakecodex: %v", err)
	}
	if err := os.Rename(tmp, p); err != nil {
		f.t.Fatalf("fakecodex: %v", err)
	}
}

// writeTemplate stores s split at each %s; the script puts the thread
// between the pieces. The piece count goes last.
func (f *Fake) writeTemplate(name, s string) {
	f.t.Helper()
	pieces := strings.Split(s, "%s")
	for i, p := range pieces {
		f.write(name+"."+strconv.Itoa(i), p)
	}
	f.write(name+".n", strconv.Itoa(len(pieces)))
}

// Dir is the directory to put on PATH.
func (f *Fake) Dir() string { return f.bin }

// Path is Dir()/codex.
func (f *Fake) Path() string { return filepath.Join(f.bin, "codex") }

// InstallManaged writes a second copy at
// codexHome/packages/app-server-daemon/current/bin/codex, with the same
// control files, and returns its path.
func (f *Fake) InstallManaged(codexHome string) string {
	f.t.Helper()
	dir := filepath.Join(codexHome, "packages", "app-server-daemon", "current", "bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		f.t.Fatalf("fakecodex: %v", err)
	}
	p := filepath.Join(dir, "codex")
	if err := os.WriteFile(p, []byte(f.code), 0o755); err != nil {
		f.t.Fatalf("fakecodex: %v", err)
	}
	return p
}

// SetHelp scripts `queue --help`. The default is the recorded help, exit 0.
func (f *Fake) SetHelp(stdout string, exit int) {
	f.t.Helper()
	f.write("help.out", stdout)
	f.write("help.exit", strconv.Itoa(exit))
}

// SetHelpDelay makes `queue --help` print, then wait this long before it
// ends.
func (f *Fake) SetHelpDelay(d time.Duration) { f.write("help.delay", seconds(d)) }

// SetQueue scripts the accepted queue call. The default is exit 0,
// StdoutQueued and no stderr. Each %s in stdout or stderr is replaced by the
// thread passed.
func (f *Fake) SetQueue(exit int, stdout, stderr string) {
	f.t.Helper()
	f.writeTemplate("queue.out", stdout)
	f.writeTemplate("queue.err", stderr)
	f.write("queue.exit", strconv.Itoa(exit))
}

// SetQueueDelay makes the queue call print its output, then wait this long
// before it ends.
func (f *Fake) SetQueueDelay(d time.Duration) { f.write("queue.delay", seconds(d)) }

// SetQueueReadsStdin makes the queue call read its stdin to the end before
// it prints anything, to prove the runner gives the child no input.
func (f *Fake) SetQueueReadsStdin(on bool) {
	f.t.Helper()
	p := filepath.Join(f.ctl, "read_stdin")
	if on {
		f.write("read_stdin", "")
		return
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		f.t.Fatalf("fakecodex: %v", err)
	}
}

// SetQueueLeavesChild makes the queue call start a background child that
// inherits stdout and stderr and outlives the call, as a daemon the real
// codex spawned for --resume might. d is the child's lifetime; zero turns it
// off. The child's pid is in Pids, so Running and KillAll cover it.
func (f *Fake) SetQueueLeavesChild(d time.Duration) {
	f.t.Helper()
	if d <= 0 {
		if err := os.Remove(filepath.Join(f.ctl, "leave_child")); err != nil && !os.IsNotExist(err) {
			f.t.Fatalf("fakecodex: %v", err)
		}
		return
	}
	f.write("leave_child", seconds(d))
}

// seconds renders d for the script's sleep. A zero or negative d is "0",
// which the script's finish function takes as no delay at all.
func seconds(d time.Duration) string {
	if d <= 0 {
		return "0"
	}
	return strconv.FormatFloat(d.Seconds(), 'f', 3, 64)
}

func (f *Fake) lines(name string) []string {
	f.t.Helper()
	b, err := os.ReadFile(filepath.Join(f.ctl, name))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		f.t.Fatalf("fakecodex: %v", err)
	}
	s := strings.TrimSuffix(string(b), "\n")
	if s == "" && len(b) == 0 {
		return nil
	}
	return strings.Split(s, "\n")
}

// Calls returns the arguments of every invocation, in order. An invocation
// with no arguments is an empty slice.
func (f *Fake) Calls() [][]string {
	var out [][]string
	for _, l := range f.lines("calls") {
		if l == "" {
			out = append(out, []string{})
			continue
		}
		out = append(out, strings.Split(l, "\x1f"))
	}
	return out
}

// QueueCalls returns the accepted queue invocations.
func (f *Fake) QueueCalls() []QueueCall {
	var out []QueueCall
	for _, l := range f.lines("queue_calls") {
		th, msg, _ := strings.Cut(l, "\x1f")
		out = append(out, QueueCall{Thread: th, Message: msg})
	}
	return out
}

// MaxConcurrent returns the most invocations that ran at the same time.
func (f *Fake) MaxConcurrent() int {
	m := 0
	for _, l := range f.lines("conc") {
		if n, err := strconv.Atoi(l); err == nil && n > m {
			m = n
		}
	}
	return m
}

// Pids returns the process id of every invocation, in order. A delayed
// success ends in exec sleep, so its pid is the sleep.
func (f *Fake) Pids() []int {
	var out []int
	for _, l := range f.lines("pids") {
		if n, err := strconv.Atoi(l); err == nil {
			out = append(out, n)
		}
	}
	return out
}

// alive reports whether pid is a running process. An exited process nobody
// has waited on (a zombie) still answers signal 0, so on Unix ps decides:
// state Z is not alive. Without ps, or when ps fails for any reason but "no
// such process" (exit status 1), the signal answer stands.
func alive(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	if p.Signal(syscall.Signal(0)) != nil {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	if _, err := exec.LookPath("ps"); err != nil {
		return true
	}
	out, err := psStat(pid)
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 1 {
			return false // ps found no such process: it exited between the two checks
		}
		return true // ps itself failed: the signal answer stands
	}
	return !strings.HasPrefix(strings.TrimSpace(string(out)), "Z")
}

// psStat is ps's state column for pid; a variable so a test can fail ps.
var psStat = func(pid int) ([]byte, error) {
	return exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
}

// Running returns how many recorded invocations are still alive.
func (f *Fake) Running() int {
	n := 0
	for _, pid := range f.Pids() {
		if alive(pid) {
			n++
		}
	}
	return n
}

// KillAll kills every recorded invocation that is still alive.
func (f *Fake) KillAll() {
	for _, pid := range f.Pids() {
		if p, err := os.FindProcess(pid); err == nil && alive(pid) {
			_ = p.Kill()
		}
	}
}
