package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/cli"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/procs"
	"github.com/ericfitz/agentbus/internal/termquery"
)

var (
	buildOnce sync.Once
	binPath   string
	buildErr  error
)

// testBinary builds the agentbus binary once and returns its path.
func testBinary(t *testing.T) string {
	t.Helper()
	buildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "agentbus-main-test")
		if err != nil {
			buildErr = err
			return
		}
		binPath = filepath.Join(dir, "agentbus")
		if runtime.GOOS == "windows" {
			binPath += ".exe"
		}
		if out, err := exec.Command("go", "build", "-o", binPath, ".").CombinedOutput(); err != nil {
			buildErr = errors.New(string(out))
		}
	})
	if buildErr != nil {
		t.Fatalf("build: %v", buildErr)
	}
	return binPath
}

func TestMain(m *testing.M) {
	// The test binary links the termquery init but never runs main; child
	// processes must not inherit its CI marker (#74).
	termquery.Restore()
	code := m.Run()
	if binPath != "" {
		_ = os.RemoveAll(filepath.Dir(binPath))
	}
	os.Exit(code)
}

type result struct {
	code           int
	stdout, stderr string
}

func execBin(t *testing.T, args ...string) result {
	t.Helper()
	return execBinIn(t, "", args...)
}

// execBinIn is execBin with stdin; an empty stdin is the null device, as
// before.
func execBinIn(t *testing.T, stdin string, args ...string) result {
	t.Helper()
	cmd := exec.Command(testBinary(t), args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	// Isolate from any real configuration or bus.
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), "HOME="+cmd.Dir, "USERPROFILE="+cmd.Dir)
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	err := cmd.Run()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("run %v: %v", args, err)
	}
	return result{code, so.String(), se.String()}
}

func TestTopLevelHelp(t *testing.T) {
	for _, args := range [][]string{{"--help"}, {"-h"}, {"help"}} {
		r := execBin(t, args...)
		if r.code != 0 {
			t.Errorf("%v: exit %d, want 0 (stderr %q)", args, r.code, r.stderr)
		}
		if strings.TrimSpace(r.stdout) != strings.TrimSpace(usage) {
			t.Errorf("%v: stdout %q, want usage", args, r.stdout)
		}
		if r.stderr != "" {
			t.Errorf("%v: unexpected stderr %q", args, r.stderr)
		}
	}
}

func TestVersionFlags(t *testing.T) {
	want := execBin(t, "version")
	if want.code != 0 || strings.TrimSpace(want.stdout) == "" {
		t.Fatalf("version: exit %d stdout %q", want.code, want.stdout)
	}
	for _, flagName := range []string{"--version", "-v"} {
		got := execBin(t, flagName)
		if got != want {
			t.Errorf("%s: got %+v, want %+v", flagName, got, want)
		}
	}
}

func TestUsageListsInstallAndConfig(t *testing.T) {
	for _, c := range []string{"install", "config"} {
		if !strings.Contains(usage, c) {
			t.Errorf("usage %q does not list %s", usage, c)
		}
	}
	if regexp.MustCompile(`\binit\b`).MatchString(usage) {
		t.Errorf("usage %q still lists init", usage)
	}
}

// TestInitPrintsSplitMessage: init is retired; any invocation names the
// replacements and exits 2 without parsing flags.
func TestInitPrintsSplitMessage(t *testing.T) {
	for _, args := range [][]string{{"init"}, {"init", "--global"}, {"init", "-dry-run"}, {"init", "extra"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			r := execBin(t, args...)
			if r.code != 2 {
				t.Errorf("exit %d, want 2", r.code)
			}
			for _, want := range []string{"agentbus install", "agentbus config", "was split"} {
				if !strings.Contains(r.stderr, want) {
					t.Errorf("stderr %q lacks %q", r.stderr, want)
				}
			}
			if r.stdout != "" {
				t.Errorf("stdout %q, want empty", r.stdout)
			}
		})
	}
}

func TestUsageListsUninstall(t *testing.T) {
	if !strings.Contains(usage, "uninstall") {
		t.Errorf("usage %q does not list uninstall", usage)
	}
}

// TestUninstallRejectsUnknownHarness: execBin points HOME at a temp dir, so
// the run cannot touch the real home.
func TestUninstallRejectsUnknownHarness(t *testing.T) {
	r := execBin(t, "uninstall", "--harness", "bogus")
	if r.code != 1 || !strings.Contains(r.stderr, `--harness must be claude, codex, grok, or antigravity, got "bogus"`) {
		t.Errorf("exit %d stderr %q", r.code, r.stderr)
	}
}

// TestUnusedConfigFlagRejected: --config means nothing to `uninstall` without
// --purge, nor to `config --remove`; both are usage errors (exit 2).
func TestUnusedConfigFlagRejected(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"uninstall", "--config", "x.json"}, "--config applies only with --purge"},
		{[]string{"config", "--remove", "--config", "x.json"}, "--config is not used by --remove"},
	} {
		r := execBin(t, tc.args...)
		if r.code != 2 || !strings.Contains(r.stderr, tc.want) {
			t.Errorf("%v: exit %d stderr %q, want exit 2 and %q", tc.args, r.code, r.stderr, tc.want)
		}
	}
}

// TestNoArgsUsageExit0: bare agentbus prints usage like help and exits 0;
// winget validation runs the executable with no arguments and needs 0.
func TestNoArgsUsageExit0(t *testing.T) {
	r := execBin(t)
	if r.code != 0 {
		t.Errorf("exit %d, want 0", r.code)
	}
	if strings.TrimSpace(r.stdout) != strings.TrimSpace(usage) || r.stderr != "" {
		t.Errorf("stdout %q stderr %q, want usage on stdout only", r.stdout, r.stderr)
	}
}

func TestUnknownCommandExit2(t *testing.T) {
	r := execBin(t, "bogus")
	if r.code != 2 || !strings.Contains(r.stderr, `unknown command "bogus"`) {
		t.Errorf("exit %d stderr %q", r.code, r.stderr)
	}
}

func TestSubcommandHelpExitsZero(t *testing.T) {
	cmds := []string{"mcp", "install", "config", "uninstall", "tui", "wait", "watch", "status", "reset", "delete-channel",
		"subscribe", "unsubscribe", "stop-hook", "subagent-hook", "identity", "park", "unpark"}
	for _, c := range cmds {
		for _, h := range []string{"-h", "--help"} {
			t.Run(c+" "+h, func(t *testing.T) {
				r := execBin(t, c, h)
				if r.code != 0 {
					t.Errorf("exit %d, want 0 (stderr %q)", r.code, r.stderr)
				}
				if !strings.Contains(r.stderr+r.stdout, "Usage of agentbus") {
					t.Errorf("no flag usage printed: stdout %q stderr %q", r.stdout, r.stderr)
				}
			})
		}
	}
}

func TestUnknownFlagStillFails(t *testing.T) {
	for _, c := range []string{"install", "config", "uninstall", "tui", "wait", "watch", "status", "reset", "delete-channel", "subscribe", "unsubscribe", "park"} {
		t.Run(c, func(t *testing.T) {
			r := execBin(t, c, "-bogus")
			if r.code == 0 {
				t.Errorf("%s -bogus exited 0", c)
			}
		})
	}
}

// TestExtraArgumentsRejected: a command that takes flags only (or nothing)
// reports a positional argument instead of ignoring it. The hooks report it
// but still exit 0, so a misconfigured hook never blocks the harness. Each
// run has a deadline: before the fix, wait, watch and tui ran with the
// argument ignored and never exited.
func TestExtraArgumentsRejected(t *testing.T) {
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"mcp", "extra"}, 1, `agentbus mcp: unexpected argument "extra"`},
		{[]string{"install", "extra"}, 2, `agentbus install: unexpected argument "extra"`},
		{[]string{"config", "extra"}, 2, `agentbus config: unexpected argument "extra"`},
		{[]string{"uninstall", "extra"}, 2, `agentbus uninstall: unexpected argument "extra"`},
		{[]string{"tui", "extra"}, 2, `agentbus tui: unexpected argument "extra"`},
		{[]string{"wait", "-as", "Pat", "extra"}, 2, `agentbus wait: unexpected argument "extra"`},
		{[]string{"watch", "-as", "Pat", "extra"}, 2, `agentbus watch: unexpected argument "extra"`},
		{[]string{"status", "extra"}, 1, `agentbus status: unexpected argument "extra"`},
		{[]string{"reset", "extra"}, 1, `agentbus reset: unexpected argument "extra"`},
		{[]string{"identity", "Sam"}, 2, `agentbus identity: unexpected argument "Sam"`},
		{[]string{"stop-hook", "extra"}, 0, `agentbus stop-hook: unexpected argument "extra"`},
		{[]string{"subagent-hook", "extra"}, 0, `agentbus subagent-hook: unexpected argument "extra"`},
		{[]string{"park", "-as", "Pat", "extra"}, 2, `agentbus park: unexpected argument "extra"`},
		{[]string{"unpark", "-as", "Pat", "extra"}, 0, ``}, // the hook prints nothing at all
		{[]string{"version", "extra"}, 2, `agentbus version: unexpected argument "extra"`},
		{[]string{"--version", "extra"}, 2, `agentbus --version: unexpected argument "extra"`},
		{[]string{"help", "status"}, 2, `agentbus help: unexpected argument "status"`},
		{[]string{"-h", "status"}, 2, `agentbus -h: unexpected argument "status"`},
		// A stray word must never start a drain: that orders every agent to restart.
		{[]string{"upgrade", "extra"}, 2, `agentbus upgrade: unexpected argument "extra"`},
		{[]string{"upgrade", "-status", "-cancel"}, 2, `at most one`},
		{[]string{"upgrade", "-force", "-cancel"}, 2, `at most one`},
		{[]string{"upgrade", "-force", "-status"}, 2, `at most one`},
	} {
		t.Run(strings.Join(c.args, " "), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, testBinary(t), c.args...)
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(), "HOME="+cmd.Dir, "USERPROFILE="+cmd.Dir)
			var so, se bytes.Buffer
			cmd.Stdout, cmd.Stderr = &so, &se
			err := cmd.Run()
			if ctx.Err() != nil {
				t.Fatalf("did not exit within 10s: the argument was ignored")
			}
			code := 0
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				code = ee.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if code != c.code || so.Len() != 0 || (c.want == "" && se.Len() != 0) || !strings.Contains(se.String(), c.want) {
				t.Errorf("exit %d stdout %q stderr %q; want exit %d, %q on stderr only", code, so.String(), se.String(), c.code, c.want)
			}
		})
	}
}

// TestIdentityUnknownFlag: identity takes only -config, so any other flag is an error.
func TestIdentityUnknownFlag(t *testing.T) {
	r := execBin(t, "identity", "-bogus")
	if r.code != 2 || r.stdout != "" || !strings.Contains(r.stderr, "Usage of agentbus identity") {
		t.Errorf("exit %d stdout %q stderr %q; want exit 2 with usage on stderr only", r.code, r.stdout, r.stderr)
	}
}

func TestWatchErrorsExit2WithNothingOnStdout(t *testing.T) {
	for name, args := range map[string][]string{
		"bad filter":       {"watch", "-as", "Pat", "-filter", "("},
		"unknown identity": {"watch", "-as", "Ghost"},
		"no -timeout":      {"watch", "-as", "Pat", "-timeout", "1s"},
	} {
		t.Run(name, func(t *testing.T) {
			r := execBin(t, args...)
			if r.code != 2 || r.stdout != "" || r.stderr == "" {
				t.Errorf("exit %d stdout %q stderr %q; want exit 2, error on stderr only", r.code, r.stdout, r.stderr)
			}
		})
	}
}

// TestIdentityBadConfigStillPrintsName: a bad -config is reported on stderr
// but the hook still exits 0 and prints the cwd name.
func TestIdentityBadConfigStillPrintsName(t *testing.T) {
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte("{not valid"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := execBin(t, "identity", "-config", bad)
	if r.code != 0 || !strings.Contains(r.stdout, "call the register tool now with the name parameter set to") || !strings.HasPrefix(r.stderr, "agentbus: ") {
		t.Errorf("exit %d stdout %q stderr %q; want exit 0, register line, agentbus: error on stderr", r.code, r.stdout, r.stderr)
	}
}

// Outside a repository, config reports that before it looks at the bus
// configuration, so a broken config file cannot turn exit 2 into exit 1.
func TestConfigOutsideRepoChecksRepoFirst(t *testing.T) {
	bad := filepath.Join(t.TempDir(), "bad.toml")
	if err := os.WriteFile(bad, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENTBUS_CONFIG", bad)
	for _, args := range [][]string{{"config"}, {"config", "--remove"}} {
		r := execBin(t, args...)
		if r.code != 2 || !strings.Contains(r.stderr, "not inside a git repository") {
			t.Errorf("%v: exit %d stderr %q, want exit 2 and the not-in-repo message", args, r.code, r.stderr)
		}
	}
}

// TestExportMemoriesRejectsPositional (#53): export-memories takes flags
// only.
func TestExportMemoriesRejectsPositional(t *testing.T) {
	r := execBin(t, "export-memories", "extra")
	if r.code != 2 {
		t.Fatalf("exit %d, want 2; stderr %q", r.code, r.stderr)
	}
	for _, want := range []string{`unexpected argument "extra"; it takes flags only`, "-pruned"} {
		if !strings.Contains(r.stderr, want) {
			t.Errorf("stderr %q lacks %q", r.stderr, want)
		}
	}
}

// TestWatchExits0WhenSessionMissing: the one case `watch` exits 0 (spec 3.6,
// orphaned waits): its identity has no live session on two consecutive polls.
// It prints the wake line and nothing else.
func TestWatchExits0WhenSessionMissing(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDirectory = filepath.Join(dir, "data")
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Register("Pat", "", "", false); err != nil {
		t.Fatal(err)
	}
	if err := b.EndSessions(); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	cfgFile := filepath.Join(dir, "config.json")
	raw, err := json.Marshal(map[string]string{"data_directory": cfg.DataDirectory})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgFile, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	r := execBin(t, "watch", "-config", cfgFile, "-as", "Pat")
	if r.code != 0 || r.stdout != "agentbus: no live session for Pat; call receive\n" || r.stderr != "" {
		t.Errorf("exit %d stdout %q stderr %q; want exit 0 and the wake line only", r.code, r.stdout, r.stderr)
	}
}

// agyDataDir is a data directory holding live session repo-a, bound to
// Antigravity conversation ROOT, with one unread DM from Sam and an idle
// status (so the Stop hook has the DM to say and no nudge). A hook that falls
// through to the Claude format, or reads the wrong input, would print
// something different from the Antigravity envelope.
func agyDataDir(t *testing.T) string {
	t.Helper()
	dataDir := t.TempDir()
	cfg := config.Default()
	cfg.DataDirectory = dataDir
	open := func() *bus.Bus {
		b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = b.Close() })
		return b
	}
	b, sam := open(), open()
	if _, err := b.RegisterSession(bus.RegisterOptions{Name: "repo-a", Context: "c", Resume: true, SessionKey: "ROOT"}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.SetStatus("repo-a", "idle", "waiting", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := sam.Register("Sam", "", "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := sam.Send("Sam", bus.SendInput{Channel: bus.DMChannel("repo-a"), Subject: "s", Content: "c"}); err != nil {
		t.Fatal(err)
	}
	return dataDir
}

const agyStopInput = `{"hookEventName":"Stop","conversationId":"ROOT","rootConversationId":"ROOT","terminationReason":"NO_TOOL_CALL"}`

// wantAgyStop fails unless stdout is the Antigravity Stop envelope for repo-a.
func wantAgyStop(t *testing.T, r result) {
	t.Helper()
	var got map[string]string
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || r.code != 0 ||
		got["decision"] != "continue" || !strings.Contains(got["reason"], "new message(s) for repo-a. ") {
		t.Fatalf("stop-hook -format antigravity: %+v (%v), want exit 0 and the continue envelope for repo-a", r, err)
	}
}

func TestHookFormatFlag(t *testing.T) {
	r := execBin(t, "identity", "-format", "bogus")
	if r.code != 2 || !strings.Contains(r.stderr, "antigravity") || r.stdout != "" {
		t.Errorf("identity -format bogus: %+v, want exit 2, stderr naming antigravity, empty stdout", r)
	}
	// A hook never fails its harness: exit 0 and nothing on stdout. The exact
	// stderr line is the proof that the unknown format was rejected rather
	// than ignored: a session with an unread message is live here, and the
	// default (Claude) format would have reported it on stdout instead.
	dataDir := agyDataDir(t)
	wantAgyStop(t, execBinData(t, dataDir, agyStopInput, 30*time.Second, "stop-hook", "-format", "antigravity"))
	for _, cmd := range []string{"stop-hook", "unpark"} {
		r := execBinData(t, dataDir, agyStopInput, 30*time.Second, cmd, "-format", "bogus")
		want := "agentbus " + cmd + ": unknown -format \"bogus\" (want antigravity, codex); doing nothing\n"
		if cmd == "stop-hook" {
			want = "agentbus stop-hook: unknown -format \"bogus\" (want antigravity, claude, codex); doing nothing\n"
		}
		if r.code != 0 || r.stdout != "" || r.stderr != want {
			t.Errorf("%s -format bogus: %+v, want exit 0, empty stdout, stderr %q", cmd, r, want)
		}
	}
}

// stop-hook -format claude prints Claude Code's hookSpecificOutput envelope
// (additionalContext, no decision) when a message is waiting. The session is
// found by the cwd name, repo-a, as Claude Code's hook input carries no
// conversation id.
func TestStopHookFormatClaude(t *testing.T) {
	dataDir := agyDataDir(t)
	in := `{"hook_event_name":"Stop","cwd":"/x/repo-a"}`
	r := execBinData(t, dataDir, in, 30*time.Second, "stop-hook", "-format", "claude")
	var got map[string]any
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || r.code != 0 {
		t.Fatalf("stop-hook -format claude: %+v (%v), want exit 0 and JSON on stdout", r, err)
	}
	if _, has := got["decision"]; has {
		t.Errorf("stdout %q has a decision key; Claude Code reports that as a problem", r.stdout)
	}
	hso, _ := got["hookSpecificOutput"].(map[string]any)
	ctx, _ := hso["additionalContext"].(string)
	if hso["hookEventName"] != "Stop" || ctx == "" {
		t.Errorf("hookSpecificOutput = %v, want hookEventName Stop and a non-empty additionalContext", hso)
	}
}

// registerPatFrom registers Pat in a fresh data directory as a session of the
// harness h and returns the directory.
func registerPatFrom(t *testing.T, h procs.Ref) string {
	t.Helper()
	dataDir := t.TempDir()
	cfg := config.Default()
	cfg.DataDirectory = dataDir
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	b.SetHarness(h)
	if _, err := b.Register("Pat", "", "", false); err != nil {
		t.Fatal(err)
	}
	return dataDir
}

// A wait whose identity's row belongs to another known harness process exits 3
// and says why; a wait replaced by a newer wait exits 3 silently.
func TestWaitHarnessMismatchLine(t *testing.T) {
	dataDir := registerPatFrom(t, procs.Ref{Pid: 1 << 22, Start: 5})
	r := execBinData(t, dataDir, "", 30*time.Second, "wait", "-as", "Pat", "-timeout", "20s")
	want := "agentbus: Pat is registered from a different harness process than this wait's (a wrapper such as bwrap or op run sits between them?); not waiting\n"
	if r.code != 3 || r.stderr != want || r.stdout != "" {
		t.Fatalf("mismatch: %+v, want exit 3 and stderr %q", r, want)
	}

	// Replaced: the row is this test process's (the waits' harness).
	dataDir = registerPatFrom(t, procs.Self(procs.System, os.Getpid()))
	home := t.TempDir()
	start := func(args ...string) (*exec.Cmd, *bytes.Buffer, *bytes.Buffer) {
		cmd := exec.Command(testBinary(t), append([]string{"wait", "-as", "Pat"}, args...)...)
		cmd.Dir = home
		cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home, "AGENTBUS_DATA_DIR="+dataDir)
		var so, se bytes.Buffer
		cmd.Stdout, cmd.Stderr = &so, &se
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return cmd, &so, &se
	}
	a, aOut, aErr := start("-timeout", "25s")
	t.Cleanup(func() { _ = a.Process.Kill(); _ = a.Wait() })
	pid := filepath.Join(dataDir, "wait", "Pat.pid")
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(pid); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the first wait never took its lock")
		}
	}
	b, _, _ := start("-timeout", "1s")
	_ = b.Wait() // exits 1 on its timeout
	err := a.Wait()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 3 || aOut.String() != "" || aErr.String() != "" {
		t.Fatalf("replaced: err %v stdout %q stderr %q, want exit 3 and nothing printed", err, aOut.String(), aErr.String())
	}
}

func TestAntigravityHooksRejectMalformedStdin(t *testing.T) {
	dataDir := agyDataDir(t)
	// The same data directory answers well-formed input with the envelope,
	// so the empty output below is the input's doing.
	wantAgyStop(t, execBinData(t, dataDir, agyStopInput, 30*time.Second, "stop-hook", "-format", "antigravity"))
	for _, in := range []string{
		`[]`,
		`{"hookEventName":"SessionStart","conversationId":"ROOT","rootConversationId":"ROOT","executionNum":"1"}`,
		`{"hookEventName":"Stop","conversationId":"ROOT","rootConversationId":"ROOT","terminationReason":"NO_TOOL_CALL","executionNum":"1"}`,
		`not json`,
	} {
		for _, cmd := range []string{"identity", "stop-hook", "unpark"} {
			r := execBinData(t, dataDir, in, 30*time.Second, cmd, "-format", "antigravity")
			if r.code != 0 || r.stdout != "" {
				t.Errorf("%s with %q: %+v, want exit 0 and empty stdout", cmd, in, r)
			}
		}
	}
}

// A subagent whose root conversation has no live session row gets nothing
// from SessionStart and exits 0; with the root live it gets the opt-in note.
func TestAntigravityLapsedRootSubagent(t *testing.T) {
	dataDir := agyDataDir(t)
	in := `{"hookEventName":"SessionStart","conversationId":"SUB","rootConversationId":"ROOT"}`
	r := execBinData(t, dataDir, in, 30*time.Second, "identity", "-format", "antigravity")
	if r.code != 0 || !strings.HasPrefix(r.stdout, `{"injectSteps":[{"systemMessage":{"systemMessage":"Agentbus: If your prompt says to use agentbus, call register with parent=\"repo-a\"`) {
		t.Fatalf("live root: %+v, want the injectSteps note naming repo-a", r)
	}
	dsn, err := bus.SQLiteDSN(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("DELETE FROM sessions WHERE session_key='ROOT'"); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	r = execBinData(t, dataDir, in, 30*time.Second, "identity", "-format", "antigravity")
	if r.code != 0 || r.stdout != "" {
		t.Fatalf("lapsed root: %+v, want exit 0 and nothing printed", r)
	}
}

// TestWaitExitsFiveOnRestartRequired: a wait started against a database whose
// floor is above this build exits 5 with the restart line on stderr.
func TestWaitExitsFiveOnRestartRequired(t *testing.T) {
	dataDir := t.TempDir()
	cfg := config.Default()
	cfg.DataDirectory = dataDir
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	dsn, err := bus.SQLiteDSN(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"UPDATE meta SET value='9999' WHERE key='min_compatible_schema'", "PRAGMA user_version = 9999"} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	cmd := exec.Command(testBinary(t), "wait", "-as", "Pat", "-no-harness-watch", "-timeout", "30s")
	cmd.Dir = home
	cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home, "AGENTBUS_DATA_DIR="+dataDir)
	var se bytes.Buffer
	cmd.Stderr = &se
	err = cmd.Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 5 {
		t.Fatalf("exit = %v, want 5 (stderr %q)", err, se.String())
	}
	want := "agentbus: upgrade in progress or this build is too old; restart or reconnect your agentbus session, register again, then start a new wait\n"
	if se.String() != want {
		t.Fatalf("stderr = %q, want %q", se.String(), want)
	}
}

// finalDataDir returns a data directory whose bus is in phase final, with
// participant Pat registered and its drain and final DMs handed out.
func finalDataDir(t *testing.T) string {
	t.Helper()
	dataDir := t.TempDir()
	cfg := config.Default()
	cfg.DataDirectory = dataDir
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	if _, err := b.Register("Pat", "", "", false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if st, err := b.ForceDrain(); err != nil || st.Phase != bus.DrainFinal {
		t.Fatalf("%+v %v", st, err)
	}
	if res, err := b.Receive("Pat", bus.ReceiveInput{}); err != nil || len(res.Messages) == 0 {
		t.Fatalf("%+v %v", res, err)
	}
	return dataDir
}

// execBinData runs the binary against dataDir with an empty HOME, bounded by
// limit; it fails the test when the command outlives it.
func execBinData(t *testing.T, dataDir, stdin string, limit time.Duration, args ...string) result {
	t.Helper()
	home := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, testBinary(t), args...)
	cmd.Dir = home
	cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home, "AGENTBUS_DATA_DIR="+dataDir)
	cmd.Stdin = strings.NewReader(stdin)
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("%v did not finish within %v", args, limit)
	}
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("run %v: %v", args, err)
	}
	return result{code, so.String(), se.String()}
}

func TestWaitExitsFiveInFinal(t *testing.T) {
	r := execBinData(t, finalDataDir(t), "", 30*time.Second, "wait", "-as", "Pat", "-no-harness-watch", "-timeout", "30s")
	want := "agentbus: upgrade in progress or this build is too old; restart or reconnect your agentbus session, register again, then start a new wait\n"
	if r.code != 5 || r.stderr != want || r.stdout != "" {
		t.Fatalf("%+v", r)
	}
}

func TestHooksStayQuickInFinal(t *testing.T) {
	dataDir := finalDataDir(t)
	cwd := t.TempDir()
	in := `{"cwd":` + strconv.Quote(cwd) + `}`
	for _, cmd := range [][]string{{"stop-hook"}, {"unpark"}, {"subagent-hook"}, {"identity"}} {
		r := execBinData(t, dataDir, in, 2*time.Second, cmd...)
		if r.code != 0 {
			t.Errorf("%v: %+v, want exit 0", cmd, r)
		}
		if (cmd[0] == "unpark" || cmd[0] == "subagent-hook") && r.stdout != "" {
			t.Errorf("%v printed %q", cmd, r.stdout)
		}
	}
}

// TestWaitAndWatchHelpMentionExitFive: the -timeout help of wait and the help
// of watch both describe exit 5.
func TestWaitAndWatchHelpMentionExitFive(t *testing.T) {
	for _, cmd := range []string{"wait", "watch"} {
		r := execBin(t, cmd, "-h")
		if r.code != 0 {
			t.Fatalf("%s -h: %+v", cmd, r)
		}
		if !strings.Contains(r.stdout+r.stderr, "exit 5") && !strings.Contains(r.stdout+r.stderr, "exits 5") {
			t.Errorf("%s help lacks exit 5:\n%s%s", cmd, r.stdout, r.stderr)
		}
	}
}

func TestUpgradeCommand(t *testing.T) {
	if r := execBin(t, "upgrade", "-status"); r.code != 0 || !strings.Contains(r.stdout, "no upgrade drain in progress") {
		t.Fatalf("status: %+v", r)
	}
	if r := execBin(t, "upgrade", "-force"); r.code != 2 || !strings.Contains(r.stderr, "no upgrade drain is in progress") {
		t.Fatalf("force: %+v", r)
	}
	if r := execBin(t, "upgrade", "-cancel"); r.code != 0 {
		t.Fatalf("cancel: %+v", r)
	}
	if r := execBin(t, "upgrade", "-status", "-cancel"); r.code != 2 || !strings.Contains(r.stderr, "at most one") {
		t.Fatalf("two modes: %+v", r)
	}
	if r := execBin(t, "upgrade", "extra"); r.code != 2 {
		t.Fatalf("extra argument: %+v", r)
	}
	if r := execBin(t); !strings.Contains(r.stdout, "|upgrade|") {
		t.Fatalf("usage: %+v", r)
	}
}

// readUntil reads r until the accumulated output contains want and returns
// it, failing the test if that takes longer than limit or r ends first. The
// caller kills the child.
func readUntil(t *testing.T, r io.Reader, want string, limit time.Duration) string {
	t.Helper()
	got, err := readUntilErr(r, want, limit)
	if err != nil {
		t.Fatalf("%v: %q", err, got)
	}
	return got
}

// readUntilErr is readUntil's body. The read runs in a goroutine; after limit
// it closes r (when it can) so the goroutine ends, and returns an error.
func readUntilErr(r io.Reader, want string, limit time.Duration) (string, error) {
	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	go func() {
		var got []byte
		one := make([]byte, 1)
		for !strings.Contains(string(got), want) {
			if _, err := r.Read(one); err != nil {
				done <- result{string(got), fmt.Errorf("output ended before %q: %w", want, err)}
				return
			}
			got = append(got, one[0])
		}
		done <- result{string(got), nil}
	}()
	select {
	case res := <-done:
		return res.out, res.err
	case <-time.After(limit):
		if c, ok := r.(io.Closer); ok {
			_ = c.Close()
		}
		return "", fmt.Errorf("no %q within %v", want, limit)
	}
}

func TestReadUntil(t *testing.T) {
	feed := func(text string, closeAfter bool) *os.File {
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pr.Close(); _ = pw.Close() })
		_, _ = pw.WriteString(text)
		if closeAfter {
			_ = pw.Close()
		}
		return pr
	}
	got, err := readUntilErr(feed("start\nInstall the new version\n", false), "Install the new version", 5*time.Second)
	if err != nil || !strings.HasPrefix(got, "start\nInstall the new version") {
		t.Fatalf("found: %q %v", got, err)
	}
	if got, err := readUntilErr(feed("partial", true), "never", 5*time.Second); err == nil || got != "partial" || !strings.Contains(err.Error(), "ended") {
		t.Fatalf("eof: %q %v", got, err)
	}
	start := time.Now()
	if _, err := readUntilErr(feed("", false), "never", 200*time.Millisecond); err == nil || !strings.Contains(err.Error(), "within") {
		t.Fatalf("silent: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("silent pipe took %v", time.Since(start))
	}
}

// finishChild reads the rest of the child's output from pr and waits for it
// to exit, returning both. After limit it kills the child and fails the test
// (from the test goroutine), so a hung child cannot hang the suite.
func finishChild(t *testing.T, cmd *exec.Cmd, pr *os.File, limit time.Duration) (string, error) {
	t.Helper()
	type result struct {
		rest string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		rest, _ := io.ReadAll(pr)
		done <- result{string(rest), cmd.Wait()}
	}()
	select {
	case r := <-done:
		return r.rest, r.err
	case <-time.After(limit):
		_ = cmd.Process.Kill()
		_ = pr.Close()
		t.Fatalf("child did not exit within %v", limit)
		return "", nil
	}
}

// TestUpgradeDetachExits130: Ctrl-C leaves the drain running and exits 130,
// so `agentbus upgrade && <install>` stops.
func TestUpgradeDetachExits130(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no SIGINT delivery to a child on Windows")
	}
	dir := t.TempDir()
	// A live participant keeps the drain open; with none it ends at once.
	cfg := config.Default()
	cfg.DataDirectory = filepath.Join(dir, "data")
	peer, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = peer.Close() }()
	if _, err := peer.Register("repo", "", "", false); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(testBinary(t), "upgrade")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+dir, "USERPROFILE="+dir, "AGENTBUS_DATA_DIR="+filepath.Join(dir, "data"))
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = pw
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = pw.Close()
	t.Cleanup(func() { _ = cmd.Process.Kill() })          // a no-op once waited
	readUntil(t, pr, "started; deadline", 30*time.Second) // the platform-independent start line
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	rest, werr := finishChild(t, cmd, pr, 30*time.Second)
	var ee *exec.ExitError
	if !errors.As(werr, &ee) || ee.ExitCode() != 130 {
		t.Fatalf("wait: %v, want exit 130", werr)
	}
	if !strings.Contains(string(rest), "detached; the drain continues") {
		t.Fatalf("output after SIGINT: %q", rest)
	}
	if r := execBinIn(t, "", "upgrade", "-h"); !strings.Contains(r.stderr+r.stdout, "exits 130") {
		t.Fatalf("help lacks exit 130: %+v", r)
	}
}

// TestUpgradeCanceledExits6: a drain canceled from another process makes the
// attached upgrade exit 6, so `agentbus upgrade && <install>` stops.
func TestUpgradeCanceledExits6(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDirectory = filepath.Join(dir, "data")
	peer, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = peer.Close() }()
	if _, err := peer.Register("repo", "", "", false); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(testBinary(t), "upgrade")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+dir, "USERPROFILE="+dir, "AGENTBUS_DATA_DIR="+filepath.Join(dir, "data"))
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = pw
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = pw.Close()
	t.Cleanup(func() { _ = cmd.Process.Kill() })          // a no-op once waited
	readUntil(t, pr, "started; deadline", 30*time.Second) // Windows prints no "Install the new version"
	c := exec.Command(testBinary(t), "upgrade", "--cancel")
	c.Dir = dir
	c.Env = cmd.Env
	if outb, err := c.CombinedOutput(); err != nil {
		t.Fatalf("upgrade --cancel: %v: %s", err, outb)
	}
	rest, werr := finishChild(t, cmd, pr, 30*time.Second)
	var ee *exec.ExitError
	if !errors.As(werr, &ee) || ee.ExitCode() != 6 {
		t.Fatalf("wait: %v, want exit 6", werr)
	}
	if !strings.Contains(string(rest), "was canceled") {
		t.Fatalf("output after cancel: %q", rest)
	}
	if r := execBinIn(t, "", "upgrade", "-h"); !strings.Contains(r.stderr+r.stdout, "exits 6") {
		t.Fatalf("help lacks exit 6: %+v", r)
	}
}

// TestNoTerminalQueryAtStart: on a terminal that answers nothing, agentbus
// must not wait for a reply to a color query (issue #74).
func TestNoTerminalQueryAtStart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no pty via script on Windows")
	}
	script, err := exec.LookPath("script")
	if err != nil {
		t.Skip("script not available")
	}
	bin := testBinary(t)
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "linux":
		cmd = exec.Command(script, "-qec", bin+" version", "/dev/null")
	case "darwin", "freebsd", "netbsd", "openbsd", "dragonfly":
		cmd = exec.Command(script, "-q", "/dev/null", bin, "version")
	default:
		t.Skipf("script syntax unknown on %s", runtime.GOOS)
	}
	home := t.TempDir()
	var env []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "CI=") { // with CI set the test passes without the fix
			env = append(env, e)
		}
	}
	cmd.Env = append(env, "TERM=xterm-256color", "HOME="+home, "USERPROFILE="+home,
		"AGENTBUS_DATA_DIR="+filepath.Join(home, "data"))
	cmd.Stdin = nil
	start := time.Now()
	out, err := cmd.Output()
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("script agentbus version: %v\n%s", err, out)
	}
	if want := strings.TrimSpace(execBin(t, "version").stdout); want == "" || !strings.Contains(string(out), want) {
		t.Errorf("stdout lacks the version line %q: %q", want, out)
	}
	for _, q := range []string{"\x1b]11;?", "\x1b[6n"} {
		if strings.Contains(string(out), q) {
			t.Errorf("stdout contains terminal query %q: %q", q, out)
		}
	}
	if elapsed >= 2*time.Second {
		t.Errorf("took %v, want under 2s", elapsed)
	}
}

// drainingFloor16Dir returns a data directory whose drain is draining and
// whose user_version and floor are 16, so this build's Open refuses it under
// the floor guard. Sam is registered and has one unread direct message.
func drainingFloor16Dir(t *testing.T) string {
	t.Helper()
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b, err := bus.Open(cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Register("Sam", "", "", false); err != nil {
		t.Fatal(err)
	}
	peer, err := bus.Open(cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := peer.Register("Peer", "", "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.Send("Peer", bus.SendInput{Channel: bus.DMChannel("Sam"), Content: "unread"}); err != nil {
		t.Fatal(err)
	}
	if _, started, err := b.StartDrain("1"); err != nil || !started {
		t.Fatalf("StartDrain started=%v err=%v", started, err)
	}
	if err := peer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	rawExecData(t, cfg.DataDirectory, "PRAGMA user_version = 16", "UPDATE meta SET value=16 WHERE key='min_compatible_schema'")
	return cfg.DataDirectory
}

func rawExecData(t *testing.T, dataDir string, stmts ...string) {
	t.Helper()
	if err := execRawData(dataDir, stmts...); err != nil {
		t.Fatal(err)
	}
}

// execRawData runs stmts on the bus database in dataDir and returns the first
// error. It never touches a *testing.T, so a spawned goroutine can use it.
func execRawData(dataDir string, stmts ...string) error {
	dsn, err := bus.SQLiteDSN(dataDir)
	if err != nil {
		return err
	}
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}
	defer func() { _ = raw.Close() }()
	for _, q := range stmts {
		if _, err := raw.Exec(q); err != nil {
			return fmt.Errorf("%s: %w", q, err)
		}
	}
	return nil
}

func TestFloorGuardExitCodes(t *testing.T) {
	dataDir := func() string { return drainingFloor16Dir(t) }
	scalar := func(dir, q string) int64 {
		t.Helper()
		dsn, err := bus.SQLiteDSN(dir)
		if err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		var n int64
		if err := db.QueryRow(q).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	for _, args := range [][]string{{"status"}, {"upgrade"}, {"tui"}} {
		dir := dataDir()
		r := execBinData(t, dir, "", 30*time.Second, args...)
		if r.code != 1 || r.stdout != "" || !strings.Contains(r.stderr, "still draining") || !strings.Contains(r.stderr, "agentbus upgrade --status") {
			t.Errorf("%v: %+v, want exit 1, no stdout, the refusal naming agentbus upgrade --status on stderr", args, r)
		}
	}
	dir := dataDir()
	r := execBinData(t, dir, "", 30*time.Second, "upgrade", "-status")
	if r.code != 0 || !strings.Contains(r.stdout, "upgrade drain #1: draining") || !strings.Contains(r.stdout, "pending  Sam") {
		t.Errorf("upgrade -status: %+v", r)
	}
	if uv := scalar(dir, "PRAGMA user_version"); uv != 16 {
		t.Errorf("after -status user_version = %d, want 16", uv)
	}
	dir = dataDir()
	r = execBinData(t, dir, "", 30*time.Second, "upgrade", "-force")
	if r.code != 0 || !strings.Contains(r.stdout, "deadline brought forward") {
		t.Errorf("upgrade -force: %+v", r)
	}
	if d := scalar(dir, "SELECT deadline_at FROM upgrade_drain WHERE id=1"); d > time.Now().UnixMilli() {
		t.Errorf("after -force deadline_at %d is in the future", d)
	}
	if uv := scalar(dir, "PRAGMA user_version"); uv != 16 {
		t.Errorf("after -force user_version = %d, want 16", uv)
	}
	dir = dataDir()
	r = execBinData(t, dir, "", 30*time.Second, "upgrade", "-cancel")
	if r.code != 1 || r.stdout != "" || !strings.Contains(r.stderr, "cannot cancel") || !strings.Contains(r.stderr, "agentbus upgrade --force") {
		t.Errorf("upgrade -cancel: %+v, want exit 1 and the refusal naming --force", r)
	}
	if n := scalar(dir, "SELECT count(*) FROM upgrade_drain WHERE id=1 AND phase='draining'"); n != 1 {
		t.Error("after -cancel the drain is not draining")
	}
	if uv := scalar(dir, "PRAGMA user_version"); uv != 16 {
		t.Errorf("after -cancel user_version = %d, want 16", uv)
	}
	in := `{"cwd":` + strconv.Quote(t.TempDir()) + `}`
	r = execBinData(t, dataDir(), in, 30*time.Second, "stop-hook")
	if r.code != 0 || r.stdout != "" || !strings.Contains(r.stderr, "still draining") {
		t.Errorf("stop-hook: %+v, want exit 0, no stdout, the refusal on stderr", r)
	}
	// The other hooks never fail their harness either.
	r = execBinData(t, dataDir(), in, 30*time.Second, "subagent-hook")
	if r.code != 0 || r.stdout != "" || !strings.Contains(r.stderr, "still draining") {
		t.Errorf("subagent-hook: %+v, want exit 0, no stdout, the refusal on stderr", r)
	}
	r = execBinData(t, dataDir(), in, 30*time.Second, "unpark")
	if r.code != 0 || r.stdout != "" || r.stderr != "" {
		t.Errorf("unpark: %+v, want exit 0 and nothing on either stream", r)
	}
	// identity falls back to the keyless line; the same hook on a bus nothing
	// guards prints it.
	wantLine := execBinData(t, t.TempDir(), in, 30*time.Second, "identity").stdout
	if wantLine == "" || strings.Contains(wantLine, "upgrade is in progress") {
		t.Fatalf("setup: keyless line %q", wantLine)
	}
	r = execBinData(t, dataDir(), in, 30*time.Second, "identity")
	if r.code != 0 || r.stdout != wantLine || !strings.Contains(r.stderr, "still draining") {
		t.Errorf("identity: %+v, want exit 0, stdout %q, the refusal on stderr", r, wantLine)
	}
}

// stderrTrigger is a stderr sink that runs fn on its own goroutine the first
// time the accumulated text contains want. The exec copier goroutine calls
// Write; the mutex guards the buffer against the test goroutine's read.
type stderrTrigger struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	want string
	once sync.Once
	fn   func()
}

func (w *stderrTrigger) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.buf.Write(p)
	hit := strings.Contains(w.buf.String(), w.want)
	w.mu.Unlock()
	if hit {
		w.once.Do(func() { go w.fn() })
	}
	return len(p), nil
}

func (w *stderrTrigger) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func TestWaitWaitsOutFloorGuard(t *testing.T) {
	bin := testBinary(t) // build first: the child must start promptly, with the guard on
	dataDir := drainingFloor16Dir(t)
	lifted := make(chan error, 1) // buffered: sent once, from the trigger goroutine
	var so bytes.Buffer
	se := &stderrTrigger{want: "still draining", fn: func() {
		lifted <- execRawData(dataDir, "UPDATE upgrade_drain SET phase='none' WHERE id=1")
	}}
	home := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "wait", "-as", "Sam", "-no-harness-watch", "-timeout", "20s")
	cmd.Dir = home
	cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home, "AGENTBUS_DATA_DIR="+dataDir)
	cmd.Stdin = strings.NewReader("")
	cmd.Stdout, cmd.Stderr = &so, se
	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("wait did not finish within 30s; stderr %q", se.String())
	}
	if err != nil {
		t.Fatalf("wait: %v; stdout %q stderr %q", err, so.String(), se.String())
	}
	if !strings.Contains(so.String(), `"channel":"dm/Sam"`) {
		t.Fatalf("stdout %q, want Sam's unread direct message", so.String())
	}
	select {
	case err := <-lifted: // the guard lifted only after the refusal appeared
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("wait returned although the guard never lifted")
	}
	if n := strings.Count(se.String(), "still draining"); n != 1 {
		t.Fatalf("stderr %q has the refusal %d times, want once", se.String(), n)
	}
	// With the guard left on, -timeout covers the wait in the guard.
	r := execBinData(t, drainingFloor16Dir(t), "", 30*time.Second, "wait", "-as", "Sam", "-no-harness-watch", "-timeout", "200ms")
	if r.code != 1 || r.stdout != "" {
		t.Fatalf("guard left on: %+v, want exit 1", r)
	}
}

// TestUpgradeTwoModesExit2: any two of -status, -force and -cancel is a usage
// error (exit 2) that names all three flags, whatever the pair.
func TestUpgradeTwoModesExit2(t *testing.T) {
	for _, pair := range [][]string{{"-status", "-force"}, {"-status", "-cancel"}, {"-force", "-cancel"}, {"-status", "-force", "-cancel"}} {
		r := execBinIn(t, "", append([]string{"upgrade"}, pair...)...)
		if r.code != 2 || !strings.Contains(r.stderr, "use at most one of -status, -force and -cancel") {
			t.Errorf("%v: got %+v, want exit 2 with the usage message", pair, r)
		}
	}
}

func TestGuardExit(t *testing.T) {
	for _, c := range []struct {
		name     string
		err      error
		code     int
		stop     bool
		wantWarn bool
	}{
		{"lifted", nil, 0, false, false},
		{"timeout", fmt.Errorf("x: %w", cli.ErrWaitTimeout), 1, true, false},
		{"signal", fmt.Errorf("x: %w", cli.ErrWaitReplaced), 3, true, false},
		{"other", errors.New("boom"), 1, true, true},
	} {
		var buf bytes.Buffer
		code, stop := guardExit(c.err, &buf)
		if code != c.code || stop != c.stop || (buf.Len() > 0) != c.wantWarn {
			t.Errorf("%s: got %d %v %q", c.name, code, stop, buf.String())
		}
		if c.wantWarn && buf.String() != "agentbus: boom\n" {
			t.Errorf("%s: stderr %q", c.name, buf.String())
		}
	}
}

// TestChildEnvironmentHasNoMarkerCI: the harness CLI that install starts does
// not inherit the CI marker the termquery guard sets at init (#74).
func TestChildEnvironmentHasNoMarkerCI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the guard is off on Windows, and the stub is a shell script")
	}
	bin := testBinary(t)
	stubDir := t.TempDir()
	envOut := filepath.Join(t.TempDir(), "child-env")
	stub := "#!/bin/sh\nenv > " + strconv.Quote(envOut) + "\nexit 0\n"
	if err := os.WriteFile(filepath.Join(stubDir, "claude"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	var env []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "CI=") && !strings.HasPrefix(e, "PATH=") {
			env = append(env, e)
		}
	}
	env = append(env, "PATH="+stubDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"HOME="+home, "USERPROFILE="+home, "AGENTBUS_DATA_DIR="+filepath.Join(home, "data"),
		"AGENTBUS_CONFIG="+filepath.Join(home, "config.json"))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "install", "-harness", "claude")
	cmd.Dir = home
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("agentbus install -harness claude: %v\n%s", err, out)
	}
	got, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatalf("the stub claude never ran: %v\n%s", err, out)
	}
	if len(got) == 0 {
		t.Fatal("the stub claude recorded no environment")
	}
	for _, line := range strings.Split(string(got), "\n") {
		if line == "CI=agentbus-termquery" {
			t.Fatal("the child inherited the marker CI=agentbus-termquery")
		}
	}
}

// TestNoTerminalQueryInTUI: agentbus tui on a terminal that answers nothing
// starts, takes q and exits without asking the terminal for its colors or
// cursor position (issue #74).
func TestNoTerminalQueryInTUI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no pty via script on Windows")
	}
	script, err := exec.LookPath("script")
	if err != nil {
		t.Skip("script not available")
	}
	bin := testBinary(t)
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "linux":
		cmd = exec.Command(script, "-qec", bin+" tui", "/dev/null")
	case "darwin", "freebsd", "netbsd", "openbsd", "dragonfly":
		cmd = exec.Command(script, "-q", "/dev/null", bin, "tui")
	default:
		t.Skipf("script syntax unknown on %s", runtime.GOOS)
	}
	// The failure path kills script; the TUI ends when script's pty closes
	// (on darwin it has a group of its own, so killGroup misses it).
	ownProcessGroup(cmd)
	home := t.TempDir()
	var env []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "CI=") { // with CI set the test passes without the fix
			env = append(env, e)
		}
	}
	cmd.Env = append(env, "TERM=xterm-256color", "HOME="+home, "USERPROFILE="+home,
		"AGENTBUS_DATA_DIR="+filepath.Join(home, "data"))
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var (
		mu  sync.Mutex
		buf bytes.Buffer
	)
	appeared := make(chan struct{})
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		var once sync.Once
		chunk := make([]byte, 4096)
		for {
			n, err := out.Read(chunk)
			if n > 0 {
				mu.Lock()
				buf.Write(chunk[:n])
				mu.Unlock()
				once.Do(func() { close(appeared) })
			}
			if err != nil {
				return
			}
		}
	}()
	waited := make(chan error, 1)
	go func() {
		<-readDone // Wait closes the pipe: read to EOF first
		waited <- cmd.Wait()
	}()
	deadline := time.After(20 * time.Second)
	kill := func(why string) {
		killGroup(cmd)
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("%s; output %q", why, buf.String())
	}
	select {
	case <-appeared:
	case <-deadline:
		kill("agentbus tui printed nothing within 20s")
	}
	// The TUI is drawn once output appears; keep sending q until it exits,
	// since the first may arrive before the program reads input.
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for exited := false; !exited; {
		select {
		case <-waited:
			exited = true
		case <-tick.C:
			_, _ = in.Write([]byte("q"))
		case <-deadline:
			kill("agentbus tui did not exit within 20s of output")
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for _, q := range []string{"\x1b]11;?", "\x1b[6n"} {
		if strings.Contains(buf.String(), q) {
			t.Errorf("output contains terminal query %q: %q", q, buf.String())
		}
	}
}

// A wait or watch without -as prints its own message for each way it can have
// no identity, and exits 2 for both (#90).
func TestNoIdentityExitMessages(t *testing.T) {
	read := fmt.Errorf("%w: database is locked", cli.ErrIdentityRead)
	var buf bytes.Buffer
	if code := noIdentityExit(read, &buf); code != 2 {
		t.Fatalf("code %d", code)
	}
	for _, want := range []string{"could not read the bus", "database is locked", "retry", "-as"} {
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("read error message %q lacks %q", buf.String(), want)
		}
	}
	if strings.Contains(buf.String(), "holds this repository's name") {
		t.Fatalf("read error message must not blame another session: %q", buf.String())
	}
	buf.Reset()
	if code := noIdentityExit(nil, &buf); code != 2 || !strings.Contains(buf.String(), "another session holds this repository's name") {
		t.Fatalf("code %d, message %q", code, buf.String())
	}
}

// stop-hook -format codex prints decision:block for a waiting message, with
// the same bytes as the plain hook, and prints nothing for a status nudge
// alone. A Codex hook that fell through to the plain format would block for
// the nudge.
func TestStopHookFormatCodex(t *testing.T) {
	dataDir := agyDataDir(t)
	in := `{"hook_event_name":"Stop","cwd":"/x/repo-a"}`
	plain := execBinData(t, dataDir, in, 30*time.Second, "stop-hook")
	got := execBinData(t, dataDir, in, 30*time.Second, "stop-hook", "-format", "codex")
	if got.code != 0 || got.stdout == "" || got.stdout != plain.stdout || !strings.Contains(got.stdout, `"decision":"block"`) {
		t.Fatalf("codex %+v, plain %+v: want identical block output", got, plain)
	}
	// repo-b is live with no status and no message: the plain hook nudges.
	cfg := config.Default()
	cfg.DataDirectory = dataDir
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	if _, err := b.Register("repo-b", "", "", false); err != nil {
		t.Fatal(err)
	}
	in = `{"hook_event_name":"Stop","cwd":"/x/repo-b"}`
	if p := execBinData(t, dataDir, in, 30*time.Second, "stop-hook"); !strings.Contains(p.stdout, "call set_status") {
		t.Fatalf("setup: the plain hook must nudge repo-b: %+v", p)
	}
	if c := execBinData(t, dataDir, in, 30*time.Second, "stop-hook", "-format", "codex"); c.code != 0 || c.stdout != "" {
		t.Fatalf("codex nudge alone: %+v, want exit 0 and empty stdout", c)
	}
}

// unpark -format codex prints the one UserPromptSubmit additionalContext object
// for a human prompt of a session with a status nudge, and nothing for the
// plain format or a non-human prompt.
func TestUnparkFormatCodex(t *testing.T) {
	dataDir := agyDataDir(t)
	cfg := config.Default()
	cfg.DataDirectory = dataDir
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	if _, err := b.Register("repo-b", "", "", false); err != nil {
		t.Fatal(err)
	}
	in := `{"hook_event_name":"UserPromptSubmit","cwd":"/x/repo-b","prompt":"fix the build"}`
	want := `{"hookSpecificOutput":{"additionalContext":"Agentbus: you have no status; call set_status.","hookEventName":"UserPromptSubmit"}}` + "\n"
	if r := execBinData(t, dataDir, in, 30*time.Second, "unpark", "-format", "codex"); r.code != 0 || r.stdout != want {
		t.Fatalf("codex: %+v, want exit 0 and %q", r, want)
	}
	for name, c := range map[string]struct{ in, format string }{
		"plain format":  {in, ""},
		"agent prompt":  {`{"cwd":"/x/repo-b","prompt":"fix","agent_type":"worker"}`, "codex"},
		"agentbus text": {`{"cwd":"/x/repo-b","prompt":"Agentbus: hi"}`, "codex"},
	} {
		args := []string{"unpark"}
		if c.format != "" {
			args = append(args, "-format", c.format)
		}
		if r := execBinData(t, dataDir, c.in, 30*time.Second, args...); r.code != 0 || r.stdout != "" {
			t.Errorf("%s: %+v, want exit 0 and empty stdout", name, r)
		}
	}
}
