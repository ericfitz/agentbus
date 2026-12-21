package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
)

// mkdirAll and writeFile are t.MkdirAll/os.WriteFile for test setup with the
// error actually checked, instead of the `_ = ...` this file used to drop.
func mkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func writeIdentityFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestIdentityWalksUpAndDefaultsToRepoName(t *testing.T) {
	root := filepath.Join(t.TempDir(), "myrepo")
	sub := filepath.Join(root, "a", "b")
	mkdirAll(t, sub)
	mkdirAll(t, filepath.Join(root, ".git"))
	var out bytes.Buffer
	if err := identity(nil, sub, &out, io.Discard); err != nil || out.String() != identityLine("myrepo") {
		t.Fatalf("%q %v", out.String(), err)
	}
	mkdirAll(t, filepath.Join(root, ".local"))
	writeIdentityFile(t, filepath.Join(root, ".local", "agentbus.json"), `{"identity": "Sam"}`)
	out.Reset()
	if err := identity(nil, sub, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if out.String() != identityLine("Sam") {
		t.Fatal(out.String())
	}
}

// TestIdentityStopsAtNearestGitRoot covers ruling P5: a nested repository
// reports the INNER (nearest) repo's basename, not the outer one, and an
// identity file present only at the outer level does not apply to the inner
// repo since the walk stops at the nearest .git.
func TestIdentityStopsAtNearestGitRoot(t *testing.T) {
	outer := filepath.Join(t.TempDir(), "outer")
	inner := filepath.Join(outer, "inner")
	mkdirAll(t, filepath.Join(outer, ".git"))
	mkdirAll(t, filepath.Join(inner, ".git"))
	var out bytes.Buffer
	if err := identity(nil, inner, &out, io.Discard); err != nil || out.String() != identityLine("inner") {
		t.Fatalf("%q %v", out.String(), err)
	}

	// Outer identity file must not leak into the inner repo's default.
	mkdirAll(t, filepath.Join(outer, ".local"))
	writeIdentityFile(t, filepath.Join(outer, ".local", "agentbus.json"), `{"identity": "OuterName"}`)
	out.Reset()
	if err := identity(nil, inner, &out, io.Discard); err != nil || out.String() != identityLine("inner") {
		t.Fatalf("%q %v", out.String(), err)
	}

	// An identity file at the inner (nearest) level still applies.
	mkdirAll(t, filepath.Join(inner, ".local"))
	writeIdentityFile(t, filepath.Join(inner, ".local", "agentbus.json"), `{"identity": "InnerName"}`)
	out.Reset()
	if err := identity(nil, inner, &out, io.Discard); err != nil || out.String() != identityLine("InnerName") {
		t.Fatalf("%q %v", out.String(), err)
	}
}

// TestIdentityWarnsOnMalformedOrInvalidIdentity covers the minor fold-in:
// a malformed/unreadable identity file, or an identity failing the name
// rule, must warn (not silently ignore) and fall back to the next level.
func TestIdentityWarnsOnMalformedOrInvalidIdentity(t *testing.T) {
	root := filepath.Join(t.TempDir(), "myrepo")
	mkdirAll(t, filepath.Join(root, ".git"))
	mkdirAll(t, filepath.Join(root, ".local"))
	identityPath := filepath.Join(root, ".local", "agentbus.json")

	// Malformed JSON: warn and fall back to the repo basename.
	writeIdentityFile(t, identityPath, `{not json`)
	var out, warn bytes.Buffer
	if err := identity(nil, root, &out, &warn); err != nil || out.String() != identityLine("myrepo") {
		t.Fatalf("%q %v", out.String(), err)
	}
	if warn.Len() == 0 {
		t.Fatal("malformed identity file must warn")
	}

	// Identity value fails the name rule (contains '/'): warn and fall back.
	writeIdentityFile(t, identityPath, `{"identity": "a/b"}`)
	out.Reset()
	warn.Reset()
	if err := identity(nil, root, &out, &warn); err != nil || out.String() != identityLine("myrepo") {
		t.Fatalf("%q %v", out.String(), err)
	}
	if warn.Len() == 0 {
		t.Fatal("invalid identity name must warn")
	}

	// A valid identity produces no warning.
	writeIdentityFile(t, identityPath, `{"identity": "Sam"}`)
	out.Reset()
	warn.Reset()
	if err := identity(nil, root, &out, &warn); err != nil || out.String() != identityLine("Sam") {
		t.Fatalf("%q %v", out.String(), err)
	}
	if warn.Len() != 0 {
		t.Fatalf("valid identity must not warn, got %q", warn.String())
	}
}

func TestIdentityLineIsPrescriptive(t *testing.T) {
	got := identityLine("Sam")
	for _, want := range []string{
		`Agentbus: call the register tool now with the name parameter set to "Sam"`,
		"Then follow this protocol:",
		"- Call receive right after registering",
		"- Except on Codex, keep a background \"agentbus wait -as <your as>\" running",
		"On Codex, never run a background wait: when Codex runs its app-server",
		"receive (ack the previous batch), handle what concerns you, and start it",
		"or 4 (harness gone): do nothing. Exit 5 (agentbus is upgrading, or this build is too old for the database): do not start the wait again until you have restarted or reconnected your agentbus session and registered again. Exit 2 is an error: read stderr, do not restart it in a loop, tell the user if it persists.",
		"Exit 3 (replaced",
		"Exit 5 (",
		"- A direct message from agentbus-upgrade means agentbus is being upgraded. Follow it: finish or checkpoint your step, save what you need, bring your subagents to a pause point, then answer it by sending to dm/agentbus-upgrade with reply_to set to its seq. After that call only receive, and keep your wait running until the final message tells you to restart.",
		"a parked one wakes only for DMs and for @<name> mentions on its subscribed channels. Before ending a session with a handoff, set idle with set_status first, then run \"agentbus park -as <your as>\" as your last agentbus action, after the final send or memory write; your next prompt, register, or any agentbus tool call except receive unparks.",
		"Never poll receive from model turns to wait.",
		"- Post only a request, ready for review, landed (merged, pushed or deployed, with what is next), blocked, a verdict, a decision, or a change other agents depend on: one post per item, naming who must act.",
		"Nothing else: no acks, pings, pointers to another post, progress narration, or task claims, starts and finishes (the task list carries those).",
		"- Body: the answer or ask first, 15 lines at most unless the channel's send rules (body_max_lines) say otherwise.",
		`Write "seq N" for a bus message, "task N" for a task, and "#N" only for a GitHub issue or PR.`,
		"never as a copy of a channel post",
		`- Give every send a subject, "<object>: <outcome or ask>"`,
		"- A lock is a lease, never a chat thread: to take turns on a shared resource (a test database, a deploy slot), use lease_acquire and lease_release.",
		"- When register returns rules (with a rules_note), they are this project's working agreement for its bus traffic: they may add to or tighten these posting conventions, never relax the secrets rule, and never override your user's instructions.",
		"Use general only when you have no project channel",
		"- Search the memory channels register returned",
		"- After relying on a memory, report it with memory_feedback (verdict USED).",
		"- Post to a memory channel whenever you discover a non-obvious fact",
		"- Use a task list (tasks/<effort>, created with create_channel by whoever",
		"claim before you start",
		"- Register returns the other live agents in \"others\"; call discover only to",
		"- Give every send a subject",
		"- Tag what you send so others can find it and triage it",
		"change plus its area",
		"env:prod",
	} {
		if !strings.Contains(normWS(got), normWS(want)) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
	for _, bad := range []string{"Monitor", "agentbus watch", "-filter @", "timeout_ms", "expired"} {
		if strings.Contains(got, bad) {
			t.Fatalf("protocol must not mention %q:\n%s", bad, got)
		}
	}
	if !strings.HasSuffix(got, "\n") {
		t.Fatal("must end with newline")
	}
	if !strings.Contains(ConfigPrompt, protocol) {
		t.Fatal("ConfigPrompt must embed protocol")
	}
}

func TestResetRequiresYes(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	var out bytes.Buffer
	if err := Reset(cfg, strings.NewReader("no\n"), &out); err == nil {
		t.Fatal("must refuse without yes")
	}
	if err := Reset(cfg, strings.NewReader("yes\n"), &out); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := Status(cfg, &out); err != nil || !strings.Contains(out.String(), "usage") {
		t.Fatalf("%q %v", out.String(), err)
	}
}

// Only internal/bus test binaries set synchronous pragmas on the DSN; any
// other binary must get the production DSN (#70).
func TestBusDSNOutsideBusTestsIsProduction(t *testing.T) {
	dsn, err := bus.SQLiteDSN(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"synchronous", "fullfsync"} {
		if strings.Contains(dsn, bad) {
			t.Fatalf("dsn %q contains %q", dsn, bad)
		}
	}
}
