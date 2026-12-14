package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

func TestReadHookInputShapes(t *testing.T) {
	hi, ok := ReadHookInput(strings.NewReader("null"), time.Second)
	if !ok || hi.Cwd != "" || hi.SessionID != "" || hi.WorkspacePaths != nil {
		t.Fatalf("null: %+v %v", hi, ok)
	}
	for _, bad := range []string{`[1]`, `{"session_id":"K1"`, ``, `not json`} {
		if got, ok := ReadHookInput(strings.NewReader(bad), time.Second); ok || got.SessionID != "" {
			t.Errorf("input %q: got %+v %v, want zero and false", bad, got, ok)
		}
	}
	full := `{"cwd":"/x","session_id":"S","source":"resume","agent_type":"a","stop_hook_active":true,"stopHookActive":true,
"hookEventName":"E","conversationId":"C","rootConversationId":"R","terminationReason":"T","workspacePaths":["/w"],
"continuationActive":true,"executionNum":2,"invocationNum":3,"prompt":"P"}`
	got, ok := ReadHookInput(strings.NewReader(full), time.Second)
	want := HookInput{Cwd: "/x", SessionID: "S", Source: "resume", AgentType: "a", StopHookActive: true, StopHookActiveGrok: true,
		HookEventName: "E", ConversationID: "C", RootConversationID: "R", TerminationReason: "T",
		WorkspacePaths: []string{"/w"}, ContinuationActive: true, ExecutionNum: 2, InvocationNum: 3, Prompt: "P"}
	if !ok || got.Cwd != want.Cwd || got.SessionID != want.SessionID || got.Source != want.Source || got.AgentType != want.AgentType ||
		!got.StopHookActive || !got.StopHookActiveGrok || got.HookEventName != "E" || got.ConversationID != "C" ||
		got.RootConversationID != "R" || got.TerminationReason != "T" || len(got.WorkspacePaths) != 1 || got.WorkspacePaths[0] != "/w" ||
		!got.ContinuationActive || got.ExecutionNum != 2 || got.InvocationNum != 3 || got.Prompt != "P" {
		t.Fatalf("full: got %+v want %+v", got, want)
	}
}

// A wrong-typed field keeps the fields that did decode; any other decode
// error still yields the zero value and false.
func TestReadHookInputPartial(t *testing.T) {
	dir := t.TempDir()
	body, _ := json.Marshal(map[string]any{"cwd": dir, "session_id": 5})
	got, ok := ReadHookInput(bytes.NewReader(body), time.Second)
	if !ok || got.Cwd != dir || got.SessionID != "" || !got.Partial {
		t.Errorf("wrong-typed session_id: got %+v %v, want cwd %q, true and Partial", got, ok, dir)
	}
	if got, ok := ReadHookInput(strings.NewReader(`{"cwd":"/x","workspacePaths":"x"}`), time.Second); !ok || got.Cwd != "/x" || got.WorkspacePaths != nil || !got.Partial {
		t.Errorf("nested wrong type: got %+v %v, want cwd kept, no paths, true and Partial", got, ok)
	}
	if got, ok := ReadHookInput(strings.NewReader(`5`), time.Second); ok || got.Partial {
		t.Errorf("scalar: got %+v %v, want zero and false", got, ok)
	}
	if got, ok := ReadHookInput(strings.NewReader(`{"cwd":`), time.Second); ok || got.Cwd != "" {
		t.Errorf("truncated: got %+v %v, want zero and false", got, ok)
	}
}

// The cwd field the unpark hook relies on: read when present, empty (never
// invented) when missing or wrong-typed, with a wrong type flagged Partial.
func TestReadHookInputCwd(t *testing.T) {
	cwd := t.TempDir()
	in, _ := json.Marshal(map[string]any{"cwd": cwd, "prompt": "hi", "hook_event_name": "UserPromptSubmit"})
	if got, ok := ReadHookInput(bytes.NewReader(in), time.Second); !ok || got.Cwd != cwd || got.Partial {
		t.Fatalf("got %+v %v, want cwd %q", got, ok, cwd)
	}
	for bad, partial := range map[string]bool{`{"cwd":5}`: true, `{}`: false} {
		got, _ := ReadHookInput(strings.NewReader(bad), time.Second)
		if got.Cwd != "" || got.Partial != partial {
			t.Errorf("input %q: got cwd %q Partial %v, want empty and Partial %v", bad, got.Cwd, got.Partial, partial)
		}
	}
	for _, bad := range []string{"", "not json"} {
		if got, ok := ReadHookInput(strings.NewReader(bad), time.Second); ok || got.Cwd != "" {
			t.Errorf("input %q: got %+v %v, want zero and false", bad, got, ok)
		}
	}
}

func TestReadHookInputDoesNotHangWithoutInput(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(); _ = w.Close() })
	start := time.Now()
	if _, ok := ReadHookInput(r, 100*time.Millisecond); ok || time.Since(start) > 2*time.Second {
		t.Fatalf("ok=%v after %v; want false within the timeout", ok, time.Since(start))
	}
}

func TestStdinHookInputSkipsTerminal(t *testing.T) {
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, ok := StdinHookInput(f); ok {
		t.Fatal("a character device must be skipped")
	}
}

// Every unusable stdin shape leaves IdentityHook on today's keyless output.
func TestIdentityHookWithUnusableInputIsKeyless(t *testing.T) {
	cfg, cwd, _, _, _ := twoSessions(t)
	setHarness(t, procRefNone, errGoneForTest)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(); _ = w.Close() })
	for name, in := range map[string]io.Reader{
		"array": strings.NewReader(`[1]`), "badtype": strings.NewReader(`{"session_id":5}`),
		"truncated": strings.NewReader(`{"session_id":"K1"`), "never": r,
	} {
		hi, _ := ReadHookInput(in, 100*time.Millisecond)
		var out bytes.Buffer
		if err := IdentityHook(&cfg, hi, cwd, &out, io.Discard); err != nil {
			t.Fatal(err)
		}
		if want := identityLine(baseOf(cwd)); out.String() != want {
			t.Errorf("%s: got %q want %q", name, out.String(), want)
		}
		if n := handoffCount(t, cfg); n != 0 {
			t.Errorf("%s: %d handoffs written", name, n)
		}
	}
}

// A non-string transcriptPath or artifactDirectoryPath is ignored (absent),
// not Partial: Partial makes the Antigravity adapters reject the whole event.
func TestReadHookInputNonStringPathsAreIgnored(t *testing.T) {
	for _, in := range []string{
		`{"cwd":"/x","transcriptPath":5,"artifactDirectoryPath":{"a":1}}`,
		`{"cwd":"/x","transcriptPath":null,"artifactDirectoryPath":["/u/.gemini/antigravity/t"]}`,
	} {
		got, ok := ReadHookInput(strings.NewReader(in), time.Second)
		if !ok || got.Partial || got.Cwd != "/x" || got.TranscriptPath != "" || got.ArtifactDirectoryPath != "" {
			t.Errorf("input %s: got %+v %v, want ok, not Partial, cwd kept and no paths", in, got, ok)
		}
	}
	// A wrong-typed field elsewhere is still Partial, and a string path decodes.
	got, _ := ReadHookInput(strings.NewReader(`{"transcriptPath":5,"session_id":5,"artifactDirectoryPath":"/a"}`), time.Second)
	if !got.Partial || got.ArtifactDirectoryPath != "/a" {
		t.Errorf("mixed: got %+v, want Partial and the string path kept", got)
	}
}
