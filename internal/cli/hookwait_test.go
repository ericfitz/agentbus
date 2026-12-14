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
	stopHook(cfg, bytes.NewReader(body), &out, &warn, func(out io.Writer, reason string) { _, _ = io.WriteString(out, reason) })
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
	body, _ := json.Marshal(map[string]any{"cwd": cwd, "agent_type": "Explore"})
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
