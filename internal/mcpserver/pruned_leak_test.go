package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestPrunedMemoryNeverLeaksThroughAnyTool (#53): a pruned memory is
// invisible to agents through every MCP tool. Each tool needs a case below;
// a tool without one fails the test, so a new tool cannot ship unguarded.
func TestPrunedMemoryNeverLeaksThroughAnyTool(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	srv := NewServer(b, cfg)
	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	raw := openDirectDB(t, cfg.DataDirectory)

	call(t, cs, "register", map[string]any{"name": "Sam"})
	call(t, cs, "create_channel", map[string]any{"as": "Sam", "name": "mem", "kind": "memory"})
	call(t, cs, "create_channel", map[string]any{"as": "Sam", "name": "tasks/work", "kind": "memory"})
	send := func(content string) int64 {
		out, _ := call(t, cs, "send", map[string]any{"subject": "s", "as": "Sam", "channel": "mem", "content": content, "tags": []string{"kind:gotcha"}})
		return int64(out["memory_id"].(float64))
	}
	p, d, live := send("zebracorn pruned"), send("zebracorn deleted"), send("zebracorn live")
	if _, res := call(t, cs, "delete_memory", map[string]any{"as": "Sam", "id": d}); res.IsError {
		t.Fatalf("delete d: %+v", res)
	}
	if _, err := raw.Exec("UPDATE memory_access SET pruned_at=?, pruned_reason='noise' WHERE memory_id=?", time.Now().UnixMilli(), p); err != nil {
		t.Fatal(err)
	}

	text := func(res *mcp.CallToolResult) string {
		var sb strings.Builder
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				sb.WriteString(tc.Text)
			}
		}
		return sb.String()
	}
	norm := func(s string, id int64) string {
		return regexp.MustCompile(fmt.Sprintf(`\b%d\b`, id)).ReplaceAllString(s, "N")
	}
	// sameAsDeleted calls tool with args for p and for d and requires equal
	// error text once each id is replaced by N.
	sameAsDeleted := func(tool string, args func(id int64) map[string]any) func(t *testing.T) {
		return func(t *testing.T) {
			_, rp := call(t, cs, tool, args(p))
			_, rd := call(t, cs, tool, args(d))
			if !rp.IsError || !rd.IsError {
				t.Fatalf("%s: p error=%v, d error=%v; both must be refused", tool, rp.IsError, rd.IsError)
			}
			if a, b := norm(text(rp), p), norm(text(rd), d); a != b {
				t.Fatalf("%s: pruned answers %q, deleted answers %q", tool, a, b)
			}
		}
	}
	// hidesContent calls tool, requires success and no trace of the pruned
	// or deleted memory. With wantLive it also requires the live control
	// memory, so the hide assertions cannot pass on an empty result.
	hidesContent := func(tool string, args map[string]any, wantLive bool) func(t *testing.T) {
		return func(t *testing.T) {
			_, res := call(t, cs, tool, args)
			s := text(res)
			if res.IsError {
				t.Fatalf("%s: unexpected error: %s", tool, s)
			}
			if strings.Contains(s, "zebracorn pruned") || strings.Contains(s, "zebracorn deleted") || strings.Contains(s, fmt.Sprintf(`"memory_id":%d`, p)) {
				t.Fatalf("%s leaked the pruned memory: %s", tool, s)
			}
			if wantLive && !strings.Contains(s, fmt.Sprintf(`"memory_id":%d`, live)) {
				t.Fatalf("%s lost the live control memory %d: %s", tool, live, s)
			}
		}
	}
	// clean makes one valid call and requires no "zebracorn" in the result.
	clean := func(tool string, args map[string]any) func(t *testing.T) {
		return func(t *testing.T) {
			_, res := call(t, cs, tool, args)
			if res.IsError {
				t.Fatalf("%s: unexpected error: %s", tool, text(res))
			}
			if strings.Contains(text(res), "zebracorn") {
				t.Fatalf("%s leaked: %s", tool, text(res))
			}
		}
	}
	as := func(m map[string]any) map[string]any { m["as"] = "Sam"; return m }

	cases := map[string]func(t *testing.T){
		"get_memory":    sameAsDeleted("get_memory", func(id int64) map[string]any { return as(map[string]any{"id": id}) }),
		"edit_memory":   sameAsDeleted("edit_memory", func(id int64) map[string]any { return as(map[string]any{"id": id, "content": "x"}) }),
		"delete_memory": sameAsDeleted("delete_memory", func(id int64) map[string]any { return as(map[string]any{"id": id}) }),
		"memory_feedback": sameAsDeleted("memory_feedback", func(id int64) map[string]any {
			return as(map[string]any{"items": []map[string]any{{"memory_id": id, "verdict": "USED"}}})
		}),
		"task_get": sameAsDeleted("task_get", func(id int64) map[string]any { return as(map[string]any{"task_id": id}) }),
		"task_update": sameAsDeleted("task_update", func(id int64) map[string]any {
			return as(map[string]any{"task_id": id, "status": "completed"})
		}),
		"task_claim":   sameAsDeleted("task_claim", func(id int64) map[string]any { return as(map[string]any{"task_id": id}) }),
		"task_release": sameAsDeleted("task_release", func(id int64) map[string]any { return as(map[string]any{"task_id": id}) }),

		"history": hidesContent("history", as(map[string]any{"channel": "mem"}), true),
		// Sam holds no memory-channel subscription and memory channels are
		// never pushed to receive, so a pruned memory is unreachable here by
		// design; the call must still succeed and show nothing of it.
		"receive": hidesContent("receive", as(map[string]any{}), false),

		"register":       clean("register", map[string]any{"name": "Sam"}),
		"create_channel": clean("create_channel", as(map[string]any{"name": "chat", "kind": "ordinary"})),
		"subscribe":      clean("subscribe", as(map[string]any{"channel": "chat"})),
		"unsubscribe":    clean("unsubscribe", as(map[string]any{"channel": "chat"})),
		"send": func(t *testing.T) {
			clean("send", as(map[string]any{"channel": "chat", "content": "hello", "subject": "s"}))(t)
			// reply_to a pruned memory's seq fails like a seq that never existed.
			var pseq int64
			if err := raw.QueryRow("SELECT seq FROM messages WHERE memory_id=? AND tombstone=0", p).Scan(&pseq); err != nil {
				t.Fatal(err)
			}
			const missing = int64(987654)
			replyTo := func(seq int64) map[string]any {
				return as(map[string]any{"channel": "chat", "content": "re", "subject": "s", "reply_to": seq})
			}
			_, rp := call(t, cs, "send", replyTo(pseq))
			_, rm := call(t, cs, "send", replyTo(missing))
			if !rp.IsError || !rm.IsError {
				t.Fatalf("send reply_to: pruned error=%v, missing error=%v; both must be refused", rp.IsError, rm.IsError)
			}
			if a, b := norm(text(rp), pseq), norm(text(rm), missing); a != b {
				t.Fatalf("send reply_to: pruned answers %q, missing answers %q", a, b)
			}
		},
		"list_channels": func(t *testing.T) {
			clean("list_channels", as(map[string]any{}))(t)
			var want int64
			if err := raw.QueryRow("SELECT count(*) FROM messages m WHERE m.channel='mem' AND m.tombstone=0 AND NOT EXISTS (SELECT 1 FROM memory_access a WHERE a.memory_id=m.memory_id AND a.pruned_at IS NOT NULL)").Scan(&want); err != nil {
				t.Fatal(err)
			}
			_, res := call(t, cs, "list_channels", as(map[string]any{}))
			var chans []struct {
				Name     string `json:"name"`
				Messages int64  `json:"messages"`
			}
			if err := json.Unmarshal([]byte(text(res)), &chans); err != nil {
				t.Fatalf("list_channels result %q: %v", text(res), err)
			}
			for _, c := range chans {
				if c.Name == "mem" {
					if c.Messages != want || want != 1 {
						t.Fatalf("list_channels mem count = %d, raw non-pruned count = %d, want 1", c.Messages, want)
					}
					return
				}
			}
			t.Fatalf("mem not listed: %s", text(res))
		},
		"discover":       clean("discover", as(map[string]any{})),
		"task_create":    clean("task_create", as(map[string]any{"channel": "tasks/work", "subject": "ship it"})),
		"task_list":      clean("task_list", as(map[string]any{"channel": "tasks/work"})),
		"lease_acquire":  clean("lease_acquire", as(map[string]any{"lease": "repo/db"})),
		"lease_release":  clean("lease_release", as(map[string]any{"lease": "repo/db"})),
		"lease_list":     clean("lease_list", as(map[string]any{})),
		"set_status":     clean("set_status", as(map[string]any{"tag": "idle", "text": "waiting"})),
		"status_history": clean("status_history", as(map[string]any{"name": "Sam"})),
	}
	searches := map[string]map[string]any{
		"query":   as(map[string]any{"query": "zebracorn"}),
		"tags":    as(map[string]any{"tags": []string{"kind:gotcha"}}),
		"channel": as(map[string]any{"query": "zebracorn", "channel": "mem"}),
		"text":    as(map[string]any{"query": "zebracorn", "mode": "text"}),
	}
	cases["search"] = func(t *testing.T) {
		for name, args := range searches {
			t.Run(name, hidesContent("search", args, true))
		}
	}

	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools.Tools {
		c, ok := cases[tl.Name]
		if !ok {
			t.Errorf("no leak case for tool %s", tl.Name)
			continue
		}
		t.Run(tl.Name, c)
	}
}
