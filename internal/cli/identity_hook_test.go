package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/procs"
)

// ADR 0025 decision 10: the SessionStart hook names the live session the
// harness holds, not the cwd/config name.
func TestIdentityHookNamesHeldSession(t *testing.T) {
	cfg, cwd, _, second, _ := twoSessions(t)
	hook := func(c *config.Config) string {
		var out bytes.Buffer
		if err := identity(c, cwd, &out, io.Discard); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	cwdName := IdentityName(cwd, io.Discard)
	// Held name differs from the cwd name.
	setHarness(t, procs.Ref{Pid: 200, Start: 2}, nil)
	if got := hook(&cfg); got != identityLine(second) || second == cwdName {
		t.Fatalf("held session: %q", got)
	}
	// Harness holds nothing and the cwd name is live under another harness.
	setHarness(t, procs.Ref{Pid: 300, Start: 3}, nil)
	if got := hook(&cfg); got != identityLine(cwdName) {
		t.Fatalf("name held by another harness: %q", got)
	}
	// findHarness fails.
	setHarness(t, procs.Ref{}, procs.ErrGone)
	if got := hook(&cfg); got != identityLine(cwdName) {
		t.Fatalf("no harness: %q", got)
	}
	// Bus cannot open: the data directory is a file.
	bad := config.Default()
	bad.DataDirectory = filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(bad.DataDirectory, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	setHarness(t, procs.Ref{Pid: 200, Start: 2}, nil)
	var badOut, badWarn bytes.Buffer
	if err := identity(&bad, cwd, &badOut, &badWarn); err != nil || badOut.String() != identityLine(cwdName) {
		t.Fatalf("bus cannot open: %q %v", badOut.String(), err)
	}
	if !strings.HasPrefix(badWarn.String(), "agentbus: ") {
		t.Fatalf("bus Open failure must warn, got %q", badWarn.String())
	}
}

// With an empty bus and no held session, the cwd name is printed.
func TestIdentityHookHarnessHoldsNothing(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cwd := t.TempDir()
	setHarness(t, procs.Ref{Pid: 400, Start: 4}, nil)
	var out bytes.Buffer
	if err := identity(&cfg, cwd, &out, io.Discard); err != nil || out.String() != identityLine(filepath.Base(cwd)) {
		t.Fatalf("%q %v", out.String(), err)
	}
}

// A malformed identity file is warned about once, not once per lookup.
func TestIdentityHookWarnsOnce(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	root := filepath.Join(t.TempDir(), "myrepo")
	mkdirAll(t, filepath.Join(root, ".git"))
	mkdirAll(t, filepath.Join(root, ".local"))
	writeIdentityFile(t, filepath.Join(root, ".local", "agentbus.json"), `{not json`)
	setHarness(t, procs.Ref{Pid: 400, Start: 4}, nil)
	var out, warn bytes.Buffer
	if err := identity(&cfg, root, &out, &warn); err != nil || out.String() != identityLine("myrepo") {
		t.Fatalf("%q %v", out.String(), err)
	}
	if n := strings.Count(warn.String(), "\n"); n != 1 {
		t.Fatalf("want 1 warning line, got %d: %q", n, warn.String())
	}
}

func TestIdentityHookFailsOpenOnFloorGuard(t *testing.T) {
	cfg := drainingAtFloor16(t, nil)
	cwd := t.TempDir()
	var out, warn bytes.Buffer
	if err := identity(&cfg, cwd, &out, &warn); err != nil {
		t.Fatal(err)
	}
	if want := identityLine(IdentityName(cwd, io.Discard)); out.String() != want {
		t.Fatalf("out = %q, want the keyless line %q", out.String(), want)
	}
	if !strings.Contains(warn.String(), "still draining") {
		t.Fatalf("warn = %q, want the refusal", warn.String())
	}
}

// When the harness cannot be found the hook passes a zero Ref, which matches
// no participant: during a drain a key no participant holds is refused.
func TestIdentityHookDrainUnknownHarnessFailsClosed(t *testing.T) {
	cfg, cwd, first, _, b := twoSessions(t)
	keyRow(t, cfg, first, "K1")
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	setHarness(t, procs.Ref{}, procs.ErrGone)
	var out bytes.Buffer
	if err := identity(&cfg, cwd, &out, io.Discard); err != nil || out.String() != upgradeHookLine {
		t.Fatalf("identity: %q %v", out.String(), err)
	}
	if got := runIdentityHook(t, cfg, HookInput{Cwd: cwd, SessionID: "KNEW", Source: "startup"}); got != upgradeHookLine {
		t.Fatalf("unknown key: %q", got)
	}
	if n := handoffCount(t, cfg); n != 0 {
		t.Fatalf("%d handoffs written for a refused start", n)
	}
}

// bogusDrainPhase sets the drain row's phase to one this build does not know,
// on a pinned connection with check constraints off.
func bogusDrainPhase(t *testing.T, cfg config.Config) {
	t.Helper()
	ctx := context.Background()
	conn, err := openRaw(t, cfg).Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	for _, q := range []string{"PRAGMA ignore_check_constraints=1", "UPDATE upgrade_drain SET phase='bogus' WHERE id=1", "PRAGMA ignore_check_constraints=0"} {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
}

// Ruling 9 (#85): a drain check that fails does not admit. The hook writes no
// handoff and prints the drain-unknown line, not a registration instruction,
// whether or not a drain is running.
func TestIdentityHookDrainCheckFailureDoesNotAdmit(t *testing.T) {
	for _, drain := range []bool{true, false} {
		for _, key := range []string{"K1", ""} {
			t.Run(fmt.Sprintf("drain=%v key=%q", drain, key), func(t *testing.T) {
				cfg, cwd, _, _, b := twoSessions(t)
				if drain {
					if _, _, err := b.StartDrain("1"); err != nil {
						t.Fatal(err)
					}
				}
				setHarness(t, procs.Ref{Pid: 300, Start: 3}, nil) // a stranger
				spentHookDeadline(t)
				var out, warn bytes.Buffer
				if err := IdentityHook(&cfg, HookInput{Cwd: cwd, SessionID: key, Source: "startup"}, cwd, &out, &warn); err != nil {
					t.Fatal(err)
				}
				if want := drainUnknownLine(IdentityName(cwd, io.Discard)); out.String() != want {
					t.Fatalf("out %q; want %q", out.String(), want)
				}
				if !strings.Contains(warn.String(), gaveUp) {
					t.Fatalf("warn %q must say it %q", warn.String(), gaveUp)
				}
				if n := handoffCount(t, cfg); n != 0 {
					t.Fatalf("%d handoffs written by a hook whose drain check failed", n)
				}
			})
		}
	}
}

// An unknown phase in the drain row fails the check; the Open before it
// succeeds, so only the check can refuse.
func TestIdentityHookUnknownDrainPhaseDoesNotAdmit(t *testing.T) {
	cfg, cwd, _, _, b := twoSessions(t)
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	bogusDrainPhase(t, cfg)
	setHarness(t, procs.Ref{Pid: 300, Start: 3}, nil)
	var out, warn bytes.Buffer
	if err := IdentityHook(&cfg, HookInput{Cwd: cwd, SessionID: "K1", Source: "startup"}, cwd, &out, &warn); err != nil {
		t.Fatal(err)
	}
	if want := drainUnknownLine(IdentityName(cwd, io.Discard)); out.String() != want {
		t.Fatalf("out %q; want %q", out.String(), want)
	}
	if !strings.Contains(warn.String(), "unknown upgrade drain phase") {
		t.Fatalf("warn %q must carry the unknown-phase error", warn.String())
	}
	if n := handoffCount(t, cfg); n != 0 {
		t.Fatalf("%d handoffs", n)
	}
}

// The line sends the agent to "agentbus upgrade --status" and names the one
// output that lets it register.
func TestDrainUnknownLineText(t *testing.T) {
	got := drainUnknownLine("Pat")
	for _, want := range []string{"agentbus upgrade --status", noDrainLine, "\"Pat\"", "do not register"} {
		if !strings.Contains(got, want) {
			t.Errorf("line %q lacks %q", got, want)
		}
	}
	if !strings.HasSuffix(got, identityTail) {
		t.Errorf("line must end with the register tail")
	}
}
