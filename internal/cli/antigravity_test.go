package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/procs"
)

const (
	agySubject = "TOPSECRET-SUBJECT"
	agyBody    = "TOPSECRET-BODY"
)

// agyEnv is a bus holding keyed session repo-a bound to ROOT and one unread
// DM whose subject and body must never reach any output.
type agyEnv struct {
	cfg config.Config
	b   *bus.Bus
}

func newAgyEnv(t *testing.T) agyEnv {
	t.Helper()
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	keyedReg(t, b, "repo-a", "ROOT", false)
	if _, err := b.SetStatus("repo-a", "idle", "waiting", ""); err != nil { // idle: no nudge
		t.Fatal(err)
	}
	sam := peerBus(t, cfg, "Sam")
	if _, err := sam.Send("Sam", bus.SendInput{Channel: bus.DMChannel("repo-a"), Subject: agySubject, Content: agyBody}); err != nil {
		t.Fatal(err)
	}
	return agyEnv{cfg, b}
}

func noLeak(t *testing.T, bufs ...*bytes.Buffer) {
	t.Helper()
	for _, b := range bufs {
		if strings.Contains(b.String(), agySubject) || strings.Contains(b.String(), agyBody) {
			t.Fatalf("message content leaked: %q", b.String())
		}
	}
}

func TestStopHookAntigravity(t *testing.T) {
	e := newAgyEnv(t)
	base := HookInput{HookEventName: "Stop", ConversationID: "ROOT", RootConversationID: "ROOT", TerminationReason: "NO_TOOL_CALL"}
	run := func(mut func(*HookInput), ok bool) (string, string) {
		hi := base
		mut(&hi)
		var out, warn bytes.Buffer
		StopHookAntigravity(e.cfg, hi, ok, &out, &warn)
		noLeak(t, &out, &warn)
		return out.String(), warn.String()
	}
	empties := map[string]func(*HookInput){
		"second stop":   func(h *HookInput) { h.ExecutionNum = 1 },
		"continuation":  func(h *HookInput) { h.ContinuationActive = true },
		"user canceled": func(h *HookInput) { h.TerminationReason = "USER_CANCELED" },
		"subagent":      func(h *HookInput) { h.ConversationID = "SUB" },
		"unknown root":  func(h *HookInput) { h.ConversationID, h.RootConversationID = "NOPE", "NOPE" },
		"wrong event":   func(h *HookInput) { h.HookEventName = "PreInvocation" },
		"missing ids":   func(h *HookInput) { h.ConversationID, h.RootConversationID = "", "" },
		"missing root":  func(h *HookInput) { h.RootConversationID = "" },
		"invalid root":  func(h *HookInput) { h.ConversationID, h.RootConversationID = "a b", "a b" },
	}
	for name, mut := range empties {
		if out, _ := run(mut, true); out != "" {
			t.Errorf("%s: stdout %q, want empty", name, out)
		}
	}
	if out, _ := run(func(*HookInput) {}, false); out != "" {
		t.Errorf("ok=false: stdout %q, want empty", out)
	}
	for _, tr := range []string{"NO_TOOL_CALL", ""} {
		out, _ := run(func(h *HookInput) { h.TerminationReason = tr }, true)
		var got map[string]string
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("termination %q: stdout %q: %v", tr, out, err)
		}
		if len(got) != 2 || got["decision"] != "continue" || !strings.Contains(got["reason"], "for repo-a. ") {
			t.Errorf("termination %q: got %v", tr, got)
		}
	}
	// Shared wake text: the reason is the text the other harnesses block with.
	out, _ := run(func(*HookInput) {}, true)
	if !strings.Contains(out, "agentbus wait -as repo-a") {
		t.Errorf("reason lacks the shared wake text: %q", out)
	}
}

// The Antigravity reason carries the count and the wake text, no channel names
// (spec 4.3); the other harnesses keep them (TestStopHookReasonKeepsChannels).
func TestAntigravityStopReasonHasNoChannels(t *testing.T) {
	e := newAgyEnv(t)
	var out, warn bytes.Buffer
	StopHookAntigravity(e.cfg, HookInput{HookEventName: "Stop", ConversationID: "ROOT", RootConversationID: "ROOT", TerminationReason: "NO_TOOL_CALL"}, true, &out, &warn)
	var got map[string]string
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("stdout %q: %v", out.String(), err)
	}
	r := got["reason"]
	if !strings.HasPrefix(r, "Agentbus: 1 new message(s) for repo-a. Call receive ") {
		t.Errorf("reason = %q, want the count and receive", r)
	}
	if strings.Contains(r, "dm/") || strings.Contains(r, "for repo-a on ") {
		t.Errorf("reason names a channel: %q", r)
	}
}

// With no unread message and a status nudge due, the reason is the nudge
// alone: no count, no wake text.
func TestAntigravityStopNudgeOnly(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	keyedReg(t, b, "repo-a", "ROOT", false) // no status: the nudge is due
	var out, warn bytes.Buffer
	StopHookAntigravity(cfg, HookInput{HookEventName: "Stop", ConversationID: "ROOT", RootConversationID: "ROOT", TerminationReason: "NO_TOOL_CALL"}, true, &out, &warn)
	var got map[string]string
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("stdout %q: %v", out.String(), err)
	}
	if want := "Agentbus: you have no status; call set_status."; got["decision"] != "continue" || got["reason"] != want {
		t.Errorf("got %v, want the continue envelope with reason %q", got, want)
	}
}

// A Stop whose executionNum has the wrong type is rejected, not read as 0.
func TestAntigravityStopRejectsPartialInput(t *testing.T) {
	e := newAgyEnv(t)
	in := `{"hookEventName":"Stop","conversationId":"ROOT","rootConversationId":"ROOT","terminationReason":"NO_TOOL_CALL","executionNum":"1"}`
	hi, ok := ReadHookInput(strings.NewReader(in), time.Second)
	if !ok || !hi.Partial {
		t.Fatalf("setup: %+v %v", hi, ok)
	}
	var out, warn bytes.Buffer
	StopHookAntigravity(e.cfg, hi, ok, &out, &warn)
	if out.Len() != 0 {
		t.Errorf("stdout %q, want empty", out.String())
	}
}

// executionNum is "0 on the first stop": any other value, negative too, is
// not a first stop.
func TestAntigravityStopNegativeExecutionNum(t *testing.T) {
	e := newAgyEnv(t)
	var out, warn bytes.Buffer
	StopHookAntigravity(e.cfg, HookInput{HookEventName: "Stop", ConversationID: "ROOT", RootConversationID: "ROOT", TerminationReason: "NO_TOOL_CALL", ExecutionNum: -1}, true, &out, &warn)
	if out.Len() != 0 {
		t.Errorf("stdout %q, want empty", out.String())
	}
}

// A cwd that does not exist falls back to workspacePaths[0].
func TestAntigravityCwdFallback(t *testing.T) {
	e := newAgyEnv(t)
	root := t.TempDir()
	wantRoot, _ := filepath.EvalSymlinks(root)
	gone := filepath.Join(t.TempDir(), "gone")
	hi := HookInput{HookEventName: "SessionStart", ConversationID: "ROOT3", RootConversationID: "ROOT3", Cwd: gone, WorkspacePaths: []string{root}}
	var out, warn bytes.Buffer
	IdentityAntigravity(&e.cfg, hi, true, &out, &warn)
	h, found, err := e.b.HookHandoffFor("ROOT3")
	if err != nil || !found {
		t.Fatalf("handoff found=%v err=%v out=%q warn=%q", found, err, out.String(), warn.String())
	}
	if h.AuthorizedRoot != wantRoot {
		t.Errorf("AuthorizedRoot = %q, want %q", h.AuthorizedRoot, wantRoot)
	}
}

func TestIdentityAntigravity(t *testing.T) {
	e := newAgyEnv(t)
	root := t.TempDir()
	sub := filepath.Join(root, "pkg")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	wantRoot, _ := filepath.EvalSymlinks(root)
	base := HookInput{HookEventName: "SessionStart", ConversationID: "ROOT2", RootConversationID: "ROOT2", Cwd: sub, WorkspacePaths: []string{root}}
	run := func(mut func(*HookInput), ok bool) string {
		hi := base
		mut(&hi)
		var out, warn bytes.Buffer
		IdentityAntigravity(&e.cfg, hi, ok, &out, &warn)
		noLeak(t, &out, &warn)
		return out.String()
	}
	handoff := func(key string) (bus.HookHandoff, bool) {
		h, found, err := e.b.HookHandoffFor(key)
		if err != nil {
			t.Fatal(err)
		}
		return h, found
	}
	type envelope struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
	}
	text := func(out string) string {
		var env envelope
		dec := json.NewDecoder(strings.NewReader(out))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&env); err != nil || len(env.InjectSteps) != 1 {
			t.Fatalf("stdout %q: %v", out, err)
		}
		return env.InjectSteps[0].SystemMessage.SystemMessage
	}

	// Nothing to do: no output, no handoff.
	for name, c := range map[string]struct {
		mut func(*HookInput)
		ok  bool
	}{
		"wrong event":         {func(h *HookInput) { h.HookEventName = "Stop" }, true},
		"invalid root":        {func(h *HookInput) { h.ConversationID, h.RootConversationID = "a b", "a b" }, true},
		"missing directory":   {func(h *HookInput) { h.Cwd, h.WorkspacePaths = filepath.Join(root, "gone"), nil }, true},
		"partial input":       {func(h *HookInput) { h.Partial = true }, true},
		"no directory at all": {func(h *HookInput) { h.Cwd, h.WorkspacePaths = "", nil }, true},
		"ok false":            {func(*HookInput) {}, false},
		"unknown-root subagent": {func(h *HookInput) {
			h.ConversationID, h.RootConversationID = "SUB", "NOPE"
		}, true},
	} {
		if out := run(c.mut, c.ok); out != "" {
			t.Errorf("%s: stdout %q, want empty", name, out)
		}
	}
	for _, k := range []string{"ROOT2", "NOPE", "SUB", "a b"} {
		if _, found := handoff(k); found {
			t.Fatalf("a rejected input left a handoff for %q", k)
		}
	}

	// Top-level with cwd inside workspacePaths[0].
	out := run(func(*HookInput) {}, true)
	h, found := handoff("ROOT2")
	if !found || h.AuthorizedRoot != wantRoot {
		t.Fatalf("handoff = %+v, %v; want root %q", h, found, wantRoot)
	}
	if want := identityLineKeyed(h.SuggestedName, "ROOT2"); text(out) != want {
		t.Errorf("instruction %q, want %q", text(out), want)
	}
	if want := `{"injectSteps":[{"systemMessage":{"systemMessage":` + jsonString(t, text(out)) + `}}]}`; out != want {
		t.Errorf("envelope %q, want %q", out, want)
	}

	// cwd empty: workspacePaths[0] alone binds.
	out = run(func(h *HookInput) { h.ConversationID, h.RootConversationID, h.Cwd = "ROOT3", "ROOT3", "" }, true)
	if h3, found := handoff("ROOT3"); !found || h3.AuthorizedRoot != wantRoot || out == "" {
		t.Errorf("cwd-less bind: handoff %+v %v, out %q", h3, found, out)
	}

	// Subagent of a live root: note naming the parent, no handoff.
	out = run(func(h *HookInput) { h.ConversationID, h.RootConversationID = "SUB", "ROOT" }, true)
	m := regexp.MustCompile(`name="(subagent-[0-9a-f]{4})"`).FindStringSubmatch(text(out))
	if m == nil || text(out) != subagentNote("repo-a", m[1]) {
		t.Errorf("subagent note %q", text(out))
	}
	if _, found := handoff("SUB"); found {
		t.Error("a subagent wrote a handoff")
	}
	if _, found := handoff("ROOT"); found {
		t.Error("a subagent wrote a handoff for its root")
	}
}

func jsonString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestUnparkAntigravity(t *testing.T) {
	e := newAgyEnv(t)
	base := HookInput{HookEventName: "PreInvocation", ConversationID: "ROOT", RootConversationID: "ROOT"}
	for name, c := range map[string]struct {
		mut      func(*HookInput)
		ok       bool
		unparked bool
	}{
		"first invocation": {func(*HookInput) {}, true, true},
		"later invocation": {func(h *HookInput) { h.InvocationNum = 2 }, true, false},
		"subagent":         {func(h *HookInput) { h.ConversationID = "SUB" }, true, false},
		"unknown root":     {func(h *HookInput) { h.ConversationID, h.RootConversationID = "NOPE", "NOPE" }, true, false},
		"wrong event":      {func(h *HookInput) { h.HookEventName = "Stop" }, true, false},
		"invalid ids":      {func(h *HookInput) { h.ConversationID, h.RootConversationID = "a b", "a b" }, true, false},
		"ok false":         {func(*HookInput) {}, false, false},
	} {
		if err := e.b.Park("repo-a"); err != nil {
			t.Fatal(err)
		}
		hi := base
		c.mut(&hi)
		UnparkAntigravity(e.cfg, hi, c.ok)
		if got := !e.b.Parked("repo-a"); got != c.unparked {
			t.Errorf("%s: unparked = %v, want %v", name, got, c.unparked)
		}
	}
}

func TestAntigravitySessionStartDuringDrain(t *testing.T) {
	e := newAgyEnv(t)
	setHarness(t, procs.Ref{Pid: 999, Start: 9}, nil)
	if _, _, err := e.b.StartDrain("1"); err != nil { // repo-a is a participant that never replies
		t.Fatal(err)
	}
	root := t.TempDir()
	run := func(id string) string {
		var out, warn bytes.Buffer
		IdentityAntigravity(&e.cfg, HookInput{HookEventName: "SessionStart", ConversationID: id, RootConversationID: id, Cwd: root, WorkspacePaths: []string{root}}, true, &out, &warn)
		return out.String()
	}
	want := `{"injectSteps":[{"systemMessage":{"systemMessage":` + jsonString(t, upgradeHookLine) + `}}]}`
	if got := run("ROOTNEW"); got != want {
		t.Fatalf("unknown key: %q, want %q", got, want)
	}
	if _, found, err := e.b.HookHandoffFor("ROOTNEW"); err != nil || found {
		t.Fatalf("handoff written during a drain: %v %v", found, err)
	}
	if got := run("ROOT"); got == want || got == "" {
		t.Fatalf("a participant's own key got %q", got)
	}
	if _, found, _ := e.b.HookHandoffFor("ROOT"); !found {
		t.Fatal("no handoff for the participant's key")
	}
}

func TestAntigravityStopDuringDrain(t *testing.T) {
	e := newAgyEnv(t)
	hi := HookInput{HookEventName: "Stop", ConversationID: "ROOT", RootConversationID: "ROOT", TerminationReason: "NO_TOOL_CALL"}
	run := func() string {
		var out, warn bytes.Buffer
		StopHookAntigravity(e.cfg, hi, true, &out, &warn)
		noLeak(t, &out, &warn)
		return out.String()
	}
	sam := peerBus(t, e.cfg, "Sam2") // registers before the drain: nobody can during it
	if _, _, err := e.b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if got := run(); !strings.Contains(got, `"decision":"continue"`) {
		t.Fatalf("not ready: %q", got)
	}
	if _, err := e.b.Receive("repo-a", bus.ReceiveInput{}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.b.Send("repo-a", bus.SendInput{Channel: bus.DMChannel(bus.CoordinatorName), Content: "ready"}); err != nil {
		t.Fatal(err)
	}
	if _, err := sam.Send("Sam2", bus.SendInput{Channel: bus.DMChannel("repo-a"), Subject: agySubject, Content: agyBody}); err != nil {
		t.Fatal(err)
	}
	if got := run(); got != "" {
		t.Fatalf("ready: %q", got)
	}
	if _, err := e.b.ForceDrain(); err != nil {
		t.Fatal(err)
	}
	if got := run(); got != "" {
		t.Fatalf("final: %q", got)
	}
}

func TestIdentityAntigravityHandoffSourceByProduct(t *testing.T) {
	e := newAgyEnv(t)
	root := t.TempDir()
	rec := agyPayload(t, "session-start-cli.json")
	recDesktop := agyPayload(t, "session-start-desktop.json")
	recNoFolder := agyPayload(t, "session-start-ide-no-folder.json")
	const (
		desktop = "/u/.gemini/antigravity/transcript.jsonl"
		ide     = "/u/.gemini/antigravity-ide/artifacts"
	)
	cases := []struct {
		name string
		mut  func(*HookInput)
		want string
	}{
		{"desktop", func(h *HookInput) { h.TranscriptPath, h.ArtifactDirectoryPath = desktop, desktop }, "startup"},
		{"ide", func(h *HookInput) { h.TranscriptPath, h.ArtifactDirectoryPath = ide, ide }, "startup"},
		{"recorded desktop payload", func(h *HookInput) {
			h.TranscriptPath, h.ArtifactDirectoryPath = recDesktop.TranscriptPath, recDesktop.ArtifactDirectoryPath
		}, "startup"},
		{"recorded IDE payload with no folder open", func(h *HookInput) {
			h.TranscriptPath, h.ArtifactDirectoryPath = recNoFolder.TranscriptPath, recNoFolder.ArtifactDirectoryPath
		}, "startup"},
		{"recorded cli payload", func(h *HookInput) {
			h.TranscriptPath, h.ArtifactDirectoryPath = rec.TranscriptPath, rec.ArtifactDirectoryPath
		}, ""},
		{"no paths", func(*HookInput) {}, ""},
		{"non-string paths are ignored, not rejected", func(h *HookInput) {
			in, ok := ReadHookInput(strings.NewReader(`{"transcriptPath":5,"artifactDirectoryPath":7}`), time.Second)
			if !ok {
				t.Fatal("input not read")
			}
			h.TranscriptPath, h.ArtifactDirectoryPath, h.Partial = in.TranscriptPath, in.ArtifactDirectoryPath, in.Partial
		}, ""},
		{"desktop with the harness's own source", func(h *HookInput) {
			h.TranscriptPath, h.ArtifactDirectoryPath, h.Source = desktop, desktop, "clear"
		}, "clear"},
		{"desktop with an unknown source", func(h *HookInput) {
			h.TranscriptPath, h.ArtifactDirectoryPath, h.Source = desktop, desktop, "new"
		}, "startup"},
		{"cli with an unknown source", func(h *HookInput) {
			h.TranscriptPath, h.ArtifactDirectoryPath, h.Source = rec.TranscriptPath, rec.ArtifactDirectoryPath, "new"
		}, ""},
	}
	for i, tc := range cases {
		key := "PROD" + string(rune('A'+i))
		hi := HookInput{HookEventName: "SessionStart", ConversationID: key, RootConversationID: key, Cwd: root, WorkspacePaths: []string{root}}
		tc.mut(&hi)
		var out, warn bytes.Buffer
		IdentityAntigravity(&e.cfg, hi, true, &out, &warn)
		h, found, err := e.b.HookHandoffFor(key)
		if err != nil || !found {
			t.Fatalf("%s: handoff found=%v err=%v warn=%q", tc.name, found, err, warn.String())
		}
		if h.Source != tc.want {
			t.Errorf("%s: handoff source = %q, want %q", tc.name, h.Source, tc.want)
		}
	}
}

// Ruling 9 (#85): the Antigravity adapter injects nothing when the drain check
// fails, and writes no handoff; the error goes to stderr.
func TestIdentityAntigravityDrainCheckFailureInjectsNothing(t *testing.T) {
	setHarness(t, procs.Ref{Pid: 300, Start: 3}, nil)
	cfg, cwd, _, _, b := twoSessions(t)
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	bogusDrainPhase(t, cfg)
	hi := HookInput{HookEventName: "SessionStart", ConversationID: "ROOT", RootConversationID: "ROOT", Cwd: cwd, Source: "startup"}
	var out, warn bytes.Buffer
	IdentityAntigravity(&cfg, hi, true, &out, &warn)
	if out.Len() != 0 {
		t.Errorf("stdout %q, want empty", out.String())
	}
	if !strings.Contains(warn.String(), "unknown upgrade drain phase") {
		t.Errorf("warn %q must carry the unknown-phase error", warn.String())
	}
	if n := handoffCount(t, cfg); n != 0 {
		t.Errorf("%d handoffs", n)
	}
}
