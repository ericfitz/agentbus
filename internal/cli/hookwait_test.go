package cli

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/procs"
)

const gaveUp = "gave up waiting for the agentbus database"

// heldLock shortens the hook deadline to 100 ms and takes the write lock on a
// second connection (never the bus's own pool) until the test ends; release
// frees it early. The bus file exists first, as it does for a real hook.
func heldLock(t *testing.T, cfg config.Config) (release func()) {
	t.Helper()
	prev := hookBusWait
	hookBusWait = 100 * time.Millisecond
	t.Cleanup(func() { hookBusWait = prev })
	db := openRaw(t, cfg)
	tx, err := db.Begin() // _txlock=immediate takes the write lock now
	if err != nil {
		t.Fatal(err)
	}
	var once bool
	release = func() {
		if !once {
			once = true
			_ = tx.Rollback()
		}
	}
	t.Cleanup(release)
	return release
}

func underASecond(t *testing.T, what string, start time.Time) {
	t.Helper()
	if d := time.Since(start); d > time.Second {
		t.Fatalf("%s took %v; it must give up within hookBusWait", what, d)
	}
}

func TestStopHookGivesUpOnHeldLock(t *testing.T) {
	cfg, cwd, me := stopHookDirs(t)
	registeredWithMessage(t, cfg, me) // without the lock this hook would block with a reason
	heldLock(t, cfg)
	body, _ := json.Marshal(map[string]any{"cwd": cwd})
	var out, warn bytes.Buffer
	start := time.Now()
	stopHook(cfg, bytes.NewReader(body), &out, &warn, true, func(out io.Writer, reason string) { _, _ = io.WriteString(out, reason) })
	underASecond(t, "stopHook", start)
	if out.Len() != 0 {
		t.Fatalf("a hook that gave up must print nothing: %q", out.String())
	}
	if !strings.Contains(warn.String(), gaveUp) {
		t.Fatalf("warn %q must say it %q", warn.String(), gaveUp)
	}
}

func TestUnparkHookGivesUpOnHeldLock(t *testing.T) {
	cfg, b, _ := parkEnv(t)
	if err := b.Park("Pat"); err != nil {
		t.Fatal(err)
	}
	release := heldLock(t, cfg)
	start := time.Now()
	UnparkHook(cfg, "Pat", HookInput{}, t.TempDir(), io.Discard)
	underASecond(t, "UnparkHook", start)
	release()
	if !b.Parked("Pat") {
		t.Fatal("an unpark that gave up must leave the park in place")
	}
}

func TestSubagentHookGivesUpOnHeldLock(t *testing.T) {
	cfg, cwd, me := stopHookDirs(t)
	registeredWithMessage(t, cfg, me)
	heldLock(t, cfg)
	body, _ := json.Marshal(map[string]any{"cwd": cwd, "agent_type": "Explore", "hook_event_name": "SubagentStart"})
	var out, warn bytes.Buffer
	start := time.Now()
	SubagentHook(cfg, bytes.NewReader(body), &out, &warn)
	underASecond(t, "SubagentHook", start)
	if out.Len() != 0 || !strings.Contains(warn.String(), gaveUp) {
		t.Fatalf("out %q warn %q; want no output and %q", out.String(), warn.String(), gaveUp)
	}
}

func TestParkGivesUpOnHeldLock(t *testing.T) {
	cfg, b, _ := parkEnv(t)
	heldLock(t, cfg)
	start := time.Now()
	err := Park(cfg, "Pat", t.TempDir(), io.Discard, io.Discard)
	underASecond(t, "Park", start)
	if err == nil || !strings.Contains(err.Error(), gaveUp) {
		t.Fatalf("Park error %v; want %q", err, gaveUp)
	}
	if b.Parked("Pat") {
		t.Fatal("a park that gave up must not park")
	}
}

// The SessionStart hook keeps its fail-open contract when it gives up: it
// still prints the cwd-name instruction on stdout (so the session registers)
// and says why on stderr, returns no error (no exit 2), and writes no
// handoff. A silent or failing hook would leave the session unregistered.
func TestIdentityHookGivesUpOnHeldLock(t *testing.T) {
	setHarness(t, procRefNone, errGoneForTest)
	cfg := freshCfg(t)
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	_ = b.Close()
	cwd := t.TempDir()
	heldLock(t, cfg)
	var out, warn bytes.Buffer
	start := time.Now()
	err = IdentityHook(&cfg, HookInput{Cwd: cwd, SessionID: "K1", Source: "startup"}, cwd, &out, &warn)
	underASecond(t, "IdentityHook", start)
	if err != nil {
		t.Fatalf("a give-up must not fail the hook: %v", err)
	}
	if want := identityLine(IdentityName(cwd, io.Discard)); out.String() != want {
		t.Fatalf("out %q; want the keyless cwd-name line %q", out.String(), want)
	}
	if !strings.Contains(warn.String(), gaveUp) {
		t.Fatalf("warn %q must say it %q", warn.String(), gaveUp)
	}
	var n int
	if err := openRaw(t, cfg).QueryRow("SELECT COUNT(*) FROM hook_handoffs").Scan(&n); err != nil && err != sql.ErrNoRows {
		t.Logf("handoff count unreadable: %v", err)
	} else if n != 0 {
		t.Fatalf("%d handoffs written by a hook that gave up", n)
	}
}

func existingBus(t *testing.T) config.Config {
	cfg := freshCfg(t)
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	_ = b.Close()
	return cfg
}

// The Antigravity adapters give up like the other hooks: nothing on stdout
// (their fail-open output today) and the reason on stderr.
func TestStopHookAntigravityGivesUpOnHeldLock(t *testing.T) {
	cfg := existingBus(t)
	heldLock(t, cfg)
	var out, warn bytes.Buffer
	start := time.Now()
	StopHookAntigravity(cfg, HookInput{HookEventName: "Stop", ConversationID: "ROOT", RootConversationID: "ROOT", TerminationReason: "NO_TOOL_CALL"}, true, &out, &warn)
	underASecond(t, "StopHookAntigravity", start)
	if out.Len() != 0 || !strings.Contains(warn.String(), gaveUp) {
		t.Fatalf("out %q warn %q; want no output and %q", out.String(), warn.String(), gaveUp)
	}
}

func TestIdentityAntigravityGivesUpOnHeldLock(t *testing.T) {
	setHarness(t, procRefNone, errGoneForTest)
	cfg := existingBus(t)
	cwd := t.TempDir()
	heldLock(t, cfg)
	var out, warn bytes.Buffer
	start := time.Now()
	IdentityAntigravity(&cfg, HookInput{HookEventName: "SessionStart", ConversationID: "ROOT", RootConversationID: "ROOT", Cwd: cwd}, true, &out, &warn)
	underASecond(t, "IdentityAntigravity", start)
	if out.Len() != 0 || !strings.Contains(warn.String(), gaveUp) {
		t.Fatalf("out %q warn %q; want no output and %q", out.String(), warn.String(), gaveUp)
	}
}

func TestUnparkAntigravityGivesUpOnHeldLock(t *testing.T) {
	cfg := existingBus(t)
	heldLock(t, cfg)
	start := time.Now()
	UnparkAntigravity(cfg, HookInput{HookEventName: "PreInvocation", ConversationID: "ROOT", RootConversationID: "ROOT"}, true)
	underASecond(t, "UnparkAntigravity", start)
}

// done closes the base bus: a second Close reports the database already closed.
func TestHookBusDoneClosesBaseBus(t *testing.T) {
	cfg := existingBus(t)
	var base *bus.Bus
	prev := openHookBus
	openHookBus = func(ctx context.Context, c config.Config, l *slog.Logger) (*bus.Bus, error) {
		b, err := prev(ctx, c, l)
		base = b
		return b, err
	}
	t.Cleanup(func() { openHookBus = prev })
	_, done, err := hookBus(cfg)
	if err != nil {
		t.Fatal(err)
	}
	done()
	if err := base.Heartbeat(); err == nil {
		t.Fatal("the base bus must be closed after done")
	}
}

// spentHookDeadline makes every hook's deadline spent before its first bus
// call, with no lock and no clock: hookBusWait is 0, and openHookBus opens on
// context.Background(), so Open succeeds and the hook's first call gives up
// (#85). No production seam is added; openHookBus and hookBusWait are the
// seams a hook already has.
func spentHookDeadline(t *testing.T) {
	t.Helper()
	prevWait, prevOpen := hookBusWait, openHookBus
	hookBusWait = 0
	openHookBus = func(_ context.Context, cfg config.Config, l *slog.Logger) (*bus.Bus, error) {
		return bus.OpenContext(context.Background(), cfg, l)
	}
	t.Cleanup(func() { hookBusWait, openHookBus = prevWait, prevOpen })
}

// A hook that gives up after a successful Open fails open: nothing on stdout
// for the hooks that print, an error and no park for park -as.
func TestHooksGiveUpAfterOpen(t *testing.T) {
	setHarness(t, procRefNone, errGoneForTest)
	noOut := func(t *testing.T, run func(out, warn io.Writer)) {
		t.Helper()
		var out, warn bytes.Buffer
		run(&out, &warn)
		if out.Len() != 0 {
			t.Fatalf("a hook that gave up must print nothing: %q", out.String())
		}
	}
	t.Run("stopHook", func(t *testing.T) {
		cfg, cwd, me := stopHookDirs(t)
		registeredWithMessage(t, cfg, me) // without the give-up this hook would block with a reason
		spentHookDeadline(t)
		body, _ := json.Marshal(map[string]any{"cwd": cwd})
		noOut(t, func(out, warn io.Writer) {
			stopHook(cfg, bytes.NewReader(body), out, warn, true, func(out io.Writer, reason string) { _, _ = io.WriteString(out, reason) })
		})
	})
	t.Run("SubagentHook", func(t *testing.T) {
		cfg, cwd, me := stopHookDirs(t)
		registeredWithMessage(t, cfg, me)
		spentHookDeadline(t)
		body, _ := json.Marshal(map[string]any{"cwd": cwd, "agent_type": "Explore", "hook_event_name": "SubagentStart"})
		noOut(t, func(out, warn io.Writer) { SubagentHook(cfg, bytes.NewReader(body), out, warn) })
	})
	// The identity read and the liveness read each give up on their own: with
	// the other stubbed to succeed, the hook must still print nothing, so
	// neither guard can be removed behind the other.
	t.Run("SubagentHook identity read alone", func(t *testing.T) {
		cfg, cwd, me := stopHookDirs(t)
		registeredWithMessage(t, cfg, me)
		setHarness(t, procs.Ref{Pid: 300, Start: 3}, nil) // a found harness: identity reads the bus
		spentHookDeadline(t)
		prev := subagentSessionLive
		subagentSessionLive = func(*bus.Bus, string) (bool, error) { return true, nil }
		t.Cleanup(func() { subagentSessionLive = prev })
		body, _ := json.Marshal(map[string]any{"cwd": cwd, "agent_type": "Explore"})
		noOut(t, func(out, warn io.Writer) { SubagentHook(cfg, bytes.NewReader(body), out, warn) })
	})
	t.Run("SubagentHook liveness read alone", func(t *testing.T) {
		cfg, cwd, me := stopHookDirs(t)
		registeredWithMessage(t, cfg, me)
		spentHookDeadline(t)
		prev := subagentIdentity
		subagentIdentity = func(*bus.Bus, HookInput, procs.Ref, error, string, io.Writer) (string, error) { return me, nil }
		t.Cleanup(func() { subagentIdentity = prev })
		body, _ := json.Marshal(map[string]any{"cwd": cwd, "agent_type": "Explore"})
		noOut(t, func(out, warn io.Writer) { SubagentHook(cfg, bytes.NewReader(body), out, warn) })
	})
	// No mutation proof for its guard (err != nil || as == ""): the mutant is equivalent, since a failed name read returns an empty name and every later read returns nothing for it.
	t.Run("StopHookAntigravity", func(t *testing.T) {
		e := newAgyEnv(t) // keyed session bound to ROOT with an unread DM
		spentHookDeadline(t)
		hi := HookInput{HookEventName: "Stop", ConversationID: "ROOT", RootConversationID: "ROOT", TerminationReason: "NO_TOOL_CALL"}
		noOut(t, func(out, warn io.Writer) { StopHookAntigravity(e.cfg, hi, true, out, warn) })
	})
	t.Run("IdentityAntigravity", func(t *testing.T) {
		e := newAgyEnv(t)
		hi := HookInput{HookEventName: "SessionStart", ConversationID: "ROOT3", RootConversationID: "ROOT3", Cwd: t.TempDir()}
		// Without the give-up this call hands the workspace to register and
		// injects the identity line (TestAntigravityCwdFallback).
		spentHookDeadline(t)
		var out, warn bytes.Buffer
		IdentityAntigravity(&e.cfg, hi, true, &out, &warn)
		if out.Len() != 0 || !strings.Contains(warn.String(), gaveUp) {
			t.Fatalf("out %q warn %q; want no output and %q", out.String(), warn.String(), gaveUp)
		}
		if _, found, err := e.b.HookHandoffFor("ROOT3"); err != nil || found {
			t.Fatalf("a hook that gave up must leave no handoff: found=%v err=%v", found, err)
		}
	})
	t.Run("Park -as", func(t *testing.T) {
		cfg, b, _ := parkEnv(t)
		spentHookDeadline(t)
		err := Park(cfg, "Pat", t.TempDir(), io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), gaveUp) {
			t.Fatalf("Park error %v; want %q", err, gaveUp)
		}
		if b.Parked("Pat") {
			t.Fatal("a park that gave up must not park")
		}
	})
}

// Ruling 10: every hook entry point that may consult the harness looks it up
// once, before the bus opens and so before the hook's deadline starts.
func TestHooksLookUpHarnessBeforeOpen(t *testing.T) {
	var opened bool
	var finds, late int
	prevOpen, prevFind := openHookBus, findHarness
	openHookBus = func(ctx context.Context, c config.Config, l *slog.Logger) (*bus.Bus, error) {
		opened = true
		return prevOpen(ctx, c, l)
	}
	findHarness = func() (procs.Ref, error) {
		finds++
		if opened {
			late++
		}
		return procs.Ref{Pid: 77, Start: 1}, nil
	}
	t.Cleanup(func() { openHookBus, findHarness = prevOpen, prevFind })
	stopBody := func(cwd, key string) io.Reader {
		b, _ := json.Marshal(map[string]any{"cwd": cwd, "session_id": key, "agent_type": "Explore"})
		return bytes.NewReader(b)
	}
	cases := []struct {
		name  string
		finds int
		run   func(t *testing.T)
	}{
		{"IdentityHook keyed", 1, func(t *testing.T) {
			cfg, cwd, _ := stopHookDirs(t)
			runIdentityHook(t, cfg, HookInput{Cwd: cwd, SessionID: "K1", Source: "startup"})
		}},
		{"IdentityHook keyless", 1, func(t *testing.T) {
			cfg, cwd, _ := stopHookDirs(t)
			runIdentityHook(t, cfg, HookInput{Cwd: cwd})
		}},
		{"IdentityHook nil config", 0, func(t *testing.T) {
			_, cwd, _ := stopHookDirs(t)
			if err := IdentityHook(nil, HookInput{Cwd: cwd}, cwd, io.Discard, io.Discard); err != nil {
				t.Fatal(err)
			}
		}},
		{"IdentityAntigravity", 1, func(t *testing.T) {
			cfg, cwd, _ := stopHookDirs(t)
			hi := HookInput{HookEventName: "SessionStart", ConversationID: "ROOT", RootConversationID: "ROOT", Cwd: cwd}
			IdentityAntigravity(&cfg, hi, true, io.Discard, io.Discard)
		}},
		{"IdentityAntigravity subagent", 0, func(t *testing.T) {
			cfg, cwd, _ := stopHookDirs(t)
			hi := HookInput{HookEventName: "SessionStart", ConversationID: "SUB", RootConversationID: "ROOT", Cwd: cwd}
			IdentityAntigravity(&cfg, hi, true, io.Discard, io.Discard)
		}},
		{"stopHook key with no row", 1, func(t *testing.T) {
			cfg, cwd, _ := stopHookDirs(t)
			stopHook(cfg, stopBody(cwd, "K1"), io.Discard, io.Discard, true, func(io.Writer, string) {})
		}},
		{"stopHook key with a row", 1, func(t *testing.T) {
			cfg, cwd, me := stopHookDirs(t)
			registeredWithMessage(t, cfg, me)
			keyRow(t, cfg, me, "K1")
			stopHook(cfg, stopBody(cwd, "K1"), io.Discard, io.Discard, true, func(io.Writer, string) {})
		}},
		{"stopHook no key", 1, func(t *testing.T) {
			cfg, cwd, _ := stopHookDirs(t)
			stopHook(cfg, stopBody(cwd, ""), io.Discard, io.Discard, true, func(io.Writer, string) {})
		}},
		{"SubagentHook", 1, func(t *testing.T) {
			cfg, cwd, _ := stopHookDirs(t)
			SubagentHook(cfg, stopBody(cwd, "K1"), io.Discard, io.Discard)
		}},
		{"UnparkHook", 1, func(t *testing.T) {
			cfg, cwd, _ := stopHookDirs(t)
			UnparkHook(cfg, "", HookInput{Cwd: cwd}, cwd, io.Discard)
		}},
		{"UnparkHook -as", 0, func(t *testing.T) {
			cfg, cwd, _ := stopHookDirs(t)
			UnparkHook(cfg, "Pat", HookInput{Cwd: cwd}, cwd, io.Discard)
		}},
		{"Park", 1, func(t *testing.T) {
			cfg, cwd, _ := stopHookDirs(t)
			_ = Park(cfg, "", cwd, io.Discard, io.Discard) // ErrNoIdentity or a park: only the lookup matters
		}},
		{"Park -as", 0, func(t *testing.T) {
			cfg, _, _ := stopHookDirs(t)
			_ = Park(cfg, "Pat", t.TempDir(), io.Discard, io.Discard)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			opened, finds, late = false, 0, 0
			c.run(t)
			if finds != c.finds || late != 0 {
				t.Errorf("%d harness lookups, %d after the bus opened; want %d and 0", finds, late, c.finds)
			}
		})
	}
}
