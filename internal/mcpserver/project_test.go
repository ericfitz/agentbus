package mcpserver

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/procs"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	_ "modernc.org/sqlite"
)

var (
	testHarness  = procs.Ref{Pid: 4242, Start: 7}
	otherHarness = procs.Ref{Pid: 9999, Start: 3}
)

// projEnv is one MCP server session plus a second bus (hb) on the same
// database for writing handoffs, and a raw handle for inspecting tables.
type projEnv struct {
	cs  *mcp.ClientSession
	b   *bus.Bus
	hb  *bus.Bus
	raw *sql.DB
}

func sessionAndBus(t *testing.T, cfg config.Config) *projEnv {
	t.Helper()
	open := func() *bus.Bus {
		b, err := bus.Open(cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = b.Close() })
		return b
	}
	b, hb := open(), open()
	b.SetHarness(testHarness)
	srv := NewServer(b, cfg)
	st, ct := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(context.Background(), st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	dsn, err := bus.SQLiteDSN(cfg.DataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	return &projEnv{cs: cs, b: b, hb: hb, raw: raw}
}

func newProjEnv(t *testing.T) *projEnv {
	t.Helper()
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	return sessionAndBus(t, cfg)
}

// repoDir makes a git repository directory named name with an agentbus file.
func repoDir(t *testing.T, name, body string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if body != "" {
		writeRepoFile(t, dir, body)
	}
	return dir
}

func (e *projEnv) handoff(t *testing.T, h bus.HookHandoff) {
	t.Helper()
	if err := e.hb.PutHookHandoff(h); err != nil {
		t.Fatal(err)
	}
}

func (e *projEnv) count(t *testing.T, q string, args ...any) int {
	t.Helper()
	var n int
	if err := e.raw.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// dump is every row of the tables a rejected call must not touch.
func (e *projEnv) dump(t *testing.T) string {
	t.Helper()
	var sb strings.Builder
	for _, tbl := range []string{"sessions", "session_bindings", "subscriptions", "hook_handoffs"} {
		rows, err := e.raw.Query("SELECT * FROM " + tbl + " ORDER BY 1, 2")
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&sb, "%s %v\n", tbl, vals)
		}
		_ = rows.Close()
	}
	return sb.String()
}

func fileBytes(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, ".local", "agentbus.json"))
	if os.IsNotExist(err) {
		return "<absent>"
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func mustOK(t *testing.T, out map[string]any, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	if res.IsError {
		t.Fatalf("unexpected tool error: %v %+v", out, res.Content[0])
	}
	return out
}

func TestRegisterWithHandoffFromHome(t *testing.T) {
	start := repoDir(t, "elsewhere", "")
	repo := repoDir(t, "repo-a", `{"identity":"repo-a","channels":["general/repo-a"]}`)
	t.Chdir(start)
	e := newProjEnv(t)
	e.handoff(t, bus.HookHandoff{SessionKey: "K1", AuthorizedRoot: repo, SuggestedName: "repo-a", Source: "startup", Harness: testHarness})
	reg, res := call(t, e.cs, "register", map[string]any{"session_key": "K1"})
	mustOK(t, reg, res)
	if reg["as"] != "repo-a" {
		t.Fatalf("as = %v", reg["as"])
	}
	if got := stringsOf(reg["subscribed"]); !slices.Contains(got, "general/repo-a") {
		t.Fatalf("subscribed = %v", got)
	}
	call(t, e.cs, "create_channel", map[string]any{"as": "repo-a", "name": "dev", "kind": "ordinary"})
	out, res := call(t, e.cs, "subscribe", map[string]any{"as": "repo-a", "channel": "dev", "persistent": true})
	mustOK(t, out, res)
	if got := fileBytes(t, repo); !strings.Contains(got, `"dev"`) {
		t.Fatalf("repository file lacks dev: %s", got)
	}
	if got := fileBytes(t, start); got != "<absent>" {
		t.Fatalf("startup directory was written: %s", got)
	}
}

func TestRegisterConsumesHandoff(t *testing.T) {
	start := repoDir(t, "start", `{"identity":"start","channels":["general/start"]}`)
	repo := repoDir(t, "repo-a", `{"identity":"repo-a","channels":["general/repo-a"]}`)
	t.Chdir(start)
	e := newProjEnv(t)
	h := bus.HookHandoff{SessionKey: "K1", AuthorizedRoot: repo, SuggestedName: "repo-a", Source: "startup", Harness: testHarness}
	e.handoff(t, h)
	reg, res := call(t, e.cs, "register", map[string]any{"session_key": "K1"})
	mustOK(t, reg, res)
	if n := e.count(t, "SELECT count(*) FROM hook_handoffs"); n != 0 {
		t.Fatalf("hook_handoffs = %d after register", n)
	}
	_, res = call(t, e.cs, "register", map[string]any{"session_key": "K1"})
	assertValidationEnvelope(t, res)
	reg, res = call(t, e.cs, "register", map[string]any{"session_key": "K1", "name": "repo-a"})
	mustOK(t, reg, res)
	if reg["as"] != "repo-a" {
		t.Fatalf("as = %v", reg["as"])
	}
	// ADR 0035 decision 11: the directory this process recorded for K1 is
	// reused, not the startup directory.
	if got := stringsOf(reg["subscribed"]); !slices.Contains(got, "general/repo-a") || slices.Contains(got, "general/start") {
		t.Fatalf("second register must reuse the directory recorded for the key: %v", got)
	}
	e.handoff(t, h)
	reg, res = call(t, e.cs, "register", map[string]any{"session_key": "K1", "name": "repo-a"})
	mustOK(t, reg, res)
	if got := stringsOf(reg["subscribed"]); !slices.Contains(got, "general/repo-a") {
		t.Fatalf("a new handoff must be used: %v", got)
	}
	if n := e.count(t, "SELECT count(*) FROM hook_handoffs"); n != 0 {
		t.Fatalf("hook_handoffs = %d", n)
	}
}

func TestRegisterClearAfterLongPause(t *testing.T) {
	for _, tc := range []struct {
		name string
		age  time.Duration
	}{{"6h", 6 * time.Hour}, {"25h", 25 * time.Hour}} {
		t.Run(tc.name, func(t *testing.T) {
			start := repoDir(t, "repo", "")
			t.Chdir(start)
			e := newProjEnv(t)
			reg, res := call(t, e.cs, "register", map[string]any{"session_key": "K1", "name": "repo"})
			mustOK(t, reg, res)
			e.hb.Now = func() time.Time { return time.Now().Add(-tc.age) }
			e.handoff(t, bus.HookHandoff{SessionKey: "K2", AuthorizedRoot: start, SuggestedName: "repo", Source: "clear", Harness: e.b.Harness()})
			e.hb.Now = nil
			if tc.age < 24*time.Hour {
				reg, res = call(t, e.cs, "register", map[string]any{"session_key": "K2"})
				mustOK(t, reg, res)
				if reg["as"] != "repo" {
					t.Fatalf("as = %v", reg["as"])
				}
				if n := e.count(t, "SELECT count(*) FROM sessions WHERE instr(sender,'/')=0"); n != 1 {
					t.Fatalf("top-level rows = %d", n)
				}
				return
			}
			_, res = call(t, e.cs, "register", map[string]any{"session_key": "K2"})
			assertValidationEnvelope(t, res)
			reg, res = call(t, e.cs, "register", map[string]any{"session_key": "K2", "name": "repo"})
			mustOK(t, reg, res)
			if reg["as"] != "repo2" {
				t.Fatalf("as = %v, want repo2 (case 5)", reg["as"])
			}
		})
	}
}

// The result's "as" is what RegisterSession returned, never the requested
// name: case 4 keeps the process's existing name.
func TestRegisterReturnsActualSenderOnClear(t *testing.T) {
	start := repoDir(t, "repo", "")
	t.Chdir(start)
	e := newProjEnv(t)
	reg, res := call(t, e.cs, "register", map[string]any{"session_key": "K1", "name": "repo"})
	mustOK(t, reg, res)
	e.handoff(t, bus.HookHandoff{SessionKey: "K2", AuthorizedRoot: start, SuggestedName: "different", Source: "clear", Harness: e.b.Harness()})
	reg, res = call(t, e.cs, "register", map[string]any{"session_key": "K2"})
	mustOK(t, reg, res)
	if reg["as"] != "repo" {
		t.Fatalf("as = %v, want the kept name repo, not the requested different", reg["as"])
	}
}

func TestRegisterClearFromOtherHarnessIsNotCase4(t *testing.T) {
	start := repoDir(t, "repo", "")
	t.Chdir(start)
	e := newProjEnv(t)
	reg, res := call(t, e.cs, "register", map[string]any{"session_key": "K1", "name": "repo"})
	mustOK(t, reg, res)
	e.handoff(t, bus.HookHandoff{SessionKey: "K2", AuthorizedRoot: start, SuggestedName: "repo", Source: "clear", Harness: otherHarness})
	reg, res = call(t, e.cs, "register", map[string]any{"session_key": "K2"})
	mustOK(t, reg, res)
	if reg["as"] != "repo2" {
		t.Fatalf("as = %v, want repo2", reg["as"])
	}
}

func TestRegisterHandoffNamedTUIRefused(t *testing.T) {
	start := repoDir(t, "repo", "")
	t.Chdir(start)
	e := newProjEnv(t)
	e.handoff(t, bus.HookHandoff{SessionKey: "K1", AuthorizedRoot: start, SuggestedName: config.Default().TUIName, Harness: testHarness})
	_, res := call(t, e.cs, "register", map[string]any{"session_key": "K1"})
	assertValidationEnvelope(t, res)
	if n := e.count(t, "SELECT count(*) FROM hook_handoffs WHERE session_key='K1'"); n != 1 {
		t.Fatalf("a refused register consumed the handoff: %d rows", n)
	}
}

// A register the rename rule refuses leaves the handoff for the retry that
// passes rename=true.
func TestRegisterRenameRefusedKeepsHandoff(t *testing.T) {
	start := repoDir(t, "repo", "")
	t.Chdir(start)
	e := newProjEnv(t)
	reg, res := call(t, e.cs, "register", map[string]any{"session_key": "K1", "name": "repo"})
	mustOK(t, reg, res)
	e.handoff(t, bus.HookHandoff{SessionKey: "K1", AuthorizedRoot: start, SuggestedName: "repo", Source: "resume", Harness: testHarness})
	_, res = call(t, e.cs, "register", map[string]any{"session_key": "K1", "name": "other"})
	assertValidationEnvelope(t, res)
	if n := e.count(t, "SELECT count(*) FROM hook_handoffs WHERE session_key='K1'"); n != 1 {
		t.Fatalf("refused rename consumed the handoff: %d rows", n)
	}
	if n := e.count(t, "SELECT count(*) FROM sessions WHERE sender='repo'"); n != 1 {
		t.Fatalf("refused rename dropped the old row: %d", n)
	}
	reg, res = call(t, e.cs, "register", map[string]any{"session_key": "K1", "name": "other", "rename": true})
	mustOK(t, reg, res)
	if reg["as"] != "other" {
		t.Fatalf("as = %v", reg["as"])
	}
	if n := e.count(t, "SELECT count(*) FROM hook_handoffs WHERE session_key='K1'"); n != 0 {
		t.Fatalf("handoff not consumed by the rename: %d", n)
	}
}

// A repository whose directory name breaks the identity rule (here 129 bytes;
// a space is allowed) still registers under the name the caller passed:
// register never derives a name from it.
func TestRegisterGitRootFailingNameRule(t *testing.T) {
	long := strings.Repeat("r", 129)
	if bus.NameRule(long) == nil {
		t.Fatal("setup: the name must break NameRule")
	}
	// Not under t.TempDir(): its path holds the long test name and would push
	// the 129-byte directory past the Windows path limit.
	root, err := os.MkdirTemp("", "ab")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	start := filepath.Join(root, long)
	if err := os.MkdirAll(filepath.Join(start, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if n := len(filepath.Join(start, ".git")); n >= 200 {
		t.Fatalf("setup: .git path is %d bytes, want under 200", n)
	}
	t.Chdir(start)
	e := newProjEnv(t)
	reg, res := call(t, e.cs, "register", map[string]any{"name": "Sam"})
	mustOK(t, reg, res)
	if reg["as"] != "Sam" {
		t.Fatalf("as = %v, want Sam", reg["as"])
	}
}

// A handoff from the server's own pid with another start time is another
// process (pid reuse): it never sets Clear, so the old row is not replaced.
func TestHandoffHarnessStartMismatch(t *testing.T) {
	start := repoDir(t, "repo", "")
	t.Chdir(start)
	e := newProjEnv(t)
	reg, res := call(t, e.cs, "register", map[string]any{"session_key": "K1", "name": "repo"})
	mustOK(t, reg, res)
	reused := procs.Ref{Pid: testHarness.Pid, Start: testHarness.Start + 1}
	e.handoff(t, bus.HookHandoff{SessionKey: "K2", AuthorizedRoot: start, SuggestedName: "repo", Source: "clear", Harness: reused})
	reg, res = call(t, e.cs, "register", map[string]any{"session_key": "K2"})
	mustOK(t, reg, res)
	if reg["as"] != "repo2" {
		t.Fatalf("as = %v, want repo2 (a separate conversation)", reg["as"])
	}
	if n := e.count(t, "SELECT count(*) FROM sessions WHERE instr(sender,'/')=0"); n != 2 {
		t.Fatalf("top-level rows = %d, want 2", n)
	}
}

func TestRegisterCwdOverridesHandoffRoot(t *testing.T) {
	start := repoDir(t, "start", "")
	hroot := repoDir(t, "repo-a", `{"identity":"repo-a","channels":["general/repo-a"]}`)
	other := repoDir(t, "repo-b", `{"identity":"repo-b","channels":["general/b"]}`)
	t.Chdir(start)
	e := newProjEnv(t)
	e.handoff(t, bus.HookHandoff{SessionKey: "K1", AuthorizedRoot: hroot, SuggestedName: "repo-a", Harness: testHarness})
	reg, res := call(t, e.cs, "register", map[string]any{"session_key": "K1", "cwd": other})
	mustOK(t, reg, res)
	if reg["as"] != "repo-a" {
		t.Fatalf("name must still come from the handoff: %v", reg["as"])
	}
	if got := stringsOf(reg["subscribed"]); !slices.Contains(got, "general/b") || slices.Contains(got, "general/repo-a") {
		t.Fatalf("subscribed = %v", got)
	}
	if n := e.count(t, "SELECT count(*) FROM hook_handoffs"); n != 0 {
		t.Fatalf("row not consumed: %d", n)
	}
}

func TestRegisterInvalidSessionKey(t *testing.T) {
	t.Chdir(repoDir(t, "start", ""))
	e := newProjEnv(t)
	for _, k := range []string{"bad key!", strings.Repeat("a", 129), "a/b"} {
		_, res := call(t, e.cs, "register", map[string]any{"name": "Sam", "session_key": k})
		assertValidationEnvelope(t, res)
	}
	_, res := call(t, e.cs, "register", map[string]any{})
	assertValidationEnvelope(t, res)
}

func TestRegisterSubagentUsesParentDirectory(t *testing.T) {
	start := repoDir(t, "start", "")
	repo := repoDir(t, "repo-a", `{"identity":"repo-a","channels":["general/repo-a","general/extra"]}`)
	t.Chdir(start)
	e := newProjEnv(t)
	e.handoff(t, bus.HookHandoff{SessionKey: "K1", AuthorizedRoot: repo, SuggestedName: "repo-a", Harness: testHarness})
	reg, res := call(t, e.cs, "register", map[string]any{"session_key": "K1"})
	mustOK(t, reg, res)
	e.handoff(t, bus.HookHandoff{SessionKey: "K9", AuthorizedRoot: start, SuggestedName: "other", Harness: testHarness})
	sub, res := call(t, e.cs, "register", map[string]any{"name": "helper", "parent": "repo-a", "session_key": "K9"})
	mustOK(t, sub, res)
	if got := stringsOf(sub["subscribed"]); !slices.Contains(got, "general/extra") {
		t.Fatalf("subagent must get the parent's channels: %v", got)
	}
	if n := e.count(t, "SELECT count(*) FROM hook_handoffs WHERE session_key='K9'"); n != 1 {
		t.Fatal("a subagent register must not consume a handoff")
	}
}

func TestNoSourceSingleConversationCLI(t *testing.T) {
	for comm, want := range map[string]bool{
		"agy": true, "agy.exe": true, "/usr/local/bin/agy": true, `C:\bin\AGY.EXE`: true,
		"claude": false, "codex": false, "Antigravity": false, "": false,
	} {
		if got := noSourceSingleConversationCLI(comm); got != want {
			t.Errorf("noSourceSingleConversationCLI(%q) = %v, want %v", comm, got, want)
		}
	}
}

func TestRegisterClearOnNewKeyForAgy(t *testing.T) {
	start := repoDir(t, "repo", "")
	t.Chdir(start)
	e := newProjEnv(t)
	old := harnessComm
	harnessComm = func(int) string { return "agy" }
	t.Cleanup(func() { harnessComm = old })
	reg, res := call(t, e.cs, "register", map[string]any{"session_key": "K1", "name": "repo"})
	mustOK(t, reg, res)
	e.handoff(t, bus.HookHandoff{SessionKey: "K2", AuthorizedRoot: start, SuggestedName: "repo", Harness: testHarness})
	reg, res = call(t, e.cs, "register", map[string]any{"session_key": "K2"})
	mustOK(t, reg, res)
	if reg["as"] != "repo" || e.count(t, "SELECT count(*) FROM sessions WHERE instr(sender,'/')=0") != 1 {
		t.Fatalf("agy new key must replace the old conversation: %v", reg)
	}
}

func TestRegisterNewKeyInMultiConversationHostIsNotClear(t *testing.T) {
	start := repoDir(t, "repo", "")
	t.Chdir(start)
	e := newProjEnv(t)
	old := harnessComm
	harnessComm = func(int) string { return "agy" }
	t.Cleanup(func() { harnessComm = old })
	reg, res := call(t, e.cs, "register", map[string]any{"session_key": "K1", "name": "repo"})
	mustOK(t, reg, res)
	e.handoff(t, bus.HookHandoff{SessionKey: "K2", AuthorizedRoot: start, SuggestedName: "repo", Source: "startup", Harness: testHarness})
	reg, res = call(t, e.cs, "register", map[string]any{"session_key": "K2"})
	mustOK(t, reg, res)
	if reg["as"] != "repo2" || e.count(t, "SELECT count(*) FROM sessions WHERE instr(sender,'/')=0") != 2 {
		t.Fatalf("a Desktop or IDE conversation must get its own name: %v", reg)
	}
	if got := e.count(t, "SELECT count(*) FROM sessions WHERE sender='repo' AND session_key='K1'"); got != 1 {
		t.Fatalf("repo must still hold K1, rows holding it: %d", got)
	}
}

func TestPersistentValidatesBeforeMutating(t *testing.T) {
	// Not inside any git repository: the directory has no .git above it.
	bare := t.TempDir()
	t.Chdir(bare)
	e := newProjEnv(t)
	call(t, e.cs, "register", map[string]any{"name": "Sam"})
	call(t, e.cs, "create_channel", map[string]any{"as": "Sam", "name": "dev", "kind": "ordinary"})
	call(t, e.cs, "subscribe", map[string]any{"as": "Sam", "channel": "dev"})
	gitDir := repoDir(t, "withgit", `{"identity":"withgit"}`)

	cases := []struct {
		name string
		tool string
		args map[string]any
		dir  string
	}{
		{"subscribe bad channel", "subscribe", map[string]any{"channel": "bad/name", "persistent": true, "cwd": gitDir}, gitDir},
		{"subscribe bad tag", "subscribe", map[string]any{"tags": []string{"Bad Tag!"}, "persistent": true, "cwd": gitDir}, gitDir},
		{"subscribe outside git", "subscribe", map[string]any{"channel": "dev2", "persistent": true}, bare},
		{"subscribe tags outside git", "subscribe", map[string]any{"tags": []string{"deploy"}, "persistent": true}, bare},
		{"unsubscribe bad channel", "unsubscribe", map[string]any{"channel": "bad/name", "persistent": true, "cwd": gitDir}, gitDir},
		{"unsubscribe bad tag", "unsubscribe", map[string]any{"tags": []string{"Bad Tag!"}, "persistent": true, "cwd": gitDir}, gitDir},
		{"unsubscribe outside git", "unsubscribe", map[string]any{"channel": "dev", "persistent": true}, bare},
	}
	call(t, e.cs, "create_channel", map[string]any{"as": "Sam", "name": "dev2", "kind": "ordinary"})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before, file := e.dump(t), fileBytes(t, tc.dir)
			tc.args["as"] = "Sam"
			_, res := call(t, e.cs, tc.tool, tc.args)
			if !res.IsError {
				t.Fatalf("expected an error: %+v", res)
			}
			if got := e.dump(t); got != before {
				t.Fatalf("bus state changed:\nbefore %s\nafter %s", before, got)
			}
			if got := fileBytes(t, tc.dir); got != file {
				t.Fatalf("file changed: %q -> %q", file, got)
			}
		})
	}
	if _, err := os.Stat(filepath.Join(bare, ".local")); !os.IsNotExist(err) {
		t.Fatalf("a file was created outside any repository: %v", err)
	}
}

// A repository with no agentbus file gets one only after the bus call works.
func TestPersistentCreatesFileAtGitRoot(t *testing.T) {
	repo := repoDir(t, "fresh", "")
	t.Chdir(repo)
	e := newProjEnv(t)
	call(t, e.cs, "register", map[string]any{"name": "Sam"})
	call(t, e.cs, "create_channel", map[string]any{"as": "Sam", "name": "dev", "kind": "ordinary"})
	out, res := call(t, e.cs, "subscribe", map[string]any{"as": "Sam", "channel": "dev", "persistent": true})
	mustOK(t, out, res)
	if got := fileBytes(t, repo); !strings.Contains(got, `"fresh"`) || !strings.Contains(got, `"dev"`) {
		t.Fatalf("file = %s", got)
	}
}

func TestRegisterCwdRejected(t *testing.T) {
	start := repoDir(t, "start", "")
	t.Chdir(start)
	e := newProjEnv(t)
	call(t, e.cs, "register", map[string]any{"name": "Sam"})
	call(t, e.cs, "create_channel", map[string]any{"as": "Sam", "name": "dev", "kind": "ordinary"})
	e.handoff(t, bus.HookHandoff{SessionKey: "K1", AuthorizedRoot: start, SuggestedName: "other", Harness: testHarness})
	file := filepath.Join(t.TempDir(), "afile")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, cwd := range []string{"rel/path", filepath.Join(t.TempDir(), "missing"), file} {
		for _, tc := range []struct {
			tool string
			args map[string]any
		}{
			{"register", map[string]any{"name": "Kim", "session_key": "K1", "cwd": cwd}},
			{"subscribe", map[string]any{"as": "Sam", "channel": "dev", "persistent": true, "cwd": cwd}},
			{"unsubscribe", map[string]any{"as": "Sam", "channel": "dev", "persistent": true, "cwd": cwd}},
		} {
			before, repo := e.dump(t), fileBytes(t, start)
			_, res := call(t, e.cs, tc.tool, tc.args)
			assertValidationEnvelope(t, res)
			if e.dump(t) != before || fileBytes(t, start) != repo {
				t.Fatalf("%s with cwd %q changed state", tc.tool, cwd)
			}
		}
	}
}

// Without persistent, cwd is not used and not validated (the bus call
// ignores it).
func TestSubscribeCwdIgnoredWhenNotPersistent(t *testing.T) {
	t.Chdir(repoDir(t, "start", ""))
	e := newProjEnv(t)
	call(t, e.cs, "register", map[string]any{"name": "Sam"})
	call(t, e.cs, "create_channel", map[string]any{"as": "Sam", "name": "dev", "kind": "ordinary"})
	out, res := call(t, e.cs, "subscribe", map[string]any{"as": "Sam", "channel": "dev", "cwd": "rel"})
	mustOK(t, out, res)
}

// ADR 0035 decision 11: a key this process never saw falls back to the
// startup directory.
func TestRegisterUnseenKeyUsesStartupDirectory(t *testing.T) {
	start := repoDir(t, "start", `{"identity":"start","channels":["general/start"]}`)
	t.Chdir(start)
	e := newProjEnv(t)
	reg, res := call(t, e.cs, "register", map[string]any{"session_key": "K9", "name": "start"})
	mustOK(t, reg, res)
	if got := stringsOf(reg["subscribed"]); !slices.Contains(got, "general/start") {
		t.Fatalf("subscribed = %v", got)
	}
}

// Issue #68: two keyed conversations in one process; a keyless register
// through the tool is a validation error, not a rename of a sibling.
func TestRegisterToolKeylessInSharedProcess(t *testing.T) {
	start := repoDir(t, "repo", "")
	t.Chdir(start)
	e := newProjEnv(t)
	reg, res := call(t, e.cs, "register", map[string]any{"session_key": "K1", "name": "repo"})
	mustOK(t, reg, res)
	reg, res = call(t, e.cs, "register", map[string]any{"session_key": "K2", "name": "repo2"})
	mustOK(t, reg, res)
	for _, args := range []map[string]any{{"name": "repo"}, {"name": "other", "rename": true}} {
		_, res = call(t, e.cs, "register", args)
		text := ""
		if res != nil && len(res.Content) > 0 {
			if tc, ok := res.Content[0].(*mcp.TextContent); ok {
				text = tc.Text
			}
		}
		if res == nil || !res.IsError || !strings.Contains(text, "validation") || !strings.Contains(text, "this process holds 2 conversations (repo, repo2)") {
			t.Fatalf("%v: %v %s", args, res, text)
		}
	}
	if n := e.count(t, "SELECT count(*) FROM sessions WHERE instr(sender,'/')=0 AND session_key<>''"); n != 2 {
		t.Fatalf("rows = %d", n)
	}
}

// A handoff whose directory was removed supplies none: register falls back to
// the server's start directory and the removed path is stored nowhere.
func TestRegisterIgnoresDeletedHandoffDir(t *testing.T) {
	start := repoDir(t, "start", `{"identity":"start","channels":["general/start"]}`)
	gone := repoDir(t, "gone", `{"identity":"gone","channels":["general/gone"]}`)
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	t.Chdir(start)
	e := newProjEnv(t)
	e.handoff(t, bus.HookHandoff{SessionKey: "K1", AuthorizedRoot: gone, SuggestedName: "start", Source: "startup", Harness: testHarness})
	reg, res := call(t, e.cs, "register", map[string]any{"session_key": "K1"})
	mustOK(t, reg, res)
	if got := stringsOf(reg["subscribed"]); !slices.Contains(got, "general/start") {
		t.Fatalf("subscribed = %v, want the start directory's channels", got)
	}
	call(t, e.cs, "create_channel", map[string]any{"as": "start", "name": "dev", "kind": "ordinary"})
	out, res := call(t, e.cs, "subscribe", map[string]any{"as": "start", "channel": "dev", "persistent": true})
	mustOK(t, out, res)
	if got := fileBytes(t, start); !strings.Contains(got, `"dev"`) {
		t.Fatalf("start directory's file lacks dev: %s", got)
	}
	if _, err := os.Stat(gone); err == nil {
		t.Fatal("the removed handoff directory exists again")
	}
}

// A handoff with an unknown (zero) harness never counts as the server's
// harness, even when the server's is zero too: it cannot retire a session.
func TestRegisterZeroHarnessNeverClears(t *testing.T) {
	start := repoDir(t, "repo", "")
	t.Chdir(start)
	e := newProjEnv(t)
	e.b.SetHarness(procs.Ref{})
	reg, res := call(t, e.cs, "register", map[string]any{"session_key": "K1", "name": "repo"})
	mustOK(t, reg, res)
	e.handoff(t, bus.HookHandoff{SessionKey: "K2", AuthorizedRoot: start, SuggestedName: "repo", Source: "clear"})
	reg, res = call(t, e.cs, "register", map[string]any{"session_key": "K2"})
	mustOK(t, reg, res)
	if reg["as"] != "repo2" {
		t.Fatalf("as = %v, want repo2 (the predecessor stays)", reg["as"])
	}
}

// persistent=true with tags writes and removes the tag set in the repository
// file; the bus call and the file stay in step.
func TestPersistentTagSetSubscribeUnsubscribe(t *testing.T) {
	repo := repoDir(t, "tagrepo", `{"identity":"tagrepo","channels":["general/tagrepo"]}`)
	t.Chdir(repo)
	e := newProjEnv(t)
	reg, res := call(t, e.cs, "register", map[string]any{"name": "Sam"})
	mustOK(t, reg, res)
	out, res := call(t, e.cs, "subscribe", map[string]any{"as": "Sam", "tags": []string{"deploy", "env:*"}, "persistent": true})
	mustOK(t, out, res)
	if out["persistent"] != true {
		t.Fatalf("subscribe result %v", out)
	}
	if got := fileBytes(t, repo); !strings.Contains(got, `"tag_subscriptions"`) || !strings.Contains(got, `"deploy"`) || !strings.Contains(got, `"env:*"`) {
		t.Fatalf("file lacks the tag set: %s", got)
	}
	out, res = call(t, e.cs, "unsubscribe", map[string]any{"as": "Sam", "tags": []string{"deploy", "env:*"}, "persistent": true})
	mustOK(t, out, res)
	if out["persistent"] != true {
		t.Fatalf("unsubscribe result %v", out)
	}
	if got := fileBytes(t, repo); strings.Contains(got, `"deploy"`) || strings.Contains(got, `"env:*"`) {
		t.Fatalf("file still holds the tag set: %s", got)
	}
}
