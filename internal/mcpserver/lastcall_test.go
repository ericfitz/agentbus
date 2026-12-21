package mcpserver

import (
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestToolCallsStampLastCall(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cs, peer := sessionOn(t, cfg), sessionOn(t, cfg)
	call(t, cs, "register", map[string]any{"name": "Sam"})
	call(t, peer, "register", map[string]any{"name": "Kim"})
	lastCall := func(name string) float64 {
		t.Helper()
		_, res := call(t, peer, "discover", map[string]any{"as": "Kim"})
		var ss []map[string]any
		if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &ss); err != nil {
			t.Fatal(err)
		}
		for _, s := range ss {
			if s["sender"] == name {
				v, _ := s["last_call"].(float64)
				return v
			}
		}
		t.Fatalf("%s not discovered: %v", name, ss)
		return 0
	}
	if lastCall("Sam") <= 0 {
		t.Fatal("register must stamp last_call")
	}
	sub, _ := call(t, cs, "register", map[string]any{"name": "impl", "parent": "Sam"})
	subName, _ := sub["as"].(string)
	if subName == "" {
		t.Fatalf("subagent register: %v", sub)
	}
	dsn, err := bus.SQLiteDSN(cfg.DataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if _, err := raw.Exec("UPDATE sessions SET last_call=1 WHERE sender=?", subName); err != nil {
		t.Fatal(err)
	}
	call(t, cs, "list_channels", map[string]any{"as": subName})
	if lastCall(subName) <= 1 {
		t.Fatalf("a call as %s must stamp its last_call", subName)
	}
	if _, err := raw.Exec("UPDATE sessions SET last_call=1 WHERE sender='Sam'"); err != nil {
		t.Fatal(err)
	}
	call(t, cs, "receive", map[string]any{"as": "Sam"})
	if got := lastCall("Sam"); got <= 1 {
		t.Fatalf("receive must stamp last_call, got %v", got)
	}
}
