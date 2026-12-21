package mcpserver

import (
	"encoding/json"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestLeaseToolsOverMCP(t *testing.T) {
	cs, peer := testPair(t)
	call(t, cs, "register", map[string]any{"name": "Sam"})
	call(t, peer, "register", map[string]any{"name": "Kim"})

	r, _ := call(t, cs, "lease_acquire", map[string]any{"as": "Sam", "lease": "repo/test-db"})
	if r["state"] != "held" || r["holder"] != "Sam" || r["renewed"] != false || r["waiters"] != float64(0) {
		t.Fatalf("sam acquire: %v", r)
	}
	r, _ = call(t, peer, "lease_acquire", map[string]any{"as": "Kim", "lease": "repo/test-db", "ttl_seconds": 60})
	if r["state"] != "queued" || r["position"] != float64(1) || r["holder"] != "Sam" {
		t.Fatalf("kim acquire: %v", r)
	}
	_, res := call(t, peer, "lease_list", map[string]any{"as": "Kim"})
	body := res.Content[0].(*mcp.TextContent).Text
	var list []struct {
		Lease   string `json:"lease"`
		Holder  string `json:"holder"`
		Waiters []struct {
			Name string `json:"name"`
		} `json:"waiters"`
	}
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Lease != "repo/test-db" || list[0].Holder != "Sam" || len(list[0].Waiters) != 1 || list[0].Waiters[0].Name != "Kim" {
		t.Fatalf("list: %s", body)
	}
	r, _ = call(t, cs, "lease_release", map[string]any{"as": "Sam", "lease": "repo/test-db"})
	if r["was"] != "held" {
		t.Fatalf("release: %v", r)
	}
}
