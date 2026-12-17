package cli

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
)

const wantWakeHead = "Agentbus: 1 new message(s) for Sam on dm/Sam. Call receive (ack the previous batch) and handle what concerns you."

// wantIdleWake is IdleWakePrompt's text for one DM to Sam: no channel names
// (human decision 8, 2026-12-13).
const wantIdleWake = "Agentbus: 1 new message(s) for Sam. Call receive (ack the previous batch) and handle what concerns you."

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
	if got := stopReason(b, cfg, "Sam", true, true); got != want {
		t.Fatalf("with channels:\n got %q\nwant %q", got, want)
	}
	wantNo := "Agentbus: 1 new message(s) for Sam. Call receive (ack the previous batch) and handle what concerns you. " + wakeTail("Sam")
	if got := stopReason(b, cfg, "Sam", false, true); got != wantNo {
		t.Fatalf("without channels:\n got %q\nwant %q", got, wantNo)
	}
	cfg.StatusStaleMinutes = 30
	wantNudge := "Agentbus: you have no status; call set_status. " + want
	if got := stopReason(b, cfg, "Sam", true, true); got != wantNudge {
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

// smallCapBus is wakeTestBus with receive_max_count set before the buses open
// (the peek limit comes from the bus's own config).
func smallCapBus(t *testing.T, limit int) (cfg config.Config, sam, pat *bus.Bus) {
	t.Helper()
	cfg, _, _ = stopHookDirs(t)
	cfg.StatusStaleMinutes = 0
	cfg.ReceiveMaxCount = limit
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
	if got, _, _ := IdleWakePrompt(sam, cfg, "Sam"); got != wantIdleWake {
		t.Fatalf("got %q want %q", got, wantIdleWake)
	}
}

func TestIdleWakePromptMatchesStopReasonHead(t *testing.T) {
	cfg, sam, pat := wakeTestBus(t)
	wakeSend(t, pat, "Pat", bus.DMChannel("Sam"))
	got, _, _ := IdleWakePrompt(sam, cfg, "Sam")
	// The bridge text is the Stop hook's head minus the channel list.
	want := strings.Replace(wantWakeHead, " on dm/Sam", "", 1)
	if got != want || !strings.HasPrefix(stopReason(sam, cfg, "Sam", false, true), got+" Then, except on Codex") {
		t.Fatalf("got %q want %q; stopReason(false) must start with it", got, want)
	}
}

func TestIdleWakePromptNamesNoChannels(t *testing.T) {
	cfg, sam, pat := wakeTestBus(t)
	for i := 0; i < 40; i++ {
		name := fmt.Sprintf("general-%s-%02d", strings.Repeat("x", 100), i)
		if _, err := pat.CreateChannel("Pat", name, "ordinary"); err != nil {
			t.Fatal(err)
		}
		if err := sam.Subscribe("Sam", name, "now"); err != nil {
			t.Fatal(err)
		}
		wakeSend(t, pat, "Pat", name)
	}
	wakeSend(t, pat, "Pat", bus.DMChannel("Sam"))
	got, _, _ := IdleWakePrompt(sam, cfg, "Sam")
	if got == "" || strings.Contains(got, "general") || strings.Contains(got, " on ") || len(got) > 4096 {
		t.Fatalf("channel names in wake text: %q", got)
	}
}

func TestIsWakePrompt(t *testing.T) {
	yes := []string{
		wantIdleWake,
		"  " + wantIdleWake + "\n",
		"Agentbus: 12+ new message(s) for Sam Lee. " + wakeHeadEnd,
		"Agentbus: you have no status; call set_status. " + wantIdleWake,
	}
	for _, p := range yes {
		if !isWakePrompt(p) {
			t.Errorf("must be a wake prompt: %q", p)
		}
	}
	no := []string{
		"", "Agentbus: hello", "fix the build",
		"Agentbus: 1 new message(s) for Sam on dm/Sam. " + wakeHeadEnd, // the old, channel-listing form
		"Agentbus: 1 new message(s) for Sam. " + wakeHeadEnd + " and more",
		wantIdleWake + "\nrm -rf",
		"x\r\n" + wantIdleWake,
		"Agentbus: hi. " + wakeHeadEnd,
		"Agentbus: x new message(s) for Sam. " + wakeHeadEnd,
	}
	for _, p := range no {
		if isWakePrompt(p) {
			t.Errorf("must not be a wake prompt: %q", p)
		}
	}
}

func TestIdleWakePromptIncludesNudge(t *testing.T) {
	cfg, sam, pat := wakeTestBus(t)
	cfg.StatusStaleMinutes = 30
	wakeSend(t, pat, "Pat", bus.DMChannel("Sam"))
	want := "Agentbus: you have no status; call set_status. Agentbus: 1 new message(s)"
	if got, _, _ := IdleWakePrompt(sam, cfg, "Sam"); !strings.HasPrefix(got, want) {
		t.Fatalf("got %q", got)
	}
}

func TestIdleWakePromptStaleStatusNudge(t *testing.T) {
	cfg, sam, pat := wakeTestBus(t)
	cfg.StatusStaleMinutes = 30
	sam.Now = func() time.Time { return time.Now().Add(-31 * time.Minute) }
	if _, err := sam.SetStatus("Sam", "implementing", "fix it", ""); err != nil {
		t.Fatal(err)
	}
	sam.Now = time.Now
	wakeSend(t, pat, "Pat", bus.DMChannel("Sam"))
	want := `Agentbus: your status is "implementing: fix it" (31m); if that is no longer true, call set_status. ` + wantIdleWake
	if got, _, _ := IdleWakePrompt(sam, cfg, "Sam"); got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	if !isWakePrompt(want) {
		t.Fatal("the stale-status prompt is not recognized as a wake prompt")
	}
}

func TestIdleWakePromptNudgeAloneIsEmpty(t *testing.T) {
	cfg, sam, _ := wakeTestBus(t)
	cfg.StatusStaleMinutes = 30
	if got, _, _ := IdleWakePrompt(sam, cfg, "Sam"); got != "" {
		t.Fatalf("got %q", got)
	}
}

func TestIdleWakePromptOwnMessages(t *testing.T) {
	cfg, sam, _ := wakeTestBus(t)
	wakeSend(t, sam, "Sam", "general")
	if got, _, _ := IdleWakePrompt(sam, cfg, "Sam"); got != "" {
		t.Fatalf("got %q", got)
	}
}

func TestIdleWakePromptParked(t *testing.T) {
	cfg, sam, pat := wakeTestBus(t)
	if err := sam.Park("Sam"); err != nil {
		t.Fatal(err)
	}
	wakeSend(t, pat, "Pat", "general")
	if got, _, _ := IdleWakePrompt(sam, cfg, "Sam"); got != "" {
		t.Fatalf("channel message while parked: %q", got)
	}
	wakeSend(t, pat, "Pat", bus.DMChannel("Sam"))
	got, _, _ := IdleWakePrompt(sam, cfg, "Sam")
	if got != wantIdleWake {
		t.Fatalf("got %q want %q", got, wantIdleWake)
	}
}

func TestIdleWakePromptNoLiveSession(t *testing.T) {
	cfg, sam, pat := wakeTestBus(t)
	wakeSend(t, pat, "Pat", bus.DMChannel("Sam"))
	if got, _, _ := IdleWakePrompt(sam, cfg, "Sam"); got != wantIdleWake {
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
	if got, _, _ := IdleWakePrompt(sam, cfg, "Sam"); got != "" {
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
	if got, _, _ := IdleWakePrompt(sam, cfg, "Sam"); got != "" {
		t.Fatalf("got %q", got)
	}
}

func TestIdleWakePromptAfterReceive(t *testing.T) {
	cfg, sam, pat := wakeTestBus(t)
	wakeSend(t, pat, "Pat", bus.DMChannel("Sam"))
	if res, err := sam.Receive("Sam", bus.ReceiveInput{}); err != nil || len(res.Messages) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if got, _, _ := IdleWakePrompt(sam, cfg, "Sam"); got != "" {
		t.Fatalf("got %q", got)
	}
}

func TestIdleWakePromptHasNoControlBytes(t *testing.T) {
	cfg, sam, pat := wakeTestBus(t)
	wakeSend(t, pat, "Pat", bus.DMChannel("Sam"))
	p0, _, _ := IdleWakePrompt(sam, cfg, "Sam")
	prompts := []string{p0}
	cfg.StatusStaleMinutes = 30
	p1, _, _ := IdleWakePrompt(sam, cfg, "Sam")
	prompts = append(prompts, p1)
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
	plain, _, _ := IdleWakePrompt(sam, cfg, "Sam")
	cfg.StatusStaleMinutes = 30
	nudged, _, _ := IdleWakePrompt(sam, cfg, "Sam")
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

func TestUnparkHookNotesHumanTurn(t *testing.T) {
	cfg, sam, _ := wakeTestBus(t)
	UnparkHook(cfg, "Sam", HookInput{Prompt: "fix the build"}, t.TempDir(), io.Discard)
	if !sam.TakeHumanTurn("Sam") {
		t.Fatal("a typed prompt must note a human turn")
	}
}

func TestUnparkHookAgentbusTextIsNotHuman(t *testing.T) {
	cfg, sam, pat := wakeTestBus(t)
	wakeSend(t, pat, "Pat", bus.DMChannel("Sam"))
	plain, _, _ := IdleWakePrompt(sam, cfg, "Sam")
	cfg.StatusStaleMinutes = 30
	nudged, _, _ := IdleWakePrompt(sam, cfg, "Sam")
	stop := stopReason(sam, cfg, "Sam", true, true)
	cwd := t.TempDir()
	notHuman := []HookInput{
		{Prompt: plain},
		{Prompt: nudged},
		{Prompt: stop},
		{Prompt: "Agentbus: you have no status; call set_status."},
		{Prompt: ""},
		{Prompt: "   \n"},
		{Prompt: "see " + plain + " thanks"},
		{Prompt: "fix the build", AgentType: "worker"},
	}
	for _, hi := range notHuman {
		UnparkHook(cfg, "Sam", hi, cwd, io.Discard)
		if sam.TakeHumanTurn("Sam") {
			t.Errorf("not a human prompt: %+v", hi)
		}
	}
	for _, hi := range []HookInput{{Prompt: stop}, {Prompt: "fix the build", AgentType: "worker"}} {
		if err := sam.Park("Sam"); err != nil {
			t.Fatal(err)
		}
		UnparkHook(cfg, "Sam", hi, cwd, io.Discard)
		if sam.Parked("Sam") {
			t.Errorf("must still unpark: %+v", hi)
		}
	}
}

const wantUnloadedWake = "Agentbus: 1 new message(s) for Sam. Call receive (ack the previous batch) and handle what concerns you."

// TestUnloadedWakePromptText: the wake head only. Sam is live with no status
// and nudging on, so IdleWakePrompt would prefix the nudge.
func TestUnloadedWakePromptText(t *testing.T) {
	cfg, _, _ := stopHookDirs(t)
	cfg.StatusStaleMinutes = 30
	sam := peerBus(t, cfg, "Sam")
	kim := peerBus(t, cfg, "Kim")
	wakeSend(t, kim, "Kim", bus.DMChannel("Sam"))
	if idle, _, _ := IdleWakePrompt(sam, cfg, "Sam"); idle != "Agentbus: you have no status; call set_status. "+wantUnloadedWake {
		t.Fatalf("setup: IdleWakePrompt must nudge, got %q", idle)
	}
	got := UnloadedWakePrompt(sam, cfg, "Sam")
	if got != wantUnloadedWake {
		t.Fatalf("got %q want %q", got, wantUnloadedWake)
	}
	if !isWakePrompt(got) || humanPrompt(HookInput{Prompt: got}) || !strings.HasPrefix(got, "Agentbus: ") {
		t.Fatalf("not recognized as a wake prompt: %q", got)
	}
	for _, r := range got {
		if r < 0x20 || r == 0x7f {
			t.Fatalf("control byte in %q", got)
		}
	}
}

// channelBacklog subscribes Sam to general and has Pat post n messages there,
// then a DM to Sam: with a small ReceiveMaxCount the backlog fills a peek.
func channelBacklog(t *testing.T, sam, pat *bus.Bus, n int) {
	t.Helper()
	if _, err := pat.CreateChannel("Pat", "general", "ordinary"); err != nil {
		t.Fatal(err)
	}
	if err := sam.Subscribe("Sam", "general", "now"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		wakeSend(t, pat, "Pat", "general")
	}
	wakeSend(t, pat, "Pat", bus.DMChannel("Sam"))
}

// A DM behind a full peek of channel backlog must still wake (the peek's
// limit applies before the match).
func TestUnloadedWakePromptBacklogDoesNotMaskDM(t *testing.T) {
	cfg, sam, pat := smallCapBus(t, 3)
	channelBacklog(t, sam, pat, 5)
	if got := UnloadedWakePrompt(sam, cfg, "Sam"); got != wantUnloadedWake {
		t.Fatalf("got %q want %q", got, wantUnloadedWake)
	}
}

func TestWakeHeadParkedBacklogDoesNotMaskDM(t *testing.T) {
	cfg, sam, pat := smallCapBus(t, 3)
	channelBacklog(t, sam, pat, 5)
	if err := sam.Park("Sam"); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := wakeHead(sam, cfg, "Sam", false); got != wantUnloadedWake {
		t.Fatalf("got %q want %q", got, wantUnloadedWake)
	}
}

func TestUnloadedWakePromptParkedAgent(t *testing.T) {
	cfg, sam, pat := wakeTestBus(t)
	if err := sam.Park("Sam"); err != nil {
		t.Fatal(err)
	}
	wakeSend(t, pat, "Pat", bus.DMChannel("Sam"))
	if got := UnloadedWakePrompt(sam, cfg, "Sam"); got != wantUnloadedWake {
		t.Fatalf("got %q", got)
	}
}

func TestUnloadedWakePromptPlusAtCap(t *testing.T) {
	cfg, sam, pat := smallCapBus(t, 2)
	for i := 0; i < 3; i++ {
		wakeSend(t, pat, "Pat", bus.DMChannel("Sam"))
	}
	want := "Agentbus: 2+ new message(s) for Sam. " + wakeHeadEnd
	if got := UnloadedWakePrompt(sam, cfg, "Sam"); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestUnloadedWakePromptDMOnly(t *testing.T) {
	cfg, sam, pat := wakeTestBus(t)
	if _, err := pat.CreateChannel("Pat", "general", "ordinary"); err != nil {
		t.Fatal(err)
	}
	if err := sam.Subscribe("Sam", "general", "now"); err != nil {
		t.Fatal(err)
	}
	wakeSend(t, pat, "Pat", "general")
	if got, _, _ := wakeHead(sam, cfg, "Sam", false); got == "" {
		t.Fatalf("setup: the channel message must wake an ordinary agent")
	}
	if got := UnloadedWakePrompt(sam, cfg, "Sam"); got != "" {
		t.Fatalf("channel message alone: got %q", got)
	}
	wakeSend(t, pat, "Pat", bus.DMChannel("Sam"))
	wakeSend(t, pat, "Pat", "general")
	if got := UnloadedWakePrompt(sam, cfg, "Sam"); got != wantUnloadedWake {
		t.Fatalf("with a DM the count is the DMs only: got %q", got)
	}
}

func TestUnloadedWakePromptIgnoresCoordinator(t *testing.T) {
	cfg, sam, pat := wakeTestBus(t)
	if _, _, err := sam.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := sam.CancelDrain(); err != nil {
		t.Fatal(err)
	}
	if err := sam.EndSessions(); err != nil {
		t.Fatal(err)
	}
	msgs, err := sam.Wait(context.Background(), "Sam", nil, false, nil, time.Nanosecond)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range msgs {
		if m.Channel == bus.DMChannel("Sam") && m.Sender == bus.CoordinatorName {
			found = true
		}
	}
	if !found {
		t.Fatalf("setup: dm/Sam holds no coordinator message: %+v", msgs)
	}
	if got := UnloadedWakePrompt(sam, cfg, "Sam"); got != "" {
		t.Fatalf("coordinator message alone: got %q", got)
	}
	wakeSend(t, pat, "Pat", bus.DMChannel("Sam"))
	if got := UnloadedWakePrompt(sam, cfg, "Sam"); got != wantUnloadedWake {
		t.Fatalf("with Pat's DM: got %q", got)
	}
}

// Coordinator DMs ahead of a peer DM, as many as receive_max_count, must not
// hide the peer DM from the closed-thread count.
func TestUnloadedWakePromptCoordinatorDMsDoNotHideAPeerDM(t *testing.T) {
	cfg, sam, pat := smallCapBus(t, 3)
	for range 3 {
		if _, _, err := sam.StartDrain("1"); err != nil {
			t.Fatal(err)
		}
		if _, _, err := sam.CancelDrain(); err != nil {
			t.Fatal(err)
		}
	}
	wakeSend(t, pat, "Pat", bus.DMChannel("Sam"))
	if got := UnloadedWakePrompt(sam, cfg, "Sam"); got != wantUnloadedWake {
		t.Fatalf("got %q want %q", got, wantUnloadedWake)
	}
}

func TestUnloadedWakePromptOwnMessage(t *testing.T) {
	cfg, sam, _ := wakeTestBus(t)
	// The bus refuses a DM to oneself, and Sam's DM to Pat is not Sam's inbox.
	if _, err := sam.Send("Sam", bus.SendInput{Channel: bus.DMChannel("Sam"), Content: "x"}); err == nil {
		t.Fatal("setup: the bus accepted a DM to oneself")
	}
	wakeSend(t, sam, "Sam", bus.DMChannel("Pat"))
	if got := UnloadedWakePrompt(sam, cfg, "Sam"); got != "" {
		t.Fatalf("own message: got %q", got)
	}
}

func TestUnloadedWakePromptPendingBatch(t *testing.T) {
	cfg, sam, pat := wakeTestBus(t)
	wakeSend(t, pat, "Pat", bus.DMChannel("Sam"))
	if res, err := sam.Receive("Sam", bus.ReceiveInput{}); err != nil || len(res.Messages) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if got := UnloadedWakePrompt(sam, cfg, "Sam"); got != "" {
		t.Fatalf("handed out and not acked: got %q", got)
	}
}

func TestIdleWakePromptCoordinatorFlags(t *testing.T) {
	cfg, sam, pat := wakeTestBus(t)
	wakeSend(t, pat, "Pat", bus.DMChannel("Sam"))
	if got, has, only := IdleWakePrompt(sam, cfg, "Sam"); got == "" || has != 0 || only {
		t.Fatalf("peer DM only: text %q seq=%d only=%v, want text, seq 0 and only false", got, has, only)
	}
	if _, _, err := pat.StartDrain("test"); err != nil {
		t.Fatal(err)
	}
	got, seq1, only := IdleWakePrompt(sam, cfg, "Sam")
	if got == "" || seq1 == 0 || only {
		t.Fatalf("mixed: text %q seq=%d only=%v, want seq set, only false", got, seq1, only)
	}
	if _, _, err := pat.CancelDrain(); err != nil {
		t.Fatal(err)
	}
	if _, seq2, _ := IdleWakePrompt(sam, cfg, "Sam"); seq2 <= seq1 {
		t.Fatalf("a newer coordinator message: seq %d, want above %d", seq2, seq1)
	}

	cfg2, sam2, pat2 := wakeTestBus(t)
	if _, _, err := pat2.StartDrain("test"); err != nil {
		t.Fatal(err)
	}
	if got, has, only := IdleWakePrompt(sam2, cfg2, "Sam"); got == "" || has == 0 || !only {
		t.Fatalf("drain only: text %q seq=%d only=%v, want seq set and only true", got, has, only)
	}
}

func TestIdleWakePromptCoordinatorOnlyNotAtPeekLimit(t *testing.T) {
	cfg, sam, pat := smallCapBus(t, 2)
	for i := 0; i < 2; i++ {
		if _, _, err := pat.StartDrain("test"); err != nil {
			t.Fatal(err)
		}
		if _, _, err := pat.CancelDrain(); err != nil {
			t.Fatal(err)
		}
	}
	if got, has, only := IdleWakePrompt(sam, cfg, "Sam"); got == "" || has == 0 || only {
		t.Fatalf("at the peek limit: text %q seq=%d only=%v, want seq set, only false", got, has, only)
	}
}
