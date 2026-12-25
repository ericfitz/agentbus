package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/procs"
)

func TestSubagentHook(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cwd := t.TempDir() // no .git: identity is the directory's basename
	me := filepath.Base(cwd)
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	if _, err := b.Register(me, "", "", false); err != nil {
		t.Fatal(err)
	}
	run := func(in map[string]any) string {
		if _, ok := in["cwd"]; !ok {
			in["cwd"] = cwd
		}
		if _, ok := in["hook_event_name"]; !ok {
			in["hook_event_name"] = "SubagentStart"
		}
		body, _ := json.Marshal(in)
		var out bytes.Buffer
		SubagentHook(cfg, bytes.NewReader(body), &out, io.Discard)
		return out.String()
	}
	context := func(t *testing.T, got string) string {
		t.Helper()
		var res struct {
			H map[string]string `json:"hookSpecificOutput"`
		}
		if err := json.Unmarshal([]byte(got), &res); err != nil || res.H["hookEventName"] != "SubagentStart" {
			t.Fatalf("bad output shape: %q (%v)", got, err)
		}
		return res.H["additionalContext"]
	}

	// The real SubagentStart stdin has no prompt (captured 2026-10-02), so a
	// registered parent always gets the conditional note; the subagent
	// decides from its own prompt whether it applies.
	c := context(t, run(map[string]any{"agent_type": "general-purpose", "agent_id": "afc4f28c9d818fff9"}))
	for _, want := range []string{
		`parent="` + me + `"`, `name="general-purpose-d818fff9"`,
		"If your prompt says to use agentbus",
		"or those your prompt names",
		"using-agentbus skill",
		"Do not start agentbus wait or watch; use receive.",
	} {
		if !strings.Contains(c, want) {
			t.Fatalf("context lacks %q: %s", want, c)
		}
	}
	if len(c) >= 300 {
		t.Fatalf("subagent hook text is %d characters, want under 300: %s", len(c), c)
	}
	// A subagent that was not asked may still read the bus as its parent.
	if strings.Contains(c, "do not call agentbus tools") {
		t.Fatalf("context forbids agentbus tools: %s", c)
	}
	// The agent type is slugged; no type falls back to "subagent".
	if c := context(t, run(map[string]any{"agent_type": "Code Reviewer"})); !strings.Contains(c, `name="code-reviewer-`) {
		t.Fatalf("agent_type name: %s", c)
	}
	if c := context(t, run(map[string]any{})); !strings.Contains(c, `name="subagent-`) {
		t.Fatalf("default name: %s", c)
	}
	// Two subagents of one type get distinct names.
	if a, b := run(map[string]any{"agent_type": "x"}), run(map[string]any{"agent_type": "x"}); a == b {
		t.Fatalf("names must differ: %s", a)
	}
	// SubagentStop ends the row the start hook's name points at, and only it.
	if _, err := b.Register("general-purpose-d818fff9", me, "", true); err != nil {
		t.Fatal(err)
	}
	if out := run(map[string]any{"hook_event_name": "SubagentStop", "agent_type": "general-purpose", "agent_id": "afc4f28c9d818fff9"}); out != "" {
		t.Fatalf("stop hook printed %q", out)
	}
	if live, err := b.SessionLive(me + "/general-purpose-d818fff9"); err != nil || live {
		t.Fatalf("subagent row still live: %v %v", live, err)
	}
	if !b.Owns(me) {
		t.Fatal("the stop hook ended the parent")
	}
	// Parent not registered: silent.
	if got := run(map[string]any{"agent_type": "general-purpose", "cwd": t.TempDir()}); got != "" {
		t.Fatalf("unregistered cwd parent must not inject: %q", got)
	}
	// Bad or empty input: silent.
	for _, in := range []string{"not json", "", "[]"} {
		var out bytes.Buffer
		SubagentHook(cfg, strings.NewReader(in), &out, io.Discard)
		if out.Len() != 0 {
			t.Fatalf("input %q must print nothing: %q", in, out.String())
		}
	}
}

// A payload that resolves to no parent must not query SessionLive.
func TestSubagentHookEmptyParent(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	calls := 0
	origLive, origID := subagentSessionLive, subagentIdentity
	subagentSessionLive = func(b *bus.Bus, name string) (bool, error) {
		calls++
		return origLive(b, name)
	}
	subagentIdentity = func(*bus.Bus, HookInput, procs.Ref, error, string, io.Writer) (string, error) { return "", nil }
	t.Cleanup(func() { subagentSessionLive, subagentIdentity = origLive, origID })
	body, _ := json.Marshal(map[string]any{"cwd": t.TempDir(), "agent_type": "x"})
	var out bytes.Buffer
	SubagentHook(cfg, bytes.NewReader(body), &out, io.Discard)
	if out.Len() != 0 {
		t.Fatalf("want no output: %q", out.String())
	}
	if calls != 0 {
		t.Fatalf("SessionLive called %d times for an empty parent", calls)
	}
}

// Codex's agent_id is a time-ordered thread UUID: subagents spawned together
// share its first characters and still need distinct names.
func TestSubagentNameDistinctForCodexSiblings(t *testing.T) {
	a := subagentName("default", "01a2a0de-b6e4-7ad0-85df-c01e0f68ac46")
	b := subagentName("default", "01a2a0de-c8f0-7920-8111-9ee10f1ddc8a")
	if a != "default-0f68ac46" || b != "default-0f1ddc8a" {
		t.Fatalf("names %q and %q, want the ids' last 8 characters", a, b)
	}
}
