package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
)

// storedDeadline is the draining drain's stored deadline_at (Unix ms).
func storedDeadline(t *testing.T, cfg config.Config) int64 {
	t.Helper()
	c, err := bus.OpenDrainControl(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	st, err := c.Status()
	if err != nil {
		t.Fatal(err)
	}
	return st.DeadlineAt
}

// refusalOf is the floor guard's refusal for cfg.
func refusalOf(t *testing.T, cfg config.Config) error {
	t.Helper()
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil {
		_ = b.Close()
		t.Fatal("Open did not refuse")
	}
	if !errors.Is(err, bus.ErrUpgradeDraining) {
		t.Fatalf("Open = %v, want the floor guard", err)
	}
	return err
}

// wantCapped checks the stored deadline is within the grace of now and that
// out names that capped time in the refusal line.
func wantCapped(t *testing.T, cfg config.Config, before int64, out string) {
	t.Helper()
	got := time.UnixMilli(storedDeadline(t, cfg))
	if d := time.Until(got); d > drainRefusalGrace || d < drainRefusalGrace-time.Minute {
		t.Fatalf("stored deadline %v is %v away, want about %v (was %v)", got, d, drainRefusalGrace, time.UnixMilli(before))
	}
	if want := "deadline " + got.Format("15:04:05"); !strings.Contains(out, want) {
		t.Fatalf("refusal line %q lacks %q", out, want)
	}
}

func TestCapDrainOnRefusal(t *testing.T) {
	now := time.Now()
	t.Run("caps and updates the refusal", func(t *testing.T) {
		cfg := drainingAtFloor16(t, nil)
		err := refusalOf(t, cfg)
		var de *bus.DrainOpenError
		if !errors.As(err, &de) || time.UnixMilli(de.DeadlineAt).Before(now.Add(drainRefusalGrace+time.Minute)) {
			t.Fatalf("fixture deadline %v too near for this test", err)
		}
		capDrainOnRefusal(cfg, err, now)
		if got := storedDeadline(t, cfg); got != now.Add(drainRefusalGrace).UnixMilli() || de.DeadlineAt != got {
			t.Fatalf("stored %d, refusal %d, want %d", got, de.DeadlineAt, now.Add(drainRefusalGrace).UnixMilli())
		}
	})
	t.Run("a nearer deadline is untouched", func(t *testing.T) {
		cfg := drainingAtFloor16(t, nil)
		err := refusalOf(t, cfg)
		rawExec(t, cfg, fmt.Sprintf("UPDATE upgrade_drain SET deadline_at=%d WHERE id=1", now.Add(time.Minute).UnixMilli()))
		var de *bus.DrainOpenError
		_ = errors.As(err, &de)
		de.DeadlineAt = now.Add(time.Minute).UnixMilli()
		capDrainOnRefusal(cfg, err, now)
		if got := storedDeadline(t, cfg); got != now.Add(time.Minute).UnixMilli() || de.DeadlineAt != got {
			t.Fatalf("stored %d, refusal %d", got, de.DeadlineAt)
		}
	})
	t.Run("another error does nothing", func(t *testing.T) {
		cfg := drainingAtFloor16(t, nil)
		before := storedDeadline(t, cfg)
		capDrainOnRefusal(cfg, errors.New("boom"), now)
		if got := storedDeadline(t, cfg); got != before {
			t.Fatalf("stored %d, want %d", got, before)
		}
	})
	t.Run("a typed-nil refusal does nothing", func(t *testing.T) {
		cfg := drainingAtFloor16(t, nil)
		before := storedDeadline(t, cfg)
		var de *bus.DrainOpenError
		capDrainOnRefusal(cfg, error(de), now)
		if got := storedDeadline(t, cfg); got != before {
			t.Fatalf("stored %d, want %d", got, before)
		}
	})
	t.Run("a drain that moved on is left alone", func(t *testing.T) {
		cfg := drainingAtFloor16(t, nil)
		err := refusalOf(t, cfg)
		var de *bus.DrainOpenError
		_ = errors.As(err, &de)
		was := de.DeadlineAt
		rawExec(t, cfg, "UPDATE upgrade_drain SET phase='final' WHERE id=1")
		capDrainOnRefusal(cfg, err, now)
		if de.DeadlineAt != was {
			t.Fatalf("refusal deadline changed to %d", de.DeadlineAt)
		}
		c, cerr := bus.OpenDrainControl(cfg)
		if cerr != nil {
			t.Fatal(cerr)
		}
		defer func() { _ = c.Close() }()
		if st, serr := c.Status(); serr != nil || st.DeadlineAt != was || st.Phase != bus.DrainFinal {
			t.Fatalf("status %+v, err %v", st, serr)
		}
	})
}

func TestStopHookFailsOpenAndCapsOnFloorGuard(t *testing.T) {
	for name, hook := range map[string]func(config.Config, io.Reader, io.Writer, io.Writer){
		"plain": StopHook, "claude": StopHookClaude, "codex": StopHookCodex,
	} {
		t.Run(name, func(t *testing.T) {
			cfg := drainingAtFloor16(t, nil)
			before := storedDeadline(t, cfg)
			var out, warn bytes.Buffer
			hook(cfg, strings.NewReader(`{"cwd":"`+t.TempDir()+`"}`), &out, &warn)
			if out.Len() != 0 {
				t.Fatalf("a refused Open must not block: %q", out.String())
			}
			if !strings.Contains(warn.String(), "still draining") {
				t.Fatalf("warn = %q, want the refusal", warn.String())
			}
			wantCapped(t, cfg, before, warn.String())
		})
	}
}

func TestStopHookAntigravityCapsOnFloorGuard(t *testing.T) {
	cfg := drainingAtFloor16(t, nil)
	before := storedDeadline(t, cfg)
	hi := HookInput{HookEventName: "Stop", ConversationID: "ROOT", RootConversationID: "ROOT", TerminationReason: "NO_TOOL_CALL"}
	var out, warn bytes.Buffer
	StopHookAntigravity(cfg, hi, true, &out, &warn)
	if out.Len() != 0 {
		t.Fatalf("stdout %q, want empty", out.String())
	}
	wantCapped(t, cfg, before, warn.String())
}

// Identity and unpark never cap (#78): they would not have delivered the notice.
func TestAntigravityIdentityAndUnparkDoNotCap(t *testing.T) {
	cfg := drainingAtFloor16(t, nil)
	before := storedDeadline(t, cfg)
	cwd := t.TempDir()
	IdentityAntigravity(&cfg, HookInput{HookEventName: "SessionStart", ConversationID: "ROOT", RootConversationID: "ROOT", Cwd: cwd, Source: "startup"}, true, io.Discard, io.Discard)
	UnparkAntigravity(cfg, HookInput{HookEventName: "PreInvocation", ConversationID: "ROOT", RootConversationID: "ROOT"}, true)
	if got := storedDeadline(t, cfg); got != before {
		t.Fatalf("stored deadline moved from %d to %d", before, got)
	}
}

func TestAwaitDrainGuardCapsOnFirstRefusal(t *testing.T) {
	cfg := drainingAtFloor16(t, nil)
	before := storedDeadline(t, cfg)
	var warn bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := AwaitDrainGuard(ctx, cfg, 0, &warn); !errors.Is(err, ErrWaitReplaced) {
		t.Fatalf("AwaitDrainGuard = %v", err)
	}
	if n := strings.Count(warn.String(), "still draining"); n != 1 {
		t.Fatalf("refusal printed %d times: %q", n, warn.String())
	}
	wantCapped(t, cfg, before, warn.String())
}
