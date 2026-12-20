package mcpserver

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ericfitz/agentbus/internal/config"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestSuggestTag(t *testing.T) {
	allowed := []string{"failed", "kind:gotcha", "env:prod"}
	for tag, want := range map[string]string{
		"gotcha":        "kind:gotcha",
		"status:failed": "failed",
		"type:gotcha":   "",
		"zzz":           "",
	} {
		if got := suggestTag(tag, allowed); got != want {
			t.Errorf("suggestTag(%q) = %q, want %q", tag, got, want)
		}
	}
}

func repoTagsSession(t *testing.T, cfg config.Config) (cs *mcp.ClientSession, sub string) {
	t.Helper()
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	writeRepoFile(t, dir, `{"identity":"Sam","tags":["repo:tmi","team-x"]}`)
	t.Chdir(dir)
	cfg.DataDirectory = t.TempDir()
	cs = sessionOn(t, cfg)
	call(t, cs, "register", map[string]any{"name": "Sam"})
	s, _ := call(t, cs, "register", map[string]any{"name": "impl", "parent": "Sam"})
	call(t, cs, "create_channel", map[string]any{"as": "Sam", "name": "dev", "kind": "ordinary"})
	return cs, s["as"].(string)
}

func TestSendUnknownTagWarns(t *testing.T) {
	cs, sub := repoTagsSession(t, config.Default())
	send := func(as string, tags ...string) map[string]any {
		out, res := call(t, cs, "send", map[string]any{"as": as, "channel": "dev", "subject": "s", "content": "b", "tags": tags})
		if res.IsError {
			t.Fatalf("send %v: %s", tags, res.Content[0].(*mcp.TextContent).Text)
		}
		return out
	}
	out := send("Sam", "gotcha", "Kind:Howto", "team-x", "repo:other")
	want := []any{map[string]any{"tag": "gotcha", "suggest": "kind:gotcha"}}
	if !reflect.DeepEqual(out["unknown_tags"], want) {
		t.Fatalf("unknown_tags = %v, want %v", out["unknown_tags"], want)
	}
	if _, ok := send("Sam", "env:prod")["unknown_tags"]; ok {
		t.Fatal("an allowed tag must not produce unknown_tags")
	}
	if _, ok := send(sub, "team-x")["unknown_tags"]; ok {
		t.Fatal("a subagent must get its parent's repo tags")
	}
}

func TestSendUnknownTagRejects(t *testing.T) {
	cfg := config.Default()
	cfg.TagEnforcement = "reject"
	cs, _ := repoTagsSession(t, cfg)
	_, res := call(t, cs, "send", map[string]any{"as": "Sam", "channel": "dev", "subject": "s", "content": "b", "tags": []string{"gotcha", "zzz"}})
	text := res.Content[0].(*mcp.TextContent).Text
	if !res.IsError || !strings.Contains(text, `\"gotcha\"`) || !strings.Contains(text, `\"kind:gotcha\"`) || !strings.Contains(text, "validation") {
		t.Fatalf("want validation error naming gotcha and kind:gotcha, got %v %s", res.IsError, text)
	}
	h, _ := call(t, cs, "history", map[string]any{"as": "Sam", "channel": "dev"})
	if msgs, _ := h["messages"].([]any); len(msgs) != 0 {
		t.Fatalf("a rejected send must store nothing: %v", h)
	}
}

func TestRegisterReturnsAllowedTags(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	writeRepoFile(t, dir, `{"identity":"Sam","tags":["repo:tmi","team-x"]}`)
	t.Chdir(dir)
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cs := sessionOn(t, cfg)
	reg, res := call(t, cs, "register", map[string]any{"name": "Sam"})
	if got := len(stringsOf(reg["allowed_tags"])); got != len(config.Default().Tags) || got == 0 {
		t.Fatalf("allowed_tags has %d entries: %s", got, res.Content[0].(*mcp.TextContent).Text)
	}
	b, _ := json.Marshal(reg["repo_tags"])
	if string(b) != `["repo:tmi","team-x"]` {
		t.Fatalf("repo_tags = %s", b)
	}
}

// A subagent in its own MCP process (Codex, ADR 0016) registers in a second
// server and still gets the repo tags its own register read from the file.
func TestSendRepoTagsForSubagentInOwnProcess(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	writeRepoFile(t, dir, `{"identity":"Sam","tags":["team-x"]}`)
	t.Chdir(dir)
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	parent, child := sessionOn(t, cfg), sessionOn(t, cfg)
	call(t, parent, "register", map[string]any{"name": "Sam"})
	s, _ := call(t, child, "register", map[string]any{"name": "impl", "parent": "Sam"})
	call(t, parent, "create_channel", map[string]any{"as": "Sam", "name": "dev", "kind": "ordinary"})
	out, res := call(t, child, "send", map[string]any{"as": s["as"], "channel": "dev", "subject": "s", "content": "b", "tags": []string{"team-x"}})
	if res.IsError {
		t.Fatalf("send: %s", res.Content[0].(*mcp.TextContent).Text)
	}
	if _, ok := out["unknown_tags"]; ok {
		t.Fatalf("a subagent in its own process must get repo tags: %v", out["unknown_tags"])
	}
}
