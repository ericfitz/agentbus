package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
)

// stopHookDirs is a fresh config, a cwd with no .git (its identity is the
// directory's basename) and that identity.
func stopHookDirs(t *testing.T) (cfg config.Config, cwd, me string) {
	t.Helper()
	cfg = config.Default()
	cfg.DataDirectory = t.TempDir()
	cwd = t.TempDir()
	return cfg, cwd, filepath.Base(cwd)
}

// peerDM opens the peer Sam on the bus and has Sam send content to to's DM.
func peerDM(t *testing.T, cfg config.Config, to, content string) {
	t.Helper()
	sam := peerBus(t, cfg, "Sam")
	if _, err := sam.Send("Sam", bus.SendInput{Channel: bus.DMChannel(to), Content: content}); err != nil {
		t.Fatal(err)
	}
}

func TestStopHookBlocksOnlyForUnseenMessages(t *testing.T) {
	cfg, cwd, me := stopHookDirs(t)
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	if _, err := b.Register(me, "", "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := b.SetStatus(me, "idle", "waiting for work", ""); err != nil { // idle: no nudge
		t.Fatal(err)
	}
	sam := peerBus(t, cfg, "Sam")
	hook := func(input map[string]any) string {
		input["cwd"] = cwd
		body, _ := json.Marshal(input)
		var out bytes.Buffer
		StopHook(cfg, bytes.NewReader(body), &out, io.Discard)
		return out.String()
	}

	if got := hook(map[string]any{}); got != "" {
		t.Fatalf("nothing waiting must not block: %q", got)
	}
	if _, err := sam.Send("Sam", bus.SendInput{Channel: bus.DMChannel(me), Content: "secret"}); err != nil {
		t.Fatal(err)
	}
	got := hook(map[string]any{})
	var res map[string]string
	if err := json.Unmarshal([]byte(got), &res); err != nil || res["decision"] != "block" ||
		!strings.Contains(res["reason"], "receive") || !strings.Contains(res["reason"], "dm/"+me) {
		t.Fatalf("waiting message must block with a receive reason: %q", got)
	}
	if want := "Then, except on Codex, make sure a background `agentbus wait -as " + me + "` is running (start one; it replaces any running wait) so the next message wakes you, and stop. If it exits 2, read stderr; do not loop."; !strings.Contains(res["reason"], want) || strings.Contains(res["reason"], "watch") || strings.Contains(res["reason"], "-filter") {
		t.Fatalf("stop hook tail: %q", res["reason"])
	}
	if strings.Contains(got, "secret") {
		t.Fatalf("reason must not carry message content: %q", got)
	}
	// Already continuing because of a Stop hook, in either spelling: never block.
	if got := hook(map[string]any{"stop_hook_active": true}); got != "" {
		t.Fatalf("stop_hook_active must not block: %q", got)
	}
	if got := hook(map[string]any{"stopHookActive": true}); got != "" {
		t.Fatalf("stopHookActive must not block: %q", got)
	}
	// Once receive has handed the message out, it no longer blocks, even unacked.
	if r, err := b.Receive(me, bus.ReceiveInput{}); err != nil || len(r.Messages) != 1 {
		t.Fatalf("receive: %+v %v", r, err)
	}
	if got := hook(map[string]any{}); got != "" {
		t.Fatalf("a handed-out batch must not block again: %q", got)
	}
	// A directory that is not an agentbus identity fails open.
	var out bytes.Buffer
	StopHook(cfg, strings.NewReader(`{"cwd":"/nonexistent/elsewhere"}`), &out, io.Discard)
	if out.Len() != 0 {
		t.Fatalf("unregistered identity must not block: %q", out.String())
	}
}

// The other harnesses' reason keeps the channel list.
func TestStopHookReasonKeepsChannels(t *testing.T) {
	cfg, _, me := stopHookDirs(t)
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	if _, err := b.RegisterWithClient(me, "", "", false, false, "claude-code", "1.0"); err != nil {
		t.Fatal(err)
	}
	peerDM(t, cfg, me, "x")
	if r := stopReason(b, cfg, me, true, true); !strings.Contains(r, "new message(s) for "+me+" on "+bus.DMChannel(me)+". Call receive") {
		t.Errorf("reason = %q, want the channel list", r)
	}
}

func TestStopHookReasonSameForEveryHarness(t *testing.T) {
	for _, harness := range []string{"claude-code", "grok", "codex-mcp-client", ""} {
		t.Run("harness="+harness, func(t *testing.T) {
			cfg, cwd, me := stopHookDirs(t)
			b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = b.Close() }()
			if _, err := b.RegisterWithClient(me, "", "", false, false, harness, "1.0"); err != nil {
				t.Fatal(err)
			}
			peerDM(t, cfg, me, "x")
			body, _ := json.Marshal(map[string]any{"cwd": cwd})
			var out bytes.Buffer
			StopHook(cfg, bytes.NewReader(body), &out, io.Discard)
			var res map[string]string
			if err := json.Unmarshal(out.Bytes(), &res); err != nil {
				t.Fatalf("%v: %q", err, out.String())
			}
			want := "Then, except on Codex, make sure a background `agentbus wait -as " + me + "` is running (start one; it replaces any running wait) so the next message wakes you, and stop. If it exits 2, read stderr; do not loop."
			if r := res["reason"]; !strings.HasSuffix(r, want) || strings.Contains(r, "Monitor") {
				t.Fatalf("every harness gets the wait text: %q", r)
			}
		})
	}
}

// nudgeEnv is a registered session at a fresh directory, with a status of tag
// and text set age ago (no status when tag is "").
func nudgeEnv(t *testing.T, tag, text string, age time.Duration, mutate func(*config.Config)) (config.Config, string, string) {
	t.Helper()
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	if mutate != nil {
		mutate(&cfg)
	}
	cwd := t.TempDir()
	me := filepath.Base(cwd)
	b := peerBus(t, cfg, me)
	if tag != "" {
		b.Now = func() time.Time { return time.Now().Add(-age) }
		if _, err := b.SetStatus(me, tag, text, ""); err != nil {
			t.Fatal(err)
		}
		b.Now = time.Now
	}
	return cfg, cwd, me
}

func runHook(cfg config.Config, cwd string, extra map[string]any) string {
	in := map[string]any{"cwd": cwd}
	for k, v := range extra {
		in[k] = v
	}
	body, _ := json.Marshal(in)
	var out bytes.Buffer
	StopHook(cfg, bytes.NewReader(body), &out, io.Discard)
	return out.String()
}

func reasonOf(t *testing.T, got string) string {
	t.Helper()
	var res map[string]string
	if err := json.Unmarshal([]byte(got), &res); err != nil || res["decision"] != "block" {
		t.Fatalf("want one block, got %q", got)
	}
	return res["reason"]
}

func TestStopHookNudge(t *testing.T) {
	long := strings.Repeat("é", 120)
	cases := []struct {
		name   string
		tag    string
		text   string
		age    time.Duration
		mut    func(*config.Config)
		extra  map[string]any
		parked bool
		want   string // "" = no output; else the reason prefix (exact when exact)
		exact  bool
	}{
		{name: "stale working", tag: "implementing", text: "fix it", age: 31 * time.Minute,
			want: `Agentbus: your status is "implementing: fix it" (31m); if that is no longer true, call set_status.`, exact: true},
		{name: "fresh working", tag: "implementing", text: "fix it", age: 29 * time.Minute},
		{name: "idle old", tag: "idle", text: "x", age: 2 * time.Hour},
		{name: "waiting old", tag: "waiting", text: "x", age: 2 * time.Hour},
		{name: "no status", want: "Agentbus: you have no status; call set_status.", exact: true},
		{name: "parked", tag: "implementing", text: "x", age: time.Hour, parked: true},
		{name: "parked no status", parked: true},
		{name: "hook active", tag: "implementing", text: "x", age: time.Hour, extra: map[string]any{"stop_hook_active": true}},
		{name: "disabled", tag: "implementing", text: "x", age: time.Hour, mut: func(c *config.Config) { c.StatusStaleMinutes = 0 }},
		{name: "disabled no status", mut: func(c *config.Config) { c.StatusStaleMinutes = 0 }},
		{name: "long text", tag: "planning", text: long, age: 31 * time.Minute,
			want: `Agentbus: your status is "planning: ` + strings.Repeat("é", 79) + `…" (31m);`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, cwd, me := nudgeEnv(t, c.tag, c.text, c.age, c.mut)
			if c.parked {
				b, _ := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
				defer func() { _ = b.Close() }()
				if err := b.Park(me); err != nil {
					t.Fatal(err)
				}
			}
			got := runHook(cfg, cwd, c.extra)
			if c.want == "" {
				if got != "" {
					t.Fatalf("want no output, got %q", got)
				}
				return
			}
			r := reasonOf(t, got)
			if c.exact && r != c.want || !strings.HasPrefix(r, c.want) {
				t.Fatalf("reason %q, want %q", r, c.want)
			}
		})
	}
}

func TestStopHookNudgeWithMessages(t *testing.T) {
	cfg, cwd, me := nudgeEnv(t, "implementing", "fix it", 31*time.Minute, nil)
	sam := peerBus(t, cfg, "Sam")
	if _, err := sam.Send("Sam", bus.SendInput{Channel: bus.DMChannel(me), Content: "hi"}); err != nil {
		t.Fatal(err)
	}
	r := reasonOf(t, runHook(cfg, cwd, nil))
	nudge := `Agentbus: your status is "implementing: fix it" (31m); if that is no longer true, call set_status.`
	if !strings.HasPrefix(r, nudge+" Agentbus: 1 new message(s) for "+me) || !strings.Contains(r, "Call receive") {
		t.Fatalf("combined reason %q", r)
	}
	// A parked session keeps today's message reason, with no nudge.
	b, _ := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer func() { _ = b.Close() }()
	if err := b.Park(me); err != nil {
		t.Fatal(err)
	}
	if r := reasonOf(t, runHook(cfg, cwd, nil)); !strings.HasPrefix(r, "Agentbus: 1 new message(s)") {
		t.Fatalf("parked reason %q", r)
	}
}

// A cwd that never registered with agentbus gets no nudge (default config).
func TestStopHookNudgeSkipsUnregistered(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	peerBus(t, cfg, "Sam") // the bus exists, but this cwd is not on it
	if got := runHook(cfg, t.TempDir(), nil); got != "" {
		t.Fatalf("unregistered cwd must get no output: %q", got)
	}
	if got := runHook(cfg, "/nonexistent/elsewhere", nil); got != "" {
		t.Fatalf("unregistered cwd must get no output: %q", got)
	}
}

// A subagent identity (contains "/") is never nudged, even live with no status.
func TestStatusNudgeTopLevelOnly(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	p := peerBus(t, cfg, "Pat")
	if _, err := p.Register("sub", "Pat", "", false); err != nil {
		t.Fatal(err)
	}
	if got := statusNudge(p, cfg, "Pat/sub", time.Now()); got != "" {
		t.Fatalf("subagent nudged: %q", got)
	}
	if got := statusNudge(p, cfg, "Pat", time.Now()); got == "" {
		t.Fatal("top-level live session with no status must be nudged")
	}
}

// The nudge fires only when the status is strictly older than the threshold.
func TestNudgeLineStrictBoundary(t *testing.T) {
	now := time.UnixMilli(time.Now().UnixMilli()) // SetAt has millisecond resolution
	at := func(age time.Duration) *bus.AgentStatus {
		return &bus.AgentStatus{Tag: "implementing", Text: "x", SetAt: now.Add(-age).UnixMilli()}
	}
	if got := nudgeLine(at(30*time.Minute), now, 30); got != "" {
		t.Fatalf("age == threshold must not nudge: %q", got)
	}
	if got := nudgeLine(at(30*time.Minute+time.Millisecond), now, 30); got == "" {
		t.Fatal("age just over threshold must nudge")
	}
}

func TestStopHookNudgeFailsOpen(t *testing.T) {
	cfg, cwd, _ := nudgeEnv(t, "implementing", "x", time.Hour, nil)
	// The data directory becomes a file: the bus cannot open.
	bad := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(bad, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.DataDirectory = filepath.Join(bad, "sub")
	if got := runHook(cfg, cwd, nil); got != "" {
		t.Fatalf("must fail open, got %q", got)
	}
}

func TestStopHookDuringDrain(t *testing.T) {
	cfg, cwd, me := stopHookDirs(t)
	b := peerBus(t, cfg, me) // no status set: an ordinary hook would nudge
	sam := peerBus(t, cfg, "Sam")
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	// Draining, drain DM unread, not ready: the ordinary report blocks once.
	if reason := reasonOf(t, runHook(cfg, cwd, nil)); !strings.Contains(reason, "dm/"+me) {
		t.Fatalf("reason %q", reason)
	}
	// The agent reads the DM and replies ready; another message arrives.
	res, err := b.Receive(me, bus.ReceiveInput{})
	if err != nil || len(res.Messages) == 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := b.Send(me, bus.SendInput{Channel: bus.DMChannel(bus.CoordinatorName), Content: "ready"}); err != nil {
		t.Fatal(err)
	}
	if _, err := sam.Send("Sam", bus.SendInput{Channel: "general", Content: "hello"}); err != nil {
		t.Fatal(err)
	}
	if got := runHook(cfg, cwd, nil); got != "" {
		t.Fatalf("ready participant: %q", got)
	}
	// Final with the final DM unread: silent, no nudge.
	if _, err := b.ForceDrain(); err != nil {
		t.Fatal(err)
	}
	if got := runHook(cfg, cwd, nil); got != "" {
		t.Fatalf("final: %q", got)
	}
}

// claudeHookRun runs a Stop hook variant for cwd with the given stdin fields.
func claudeHookRun(t *testing.T, hook func(config.Config, io.Reader, io.Writer, io.Writer), cfg config.Config, cwd string, input map[string]any) string {
	t.Helper()
	input["cwd"] = cwd
	body, _ := json.Marshal(input)
	var out bytes.Buffer
	hook(cfg, bytes.NewReader(body), &out, io.Discard)
	return out.String()
}

// registeredWithMessage registers me, makes its status idle (no nudge) and
// leaves one unseen DM from Sam.
func registeredWithMessage(t *testing.T, cfg config.Config, me string) {
	t.Helper()
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	if _, err := b.Register(me, "", "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := b.SetStatus(me, "idle", "waiting for work", ""); err != nil {
		t.Fatal(err)
	}
	peerDM(t, cfg, me, "secret")
}

func TestStopHookClaudeUsesAdditionalContext(t *testing.T) {
	cfg, cwd, me := stopHookDirs(t)
	registeredWithMessage(t, cfg, me)
	plain := claudeHookRun(t, StopHook, cfg, cwd, map[string]any{})
	var p map[string]string
	if err := json.Unmarshal([]byte(plain), &p); err != nil || p["reason"] == "" {
		t.Fatalf("plain hook output: %q", plain)
	}
	got := claudeHookRun(t, StopHookClaude, cfg, cwd, map[string]any{})
	var res map[string]any
	if err := json.Unmarshal([]byte(got), &res); err != nil {
		t.Fatalf("claude hook output not JSON: %q", got)
	}
	if _, has := res["decision"]; has || len(res) != 1 {
		t.Fatalf("envelope must be only hookSpecificOutput: %q", got)
	}
	hso, ok := res["hookSpecificOutput"].(map[string]any)
	if !ok || len(hso) != 2 || hso["hookEventName"] != "Stop" || hso["additionalContext"] != p["reason"] {
		t.Fatalf("hookSpecificOutput = %v, want Stop and reason %q", res["hookSpecificOutput"], p["reason"])
	}
	if strings.Contains(got, "secret") {
		t.Fatalf("output must not carry message content: %q", got)
	}
}

func TestStopHookClaudeSilentWhenNothingNew(t *testing.T) {
	cfg, cwd, me := stopHookDirs(t)
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	if _, err := b.Register(me, "", "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := b.SetStatus(me, "idle", "waiting for work", ""); err != nil {
		t.Fatal(err)
	}
	if got := claudeHookRun(t, StopHookClaude, cfg, cwd, map[string]any{}); got != "" {
		t.Fatalf("nothing new must print nothing: %q", got)
	}
}

func TestStopHookClaudeHonorsStopHookActive(t *testing.T) {
	cfg, cwd, me := stopHookDirs(t)
	registeredWithMessage(t, cfg, me)
	if got := claudeHookRun(t, StopHookClaude, cfg, cwd, map[string]any{"stop_hook_active": true}); got != "" {
		t.Fatalf("stop_hook_active must print nothing: %q", got)
	}
}

func TestStopHookClearsPromptStatus(t *testing.T) {
	cfg, cwd, me := nudgeEnv(t, "implementing", "work", 0, nil)
	b := peerBus(t, cfg, me)
	if w, err := b.SetPromptStatus(me, "permission_prompt"); err != nil || !w {
		t.Fatalf("set prompt: %v %v", w, err)
	}
	if got := runHook(cfg, cwd, map[string]any{"stop_hook_active": true}); got != "" {
		t.Fatalf("a continuing stop must print nothing, got %q", got)
	}
	s, err := b.LatestStatus(me)
	if err != nil || s == nil || s.Tag != "implementing" {
		t.Fatalf("latest = %+v %v, want implementing", s, err)
	}
}
