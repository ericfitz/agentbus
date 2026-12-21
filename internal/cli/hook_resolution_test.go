package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/procs"
)

func sendDM(t *testing.T, cfg config.Config, to string) {
	t.Helper()
	sam := peerBus(t, cfg, "Sam")
	if _, err := sam.Send("Sam", bus.SendInput{Channel: bus.DMChannel(to), Content: "hi"}); err != nil {
		t.Fatal(err)
	}
}

// fallbackEnv is twoSessions with this process's harness being first's.
func fallbackEnv(t *testing.T) (cfg config.Config, cwd, first string) {
	t.Helper()
	cfg, cwd, first, _, _ = twoSessions(t)
	cfg.StatusStaleMinutes = 0
	setHarness(t, procs.Ref{Pid: 100, Start: 1}, nil)
	return cfg, cwd, first
}

// The harness-PID fallback borrows only keyless rows (spec 3.5).
func TestHookFallbackOnlyBorrowsKeylessRows(t *testing.T) {
	t.Run("stop", func(t *testing.T) {
		cfg, cwd, first := fallbackEnv(t)
		sendDM(t, cfg, first)
		in := map[string]any{"session_id": "UNKNOWN"}
		if r := reasonOf(t, runHook(cfg, cwd, in)); !strings.Contains(r, "dm/"+first) {
			t.Fatalf("keyless: %q", r)
		}
		keyRow(t, cfg, first, "K1")
		if got := runHook(cfg, cwd, in); got != "" {
			t.Fatalf("keyed row borrowed: %q", got)
		}
		if r := reasonOf(t, runHook(cfg, cwd, map[string]any{"session_id": "K1"})); !strings.Contains(r, "dm/"+first) {
			t.Fatalf("by key: %q", r)
		}
	})
	t.Run("unpark", func(t *testing.T) {
		cfg, cwd, first := fallbackEnv(t)
		b := peerBus(t, cfg, "Pat")
		if err := b.Park(first); err != nil {
			t.Fatal(err)
		}
		run := func(key string) bool {
			UnparkHook(cfg, "", HookInput{Cwd: cwd, SessionID: key}, cwd, io.Discard)
			parked := b.Parked(first)
			if !parked {
				if err := b.Park(first); err != nil {
					t.Fatal(err)
				}
			}
			return parked
		}
		if run("UNKNOWN") {
			t.Fatal("keyless row should unpark")
		}
		keyRow(t, cfg, first, "K1")
		if !run("UNKNOWN") {
			t.Fatal("keyed row borrowed")
		}
		if run("K1") {
			t.Fatal("by key should unpark")
		}
	})
	t.Run("subagent", func(t *testing.T) {
		cfg, cwd, first := fallbackEnv(t)
		run := func(key string) string {
			body, _ := json.Marshal(map[string]any{"cwd": cwd, "agent_type": "x", "session_id": key, "hook_event_name": "SubagentStart"})
			var out bytes.Buffer
			SubagentHook(cfg, bytes.NewReader(body), &out, io.Discard)
			return out.String()
		}
		want := `parent=\"` + first + `\"`
		if got := run("UNKNOWN"); !strings.Contains(got, want) {
			t.Fatalf("keyless: %q", got)
		}
		keyRow(t, cfg, first, "K1")
		if got := run("UNKNOWN"); got != "" {
			t.Fatalf("keyed row borrowed: %q", got)
		}
		if got := run("K1"); !strings.Contains(got, want) {
			t.Fatalf("by key: %q", got)
		}
	})
}

// Hook diagnostics never carry stdin.
func TestHookDiagnosticsOmitStdin(t *testing.T) {
	cfg := config.Default()
	f := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.DataDirectory = filepath.Join(f, "sub") // not creatable
	const marker = "SECRET-SUBJECT"
	body := `{"cwd":"` + marker + `","session_id":"` + marker + `","marker":"` + marker + `"}`
	var warn bytes.Buffer
	StopHook(cfg, strings.NewReader(body), io.Discard, &warn)
	SubagentHook(cfg, strings.NewReader(body), io.Discard, &warn)
	if err := IdentityHook(&cfg, HookInput{Cwd: marker, SessionID: marker}, t.TempDir(), io.Discard, &warn); err != nil {
		t.Fatal(err)
	}
	if warn.Len() == 0 {
		t.Fatal("expected a diagnostic from the unopenable bus")
	}
	if strings.Contains(warn.String(), marker) {
		t.Fatalf("diagnostics leaked stdin: %q", warn.String())
	}
}

// ADR 0035 ruling 5 and decision 10 (Grok Build): a valid session_id with no
// row of its own still resolves to the harness's keyless row, never to its
// keyed one.
func TestHookSessionIdentityKeepsKeylessFallback(t *testing.T) {
	cfg, cwd, first := fallbackEnv(t)
	b := peerBus(t, cfg, "Pat")
	hi := HookInput{Cwd: cwd, SessionID: "NOROW"}
	h, herr := findHarness()
	if got, _ := hookSessionIdentity(b, hi, h, herr, cwd, io.Discard); got != first {
		t.Fatalf("keyless row: got %q, want %q", got, first)
	}
	keyRow(t, cfg, first, "K1")
	if got, _ := hookSessionIdentity(b, hi, h, herr, cwd, io.Discard); got != "" {
		t.Fatalf("keyed row: got %q, want empty", got)
	}
}

// #98: a person types into a resumed Codex thread before its agent registers
// again. The thread's own row has lapsed; its session_bindings row still names
// it. The hook's harness is the Codex daemon, which another keyed agent also
// holds. The hook must resolve the bound name, so UnparkHook records the human
// turn for it (and the closed-thread waker's headless count can restart).
func TestHookSessionIdentityUsesBindingOfLapsedKey(t *testing.T) {
	cfg, cwd, first := fallbackEnv(t) // first: live, on this process's harness
	keyRow(t, cfg, first, "K2")       // ... and keyed, like a second Codex agent
	const bound = "resumed"
	if _, err := openRaw(t, cfg).Exec(`INSERT INTO session_bindings(session_key,sender,owner,binding_epoch,updated_at) VALUES('K1',?,'o',1,1)`, bound); err != nil {
		t.Fatal(err)
	}
	b := peerOpen(t, cfg)
	hi := HookInput{Cwd: cwd, SessionID: "K1", Prompt: "a person typed this"}
	h, herr := findHarness()
	if got, _ := hookSessionIdentity(b, hi, h, herr, cwd, io.Discard); got != bound {
		t.Fatalf("hookSessionIdentity = %q, want the bound name %q", got, bound)
	}
	UnparkHook(cfg, "", hi, cwd, io.Discard)
	if _, ok := b.TakeHumanTurnAt(bound); !ok {
		t.Fatalf("no human-turn marker for %q", bound)
	}
	if _, ok := b.TakeHumanTurnAt(first); ok {
		t.Fatalf("human-turn marker went to the daemon's other agent %q", first)
	}
}

// A binding whose name a live session holds under another key is not the
// hook's: the bound name is used only while no live row holds it.
func TestHookSessionIdentitySkipsBindingHeldElsewhere(t *testing.T) {
	cfg, cwd, first := fallbackEnv(t)
	keyRow(t, cfg, first, "K2")
	if _, err := openRaw(t, cfg).Exec(`INSERT INTO session_bindings(session_key,sender,owner,binding_epoch,updated_at) VALUES('K1',?,'o',1,1)`, first); err != nil {
		t.Fatal(err)
	}
	b := peerOpen(t, cfg)
	h, herr := findHarness()
	if got, _ := hookSessionIdentity(b, HookInput{Cwd: cwd, SessionID: "K1"}, h, herr, cwd, io.Discard); got != "" {
		t.Fatalf("hookSessionIdentity = %q, want empty", got)
	}
}

// #98's related risk: when the daemon's other agent is keyless, the harness
// lookup would hand the hook that agent's name. The binding comes first.
func TestHookSessionIdentityBindingBeatsKeylessNeighbor(t *testing.T) {
	cfg, cwd, first := fallbackEnv(t) // first: live, keyless, on this process's harness
	const bound = "resumed"
	if _, err := openRaw(t, cfg).Exec(`INSERT INTO session_bindings(session_key,sender,owner,binding_epoch,updated_at) VALUES('K1',?,'o',1,1)`, bound); err != nil {
		t.Fatal(err)
	}
	b := peerOpen(t, cfg)
	hi := HookInput{Cwd: cwd, SessionID: "K1", Prompt: "a person typed this"}
	h, herr := findHarness()
	if got, _ := hookSessionIdentity(b, hi, h, herr, cwd, io.Discard); got != bound {
		t.Fatalf("hookSessionIdentity = %q, want %q (not the keyless neighbor %q)", got, bound, first)
	}
}

// The stop hook of a resumed session that has not registered again reports
// the bound name's waiting direct messages, as the cwd fallback already did
// for a cwd-named session; receive restores the lapsed row.
func TestStopHookReportsBoundNameOfLapsedKey(t *testing.T) {
	cfg, cwd, first := fallbackEnv(t)
	keyRow(t, cfg, first, "K2")
	const bound = "resumed"
	peerBus(t, cfg, bound)
	sendDM(t, cfg, bound)
	raw := openRaw(t, cfg)
	if _, err := raw.Exec(`DELETE FROM sessions WHERE sender=?`, bound); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO session_bindings(session_key,sender,owner,binding_epoch,updated_at) VALUES('K1',?,'o',1,1)`, bound); err != nil {
		t.Fatal(err)
	}
	if r := reasonOf(t, runHook(cfg, cwd, map[string]any{"session_id": "K1"})); !strings.Contains(r, "dm/"+bound) {
		t.Fatalf("stop hook reason = %q, want dm/%s", r, bound)
	}
}
