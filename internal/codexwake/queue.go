package codexwake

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
	"time"
	"unicode/utf8"
)

var (
	// ErrCodexNotFound means no codex binary exists on PATH or in the Codex home.
	ErrCodexNotFound = errors.New("codex not found")
	// ErrQueueUnsupported means a codex binary exists but none has `codex queue --resume`.
	ErrQueueUnsupported = errors.New("codex queue not supported")
	// ErrInvalidThreadID means the session key is not a canonical Codex thread id.
	ErrInvalidThreadID = errors.New("session key is not a Codex thread id")
	// ErrInvalidText means the wake text is not of the form Queue sends.
	ErrInvalidText = errors.New("invalid wake text")
)

// Variables so tests can shorten them.
var (
	probeTimeout = 5 * time.Second
	queueTimeout = 60 * time.Second
)

const (
	waitDelay     = 2 * time.Second
	resultCap     = 1024
	probeCap      = 64 << 10
	maxTextLen    = 4096
	textPrefix    = "Agentbus: "
	confirmedText = "Queued message "
)

// ValidThreadID reports whether id is a canonical lower-case UUID:
// 8-4-4-4-12 hex digits. Only such an id ever reaches codex's command line:
// a session key may begin with "-", and `codex queue --thread` would also
// match a value against session names.
func ValidThreadID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}
	}
	return true
}

// validText reports whether text has the form of a wake text: it begins with
// "Agentbus: ", is valid UTF-8 of at most 4096 bytes, and holds no control
// byte.
func validText(text string) bool {
	if len(text) > maxTextLen || !strings.HasPrefix(text, textPrefix) || !utf8.ValidString(text) {
		return false
	}
	for i := 0; i < len(text); i++ {
		if c := text[i]; c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

// Outcome classifies how a `codex queue` run ended.
type Outcome int

const (
	OutcomeQueued   Outcome = iota + 1 // exit 0
	OutcomeFailed                      // a non-zero exit other than 2, or the process could not start
	OutcomeRejected                    // exit 2: the arguments were rejected
	OutcomeUnknown                     // timed out, cancelled or killed: the message may be stored
)

func (o Outcome) String() string {
	switch o {
	case OutcomeQueued:
		return "queued"
	case OutcomeFailed:
		return "failed"
	case OutcomeRejected:
		return "rejected"
	case OutcomeUnknown:
		return "unknown"
	default:
		return fmt.Sprintf("Outcome(%d)", int(o))
	}
}

// Result is what one `codex queue` run did.
type Result struct {
	Outcome        Outcome
	ExitCode       int    // -1 when there is none
	Stdout, Stderr string // each capped at 1024 bytes
	Confirmed      bool   // the captured stdout contains "Queued message "
	Duration       time.Duration
}

// cappedBuffer keeps the first limit bytes written and drops the rest. Write
// always succeeds, so a chatty child is never blocked on a full pipe.
type cappedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string { return strings.ToValidUTF8(b.buf.String(), "") }

// Codex runs `codex queue`. Calls on one Codex run one at a time.
type Codex struct {
	path string
	sem  chan struct{} // capacity 1: held for the length of one command
}

// Path returns the binary the runner executes.
func (c *Codex) Path() string { return c.path }

// FindCodex returns the first binary that passes the probe: `codex` on PATH,
// then <codex home>/packages/app-server-daemon/current/bin/codex, where
// <codex home> is $CODEX_HOME, else ~/.codex. It returns ErrCodexNotFound
// when neither is a regular executable file, and ErrQueueUnsupported when at
// least one exists and none passes.
func FindCodex(ctx context.Context) (*Codex, error) {
	var candidates []string
	if p, err := exec.LookPath("codex"); err == nil && isExecutable(p) {
		candidates = append(candidates, p)
	}
	if home := codexHome(); home != "" {
		m := filepath.Join(home, "packages", "app-server-daemon", "current", "bin", "codex")
		if isExecutable(m) && (len(candidates) == 0 || !sameFile(candidates[0], m)) {
			candidates = append(candidates, m)
		}
	}
	if len(candidates) == 0 {
		return nil, ErrCodexNotFound
	}
	var reasons []string
	for _, p := range candidates {
		reason := probe(ctx, p)
		if reason == "" {
			return &Codex{path: p, sem: make(chan struct{}, 1)}, nil
		}
		reasons = append(reasons, filepath.Base(filepath.Dir(p))+"/"+filepath.Base(p)+": "+reason)
	}
	return nil, fmt.Errorf("%w: %s", ErrQueueUnsupported, strings.Join(reasons, "; "))
}

func codexHome() string {
	if h := os.Getenv("CODEX_HOME"); h != "" {
		return h
	}
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return filepath.Join(h, ".codex")
	}
	return ""
}

func isExecutable(p string) bool {
	fi, err := os.Stat(p)
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	return runtime.GOOS == "windows" || fi.Mode().Perm()&0o111 != 0
}

func sameFile(a, b string) bool {
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	return err == nil && os.SameFile(fa, fb)
}

// probe runs `<path> queue --help` and returns why the binary does not
// qualify, or "" when it does.
func probe(ctx context.Context, path string) string {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	out := &cappedBuffer{limit: probeCap}
	cmd := exec.CommandContext(ctx, path, "queue", "--help")
	cmd.Stdout = out
	cmd.Stderr = &cappedBuffer{limit: resultCap}
	cmd.WaitDelay = waitDelay
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "queue --help did not finish: " + ctx.Err().Error()
		}
		return "queue --help failed: " + err.Error()
	}
	help := out.String()
	for _, flag := range []string{"--thread", "--message", "--resume"} {
		if !strings.Contains(help, flag) {
			return "queue --help does not list " + flag
		}
	}
	return ""
}

// Queue runs `codex queue --thread=<threadID> --message=<text> --resume`.
// The error is non-nil only when the input is refused and nothing ran. A
// killed command may leave its message stored in Codex's queue; Queue
// reports OutcomeUnknown and never cleans that store.
func (c *Codex) Queue(ctx context.Context, threadID, text string) (Result, error) {
	if !ValidThreadID(threadID) {
		return Result{}, ErrInvalidThreadID
	}
	if !validText(text) {
		return Result{}, ErrInvalidText
	}
	// The wait for the previous command honors ctx; nothing ran, so the
	// result is the same as for a context cancelled before the start.
	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	case <-ctx.Done():
		return Result{Outcome: OutcomeUnknown, ExitCode: -1}, nil
	}

	ctx, cancel := context.WithTimeout(ctx, queueTimeout)
	defer cancel()
	stdout := &cappedBuffer{limit: resultCap}
	stderr := &cappedBuffer{limit: resultCap}
	cmd := exec.CommandContext(ctx, c.path, "queue", "--thread="+threadID, "--message="+text, "--resume")
	cmd.Stdout, cmd.Stderr = stdout, stderr // Stdin stays nil: the null device
	cmd.WaitDelay = waitDelay
	start := time.Now()
	err := cmd.Run()
	res := Result{ExitCode: -1, Stdout: stdout.String(), Stderr: stderr.String(), Duration: time.Since(start)}
	res.Confirmed = strings.Contains(res.Stdout, confirmedText)
	res.Outcome = classify(ctx, cmd, err, &res)
	return res, nil
}

func classify(ctx context.Context, cmd *exec.Cmd, err error, res *Result) Outcome {
	if err == nil {
		res.ExitCode = 0
		return OutcomeQueued
	}
	if ps := cmd.ProcessState; ps != nil {
		if !ps.Exited() { // killed by a signal, ours on timeout or cancel
			return OutcomeUnknown
		}
		res.ExitCode = ps.ExitCode()
		return classifyExit(ctx.Err() != nil, res.ExitCode)
	}
	if ctx.Err() != nil {
		return OutcomeUnknown
	}
	return OutcomeFailed
}

// killExitsNormally is true where a killed process reports an ordinary exit
// code (Windows: TerminateProcess exits 1) instead of a signal.
var killExitsNormally = runtime.GOOS == "windows"

// classifyExit classifies a process that exited with code. On a platform
// where a kill looks like an ordinary exit, a non-zero code other than 2
// with the context done is our own kill on timeout or cancel: the message may
// be stored, so it is unknown, as a signal kill is on Unix.
func classifyExit(ctxDone bool, code int) Outcome {
	switch code {
	case 0: // exited cleanly, but a grandchild kept a pipe open past WaitDelay
		return OutcomeQueued
	case 2:
		return OutcomeRejected
	}
	if ctxDone && killExitsNormally {
		return OutcomeUnknown
	}
	return OutcomeFailed
}
