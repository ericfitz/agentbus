package mcpserver

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ericfitz/agentbus/internal/config"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestBodyLines(t *testing.T) {
	for in, want := range map[string]int{"": 0, "\n\n": 0, "a": 1, "a\n": 1, "a\r\nb": 2, "a\n\nb\n": 3,
		"a\rb": 2, "a\r\rb\r": 3, "a\u0085b": 2, "a\u2028b": 2, "a\u2029b\u2029": 2, "a\r\n\r\nb": 3, "a\vb\fc": 3} {
		if got := bodyLines(in); got != want {
			t.Errorf("bodyLines(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestMatchRules(t *testing.T) {
	cfg := config.Config{Agents: map[string]config.SendRules{"Sam": {Tags: []string{"team-y"}}}}
	if got := matchRules(cfg, "Samantha", "dev"); len(got) != 0 {
		t.Fatalf("Sam must not cover Samantha: %v", got)
	}
	// A unit test cannot drive an upgrade drain, so the bus-inbox exemption is
	// asserted here, at the one place send rules are matched.
	cfg.Agents["Sam"] = config.SendRules{RequiredTags: []string{"request"}, Enforcement: "reject"}
	for _, ch := range []string{"dm/agentbus-upgrade", "dm/agentbus-lease", "dm/agentbus-tasks"} {
		if got := matchRules(cfg, "Sam", ch); len(got) != 0 {
			t.Fatalf("%s must match no rules: %v", ch, got)
		}
	}
}

func TestSendRulesWarn(t *testing.T) {
	cfg := config.Default()
	cfg.Channels = map[string]config.SendRules{"dev": {RequiredTags: []string{"request"}, BodyMaxLines: 2, Enforcement: "warn"}}
	cfg.Agents = map[string]config.SendRules{"Sam": {Tags: []string{"team-y", "failed"}, BodyMaxLines: 1, Enforcement: "warn"}}
	cs, sub := repoTagsSession(t, cfg)
	send := func(as, channel, content string, tags ...string) map[string]any {
		out, res := call(t, cs, "send", map[string]any{"as": as, "channel": channel, "subject": "s", "content": content, "tags": tags})
		if res.IsError {
			t.Fatalf("send: %s", res.Content[0].(*mcp.TextContent).Text)
		}
		return out
	}
	out := send("Sam", "dev", "a\nb\nc")
	want := []any{"channel dev: body has 3 lines, at most 2", "channel dev: needs one of the tags request", "agent Sam: body has 3 lines, at most 1"}
	if !reflect.DeepEqual(out["warnings"], want) {
		t.Fatalf("warnings = %v, want %v", out["warnings"], want)
	}
	if n := devMessages(t, cs); n != 1 {
		t.Fatalf("a warned send stores exactly one message, got %d", n)
	}
	out = send(sub, "dev", "a", "Request", "team-y")
	if _, ok := out["warnings"]; ok {
		t.Fatalf("warnings = %v", out["warnings"])
	}
	if _, ok := out["unknown_tags"]; ok {
		t.Fatalf("unknown_tags = %v", out["unknown_tags"])
	}
	if _, ok := send("Sam", "memory", "1\n2\n3\n4\n5", "kind:gotcha")["warnings"]; ok {
		t.Fatal("memories are exempt")
	}
	reg, _ := call(t, cs, "register", map[string]any{"name": "Sam"})
	at, _ := reg["allowed_tags"].([]any)
	if !slices.Contains(at, any("team-y")) {
		t.Fatalf("allowed_tags = %v", reg["allowed_tags"])
	}
	seen := map[any]bool{}
	for _, v := range at {
		if seen[v] {
			t.Fatalf("allowed_tags repeats %v: %v", v, at)
		}
		seen[v] = true
	}
}

// devMessages counts the messages in channel dev (history returns a JSON array).
func devMessages(t *testing.T, cs *mcp.ClientSession) int {
	t.Helper()
	_, res := call(t, cs, "history", map[string]any{"as": "Sam", "channel": "dev"})
	var msgs []any
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &msgs); err != nil {
		t.Fatal(err)
	}
	return len(msgs)
}

func TestSendRulesReject(t *testing.T) { // the feature: a rejected send stores nothing
	cfg := config.Default()
	cfg.Channels = map[string]config.SendRules{"dev": {RequiredTags: []string{"request", "verdict"}, Enforcement: "reject"}}
	cfg.Agents = map[string]config.SendRules{"Sam": {BodyMaxLines: 2, Enforcement: "reject"}}
	cs, _ := repoTagsSession(t, cfg)
	send := func(tags ...string) (map[string]any, *mcp.CallToolResult) {
		return call(t, cs, "send", map[string]any{"as": "Sam", "channel": "dev", "subject": "s", "content": "b", "tags": tags})
	}
	_, res := send()
	text := res.Content[0].(*mcp.TextContent).Text
	if !res.IsError || !strings.Contains(text, "validation") || !strings.Contains(text, "channel dev: needs one of the tags request, verdict") {
		t.Fatalf("want validation error, got %v %s", res.IsError, text)
	}
	if n := devMessages(t, cs); n != 0 {
		t.Fatalf("a rejected send must store nothing, got %d", n)
	}
	if out, res := send("verdict"); res.IsError || out["warnings"] != nil {
		t.Fatalf("tagged send: %v %v", res.IsError, out)
	}
	// An agent entry rejects too, and the rejected body stores nothing.
	_, res = call(t, cs, "send", map[string]any{"as": "Sam", "channel": "dev", "subject": "s", "content": "a\nb\nc", "tags": []string{"verdict"}})
	if text := res.Content[0].(*mcp.TextContent).Text; !res.IsError || !strings.Contains(text, "agent Sam: body has 3 lines, at most 2") {
		t.Fatalf("want agent rejection, got %v %s", res.IsError, text)
	}
	if n := devMessages(t, cs); n != 1 {
		t.Fatalf("a rejected send must store nothing, got %d messages", n)
	}
}
