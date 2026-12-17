package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// lapseRepoA drops repo-a's session row while session_bindings keeps naming
// it for ROOT, as after a resumed Antigravity conversation.
func lapseRepoA(t *testing.T, e agyEnv) {
	t.Helper()
	raw := openRaw(t, e.cfg)
	if _, err := raw.Exec(`DELETE FROM sessions WHERE sender='repo-a'`); err != nil {
		t.Fatal(err)
	}
	var n int // registration already bound ROOT to repo-a
	if err := raw.QueryRow(`SELECT count(*) FROM session_bindings WHERE session_key='ROOT' AND sender='repo-a'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("binding rows = %d, err %v", n, err)
	}
}

// holdRepoA gives another live session the bound name repo-a.
func holdRepoA(t *testing.T, e agyEnv) {
	t.Helper()
	peerBus(t, e.cfg, "repo-a")
}

// #99: the first invocation of a resumed conversation whose row has lapsed
// unparks the name session_bindings records for its key.
func TestUnparkAntigravityLapsedKey(t *testing.T) {
	base := HookInput{HookEventName: "PreInvocation", ConversationID: "ROOT", RootConversationID: "ROOT"}
	for name, c := range map[string]struct {
		mut      func(*HookInput)
		held     bool // another live session holds the bound name
		unparked bool
	}{
		"first invocation":      {func(*HookInput) {}, false, true},
		"name held by neighbor": {func(*HookInput) {}, true, false},
		"later invocation":      {func(h *HookInput) { h.InvocationNum = 2 }, false, false},
		"subagent":              {func(h *HookInput) { h.ConversationID = "SUB" }, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAgyEnv(t)
			lapseRepoA(t, e)
			if c.held {
				holdRepoA(t, e)
			}
			if err := e.b.Park("repo-a"); err != nil {
				t.Fatal(err)
			}
			hi := base
			c.mut(&hi)
			UnparkAntigravity(e.cfg, hi, true)
			if got := !e.b.Parked("repo-a"); got != c.unparked {
				t.Errorf("unparked = %v, want %v", got, c.unparked)
			}
		})
	}
}

// #99: the stop hook of a resumed conversation reports the bound name's
// waiting messages while the row has lapsed, and says nothing when a live
// session holds that name.
func TestStopHookAntigravityLapsedKey(t *testing.T) {
	hi := HookInput{HookEventName: "Stop", ConversationID: "ROOT", RootConversationID: "ROOT", TerminationReason: "NO_TOOL_CALL"}
	t.Run("bound name free", func(t *testing.T) {
		e := newAgyEnv(t)
		lapseRepoA(t, e)
		// The fixture's status is idle, which never nudges; with no status row
		// the reason would also carry the set_status reminder for the bound
		// name, a name no live session holds.
		if _, err := openRaw(t, e.cfg).Exec(`DELETE FROM statuses WHERE identity='repo-a'`); err != nil {
			t.Fatal(err)
		}
		var out, warn bytes.Buffer
		StopHookAntigravity(e.cfg, hi, true, &out, &warn)
		noLeak(t, &out, &warn)
		var got map[string]string
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatalf("stdout %q: %v", out.String(), err)
		}
		if got["decision"] != "continue" || !strings.Contains(got["reason"], "for repo-a. ") {
			t.Errorf("got %v", got)
		}
		if strings.Contains(got["reason"], "set_status") {
			t.Errorf("reason %q carries the status reminder for a lapsed name", got["reason"])
		}
	})
	t.Run("bound name held by another session", func(t *testing.T) {
		e := newAgyEnv(t)
		lapseRepoA(t, e)
		holdRepoA(t, e)
		var out, warn bytes.Buffer
		StopHookAntigravity(e.cfg, hi, true, &out, &warn)
		if out.Len() != 0 {
			t.Errorf("stdout %q, want empty", out.String())
		}
	})
}

// #99: the subagent note stays on the live row. A subagent pointed at a
// lapsed parent's name could not register under it.
func TestIdentityAntigravitySubagentNoteNeedsLiveParent(t *testing.T) {
	e := newAgyEnv(t)
	lapseRepoA(t, e)
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	hi := HookInput{HookEventName: "SessionStart", ConversationID: "SUB", RootConversationID: "ROOT", Cwd: root, WorkspacePaths: []string{root}}
	var out, warn bytes.Buffer
	IdentityAntigravity(&e.cfg, hi, true, &out, &warn)
	if out.Len() != 0 {
		t.Errorf("stdout %q, want empty", out.String())
	}
}
