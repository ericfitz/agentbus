package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/config"
)

// codexStop runs StopHookCodex for cwd with extra stdin fields.
func codexStop(t *testing.T, cfg config.Config, cwd string, extra map[string]any) string {
	t.Helper()
	in := map[string]any{"cwd": cwd}
	for k, v := range extra {
		in[k] = v
	}
	return claudeHookRun(t, StopHookCodex, cfg, cwd, in)
}

// A status nudge alone never blocks a Codex stop (#100); the other envelopes
// keep blocking for it.
func TestStopHookCodexSilentForNudgeAlone(t *testing.T) {
	cases := []struct {
		name string
		tag  string
		text string
		age  time.Duration
		want string
	}{
		{"no status", "", "", 0, "Agentbus: you have no status; call set_status."},
		{"stale working", "implementing", "fix it", 31 * time.Minute,
			`Agentbus: your status is "implementing: fix it" (31m); if that is no longer true, call set_status.`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, cwd, _ := nudgeEnv(t, c.tag, c.text, c.age, nil)
			if got := codexStop(t, cfg, cwd, nil); got != "" {
				t.Fatalf("codex: nudge alone must print nothing, got %q", got)
			}
			// Regression pins: every other envelope still carries the nudge.
			if r := reasonOf(t, runHook(cfg, cwd, nil)); r != c.want {
				t.Fatalf("plain reason %q, want %q", r, c.want)
			}
			cl := claudeHookRun(t, StopHookClaude, cfg, cwd, map[string]any{})
			var env struct {
				H struct{ AdditionalContext string } `json:"hookSpecificOutput"`
			}
			if err := json.Unmarshal([]byte(cl), &env); err != nil || env.H.AdditionalContext != c.want {
				t.Fatalf("claude output %q lost the nudge (%v)", cl, err)
			}
		})
	}
}

// With a message waiting the Codex hook prints exactly the plain hook's bytes,
// nudge included; with only a message, too.
func TestStopHookCodexMessageWakeMatchesPlain(t *testing.T) {
	for _, nudged := range []bool{true, false} {
		tag := ""
		if !nudged {
			tag = "idle"
		}
		cfg, cwd, me := nudgeEnv(t, tag, "waiting for work", 0, nil)
		peerDM(t, cfg, me, "secret")
		plain := runHook(cfg, cwd, nil)
		got := codexStop(t, cfg, cwd, nil)
		if plain == "" || got != plain {
			t.Fatalf("nudged=%v: codex %q, plain %q, want identical non-empty bytes", nudged, got, plain)
		}
		if nudged != strings.Contains(got, "call set_status") {
			t.Fatalf("nudged=%v: reason %q", nudged, got)
		}
		if got := codexStop(t, cfg, cwd, map[string]any{"stop_hook_active": true}); got != "" {
			t.Fatalf("stop_hook_active must print nothing: %q", got)
		}
		if got := codexStop(t, cfg, cwd, map[string]any{"stopHookActive": true}); got != "" {
			t.Fatalf("stopHookActive must print nothing: %q", got)
		}
	}
}

// stopReason, which the plain, Claude and Antigravity hooks share, still
// returns the nudge alone.
func TestStopReasonNudgeAloneUnchanged(t *testing.T) {
	cfg, _, me := nudgeEnv(t, "", "", 0, nil)
	b := peerBus(t, cfg, "Obs")
	for _, withChannels := range []bool{true, false} {
		if got := stopReason(b, cfg, me, withChannels, true); got != "Agentbus: you have no status; call set_status." {
			t.Fatalf("withChannels=%v: %q", withChannels, got)
		}
		if got := stopReason(b, cfg, me, withChannels, false); got != "" {
			t.Fatalf("withChannels=%v, nudge alone not allowed: %q", withChannels, got)
		}
	}
}

// codexUnpark runs UnparkHookCodex and returns stdout.
func codexUnpark(t *testing.T, cfg config.Config, hi HookInput, cwd string) string {
	t.Helper()
	var out bytes.Buffer
	UnparkHookCodex(cfg, "", hi, cwd, &out, io.Discard)
	return out.String()
}

func wantNudgeJSON(nudge string) string {
	b, _ := json.Marshal(map[string]any{"hookSpecificOutput": map[string]string{
		"hookEventName": "UserPromptSubmit", "additionalContext": nudge,
	}})
	return string(b) + "\n"
}

func TestUnparkHookCodexPrintsNudge(t *testing.T) {
	cases := []struct {
		name string
		tag  string
		text string
		age  time.Duration
		want string
	}{
		{"no status", "", "", 0, "Agentbus: you have no status; call set_status."},
		{"stale working", "implementing", "fix it", 31 * time.Minute,
			`Agentbus: your status is "implementing: fix it" (31m); if that is no longer true, call set_status.`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, cwd, me := nudgeEnv(t, c.tag, c.text, c.age, nil)
			b := peerBus(t, cfg, "Obs")
			if err := b.Park(me); err != nil {
				t.Fatal(err)
			}
			got := codexUnpark(t, cfg, HookInput{Cwd: cwd, Prompt: "fix the build"}, cwd)
			if got != wantNudgeJSON(c.want) {
				t.Fatalf("stdout %q, want %q", got, wantNudgeJSON(c.want))
			}
			var v map[string]any
			if err := json.Unmarshal([]byte(got), &v); err != nil || strings.Count(got, "\n") != 1 || len(v) != 1 {
				t.Fatalf("not one single-line JSON object: %q (%v)", got, err)
			}
			// UnparkHook's side effects are the same: the park ends (so the
			// nudge, which is "" for a parked name, could print) and the human
			// turn is noted.
			if b.Parked(me) {
				t.Fatal("still parked")
			}
			if !b.TakeHumanTurn(me) {
				t.Fatal("human turn not noted")
			}
		})
	}
}

func TestUnparkHookCodexSilentCases(t *testing.T) {
	staleWork := func(t *testing.T) (config.Config, string, string) {
		return nudgeEnv(t, "implementing", "fix it", 31*time.Minute, nil)
	}
	cases := []struct {
		name       string
		setup      func(t *testing.T) (config.Config, string, string)
		hi         func(cwd string) HookInput
		wantHuman  bool // the human turn is noted, as UnparkHook does
		wantUnpark bool
	}{
		{"fresh status", func(t *testing.T) (config.Config, string, string) {
			return nudgeEnv(t, "implementing", "x", time.Minute, nil)
		}, func(cwd string) HookInput { return HookInput{Cwd: cwd, Prompt: "go"} }, true, true},
		{"idle status", func(t *testing.T) (config.Config, string, string) {
			return nudgeEnv(t, "idle", "x", 5*time.Hour, nil)
		}, func(cwd string) HookInput { return HookInput{Cwd: cwd, Prompt: "go"} }, true, true},
		{"nudging off", func(t *testing.T) (config.Config, string, string) {
			return nudgeEnv(t, "", "", 0, func(c *config.Config) { c.StatusStaleMinutes = 0 })
		}, func(cwd string) HookInput { return HookInput{Cwd: cwd, Prompt: "go"} }, true, true},
		{"agent type set", staleWork, func(cwd string) HookInput { return HookInput{Cwd: cwd, Prompt: "go", AgentType: "worker"} }, false, true},
		{"agentbus text", staleWork, func(cwd string) HookInput {
			return HookInput{Cwd: cwd, Prompt: "Agentbus: you have no status; call set_status."}
		}, false, true},
		{"empty prompt", staleWork, func(cwd string) HookInput { return HookInput{Cwd: cwd} }, false, true},
		{"wake bridge prompt", staleWork, func(cwd string) HookInput {
			return HookInput{Cwd: cwd, Prompt: "Agentbus: 1 new message(s) for x. " + wakeHeadEnd}
		}, false, false},
		{"unresolved identity", staleWork, func(string) HookInput {
			d := filepath.Join(t.TempDir(), "elsewhere")
			_ = os.MkdirAll(d, 0o755)
			return HookInput{Cwd: d, Prompt: "go"}
		}, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, cwd, me := c.setup(t)
			b := peerBus(t, cfg, "Obs")
			if err := b.Park(me); err != nil {
				t.Fatal(err)
			}
			hi := c.hi(cwd)
			workCwd := cwd
			if hi.Cwd != cwd {
				workCwd = hi.Cwd
			}
			got := codexUnpark(t, cfg, hi, workCwd)
			if got != "" {
				t.Fatalf("stdout %q, want empty", got)
			}
			if c.wantUnpark == b.Parked(me) {
				t.Fatalf("parked=%v after the hook, wantUnpark=%v", b.Parked(me), c.wantUnpark)
			}
			if c.wantHuman != b.TakeHumanTurn(me) {
				t.Fatalf("human turn noted = %v, want %v", !c.wantHuman, c.wantHuman)
			}
		})
	}
}

// A prompt that would get the reminder prints nothing when the identity read
// fails (the hook's deadline is spent): no name, so no nudge.
func TestUnparkHookCodexSilentWhenIdentityReadFails(t *testing.T) {
	cfg, cwd, _ := nudgeEnv(t, "", "", 0, nil)
	spentHookDeadline(t)
	if got := codexUnpark(t, cfg, HookInput{Cwd: cwd, Prompt: "fix the build"}, cwd); got != "" {
		t.Fatalf("stdout %q, want empty", got)
	}
}

func TestUnparkHookCodexSilentDuringDrain(t *testing.T) {
	cfg, cwd, me := stopHookDirs(t)
	b := peerBus(t, cfg, me) // no status: an ordinary hook would nudge
	if got := codexUnpark(t, cfg, HookInput{Cwd: cwd, Prompt: "go"}, cwd); got != wantNudgeJSON("Agentbus: you have no status; call set_status.") {
		t.Fatalf("before the drain: %q", got)
	}
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ForceDrain(); err != nil {
		t.Fatal(err)
	}
	if !b.DrainSilencesStop(me) {
		t.Fatal("setup: the drain must silence the stop hook")
	}
	if got := codexUnpark(t, cfg, HookInput{Cwd: cwd, Prompt: "go"}, cwd); got != "" {
		t.Fatalf("during the drain: %q", got)
	}
}

func TestUnparkHookCodexSilentWhenBusCannotOpen(t *testing.T) {
	cfg, cwd, _ := nudgeEnv(t, "", "", 0, nil)
	bad := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(bad, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.DataDirectory = filepath.Join(bad, "sub")
	if got := codexUnpark(t, cfg, HookInput{Cwd: cwd, Prompt: "go"}, cwd); got != "" {
		t.Fatalf("stdout %q, want empty", got)
	}
}

// An explicit -as resolves the name without the cwd.
func TestUnparkHookCodexWithAs(t *testing.T) {
	cfg, _, me := nudgeEnv(t, "", "", 0, nil)
	var out bytes.Buffer
	UnparkHookCodex(cfg, me, HookInput{Prompt: "go"}, t.TempDir(), &out, io.Discard)
	if out.String() != wantNudgeJSON("Agentbus: you have no status; call set_status.") {
		t.Fatalf("stdout %q", out.String())
	}
}

// The Codex install replaces the plain Stop and UserPromptSubmit lines with the
// -format codex ones, once per event, and a second install changes nothing.
// Grok, which shares the plain commands, keeps them.
func TestInstallRewritesCodexHooksIdempotently(t *testing.T) {
	home := t.TempDir()
	h := harnessByName(t, "codex")
	writeHookBody(t, home, h, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"agentbus stop-hook"}]}],"UserPromptSubmit":[{"hooks":[{"type":"command","command":"agentbus unpark"}]}]}}`)
	o := initOpts(t, home, &fakeHarness{home: home})
	o.Harness = "codex"
	var out bytes.Buffer
	if err := Install(o, &out); err != nil {
		t.Fatal(err, out.String())
	}
	path := filepath.Join(home, h.hookFile)
	m := readJSON(t, path)
	for event, want := range map[string]string{"Stop": "agentbus stop-hook -format codex", "UserPromptSubmit": "agentbus unpark -format codex"} {
		if got := hookCommands(m, event); len(got) != 1 || got[0] != want {
			t.Fatalf("%s commands = %v, want only %q", event, got, want)
		}
	}
	if !strings.Contains(out.String(), "trust") {
		t.Fatalf("install output must say the hooks need trusting again:\n%s", out.String())
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ageHome(t, home)
	st, _ := os.Stat(path)
	if err := Install(o, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(path)
	st2, _ := os.Stat(path)
	if !bytes.Equal(before, after) || !st.ModTime().Equal(st2.ModTime()) {
		t.Fatalf("second install rewrote hooks.json:\n%s\n---\n%s", before, after)
	}
}

func TestInstallGrokKeepsPlainHooks(t *testing.T) {
	home := t.TempDir()
	h := harnessByName(t, "grok")
	o := initOpts(t, home, &fakeHarness{home: home})
	o.Harness = "grok"
	if err := Install(o, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	m := readJSON(t, filepath.Join(home, h.hookFile))
	for event, want := range map[string]string{"Stop": "agentbus stop-hook", "UserPromptSubmit": "agentbus unpark"} {
		if got := hookCommands(m, event); len(got) != 1 || got[0] != want {
			t.Fatalf("%s commands = %v, want only %q", event, got, want)
		}
	}
}
