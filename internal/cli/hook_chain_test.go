package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/cli"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/mcpserver"
	"github.com/ericfitz/agentbus/internal/procs"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The whole keyed chain across the packages: SessionStart hook writes the
// handoff, the MCP register consumes it, the Stop hook resolves the same
// identity by key; then a keyless register by the same process (ADR 0035
// decision 10) leaves a keyless row that the Stop hook still finds through
// the harness-PID fallback.
func TestHookHandoffRegisterStopChain(t *testing.T) {
	h := procs.Ref{Pid: 4242, Start: 7}
	t.Cleanup(cli.SetFindHarnessForTest(h))
	repo := filepath.Join(t.TempDir(), "chainrepo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()

	var out, warn bytes.Buffer
	hi := cli.HookInput{SessionID: "K1", Cwd: repo, Source: "startup"}
	if err := cli.IdentityHook(&cfg, hi, repo, &out, &warn); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "session_key") || !strings.Contains(out.String(), "K1") {
		t.Fatalf("SessionStart did not print the keyed instruction: %q (warn %q)", out.String(), warn.String())
	}

	b, err := bus.Open(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	b.SetHarness(h)
	srv := mcpserver.NewServer(b, cfg)
	st, ct := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(context.Background(), st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	callReg := func(args map[string]any) string {
		t.Helper()
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "register", Arguments: args})
		if err != nil || res.IsError {
			t.Fatalf("register %v: %v %+v", args, err, res)
		}
		var reg map[string]any
		if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &reg); err != nil {
			t.Fatal(err)
		}
		as, _ := reg["as"].(string)
		return as
	}
	as := callReg(map[string]any{"session_key": "K1"})
	if as != "chainrepo" {
		t.Fatalf("register picked up the handoff name %q, want chainrepo", as)
	}

	sam, err := bus.Open(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sam.Close() })
	if _, err := sam.Register("Sam", "", "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := sam.Send("Sam", bus.SendInput{Channel: bus.DMChannel(as), Content: "hi"}); err != nil {
		t.Fatal(err)
	}
	stop := func() string {
		var o bytes.Buffer
		cli.StopHook(cfg, strings.NewReader(`{"session_id":"K1","cwd":`+quote(repo)+`}`), &o, &warn)
		return o.String()
	}
	if got := stop(); !strings.Contains(got, `"decision":"block"`) {
		t.Fatalf("Stop hook did not resolve %q by key: %q", as, got)
	}

	// Decision 10: the same process registers again without the key.
	if got := callReg(map[string]any{"name": as}); got != as {
		t.Fatalf("keyless re-register returned %q", got)
	}
	if name, _ := b.IdentityForSessionKey("K1"); name != "" {
		t.Fatalf("the key still resolves to %q", name)
	}
	if got := stop(); !strings.Contains(got, `"decision":"block"`) {
		t.Fatalf("Stop hook lost the session after a keyless register: %q", got)
	}
}

func quote(s string) string { j, _ := json.Marshal(s); return string(j) }
