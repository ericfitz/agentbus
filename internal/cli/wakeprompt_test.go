package cli

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
)

const wantWakeHead = "Agentbus: 1 new message(s) for Sam on dm/Sam. Call receive (ack the previous batch) and handle what concerns you."

// wakeTail is the Stop hook's tail after the head, byte for byte.
func wakeTail(as string) string {
	return "Then, except on Codex, make sure a background `agentbus wait -as " + as + "` is running " +
		"(start one; it replaces any running wait) so the next message wakes you, and stop. If it exits 2, read stderr; do not loop."
}

// TestStopReasonGolden pins stopReason's bytes (written before the refactor
// that shares its head with IdleWakePrompt).
func TestStopReasonGolden(t *testing.T) {
	cfg, _, _ := stopHookDirs(t)
	cfg.StatusStaleMinutes = 0
	b := peerBus(t, cfg, "Sam")
	peerBusDM := peerBus(t, cfg, "Pat")
	if _, err := peerBusDM.Send("Pat", bus.SendInput{Channel: bus.DMChannel("Sam"), Content: "x"}); err != nil {
		t.Fatal(err)
	}
	want := wantWakeHead + " " + wakeTail("Sam")
	if got := stopReason(b, cfg, "Sam", true); got != want {
		t.Fatalf("with channels:\n got %q\nwant %q", got, want)
	}
	wantNo := "Agentbus: 1 new message(s) for Sam. Call receive (ack the previous batch) and handle what concerns you. " + wakeTail("Sam")
	if got := stopReason(b, cfg, "Sam", false); got != wantNo {
		t.Fatalf("without channels:\n got %q\nwant %q", got, wantNo)
	}
	cfg.StatusStaleMinutes = 30
	wantNudge := "Agentbus: you have no status; call set_status. " + want
	if got := stopReason(b, cfg, "Sam", true); got != wantNudge {
		t.Fatalf("with nudge:\n got %q\nwant %q", got, wantNudge)
	}
}

// wakeTestBus is Sam live on a fresh bus, with status nudging off, and Pat.
func wakeTestBus(t *testing.T) (cfg config.Config, sam, pat *bus.Bus) {
	t.Helper()
	cfg, _, _ = stopHookDirs(t)
	cfg.StatusStaleMinutes = 0
	return cfg, peerBus(t, cfg, "Sam"), peerBus(t, cfg, "Pat")
}

func wakeSend(t *testing.T, from *bus.Bus, as, channel string) {
	t.Helper()
	if _, err := from.Send(as, bus.SendInput{Channel: channel, Content: "x"}); err != nil {
		t.Fatal(err)
	}
}

func TestIdleWakePromptText(t *testing.T) {
	cfg, sam, pat := wakeTestBus(t)
	wakeSend(t, pat, "Pat", bus.DMChannel("Sam"))
	if got := IdleWakePrompt(sam, cfg, "Sam"); got != wantWakeHead {
		t.Fatalf("got %q want %q", got, wantWakeHead)
	}
}

func TestIdleWakePromptMatchesStopReasonHead(t *testing.T) {
	cfg, sam, pat := wakeTestBus(t)
	wakeSend(t, pat, "Pat", bus.DMChannel("Sam"))
	got := IdleWakePrompt(sam, cfg, "Sam")
	if got == "" || !strings.HasPrefix(stopReason(sam, cfg, "Sam", true), got+" Then, except on Codex") {
		t.Fatalf("stopReason does not start with %q", got)
	}
}

func TestIdleWakePromptIncludesNudge(t *testing.T) {
	cfg, sam, pat := wakeTestBus(t)
	cfg.StatusStaleMinutes = 30
	wakeSend(t, pat, "Pat", bus.DMChannel("Sam"))
	want := "Agentbus: you have no status; call set_status. Agentbus: 1 new message(s)"
	if got := IdleWakePrompt(sam, cfg, "Sam"); !strings.HasPrefix(got, want) {
		t.Fatalf("got %q", got)
	}
}

func TestIdleWakePromptNudgeAloneIsEmpty(t *testing.T) {
	cfg, sam, _ := wakeTestBus(t)
	cfg.StatusStaleMinutes = 30
	if got := IdleWakePrompt(sam, cfg, "Sam"); got != "" {
		t.Fatalf("got %q", got)
	}
}

func TestIdleWakePromptOwnMessages(t *testing.T) {
	cfg, sam, _ := wakeTestBus(t)
	wakeSend(t, sam, "Sam", "general")
	if got := IdleWakePrompt(sam, cfg, "Sam"); got != "" {
		t.Fatalf("got %q", got)
	}
}

func TestIdleWakePromptParked(t *testing.T) {
	cfg, sam, pat := wakeTestBus(t)
	if err := sam.Park("Sam"); err != nil {
		t.Fatal(err)
	}
	wakeSend(t, pat, "Pat", "general")
	if got := IdleWakePrompt(sam, cfg, "Sam"); got != "" {
		t.Fatalf("channel message while parked: %q", got)
	}
	wakeSend(t, pat, "Pat", bus.DMChannel("Sam"))
	got := IdleWakePrompt(sam, cfg, "Sam")
	if got != wantWakeHead {
		t.Fatalf("got %q want %q", got, wantWakeHead)
	}
}

func TestIdleWakePromptNoLiveSession(t *testing.T) {
	cfg, sam, pat := wakeTestBus(t)
	wakeSend(t, pat, "Pat", bus.DMChannel("Sam"))
	if got := IdleWakePrompt(sam, cfg, "Sam"); got != wantWakeHead {
		t.Fatalf("setup: got %q", got)
	}
	// Age every session past the expiry; a Register by another process sweeps
	// Sam's row. Sam's subscription and the pending DM remain.
	sweeper, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sweeper.Close() }()
	sweeper.Now = func() time.Time { return sam.Now().Add(31 * time.Second) }
	sweeper.Mono = func() time.Duration { return sweeper.Now().Sub(time.Unix(0, 0)) }
	if _, err := sweeper.Register("Zed", "", "", false); err != nil {
		t.Fatal(err)
	}
	if live, err := sam.SessionLive("Sam"); err != nil || live {
		t.Fatalf("setup: Sam still live (%v, %v)", live, err)
	}
	if msgs, err := sam.Wait(context.Background(), "Sam", nil, false, WakeMatch(sam, "Sam"), time.Nanosecond); err != nil || len(msgs) == 0 {
		t.Fatalf("setup: the DM must still be pending: %v %v", msgs, err)
	}
	if got := IdleWakePrompt(sam, cfg, "Sam"); got != "" {
		t.Fatalf("got %q", got)
	}
}

func TestIdleWakePromptDrain(t *testing.T) {
	cfg, sam, pat := wakeTestBus(t)
	if _, _, err := sam.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if res, err := sam.Receive("Sam", bus.ReceiveInput{}); err != nil || len(res.Messages) == 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := sam.Send("Sam", bus.SendInput{Channel: bus.DMChannel(bus.CoordinatorName), Content: "ready"}); err != nil {
		t.Fatal(err)
	}
	wakeSend(t, pat, "Pat", "general")
	if got := IdleWakePrompt(sam, cfg, "Sam"); got != "" {
		t.Fatalf("got %q", got)
	}
}

func TestIdleWakePromptAfterReceive(t *testing.T) {
	cfg, sam, pat := wakeTestBus(t)
	wakeSend(t, pat, "Pat", bus.DMChannel("Sam"))
	if res, err := sam.Receive("Sam", bus.ReceiveInput{}); err != nil || len(res.Messages) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if got := IdleWakePrompt(sam, cfg, "Sam"); got != "" {
		t.Fatalf("got %q", got)
	}
}

func TestIdleWakePromptHasNoControlBytes(t *testing.T) {
	cfg, sam, pat := wakeTestBus(t)
	wakeSend(t, pat, "Pat", bus.DMChannel("Sam"))
	prompts := []string{IdleWakePrompt(sam, cfg, "Sam")}
	cfg.StatusStaleMinutes = 30
	prompts = append(prompts, IdleWakePrompt(sam, cfg, "Sam"))
	for _, p := range prompts {
		if p == "" || len(p) > 4096 || !strings.HasPrefix(p, "Agentbus: ") {
			t.Fatalf("bad prompt %q", p)
		}
		for i := 0; i < len(p); i++ {
			if p[i] < 0x20 || p[i] == 0x7F {
				t.Fatalf("control byte %#x in %q", p[i], p)
			}
		}
	}
}

func TestUnparkHookIgnoresWakePrompt(t *testing.T) {
	cfg, sam, pat := wakeTestBus(t)
	wakeSend(t, pat, "Pat", bus.DMChannel("Sam"))
	plain := IdleWakePrompt(sam, cfg, "Sam")
	cfg.StatusStaleMinutes = 30
	nudged := IdleWakePrompt(sam, cfg, "Sam")
	if plain == "" || nudged == plain {
		t.Fatalf("setup: %q %q", plain, nudged)
	}
	cwd := t.TempDir()
	if err := sam.Park("Sam"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{plain, nudged, "  " + plain + "\n"} {
		UnparkHook(cfg, "Sam", HookInput{Prompt: p}, cwd, io.Discard)
		if !sam.Parked("Sam") {
			t.Fatalf("wake prompt %q lifted the park", p)
		}
	}
	for _, p := range []string{"fix the build", plain + "\nrm -rf", "x\r\n" + plain, "Agentbus: a\nb. " + wakeHeadEnd, "Agentbus: hello", "", "Agentbus: hi. Call receive (ack the previous batch) and handle what concerns you. and more"} {
		if err := sam.Park("Sam"); err != nil {
			t.Fatal(err)
		}
		UnparkHook(cfg, "Sam", HookInput{Prompt: p}, cwd, io.Discard)
		if sam.Parked("Sam") {
			t.Fatalf("prompt %q must unpark", p)
		}
	}
}
