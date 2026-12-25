package mcpserver

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func testSession(t *testing.T) *mcp.ClientSession {
	t.Helper()
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	return sessionOn(t, cfg)
}

// testPair is two MCP sessions, two processes, on one database. One process
// holds one top-level name (ADR 0025 decision 6), so a test that needs a
// second agent registers it through the second session.
func testPair(t *testing.T) (cs, peer *mcp.ClientSession) {
	t.Helper()
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	return sessionOn(t, cfg), sessionOn(t, cfg)
}

func sessionOn(t *testing.T, cfg config.Config) *mcp.ClientSession {
	t.Helper()
	cs, _ := sessionWithBus(t, cfg)
	return cs
}

// sessionWithBus is sessionOn that also returns the bus the server runs on.
// A cfg without a data directory gets a fresh temp one.
func sessionWithBus(t *testing.T, cfg config.Config) (*mcp.ClientSession, *bus.Bus) {
	t.Helper()
	if cfg.DataDirectory == "" {
		cfg.DataDirectory = t.TempDir()
	}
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
	return cs, b
}

func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (map[string]any, *mcp.CallToolResult) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error %v", name, err)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	var out map[string]any
	_ = json.Unmarshal([]byte(text), &out)
	return out, res
}

func TestToolsRegisteredWithPrefixDescriptions(t *testing.T) {
	cs := testSession(t)
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"register": true, "create_channel": true, "list_channels": true, "subscribe": true, "unsubscribe": true, "send": true, "receive": true, "history": true, "search": true, "get_memory": true, "edit_memory": true, "delete_memory": true, "memory_feedback": true, "discover": true, "task_create": true, "task_claim": true, "task_release": true, "task_update": true, "task_get": true, "task_list": true, "lease_acquire": true, "lease_release": true, "lease_list": true, "set_status": true, "status_history": true}
	for _, tl := range tools.Tools {
		if !strings.HasPrefix(tl.Description, "Agentbus:") {
			t.Fatalf("%s description must start with Agentbus:", tl.Name)
		}
		delete(want, tl.Name)
	}
	if len(want) != 0 {
		t.Fatalf("missing tools: %v", want)
	}
}

func TestRegisterSendReceiveOverMCP(t *testing.T) {
	cs, peer := testPair(t)
	reg, _ := call(t, cs, "register", map[string]any{"name": "Sam"})
	if reg["as"] != "Sam" {
		t.Fatal(reg)
	}
	kim, _ := call(t, peer, "register", map[string]any{"name": "Kim"})
	call(t, cs, "create_channel", map[string]any{"as": "Sam", "name": "dev", "kind": "ordinary"})
	call(t, peer, "subscribe", map[string]any{"as": kim["as"], "channel": "dev"})
	call(t, cs, "send", map[string]any{"subject": "s", "as": "Sam", "channel": "dev", "content": "hi"})
	r, _ := call(t, peer, "receive", map[string]any{"as": "Kim"})
	msgs := r["messages"].([]any)
	if len(msgs) != 1 || r["batch"] == "" {
		t.Fatalf("%v", r)
	}
	_, res := call(t, cs, "send", map[string]any{"subject": "s", "as": "Nobody", "channel": "dev", "content": "x"})
	if !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "not_registered") {
		t.Fatalf("error must be a tool error carrying the code: %+v", res)
	}
	_, res = call(t, cs, "send", map[string]any{"subject": "s", "channel": "dev", "content": "x"})
	if !res.IsError {
		t.Fatal("missing as must fail")
	}
}

func TestMissingAsIsValidationError(t *testing.T) {
	cs := testSession(t)
	_, res := call(t, cs, "list_channels", map[string]any{})
	if !res.IsError {
		t.Fatal("missing as must fail")
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(text, "validation") {
		t.Fatalf("missing as must be a validation error, got %s", text)
	}
}

// TestBackgroundLoopsStopBeforeCallerCanCloseSafely covers fix round 1
// finding 1: Run must wait for the heartbeat and tick goroutines to exit
// before closing the bus, or an in-flight call can run against a closed
// bus. StartBackgroundLoops is exercised directly (Run itself blocks on
// stdio, which isn't testable in-process) with a fast heartbeat interval so
// several heartbeats actually fire while the loop is running.
func TestBackgroundLoopsStopBeforeCallerCanCloseSafely(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.CleanupIntervalSeconds = 5 // long enough not to fire during this test
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	b, err := bus.Open(cfg, log)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	wg := StartBackgroundLoops(ctx, b, cfg, log, 3*time.Millisecond, true)
	time.Sleep(20 * time.Millisecond) // let several heartbeats actually run
	cancel()

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("wg.Wait did not return after cancel; a background goroutine leaked")
	}

	// Only safe to close now that wg.Wait has confirmed both loops exited.
	if err := b.Close(); err != nil {
		t.Fatalf("close after wg.Wait failed: %v", err)
	}
	if strings.Contains(buf.String(), "heartbeat failed") {
		t.Fatalf("a heartbeat ran against the closed bus: %s", buf.String())
	}
}

// TestBackgroundLoopsWaitForInFlightHeartbeatBeforeReturning strengthens
// TestBackgroundLoopsStopBeforeCallerCanCloseSafely (xfa #74's deferred
// minor): that test only shows wg.Wait returns and the bus survives, which
// would also pass if wg.Wait never actually waited on anything. Here a
// second connection holds the database's write lock while a heartbeat is
// due, so Heartbeat's UPDATE is provably still in flight (blocked on
// busy_timeout) when ctx is canceled; only releasing that lock lets wg.Wait
// return, proving the wait is real.
func TestBackgroundLoopsWaitForInFlightHeartbeatBeforeReturning(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.CleanupIntervalSeconds = 5 // long enough not to fire during this test
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b, err := bus.Open(cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })

	db := openDirectDB(t, cfg.DataDirectory)
	tx, err := db.Begin() // _txlock=immediate takes the write lock now
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	wg := StartBackgroundLoops(ctx, b, cfg, log, 5*time.Millisecond, true)
	time.Sleep(30 * time.Millisecond) // let a heartbeat fire and block on the held write lock
	cancel()

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
		t.Fatal("wg.Wait returned while the in-flight heartbeat was still blocked on the write lock")
	case <-time.After(150 * time.Millisecond):
	}

	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("wg.Wait did not return after the blocked heartbeat was released")
	}
}

// TestRegisterPendingTrimmedToResultBudget covers Task 12 round 2's
// deferred minor: no test exercised sessions.Register's own trimToBytes call
// on Pending. result_default_kib is dropped to 1 KiB so a few dozen
// subscriptions are enough to force the trim without a slow multi-thousand
// channel setup.
func TestRegisterPendingTrimmedToResultBudget(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.ResultDefaultKiB = 1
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

	const channels = 80
	call(t, cs, "register", map[string]any{"name": "Sam"})
	for i := 0; i < channels; i++ {
		name := fmt.Sprintf("chan%03d", i)
		call(t, cs, "create_channel", map[string]any{"as": "Sam", "name": name, "kind": "ordinary"})
		call(t, cs, "subscribe", map[string]any{"as": "Sam", "channel": name})
	}

	reg, _ := call(t, cs, "register", map[string]any{"name": "Sam"})
	pending, _ := reg["pending"].([]any)
	if len(pending) == 0 || len(pending) >= channels {
		t.Fatalf("expected the pending list trimmed below %d entries, got %d", channels, len(pending))
	}
	j, err := json.Marshal(reg["pending"])
	if err != nil {
		t.Fatal(err)
	}
	if len(j) > cfg.ResultDefaultKiB*1024+512 { // slack for framing/the first-record allowance
		t.Fatalf("trimmed pending list is %d bytes, want roughly within the %d KiB budget", len(j), cfg.ResultDefaultKiB)
	}
}

func TestDefaultContextFallsBackAndLogsOnGetwdError(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	got := defaultContextFor("", errors.New("boom"), log)
	if got != "." {
		t.Fatalf(`want ".", got %q`, got)
	}
	if !strings.Contains(buf.String(), "boom") {
		t.Fatalf("expected the Getwd error to be logged, got %q", buf.String())
	}
}

func TestDefaultContextUsesCwdBasenameWhenNoError(t *testing.T) {
	got := defaultContextFor("/foo/bar", nil, nil)
	if got != "bar" {
		t.Fatalf("want bar, got %q", got)
	}
}

// TestRunLogsBusOpenFailure covers the M12.1-3 amendment's logging minor:
// once OpenLog has succeeded, a subsequent bus.Open failure must be
// recorded in the log file, not silently discarded.
func TestRunLogsBusOpenFailure(t *testing.T) {
	dir := t.TempDir()
	// agentbus.db as a directory makes bus.Open fail after OpenLog succeeds.
	if err := os.Mkdir(filepath.Join(dir, "agentbus.db"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.DataDirectory = dir

	if err := Run(context.Background(), cfg); err == nil {
		t.Fatal("expected Run to fail")
	}
	data, err := os.ReadFile(filepath.Join(dir, "agentbus.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "bus open failed") {
		t.Fatalf("expected the bus.Open failure to be logged, got %q", data)
	}
}

// assertValidationEnvelope requires res to be a tool error whose content is
// the {code,message,retryable} JSON envelope with code "validation".
func assertValidationEnvelope(t *testing.T, res *mcp.CallToolResult) {
	t.Helper()
	if !res.IsError {
		t.Fatalf("expected a tool error, got %+v", res)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	var envelope struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		Retryable bool   `json:"retryable"`
	}
	if err := json.Unmarshal([]byte(text), &envelope); err != nil {
		t.Fatalf("error content is not a JSON envelope: %s (%v)", text, err)
	}
	if envelope.Code != "validation" {
		t.Fatalf("want code validation, got %q (content %q)", envelope.Code, text)
	}
}

// TestSchemaValidationFailuresGetJSONEnvelope covers M12.3: the SDK's own
// typed-argument validation (missing required field, wrong-typed field)
// must produce the same JSON envelope as a bus.Error, via
// wrapSchemaErrorsInEnvelope, not go-sdk's plain validation text.
func TestSchemaValidationFailuresGetJSONEnvelope(t *testing.T) {
	cs := testSession(t)

	_, res := call(t, cs, "register", map[string]any{}) // missing required "name"
	assertValidationEnvelope(t, res)

	sam, _ := call(t, cs, "register", map[string]any{"name": "Sam"})
	call(t, cs, "create_channel", map[string]any{"as": sam["as"], "name": "dev", "kind": "ordinary"})
	_, res = call(t, cs, "history", map[string]any{"as": sam["as"], "channel": "dev", "count": "not-a-number"}) // wrong-typed
	assertValidationEnvelope(t, res)
}

// TestOversizedArgumentErrorIsBoundedOverMCP reproduces F1 at the MCP layer:
// an oversized caller-controlled argument (here search's cursor) must not
// make the serialized tool error result itself blow past the result
// budgets it exists to enforce.
func TestOversizedArgumentErrorIsBoundedOverMCP(t *testing.T) {
	cs := testSession(t)
	sam, _ := call(t, cs, "register", map[string]any{"name": "Sam"})
	big := strings.Repeat("x", 5*1024*1024) // >4 MiB
	_, res := call(t, cs, "search", map[string]any{"as": sam["as"], "query": "widget", "cursor": big})
	if !res.IsError {
		t.Fatal("expected an error for a non-numeric oversized cursor")
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if n := len(text); n > 8*1024 {
		t.Fatalf("serialized error result is %d bytes, want <= 8 KiB", n)
	}
}

// TestRealBusErrorsPassThroughUnwrapped confirms wrapSchemaErrorsInEnvelope
// leaves an already-enveloped bus.Error untouched (it must not double-wrap
// or otherwise alter a real bus error's code, such as not_registered).
func TestRealBusErrorsPassThroughUnwrapped(t *testing.T) {
	cs := testSession(t)
	_, res := call(t, cs, "list_channels", map[string]any{"as": "Nobody"})
	if !res.IsError {
		t.Fatal("expected a tool error")
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(text, "not_registered") {
		t.Fatalf("real bus error must pass through with its own code, got %s", text)
	}
}

// TestConfigPromptListed: Claude Code turns MCP prompts into slash commands
// (/agentbus:config), so the server must advertise one and return the CLI
// instructions when asked for it.
func TestConfigPromptListed(t *testing.T) {
	cs := testSession(t)
	ps, err := cs.ListPrompts(context.Background(), nil)
	if err != nil || len(ps.Prompts) != 1 || ps.Prompts[0].Name != "config" {
		t.Fatalf("prompts = %+v, err %v", ps, err)
	}
	got, err := cs.GetPrompt(context.Background(), &mcp.GetPromptParams{Name: "config"})
	if err != nil || len(got.Messages) != 1 || !strings.Contains(got.Messages[0].Content.(*mcp.TextContent).Text, "agentbus config") {
		t.Fatalf("get prompt: %+v, err %v", got, err)
	}
}

// testSessionIn is testSession with the server's working directory set to
// dir, so register finds dir/.local/agentbus.json.
func testSessionIn(t *testing.T, dir string) *mcp.ClientSession {
	t.Helper()
	t.Chdir(dir)
	return testSession(t)
}

func testPairIn(t *testing.T, dir string) (cs, peer *mcp.ClientSession) {
	t.Helper()
	t.Chdir(dir)
	return testPair(t)
}

func writeRepoFile(t *testing.T, dir, body string) {
	t.Helper()
	p := filepath.Join(dir, ".local", "agentbus.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func stringsOf(v any) []string {
	list, _ := v.([]any)
	out := []string{}
	for _, e := range list {
		out = append(out, e.(string))
	}
	return out
}

func TestRegisterSubscribesDefaultsWithoutRepoFile(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	cs, peer := testPairIn(t, dir)
	reg, _ := call(t, cs, "register", map[string]any{"name": "Sam"})
	if got := stringsOf(reg["subscribed"]); len(got) != 1 || got[0] != "general" {
		t.Fatal(reg)
	}
	if _, ok := reg["subscribe_failed"]; ok {
		t.Fatal("subscribe_failed must be omitted when empty", reg)
	}
	if _, ok := reg["ignored_channels"]; ok {
		t.Fatal("ignored_channels must be omitted when empty", reg)
	}
	// A message on general is now received without an explicit subscribe.
	kim, _ := call(t, peer, "register", map[string]any{"name": "Kim"})
	call(t, peer, "send", map[string]any{"subject": "s", "as": kim["as"], "channel": "general", "content": "hi"})
	got, _ := call(t, cs, "receive", map[string]any{"as": "Sam"})
	if msgs, _ := got["messages"].([]any); len(msgs) != 1 {
		t.Fatal(got)
	}
}

func TestRegisterSubscribesDefaultsWhenChannelsKeyAbsent(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	writeRepoFile(t, dir, `{"identity":"Sam"}`)
	cs := testSessionIn(t, dir)
	reg, _ := call(t, cs, "register", map[string]any{"name": "Sam"})
	if got := stringsOf(reg["subscribed"]); len(got) != 1 || got[0] != "general" {
		t.Fatal(reg)
	}
}

func TestRegisterMalformedRepoFileReportsFailureUnderPath(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	writeRepoFile(t, dir, `{not json`)
	cs := testSessionIn(t, dir)
	reg, _ := call(t, cs, "register", map[string]any{"name": "Sam"})
	if got := stringsOf(reg["subscribed"]); len(got) != 1 || got[0] != "general" {
		t.Fatal(reg)
	}
	failed, _ := reg["subscribe_failed"].(map[string]any)
	if _, ok := failed[".local/agentbus.json"]; !ok {
		t.Fatal("malformed file must be reported under its path:", reg)
	}
}

func TestRegisterInvalidChannelNameReportsFailureUnderName(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	writeRepoFile(t, dir, `{"identity":"Sam","channels":["general","bad/name"]}`)
	cs := testSessionIn(t, dir)
	reg, _ := call(t, cs, "register", map[string]any{"name": "Sam"})
	if got := stringsOf(reg["subscribed"]); len(got) != 1 || got[0] != "general" {
		t.Fatal(reg)
	}
	failed, _ := reg["subscribe_failed"].(map[string]any)
	if msg, _ := failed["bad/name"].(string); !strings.Contains(msg, "rejected by") {
		t.Fatal(reg)
	}
}

func TestRegisterSubscribesListedChannelsAndReportsUnknown(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	writeRepoFile(t, dir, `{"identity":"Sam","channels":["memory","reviews"]}`)
	cs := testSessionIn(t, dir)
	reg, _ := call(t, cs, "register", map[string]any{"name": "Sam"})
	if got := stringsOf(reg["subscribed"]); len(got) != 0 {
		t.Fatal(reg)
	}
	if got := stringsOf(reg["memory_channels"]); len(got) != 1 || got[0] != "memory" {
		t.Fatal("memory channels are reported, not subscribed:", reg)
	}
	failed, _ := reg["subscribe_failed"].(map[string]any)
	if msg, _ := failed["reviews"].(string); !strings.Contains(msg, "does not exist") {
		t.Fatal(reg)
	}
	// Once the channel exists, the next register picks it up; general stays out.
	call(t, cs, "create_channel", map[string]any{"as": "Sam", "name": "reviews", "kind": "ordinary"})
	reg, _ = call(t, cs, "register", map[string]any{"name": "Sam"})
	if got := stringsOf(reg["subscribed"]); len(got) != 1 || got[0] != "reviews" {
		t.Fatal(reg)
	}
	kim, _ := call(t, cs, "register", map[string]any{"name": "Kim"})
	call(t, cs, "send", map[string]any{"subject": "s", "as": kim["as"], "channel": "general", "content": "unseen"})
	got, _ := call(t, cs, "receive", map[string]any{"as": "Sam"})
	if msgs, _ := got["messages"].([]any); len(msgs) != 0 {
		t.Fatal("Sam must not be subscribed to general:", got)
	}
}

// ADR 0008, 0025: register never pushes memories. A memory subscription left
// by an older version, listed in the repo file or not, is dropped on the next
// register, and memory posts are not received.
func TestRegisterDropsMemorySubscription(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	writeRepoFile(t, dir, `{"identity":"Sam","channels":["general"]}`)
	t.Chdir(dir)
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cs, peer := sessionOn(t, cfg), sessionOn(t, cfg)
	raw := openDirectDB(t, cfg.DataDirectory)
	call(t, cs, "register", map[string]any{"name": "Sam"})
	call(t, cs, "create_channel", map[string]any{"as": "Sam", "name": "notes", "kind": "memory"})
	for _, ch := range []string{"memory", "notes"} { // neither is in the repo file
		if _, err := raw.Exec("INSERT INTO subscriptions(sender,channel,cursor_seq,last_activity) VALUES('Sam',?,0,?)", ch, time.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	call(t, cs, "register", map[string]any{"name": "Sam"})
	var n int
	if err := raw.QueryRow("SELECT count(*) FROM subscriptions WHERE sender='Sam' AND channel IN ('memory','notes')").Scan(&n); err != nil || n != 0 {
		t.Fatalf("register must drop every memory subscription: %d %v", n, err)
	}
	kim, _ := call(t, peer, "register", map[string]any{"name": "Kim"})
	call(t, peer, "send", map[string]any{"subject": "s", "as": kim["as"], "channel": "memory", "content": "a fact"})
	got, _ := call(t, cs, "receive", map[string]any{"as": "Sam"})
	if msgs, _ := got["messages"].([]any); len(msgs) != 0 {
		t.Fatal("memories must not be pushed:", got)
	}
	if hits, _ := call(t, cs, "search", map[string]any{"as": "Sam", "query": "fact"}); len(hits["hits"].([]any)) != 1 {
		t.Fatal("memory must still be searchable:", hits)
	}
}

// ADR 0025 decision 7: subscribe refuses a memory channel, and persistent=true
// must not write it to the repo file either.
func TestSubscribeRefusesMemoryChannelAndDoesNotPersist(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	writeRepoFile(t, dir, `{"identity":"Sam","channels":["general"]}`)
	cs := testSessionIn(t, dir)
	call(t, cs, "register", map[string]any{"name": "Sam"})
	for _, persistent := range []bool{false, true} {
		out, res := call(t, cs, "subscribe", map[string]any{"as": "Sam", "channel": "memory", "persistent": persistent})
		if !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "use search") {
			t.Fatalf("persistent=%v: want refusal pointing at search: %v", persistent, out)
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, ".local", "agentbus.json"))
	if err != nil || strings.Contains(string(raw), "memory") || !strings.Contains(string(raw), "general") {
		t.Fatalf("repo file must be untouched: %s %v", raw, err)
	}
}

func TestRegisterEmptyListSubscribesNothing(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	writeRepoFile(t, dir, `{"identity":"Sam","channels":[]}`)
	cs := testSessionIn(t, dir)
	reg, _ := call(t, cs, "register", map[string]any{"name": "Sam"})
	if got := stringsOf(reg["subscribed"]); len(got) != 0 {
		t.Fatal(reg)
	}
}

func TestRegisterPersistentAppliesToSubagentsAndNoResume(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	cs := testSessionIn(t, dir)
	call(t, cs, "register", map[string]any{"name": "Sam"})
	sub, _ := call(t, cs, "register", map[string]any{"name": "worker", "parent": "Sam"})
	if got := stringsOf(sub["subscribed"]); len(got) != 1 {
		t.Fatal(sub)
	}
	call(t, cs, "unsubscribe", map[string]any{"as": "Sam", "channel": "general"})
	reg, _ := call(t, cs, "register", map[string]any{"name": "Sam", "resume": false})
	if got := stringsOf(reg["subscribed"]); len(got) != 1 || got[0] != "general" {
		t.Fatal(reg)
	}
}

func TestRegisterExistingCursorUntouched(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	cs := testSessionIn(t, dir)
	call(t, cs, "register", map[string]any{"name": "Sam"})
	kim, _ := call(t, cs, "register", map[string]any{"name": "Kim", "rename": true})
	call(t, cs, "send", map[string]any{"subject": "s", "as": kim["as"], "channel": "general", "content": "before"})
	// Re-register; the general cursor must still be behind the message.
	call(t, cs, "register", map[string]any{"name": "Sam", "rename": true})
	got, _ := call(t, cs, "receive", map[string]any{"as": "Sam"})
	if msgs, _ := got["messages"].([]any); len(msgs) != 1 {
		t.Fatal("cursor moved on re-register:", got)
	}
}

func TestSubscribePersistentWritesRepoFile(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	writeRepoFile(t, dir, `{"identity":"Sam"}`)
	cs := testSessionIn(t, dir)
	call(t, cs, "register", map[string]any{"name": "Sam"})
	call(t, cs, "create_channel", map[string]any{"as": "Sam", "name": "reviews", "kind": "ordinary"})
	out, _ := call(t, cs, "subscribe", map[string]any{"as": "Sam", "channel": "reviews", "persistent": true})
	if out["subscribed"] != "reviews" || out["persistent"] != true {
		t.Fatal(out)
	}
	body, _ := os.ReadFile(filepath.Join(dir, ".local", "agentbus.json"))
	if !strings.Contains(string(body), `"reviews"`) || !strings.Contains(string(body), `"general"`) {
		t.Fatalf("%s", body)
	}
	out, _ = call(t, cs, "unsubscribe", map[string]any{"as": "Sam", "channel": "memory", "persistent": true})
	if out["unsubscribed"] != "memory" || out["persistent"] != true {
		t.Fatal(out)
	}
	body, _ = os.ReadFile(filepath.Join(dir, ".local", "agentbus.json"))
	if strings.Contains(string(body), `"memory"`) {
		t.Fatalf("memory still listed: %s", body)
	}
}

func TestSubscribePersistentNotWrittenWhenSessionSubscribeFails(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	writeRepoFile(t, dir, `{"identity":"Sam"}`)
	cs := testSessionIn(t, dir)
	call(t, cs, "register", map[string]any{"name": "Sam"})
	_, res := call(t, cs, "subscribe", map[string]any{"as": "Sam", "channel": "nope", "persistent": true})
	if !res.IsError {
		t.Fatal("expected not_found error")
	}
	body, _ := os.ReadFile(filepath.Join(dir, ".local", "agentbus.json"))
	if strings.Contains(string(body), "channels") {
		t.Fatalf("file must be untouched: %s", body)
	}
}

func TestSubscribeNonPersistentLeavesFileAlone(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	cs := testSessionIn(t, dir)
	call(t, cs, "register", map[string]any{"name": "Sam"})
	out, _ := call(t, cs, "subscribe", map[string]any{"as": "Sam", "channel": "general"})
	if _, ok := out["persistent"]; ok {
		t.Fatal(out)
	}
	if _, err := os.Stat(filepath.Join(dir, ".local", "agentbus.json")); !os.IsNotExist(err) {
		t.Fatal("no file must be created without persistent")
	}
}

func TestSubscribePersistentCreatesMissingFileAtGitRoot(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "myrepo")
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	cs := testSessionIn(t, dir)
	call(t, cs, "register", map[string]any{"name": "Sam"})
	out, _ := call(t, cs, "subscribe", map[string]any{"as": "Sam", "channel": "general", "persistent": true})
	if out["persistent"] != true {
		t.Fatal(out)
	}
	body, err := os.ReadFile(filepath.Join(dir, ".local", "agentbus.json"))
	if err != nil || !strings.Contains(string(body), `"identity": "myrepo"`) {
		t.Fatalf("%s %v", body, err)
	}
}

func TestPersistErrClassifiesIOAsInternalRetryable(t *testing.T) {
	var be *bus.Error
	if !errors.As(persistErr(&os.PathError{Op: "open", Path: "x", Err: os.ErrPermission}), &be) || be.Code != "internal" || !be.Retryable {
		t.Fatalf("I/O error: %+v", be)
	}
	for _, ioErr := range []error{
		&os.LinkError{Op: "rename", Old: "a", New: "b", Err: syscall.EIO},
		&os.SyscallError{Syscall: "fsync", Err: syscall.EIO},
		fmt.Errorf("wrapped: %w", &os.LinkError{Op: "rename", Old: "a", New: "b", Err: syscall.EACCES}),
	} {
		if !errors.As(persistErr(ioErr), &be) || be.Code != "internal" || !be.Retryable {
			t.Fatalf("%T: %+v", ioErr, be)
		}
	}
	if !errors.As(persistErr(errors.New("channel \"a/b\": must not contain '/'")), &be) || be.Code != "validation" || be.Retryable {
		t.Fatalf("validation error: %+v", be)
	}
}

// A prefixed chat or memory channel listed in .local/agentbus.json (general/,
// memory/) is recreated by register if it is missing: the tick reaps an
// empty channel with no live subscriber, so the ones agentbus config created
// can be gone by the time the first session registers. A leftover tasks/...
// entry (ADR 0013) is ignored instead: never recreated, never subscribed.
func TestRegisterRecreatesMissingPrefixedChannels(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	writeRepoFile(t, dir, `{"identity":"Sam","channels":["general/Sam","memory/Sam","tasks/Sam","reviews"]}`)
	cs := testSessionIn(t, dir)
	reg, _ := call(t, cs, "register", map[string]any{"name": "Sam"})
	if got := stringsOf(reg["subscribed"]); len(got) != 1 || got[0] != "general/Sam" {
		t.Fatal(reg)
	}
	// tasks/Sam is a leftover task-list entry (ADR 0013): ignored, not
	// subscribed, not created, and not reported as failed.
	if got := stringsOf(reg["ignored_channels"]); len(got) != 1 || got[0] != "tasks/Sam" {
		t.Fatal(reg)
	}
	failed, _ := reg["subscribe_failed"].(map[string]any)
	if msg, _ := failed["reviews"].(string); !strings.Contains(msg, "does not exist") {
		t.Fatal("a bare name still needs create_channel:", reg)
	}
	if _, ok := failed["tasks/Sam"]; ok {
		t.Fatal("an ignored task list must not also be reported as failed:", reg)
	}
	_, res := call(t, cs, "list_channels", map[string]any{"as": "Sam"})
	var list []struct{ Name, Kind string }
	_ = json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &list)
	kinds := map[string]string{}
	for _, c := range list {
		kinds[c.Name] = c.Kind
	}
	if kinds["general/Sam"] != "ordinary" || kinds["memory/Sam"] != "memory" {
		t.Fatal(kinds)
	}
	if _, ok := kinds["tasks/Sam"]; ok {
		t.Fatal("register must not create an ignored task list:", kinds)
	}
}

// TestRegisterIgnoresBareTasksEntry (ADR 0013): a bare "tasks" entry, left
// by a repository from before the upgrade, is ignored the same way as a
// prefixed one.
func TestRegisterIgnoresBareTasksEntry(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	writeRepoFile(t, dir, `{"identity":"Sam","channels":["general","tasks"]}`)
	cs := testSessionIn(t, dir)
	reg, _ := call(t, cs, "register", map[string]any{"name": "Sam"})
	if got := stringsOf(reg["subscribed"]); len(got) != 1 || got[0] != "general" {
		t.Fatal(reg)
	}
	if got := stringsOf(reg["ignored_channels"]); len(got) != 1 || got[0] != "tasks" {
		t.Fatal(reg)
	}
}

func TestSendTagsRoundTripOverMCP(t *testing.T) {
	cs := testSession(t)
	call(t, cs, "register", map[string]any{"name": "Sam"})
	call(t, cs, "send", map[string]any{"subject": "s", "as": "Sam", "channel": "general", "content": "tagged", "tags": []string{"Release", "bug"}})
	call(t, cs, "send", map[string]any{"subject": "s", "as": "Sam", "channel": "general", "content": "plain"})
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "history", Arguments: map[string]any{"as": "Sam", "channel": "general", "tags": []string{"bug"}}})
	if err != nil {
		t.Fatal(err)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(text, `"tags":["bug","release"]`) || strings.Contains(text, "plain") {
		t.Fatalf("history tags filter and tags field: %s", text)
	}
	_, bad := call(t, cs, "send", map[string]any{"subject": "s", "as": "Sam", "channel": "general", "content": "x", "tags": []string{"no spaces"}})
	if !bad.IsError {
		t.Fatal("invalid tag must be rejected")
	}
}

func TestTagSubscriptionOverMCP(t *testing.T) {
	cs, peer := testPair(t)
	call(t, cs, "register", map[string]any{"name": "Sam"})
	// Kim is registered without ever subscribing to "dev" directly (unlike
	// "general", which register's persistent default channel list already
	// subscribes her to), so a message there can only reach her through the
	// tag source and carries matched_tags.
	call(t, cs, "create_channel", map[string]any{"as": "Sam", "name": "dev", "kind": "ordinary"})
	call(t, peer, "register", map[string]any{"name": "Kim"})
	out, res := call(t, peer, "subscribe", map[string]any{"as": "Kim", "tags": []string{"Release", "Release"}})
	if res.IsError {
		t.Fatalf("%v %+v", out, res)
	}
	if got, ok := out["subscribed_tags"].([]any); !ok || len(got) != 1 || got[0] != "release" {
		t.Fatalf("subscribed_tags must echo the normalized set: %+v", out)
	}
	if _, res := call(t, peer, "subscribe", map[string]any{"as": "Kim", "channel": "general", "tags": []string{"x"}}); !res.IsError {
		t.Fatal("channel and tags together must be rejected")
	}
	call(t, cs, "send", map[string]any{"subject": "s", "as": "Sam", "channel": "dev", "content": "ship it", "tags": []string{"release"}})
	res, err := peer.CallTool(context.Background(), &mcp.CallToolParams{Name: "receive", Arguments: map[string]any{"as": "Kim"}})
	if err != nil {
		t.Fatal(err)
	}
	if text := res.Content[0].(*mcp.TextContent).Text; !strings.Contains(text, `"matched_tags":["release"]`) {
		t.Fatalf("receive: %s", text)
	}
	uout, ures := call(t, peer, "unsubscribe", map[string]any{"as": "Kim", "tags": []string{"Release"}})
	if ures.IsError {
		t.Fatal("unsubscribe tags")
	}
	if got, ok := uout["unsubscribed_tags"].([]any); !ok || len(got) != 1 || got[0] != "release" {
		t.Fatalf("unsubscribed_tags must echo the normalized set: %+v", uout)
	}
}

// TestSendAndEditMemoryCarrySubject (ADR 0010): both tool schemas list
// subject (it reaches them through bus.SendInput / bus.EditInput), both
// descriptions explain it, and a subject sent over MCP comes back on
// history.
func TestSendAndEditMemoryCarrySubject(t *testing.T) {
	cs := testSession(t)
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, tl := range tools.Tools {
		if tl.Name != "send" && tl.Name != "edit_memory" {
			continue
		}
		seen++
		j, err := json.Marshal(tl.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(j), `"subject"`) {
			t.Fatalf("%s schema lacks subject: %s", tl.Name, j)
		}
		if !strings.Contains(tl.Description, "subject") {
			t.Fatalf("%s description must explain subject: %s", tl.Name, tl.Description)
		}
	}
	if seen != 2 {
		t.Fatalf("saw %d of send and edit_memory", seen)
	}
	call(t, cs, "register", map[string]any{"name": "Sam"})
	call(t, cs, "send", map[string]any{"as": "Sam", "channel": "general", "subject": "Deploy plan", "content": "step one"})
	_, res := call(t, cs, "history", map[string]any{"as": "Sam", "channel": "general"})
	if text := res.Content[0].(*mcp.TextContent).Text; !strings.Contains(text, `"subject":"Deploy plan"`) {
		t.Fatalf("history over MCP lacks the subject: %s", text)
	}
	_, bad := call(t, cs, "send", map[string]any{"as": "Sam", "channel": "general", "subject": "two\nlines", "content": "x"})
	if !bad.IsError || !strings.Contains(bad.Content[0].(*mcp.TextContent).Text, "subject") {
		t.Fatalf("a bad subject is refused naming the field: %+v", bad)
	}
}

// TestSearchAndGetMemoryToolsUpdateAccessedAt (ADR 0013): the search and
// get_memory MCP tools each touch memory_access after their result is
// known; Bus.Search and Bus.GetMemory themselves never do (see
// TestBusReadPathsNeverTouchMemoryAccess in internal/bus), so this is the
// only place the wiring in the tool handlers is exercised.
func TestSearchAndGetMemoryToolsUpdateAccessedAt(t *testing.T) {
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

	// A second, read-only connection to the same file: memory_access has no
	// exported bus accessor (there is no legitimate caller for one outside
	// the bus package), so the test reads the table directly, the same way
	// migrate_test.go shapes a database in the bus package's own tests.
	dsn, err := bus.SQLiteDSN(cfg.DataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })

	call(t, cs, "register", map[string]any{"name": "Sam"})
	call(t, cs, "create_channel", map[string]any{"as": "Sam", "name": "mem", "kind": "memory"})
	sent, _ := call(t, cs, "send", map[string]any{"subject": "s", "as": "Sam", "channel": "mem", "content": "widget rollout notes"})
	id := int64(sent["memory_id"].(float64))

	accessedAt := func() int64 {
		var at int64
		if err := raw.QueryRow("SELECT accessed_at FROM memory_access WHERE memory_id=?", id).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	before := accessedAt()

	b.Mono = func() time.Duration { return b.Now().Sub(time.Unix(0, 0)) } // a Now jump is not a sleep
	b.Now = func() time.Time { return time.Now().Add(time.Hour) }
	call(t, cs, "search", map[string]any{"as": "Sam", "query": "widget"})
	afterSearch := accessedAt()
	if afterSearch <= before {
		t.Fatalf("the search tool must bump accessed_at on a hit: before=%d after=%d", before, afterSearch)
	}

	b.Now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	call(t, cs, "get_memory", map[string]any{"as": "Sam", "id": id})
	afterGet := accessedAt()
	if afterGet <= afterSearch {
		t.Fatalf("the get_memory tool must bump accessed_at: before=%d after=%d", afterSearch, afterGet)
	}
}

// TestSearchAndGetMemoryToolsCountServes (#53): each search hit and each
// get_memory counts one serve, once per call; history and a failed
// get_memory count nothing.
func TestSearchAndGetMemoryToolsCountServes(t *testing.T) {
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
	sent := func(content string) int64 {
		out, _ := call(t, cs, "send", map[string]any{"subject": "s", "as": "Sam", "channel": "mem", "content": content})
		return int64(out["memory_id"].(float64))
	}
	a := sent("widget alpha")
	bb := sent("widget beta")
	served := func(id int64) int {
		var n int
		if err := raw.QueryRow("SELECT served_count FROM memory_access WHERE memory_id=?", id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	want := map[int64]int{a: 0, bb: 0}
	check := func(step string) {
		t.Helper()
		for id, n := range want {
			if got := served(id); got != n {
				t.Fatalf("%s: served_count(%d) = %d, want %d", step, id, got, n)
			}
		}
	}
	check("after send")

	call(t, cs, "search", map[string]any{"as": "Sam", "query": "widget"})
	want[a]++
	want[bb]++
	check("search")

	out, _ := call(t, cs, "search", map[string]any{"as": "Sam", "query": "widget", "count": 1})
	hits := out["hits"].([]any)
	if len(hits) != 1 {
		t.Fatalf("count=1 returned %d hits", len(hits))
	}
	want[int64(hits[0].(map[string]any)["memory_id"].(float64))]++
	check("search count=1")

	call(t, cs, "search", map[string]any{"as": "Sam", "query": "widget", "channel": "mem"})
	want[a]++
	want[bb]++
	check("search channel=mem")

	call(t, cs, "get_memory", map[string]any{"as": "Sam", "id": a})
	want[a]++
	check("get_memory")

	call(t, cs, "history", map[string]any{"as": "Sam", "channel": "mem"})
	check("history")

	_, bad := call(t, cs, "get_memory", map[string]any{"as": "Sam", "id": 999999})
	if !bad.IsError {
		t.Fatalf("get_memory on an unknown id must error: %+v", bad)
	}
	check("get_memory unknown id")
}

// TestSearchToolOverTaskRowDoesNotCreateAccessRow (ADR 0013): a search hit
// on a task never creates a memory_access row for it — an insert there
// would let memory expiry delete tasks.
func TestSearchToolOverTaskRowDoesNotCreateAccessRow(t *testing.T) {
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

	dsn, err := bus.SQLiteDSN(cfg.DataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })

	call(t, cs, "register", map[string]any{"name": "Sam"})
	call(t, cs, "create_channel", map[string]any{"as": "Sam", "name": "tasks/work", "kind": "memory"})
	created, _ := call(t, cs, "task_create", map[string]any{"as": "Sam", "channel": "tasks/work", "subject": "ship the widget"})
	id := int64(created["id"].(float64))

	_, res := call(t, cs, "search", map[string]any{"as": "Sam", "query": "widget"})
	if res.IsError {
		t.Fatalf("search over a task list failed: %+v", res)
	}
	var n int
	if err := raw.QueryRow("SELECT count(*) FROM memory_access WHERE memory_id=?", id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("a search hit on a task must never create a memory_access row")
	}
}

// TestSearchTaskHitNotTouched: a task hit must not bump memory_access even
// if a row exists for its id (TouchMemoryAccess is an UPDATE, so without a
// row the call is a no-op either way; the row makes the filter observable).
func TestSearchTaskHitNotTouched(t *testing.T) {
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
	dsn, err := bus.SQLiteDSN(cfg.DataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })

	call(t, cs, "register", map[string]any{"name": "Sam"})
	call(t, cs, "create_channel", map[string]any{"as": "Sam", "name": "tasks/work", "kind": "memory"})
	created, _ := call(t, cs, "task_create", map[string]any{"as": "Sam", "channel": "tasks/work", "subject": "ship the widget"})
	id := int64(created["id"].(float64))
	const known = 12345
	if _, err := raw.Exec("INSERT OR REPLACE INTO memory_access(memory_id, accessed_at) VALUES(?,?)", id, known); err != nil {
		t.Fatal(err)
	}
	b.Now = func() time.Time { return time.Now().Add(time.Hour) }
	out, res := call(t, cs, "search", map[string]any{"as": "Sam", "query": "widget"})
	if res.IsError {
		t.Fatalf("search failed: %+v", res)
	}
	if hits, _ := out["hits"].([]any); len(hits) == 0 {
		t.Fatalf("the task hit must be returned: %+v", out)
	}
	var at int64
	if err := raw.QueryRow("SELECT accessed_at FROM memory_access WHERE memory_id=?", id).Scan(&at); err != nil {
		t.Fatal(err)
	}
	if at != known {
		t.Fatalf("a task hit touched memory_access: accessed_at=%d, want %d", at, known)
	}
}

// TestTagsOnlySearchTouchesMemoryAccess (ADR 0013 item 9, Eric 2026-11-30,
// #54): a tags-only search page touches accessed_at for every memory it
// returns, like any hit; a hit not returned (tag mismatch) is untouched.
func TestTagsOnlySearchTouchesMemoryAccess(t *testing.T) {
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
	dsn, err := bus.SQLiteDSN(cfg.DataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })

	call(t, cs, "register", map[string]any{"name": "Sam"})
	call(t, cs, "create_channel", map[string]any{"as": "Sam", "name": "notes", "kind": "memory"})
	send := func(content string, tags ...string) {
		t.Helper()
		call(t, cs, "send", map[string]any{"subject": "s", "as": "Sam", "channel": "notes", "content": content, "tags": tags})
	}
	send("hit", "deployment")
	send("miss", "other")
	const known = 12345
	if _, err := raw.Exec("UPDATE memory_access SET accessed_at=?", known); err != nil {
		t.Fatal(err)
	}
	b.Now = func() time.Time { return time.Now().Add(time.Hour) }
	out, res := call(t, cs, "search", map[string]any{"as": "Sam", "tags": []string{"deployment"}})
	if hits, _ := out["hits"].([]any); res.IsError || len(hits) != 1 {
		t.Fatalf("want one tags-only hit: %+v", out)
	}
	at := func(content string) int64 {
		t.Helper()
		var v int64
		err := raw.QueryRow("SELECT a.accessed_at FROM memory_access a JOIN messages m ON m.memory_id=a.memory_id WHERE m.content=?", content).Scan(&v)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if got := at("hit"); got <= known {
		t.Fatalf("a tags-only hit must touch accessed_at: %d", got)
	}
	if got := at("miss"); got != known {
		t.Fatalf("a memory not returned was touched: %d", got)
	}
}

func TestRegisterReturnsRepoTags(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	writeRepoFile(t, dir, `{"identity":"Sam","tags":["tmi","TMI","repo:tmi","a_b"]}`)
	cs := testSessionIn(t, dir)
	reg, _ := call(t, cs, "register", map[string]any{"name": "Sam"})
	if got := stringsOf(reg["repo_tags"]); len(got) != 2 || got[0] != "tmi" || got[1] != "repo:tmi" {
		t.Fatal(reg)
	}
	if got := stringsOf(reg["ignored_tags"]); len(got) != 1 || got[0] != "a_b" {
		t.Fatal(reg)
	}
	if got := stringsOf(reg["subscribed"]); len(got) != 1 || got[0] != "general" {
		t.Fatal("bad tags must not fail register:", reg)
	}
}

func TestRegisterOmitsRepoTagsWhenAbsent(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	writeRepoFile(t, dir, `{"identity":"Sam"}`)
	cs := testSessionIn(t, dir)
	reg, _ := call(t, cs, "register", map[string]any{"name": "Sam"})
	for _, k := range []string{"repo_tags", "ignored_tags"} {
		if _, ok := reg[k]; ok {
			t.Fatalf("%s must be omitted when empty: %v", k, reg)
		}
	}
}

// TestRegisterRecordsClientInfoFromInitialize (ADR 0015): register stores the
// name and version the client sent in the initialize handshake, discover
// returns them, and a client that sends none still registers.
func TestRegisterRecordsClientInfoFromInitialize(t *testing.T) {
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
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "claude-code", Version: "2.1.0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	call(t, cs, "register", map[string]any{"name": "Sam"})
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "discover", Arguments: map[string]any{"as": "Sam"}})
	if err != nil {
		t.Fatal(err)
	}
	var ss []map[string]any
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &ss); err != nil {
		t.Fatal(err)
	}
	if len(ss) != 1 || ss[0]["harness"] != "claude-code" || ss[0]["harness_version"] != "2.1.0" {
		t.Fatalf("discover: %v", ss)
	}
	// A client with an empty clientInfo registers and shows no harness. It
	// shares the server's process, so taking a second name is a rename.
	st2, ct2 := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, st2, nil); err != nil {
		t.Fatal(err)
	}
	cs2, err := mcp.NewClient(&mcp.Implementation{}, nil).Connect(ctx, ct2, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs2.Close() })
	if reg2, _ := call(t, cs2, "register", map[string]any{"name": "Kim", "rename": true}); reg2["as"] != "Kim" {
		t.Fatalf("register without clientInfo: %v", reg2)
	}
}

// TestTagDescriptionsStateRulesAndPatterns (#20): send and edit_memory
// state the tag rule; the four filters say a trailing * is a prefix; the
// subscribe and unsubscribe results echo normalized patterns.
func TestTagDescriptionsStateRulesAndPatterns(t *testing.T) {
	cs := testSession(t)
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"send": "1-32 characters", "edit_memory": "1-32 characters", "history": "ending in *", "search": "ending in *", "subscribe": "ending in *", "unsubscribe": "pattern"}
	for _, tl := range tools.Tools {
		s, ok := want[tl.Name]
		if !ok {
			continue
		}
		if !strings.Contains(tl.Description, s) {
			t.Fatalf("%s description must contain %q: %s", tl.Name, s, tl.Description)
		}
		if tl.Name == "subscribe" || tl.Name == "history" {
			j, err := json.Marshal(tl.InputSchema)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(j), "env:*") {
				t.Fatalf("%s tags schema must show a pattern: %s", tl.Name, j)
			}
		}
		delete(want, tl.Name)
	}
	if len(want) != 0 {
		t.Fatalf("tools not seen: %v", want)
	}
	call(t, cs, "register", map[string]any{"name": "Sam"})
	out, _ := call(t, cs, "subscribe", map[string]any{"as": "Sam", "tags": []string{"ENV:*", "failed"}})
	if fmt.Sprint(out["subscribed_tags"]) != "[env:* failed]" {
		t.Fatalf("subscribed_tags: %v", out["subscribed_tags"])
	}
	out, _ = call(t, cs, "unsubscribe", map[string]any{"as": "Sam", "tags": []string{"env:*", "failed"}})
	if fmt.Sprint(out["unsubscribed_tags"]) != "[env:* failed]" {
		t.Fatalf("unsubscribed_tags: %v", out["unsubscribed_tags"])
	}
	if _, res := call(t, cs, "history", map[string]any{"as": "Sam", "channel": "general", "tags": []string{"env_*"}}); !res.IsError {
		t.Fatal("history must reject an invalid pattern")
	}
	if _, res := call(t, cs, "send", map[string]any{"subject": "s", "as": "Sam", "channel": "general", "content": "x", "tags": []string{"env:*"}}); !res.IsError {
		t.Fatal("send must reject a pattern as a stored tag")
	}
}

// TestSearchDescriptionDocumentsPrefixTerms (ADR 0019): the search tool
// tells agents that a word ending in * matches by prefix.
func TestSearchDescriptionDocumentsPrefixTerms(t *testing.T) {
	cs := testSession(t)
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools.Tools {
		if tl.Name != "search" {
			continue
		}
		if !strings.Contains(tl.Description, "matches by prefix") {
			t.Fatalf("search description must document prefix terms: %s", tl.Description)
		}
		return
	}
	t.Fatal("search tool not registered")
}

// TestSendAndEditMemoryRejectRefs (ADR 0019): refs is gone from the tool
// schemas, so a caller still passing it gets the validation envelope
// naming the property, nothing is written, and payloads no longer carry
// a refs key.
func TestSendAndEditMemoryRejectRefs(t *testing.T) {
	cs := testSession(t)
	sam, _ := call(t, cs, "register", map[string]any{"name": "Sam"})
	call(t, cs, "create_channel", map[string]any{"as": sam["as"], "name": "mem", "kind": "memory"})
	refs := []map[string]any{{"kind": "url", "value": "https://example.com"}}

	_, res := call(t, cs, "send", map[string]any{"subject": "s", "as": sam["as"], "channel": "mem", "content": "x", "refs": refs})
	assertValidationEnvelope(t, res)
	if text := res.Content[0].(*mcp.TextContent).Text; !strings.Contains(text, "refs") {
		t.Fatalf("send error must name refs: %s", text)
	}
	// history returns a JSON array, which call's map decode leaves empty,
	// so decode the raw text here.
	_, hres := call(t, cs, "history", map[string]any{"as": sam["as"], "channel": "mem"})
	var hist []map[string]any
	if err := json.Unmarshal([]byte(hres.Content[0].(*mcp.TextContent).Text), &hist); err != nil || len(hist) != 0 {
		t.Fatalf("refused send must write nothing: %v %v", hist, err)
	}

	created, res := call(t, cs, "send", map[string]any{"subject": "s", "as": sam["as"], "channel": "mem", "content": "x"})
	if res.IsError {
		t.Fatalf("send without refs: %+v", res)
	}
	_, res = call(t, cs, "edit_memory", map[string]any{"as": sam["as"], "id": created["memory_id"], "content": "y", "refs": refs})
	assertValidationEnvelope(t, res)
	if text := res.Content[0].(*mcp.TextContent).Text; !strings.Contains(text, "refs") {
		t.Fatalf("edit_memory error must name refs: %s", text)
	}
	got, _ := call(t, cs, "get_memory", map[string]any{"as": sam["as"], "id": created["memory_id"]})
	if got["content"] != "x" {
		t.Fatalf("refused edit must leave the memory alone: %v", got)
	}
	if _, ok := got["refs"]; ok {
		t.Fatalf("payloads must not carry refs: %v", got)
	}
}

func TestRegisterRefusesTUIName(t *testing.T) {
	cs := testSession(t)
	cfg := config.Default()
	out, res := call(t, cs, "register", map[string]any{"name": cfg.TUIName})
	if !res.IsError {
		t.Fatalf("register as tui_name %q was accepted: %v", cfg.TUIName, out)
	}
	if !strings.Contains(out["message"].(string), "tui_name") || out["code"] != "validation" {
		t.Fatalf("want validation error naming tui_name, got %v", out)
	}
	for _, parent := range []string{cfg.TUIName, cfg.TUIName + "/x", "Sam/" + cfg.TUIName} {
		out, res := call(t, cs, "register", map[string]any{"name": "worker", "parent": parent})
		if !res.IsError || !strings.Contains(out["message"].(string), "tui_name") {
			t.Fatalf("parent %q: want a refusal naming tui_name, got %v", parent, out)
		}
	}
	if _, res := call(t, cs, "register", map[string]any{"name": cfg.TUIName + "-home"}); res.IsError {
		t.Fatal("register under <tui_name>-home was refused")
	}
}

// ADR 0025 decision 8 over MCP: a second top-level name on one session needs
// rename=true; the refusal tells a subagent to pass parent.
func TestRegisterRefusesParentlessRename(t *testing.T) {
	cs := testSession(t)
	call(t, cs, "register", map[string]any{"name": "Sam"})
	out, res := call(t, cs, "register", map[string]any{"name": "Kim"})
	if !res.IsError || out["code"] != "validation" {
		t.Fatalf("parentless rename accepted: %v", out)
	}
	if msg := out["message"].(string); !strings.Contains(msg, `parent="Sam"`) || !strings.Contains(msg, "rename=true") {
		t.Fatalf("refusal must name parent and rename: %s", msg)
	}
	if sub, res := call(t, cs, "register", map[string]any{"name": "worker", "parent": "Sam"}); res.IsError || sub["as"] != "Sam/worker" {
		t.Fatalf("subagent register: %v", sub)
	}
	if kim, res := call(t, cs, "register", map[string]any{"name": "Kim", "rename": true}); res.IsError || kim["as"] != "Kim" {
		t.Fatalf("rename=true: %v", kim)
	}
}

// ADR 0025 decision 9: a name a live TUI holds is refused, whatever tui_name
// says, and is free again once the TUI ends.
func TestRegisterRefusesLiveTUIName(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	tb, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tb.Close() })
	if _, err := tb.Register("boss", "", bus.TUIContext, true); err != nil {
		t.Fatal(err)
	}
	cs := sessionOn(t, cfg)
	out, res := call(t, cs, "register", map[string]any{"name": "boss"})
	if !res.IsError || out["code"] != "validation" || !strings.Contains(out["message"].(string), "TUI") {
		t.Fatalf("want validation error naming the TUI, got %v", out)
	}
	for _, in := range []map[string]any{{"name": "worker", "parent": "boss"}, {"name": "worker", "parent": "Sam/boss"}, {"name": "boss", "parent": "Sam"}} {
		out, res := call(t, cs, "register", in)
		if !res.IsError || !strings.Contains(out["message"].(string), "TUI") {
			t.Fatalf("%v poses as a running TUI: %v", in, out)
		}
	}
	if err := tb.EndSessions(); err != nil {
		t.Fatal(err)
	}
	if reg, res := call(t, cs, "register", map[string]any{"name": "boss"}); res.IsError || reg["as"] != "boss" {
		t.Fatalf("register after the TUI ended: %v", reg)
	}
}

// Only the TUI writes the tui context: an agent may not pass it, and one
// working in a directory named tui gets <parent>/tui, so its own
// re-register is never mistaken for a TUI (ADR 0025 decision 9).
func TestRegisterReservesTUIContext(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "internal", "tui")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cs := testSessionIn(t, dir)
	out, res := call(t, cs, "register", map[string]any{"name": "Sam", "context": "tui"})
	if !res.IsError || out["code"] != "validation" || !strings.Contains(out["message"].(string), "reserved") {
		t.Fatalf("explicit tui context accepted: %v", out)
	}
	for range 2 {
		if reg, res := call(t, cs, "register", map[string]any{"name": "Sam"}); res.IsError || reg["as"] != "Sam" {
			t.Fatalf("register from a tui directory: %v", reg)
		}
	}
	if got := defaultContextFor("/x/internal/tui", nil, nil); got != "internal/tui" {
		t.Fatalf("default context = %q, want internal/tui", got)
	}
}

func TestRegisterRefusesRenameWithParent(t *testing.T) {
	cs := testSession(t)
	call(t, cs, "register", map[string]any{"name": "Sam"})
	out, res := call(t, cs, "register", map[string]any{"name": "worker", "parent": "Sam", "rename": true})
	if !res.IsError || out["code"] != "validation" {
		t.Fatalf("rename with parent accepted: %v", out)
	}
}

// rename=true does not get past the live-TUI guard.
func TestRegisterRenameStillRefusesLiveTUIName(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	tb, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tb.Close() })
	if _, err := tb.Register("boss", "", bus.TUIContext, true); err != nil {
		t.Fatal(err)
	}
	cs := sessionOn(t, cfg)
	call(t, cs, "register", map[string]any{"name": "Sam"})
	if out, res := call(t, cs, "register", map[string]any{"name": "boss", "rename": true}); !res.IsError || !strings.Contains(out["message"].(string), "TUI") {
		t.Fatalf("rename onto a live TUI name accepted: %v", out)
	}
}

// TestSearchToolTagsOnly (ADR 0031): search takes tags without a query, every
// tag must match, hits come back newest first, and the input schema no longer
// requires query.
func TestSearchToolTagsOnly(t *testing.T) {
	cs := testSession(t)
	call(t, cs, "register", map[string]any{"name": "Sam"})
	send := func(content string, tags ...string) {
		t.Helper()
		call(t, cs, "send", map[string]any{"subject": "s", "as": "Sam", "channel": "general", "content": content, "tags": tags})
	}
	send("first", "deployment", "failed")
	send("second", "deployment")
	send("third", "deployment", "failed")

	out, res := call(t, cs, "search", map[string]any{"as": "Sam", "tags": []string{"deployment", "failed"}})
	if res.IsError {
		t.Fatalf("tags-only search must succeed: %+v", out)
	}
	hits, _ := out["hits"].([]any)
	if len(hits) != 2 {
		t.Fatalf("want 2 hits carrying both tags, got %+v", out)
	}
	got := []any{hits[0].(map[string]any)["content"], hits[1].(map[string]any)["content"]}
	if got[0] != "third" || got[1] != "first" {
		t.Fatalf("hits must be newest first: %v", got)
	}

	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools.Tools {
		if tl.Name != "search" {
			continue
		}
		schema, ok := tl.InputSchema.(map[string]any)
		if !ok {
			t.Fatalf("search input schema: %T", tl.InputSchema)
		}
		req, _ := schema["required"].([]any)
		for _, r := range req {
			if r == "query" {
				t.Fatalf("query must not be required: %v", req)
			}
		}
		return
	}
	t.Fatal("search tool not registered")
}

// TestHistoryTagsSchemaSaysAll (ADR 0031): the history tags parameter text
// that MCP clients show says all-of, not any-of.
func TestHistoryTagsSchemaSaysAll(t *testing.T) {
	cs := testSession(t)
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools.Tools {
		if tl.Name != "history" {
			continue
		}
		schema, _ := tl.InputSchema.(map[string]any)
		props, _ := schema["properties"].(map[string]any)
		tags, _ := props["tags"].(map[string]any)
		desc, _ := tags["description"].(string)
		if strings.Contains(desc, "at least one") || !strings.Contains(desc, "all of these tags") {
			t.Fatalf("history tags description must say all of: %q", desc)
		}
		return
	}
	t.Fatal("history tool not registered")
}

// TestSearchToolKinds (#52): kinds narrows a search through the MCP tool,
// the schema advertises it, an unknown kind is a tool error, and the
// description documents kinds and channel scope.
func TestSearchToolKinds(t *testing.T) {
	cs := testSession(t)
	sam, _ := call(t, cs, "register", map[string]any{"name": "Sam"})
	as := sam["as"]
	call(t, cs, "create_channel", map[string]any{"as": as, "name": "tasks/work", "kind": "memory"})
	call(t, cs, "create_channel", map[string]any{"as": as, "name": "notes", "kind": "memory"})
	call(t, cs, "create_channel", map[string]any{"as": as, "name": "talk"})
	created, _ := call(t, cs, "task_create", map[string]any{"as": as, "channel": "tasks/work", "subject": "ship the widget"})
	taskID := int64(created["id"].(float64))
	call(t, cs, "send", map[string]any{"subject": "s", "as": as, "channel": "notes", "content": "widget memory"})
	call(t, cs, "send", map[string]any{"subject": "s", "as": as, "channel": "talk", "content": "widget chat"})

	out, res := call(t, cs, "search", map[string]any{"as": as, "query": "widget", "kinds": []string{"tasks"}})
	if res.IsError {
		t.Fatalf("kinds=tasks failed: %+v", out)
	}
	hits, _ := out["hits"].([]any)
	if len(hits) != 1 {
		t.Fatalf("kinds=tasks want 1 hit, got %d: %+v", len(hits), out)
	}
	h := hits[0].(map[string]any)
	if mid, _ := h["memory_id"].(float64); int64(mid) != taskID {
		t.Fatalf("kinds=tasks returned %+v, want task %d", h, taskID)
	}

	_, res = call(t, cs, "search", map[string]any{"as": as, "query": "widget", "kinds": []string{"bogus"}})
	if !res.IsError {
		t.Fatal("kinds=bogus must be a tool error")
	}
	if txt := res.Content[0].(*mcp.TextContent).Text; !strings.Contains(txt, "bogus") {
		t.Fatalf("error must name the bad kind: %s", txt)
	}

	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools.Tools {
		if tl.Name != "search" {
			continue
		}
		schema, _ := json.Marshal(tl.InputSchema)
		if !strings.Contains(string(schema), `"kinds"`) {
			t.Fatalf("search input schema lacks kinds: %s", schema)
		}
		if !strings.Contains(tl.Description, "kinds") {
			t.Fatalf("description must document kinds: %s", tl.Description)
		}
		if strings.Contains(tl.Description, "ranks memories by meaning") {
			t.Fatalf("description still says semantic ranks only memories: %s", tl.Description)
		}
		return
	}
	t.Fatal("search tool not registered")
}

// TestMemoryFeedbackTool (#53): one call carries USED and INCORRECT verdicts;
// bad verdicts and empty input are validation errors.
func TestMemoryFeedbackTool(t *testing.T) {
	cs := testSession(t)
	call(t, cs, "register", map[string]any{"name": "Sam"})
	call(t, cs, "create_channel", map[string]any{"as": "Sam", "name": "mem", "kind": "memory"})
	var ids []int64
	for _, c := range []string{"one", "two"} {
		out, _ := call(t, cs, "send", map[string]any{"subject": "s", "as": "Sam", "channel": "mem", "content": c})
		ids = append(ids, int64(out["memory_id"].(float64)))
	}
	out, res := call(t, cs, "memory_feedback", map[string]any{"as": "Sam", "items": []map[string]any{
		{"memory_id": ids[0], "verdict": "USED"}, {"memory_id": ids[1], "verdict": "INCORRECT"},
	}})
	if res.IsError {
		t.Fatalf("feedback: %+v", res)
	}
	if applied, _ := out["applied"].([]any); len(applied) != 2 {
		t.Fatalf("applied = %v, want 2 items", out["applied"])
	}
	_, res = call(t, cs, "memory_feedback", map[string]any{"as": "Sam", "items": []map[string]any{{"memory_id": ids[0], "verdict": "MAYBE"}}})
	txt := res.Content[0].(*mcp.TextContent).Text
	if !res.IsError || !strings.Contains(txt, "validation") || !strings.Contains(txt, "unknown verdict") {
		t.Fatalf("MAYBE: error=%v text=%s", res.IsError, txt)
	}
	_, res = call(t, cs, "memory_feedback", map[string]any{"as": "Sam", "items": []map[string]any{}})
	if txt := res.Content[0].(*mcp.TextContent).Text; !res.IsError || !strings.Contains(txt, "validation") {
		t.Fatalf("empty items: error=%v text=%s", res.IsError, txt)
	}
}

// flaggedMemSession registers Sam, makes memory channel "mem" with two
// memories ("widget flagged", "widget fine") and flags the first.
func flaggedMemSession(t *testing.T) (cs *mcp.ClientSession, dir string, flagged, fine int64) {
	t.Helper()
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cs = sessionOn(t, cfg)
	call(t, cs, "register", map[string]any{"name": "Sam"})
	call(t, cs, "create_channel", map[string]any{"as": "Sam", "name": "mem", "kind": "memory"})
	sent := func(content string) int64 {
		out, _ := call(t, cs, "send", map[string]any{"subject": "s", "as": "Sam", "channel": "mem", "content": content})
		return int64(out["memory_id"].(float64))
	}
	flagged = sent("widget flagged")
	fine = sent("widget fine")
	out, res := call(t, cs, "memory_feedback", map[string]any{"as": "Sam", "items": []map[string]any{{"memory_id": flagged, "verdict": "INCORRECT"}}})
	if res.IsError {
		t.Fatalf("feedback: %+v", out)
	}
	return cs, cfg.DataDirectory, flagged, fine
}

func TestSearchToolCarriesIncorrect(t *testing.T) {
	cs, _, flagged, fine := flaggedMemSession(t)
	out, _ := call(t, cs, "search", map[string]any{"as": "Sam", "query": "widget"})
	hits, _ := out["hits"].([]any)
	if len(hits) != 2 {
		t.Fatalf("hits: %+v", out)
	}
	for _, h := range hits {
		m := h.(map[string]any)
		id := int64(m["memory_id"].(float64))
		switch id {
		case flagged:
			if m["incorrect"] != true {
				t.Fatalf("flagged hit lacks incorrect: %+v", m)
			}
		case fine:
			if _, ok := m["incorrect"]; ok {
				t.Fatalf("unflagged hit carries incorrect: %+v", m)
			}
		}
	}
	if int64(hits[1].(map[string]any)["memory_id"].(float64)) != flagged {
		t.Fatalf("flagged hit must rank last: %+v", hits)
	}
}

func TestGetMemoryToolCarriesIncorrect(t *testing.T) {
	cs, dir, flagged, fine := flaggedMemSession(t)
	raw := openDirectDB(t, dir)
	served := func(id int64) int {
		var n int
		if err := raw.QueryRow("SELECT served_count FROM memory_access WHERE memory_id=?", id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := served(flagged)
	out, res := call(t, cs, "get_memory", map[string]any{"as": "Sam", "id": flagged})
	if res.IsError || out["incorrect"] != true {
		t.Fatalf("flagged get_memory: %+v", out)
	}
	out, res = call(t, cs, "get_memory", map[string]any{"as": "Sam", "id": fine})
	if res.IsError {
		t.Fatalf("get_memory: %+v", out)
	}
	if _, ok := out["incorrect"]; ok {
		t.Fatalf("unflagged get_memory carries incorrect: %+v", out)
	}
	call(t, cs, "get_memory", map[string]any{"as": "Sam", "id": flagged})
	if got := served(flagged); got != before+2 {
		t.Fatalf("served_count = %d, want %d", got, before+2)
	}
}

func leaseOwner(t *testing.T, db *sql.DB) string {
	t.Helper()
	var owner string
	if err := db.QueryRow(`SELECT owner FROM leases WHERE name='maintenance'`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	return owner
}

// tick=false keeps the heartbeat but never competes for the maintenance
// lease.
func TestBackgroundLoopsNoTickDoesNotTakeLease(t *testing.T) {
	t.Parallel()
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.CleanupIntervalSeconds = 1
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b, err := bus.Open(cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	db := openDirectDB(t, cfg.DataDirectory)
	ctx, cancel := context.WithCancel(context.Background())
	wg := StartBackgroundLoops(ctx, b, cfg, log, 5*time.Millisecond, false)
	time.Sleep(1500 * time.Millisecond) // one interval is 1 s
	if o := leaseOwner(t, db); o != "" {
		t.Fatalf("tick=false took the lease: owner %q", o)
	}
	cancel()
	wg.Wait() // must not hang on the skipped tick goroutine
	_ = b.Close()
}

// tick=true (the control) takes the lease within one cleanup interval.
func TestBackgroundLoopsTickTakesLease(t *testing.T) {
	t.Parallel()
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.CleanupIntervalSeconds = 1
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b, err := bus.Open(cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	db := openDirectDB(t, cfg.DataDirectory)
	ctx, cancel := context.WithCancel(context.Background())
	wg := StartBackgroundLoops(ctx, b, cfg, log, 5*time.Millisecond, true)
	deadline := time.Now().Add(4 * time.Second)
	for leaseOwner(t, db) == "" {
		if time.Now().After(deadline) {
			t.Fatal("tick=true never took the lease")
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	wg.Wait()
	_ = b.Close()
}

func TestRegisterRefusedDuringDrainEnvelope(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cs, stranger := sessionOn(t, cfg), sessionOn(t, cfg)
	if reg, _ := call(t, cs, "register", map[string]any{"name": "Sam"}); reg["as"] != "Sam" {
		t.Fatal(reg)
	}
	ctl, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctl.Close() })
	if _, _, err := ctl.StartDrain("1"); err != nil { // Sam never replies: the drain stays open
		t.Fatal(err)
	}
	_, res := call(t, stranger, "register", map[string]any{"name": "Kim"})
	if !res.IsError {
		t.Fatalf("expected a tool error, got %+v", res)
	}
	var env struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		Retryable bool   `json:"retryable"`
	}
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &env); err != nil {
		t.Fatal(err)
	}
	if env.Code != "upgrade_in_progress" || !env.Retryable || !strings.Contains(env.Message, "phase draining") {
		t.Fatalf("envelope %+v", env)
	}
	if reg, _ := call(t, cs, "register", map[string]any{"name": "Sam"}); reg["as"] != "Sam" {
		t.Fatalf("a participant's own register was refused: %v", reg)
	}
}

func TestOnceSetFirstAndBound(t *testing.T) {
	s := newOnceSet(maxHarnessLogged)
	if maxHarnessLogged != 256 {
		t.Fatalf("maxHarnessLogged = %d, want 256", maxHarnessLogged)
	}
	for i := 0; i < maxHarnessLogged; i++ {
		k := fmt.Sprintf("k%d", i)
		if !s.first(k) {
			t.Fatalf("first(%s) = false, want true", k)
		}
		if s.first(k) {
			t.Fatalf("second first(%s) = true, want false", k)
		}
	}
	if s.first("k256") {
		t.Fatal("key 257 reported new on a full set")
	}
	if s.first("k256") {
		t.Fatal("key 257 reported new on a second call")
	}

	c := newOnceSet(4)
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if c.first("same") {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("concurrent first(same) true %d times, want 1", wins)
	}
}

// A handoff whose harness differs from the server's is logged once per
// session key, however often the key registers.
func TestHarnessMismatchLoggedOncePerKey(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	repo := repoDir(t, "repo-a", "")
	t.Chdir(repo)
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	b, err := bus.Open(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	hb, err := bus.Open(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hb.Close() })
	b.SetHarness(testHarness)
	srv := newServer(context.Background(), b, cfg, log, nil)
	st, ct := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(context.Background(), st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	h := bus.HookHandoff{SessionKey: "K1", AuthorizedRoot: repo, SuggestedName: "repo-a", Source: "startup", Harness: otherHarness}
	for i := 0; i < 2; i++ {
		if err := hb.PutHookHandoff(h); err != nil {
			t.Fatal(err)
		}
		args := map[string]any{"session_key": "K1"}
		if i > 0 {
			args["name"] = "repo-a"
		}
		reg, res := call(t, cs, "register", args)
		mustOK(t, reg, res)
	}
	want := harnessMismatchMessage(otherHarness, testHarness)
	if n := strings.Count(buf.String(), want); n != 1 {
		t.Fatalf("mismatch message logged %d times, want 1; log: %s", n, buf.String())
	}
}

// A tool call whose context ends stops waiting for a held write lock instead
// of queuing behind it (#79); without cancellation the same call waits the
// lock out and lands.
func TestToolCallStopsWaitingWhenCanceled(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cs := sessionOn(t, cfg)
	call(t, cs, "register", map[string]any{"name": "Sam"})
	call(t, cs, "create_channel", map[string]any{"as": "Sam", "name": "dev", "kind": "ordinary"})
	call(t, cs, "subscribe", map[string]any{"as": "Sam", "channel": "dev"})
	db := openDirectDB(t, cfg.DataDirectory)

	histLen := func() int {
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "history", Arguments: map[string]any{"as": "Sam", "channel": "dev"}})
		if err != nil {
			t.Fatal(err)
		}
		var msgs []any
		if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &msgs); err != nil {
			t.Fatal(err)
		}
		return len(msgs)
	}
	send := func(ctx context.Context) error {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "send", Arguments: map[string]any{"as": "Sam", "channel": "dev", "content": "x", "subject": "s"}})
		if err == nil && res.IsError {
			return errors.New(res.Content[0].(*mcp.TextContent).Text)
		}
		return err
	}
	holdThenSend := func(ctx context.Context) time.Duration {
		tx, err := db.Begin() // _txlock=immediate takes the write lock now
		if err != nil {
			t.Fatal(err)
		}
		go func() { time.Sleep(300 * time.Millisecond); _ = tx.Rollback() }()
		start := time.Now()
		if err := send(ctx); err != nil {
			t.Logf("send: %v", err)
		}
		return time.Since(start)
	}

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	if d := holdThenSend(ctx); d > 250*time.Millisecond {
		t.Fatalf("canceled send took %v; it must stop waiting for the lock", d)
	}
	time.Sleep(400 * time.Millisecond) // the lock is free; the abandoned send must not land late
	if n := histLen(); n != 0 {
		t.Fatalf("canceled send left %d messages; want 0", n)
	}
	holdThenSend(context.Background())
	if n := histLen(); n != 1 {
		t.Fatalf("uncanceled send left %d messages; want 1", n)
	}
}

// A receive whose server exit context ends (a drain) while a write lock is
// held stops waiting and reports the retryable internal give-up envelope,
// never validation (#79). The client waits on Background so the handler's
// result is observable.
func TestReceiveStopsWaitingWhenExitCanceledUnderHeldLock(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	exit, cancelExit := context.WithCancel(context.Background())
	t.Cleanup(cancelExit)
	srv := newServer(exit, b, cfg, nil, nil)
	st, ct := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(context.Background(), st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	call(t, cs, "register", map[string]any{"name": "Sam"})
	call(t, cs, "create_channel", map[string]any{"as": "Sam", "name": "dev", "kind": "ordinary"})
	call(t, cs, "subscribe", map[string]any{"as": "Sam", "channel": "dev"})
	db := openDirectDB(t, cfg.DataDirectory)
	tx, err := db.Begin() // _txlock=immediate takes the write lock now
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })

	time.AfterFunc(50*time.Millisecond, cancelExit)
	start := time.Now()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "receive", Arguments: map[string]any{"as": "Sam", "wait_seconds": 5}})
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 750*time.Millisecond {
		t.Fatalf("receive took %v after exit was canceled; it must stop waiting for the lock", d)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	var env struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		Retryable bool   `json:"retryable"`
	}
	if !res.IsError || json.Unmarshal([]byte(text), &env) != nil || env.Code != "internal" || !env.Retryable || !strings.HasPrefix(env.Message, "gave up waiting") {
		t.Fatalf("receive result = %s (IsError %v), want a retryable internal give-up envelope", text, res.IsError)
	}
}

func TestTaskCreateClaimTool(t *testing.T) {
	cs := testSession(t)
	call(t, cs, "register", map[string]any{"name": "Sam"})
	call(t, cs, "create_channel", map[string]any{"as": "Sam", "name": "tasks/work", "kind": "memory"})
	created, res := call(t, cs, "task_create", map[string]any{"as": "Sam", "channel": "tasks/work", "subject": "ship it", "claim": true})
	if res.IsError || created["status"] != "in_progress" || created["owner"] != "Sam" {
		t.Fatalf("%+v %+v", created, res)
	}
}

func TestTaskUpdateToolRequiresResult(t *testing.T) {
	cs, b := sessionWithBus(t, config.Default())

	call(t, cs, "register", map[string]any{"name": "Sam"})
	call(t, cs, "create_channel", map[string]any{"as": "Sam", "name": "tasks/work", "kind": "memory"})
	first, _ := call(t, cs, "task_create", map[string]any{"as": "Sam", "channel": "tasks/work", "subject": "one"})
	id := int64(first["id"].(float64))

	for _, force := range []bool{false, true} {
		out, res := call(t, cs, "task_update", map[string]any{"as": "Sam", "task_id": id, "status": "completed", "force": force})
		if !res.IsError || out["code"] != "validation" || out["message"] != "result is required when completing a task" {
			t.Fatalf("force=%v: want result-required error, got %v", force, out)
		}
	}
	out, res := call(t, cs, "task_update", map[string]any{"as": "Sam", "task_id": id, "status": "completed", "result": "done: merged"})
	if res.IsError || out["task"].(map[string]any)["result"] != "done: merged" {
		t.Fatalf("complete with result: %v", out)
	}

	// A task completed without a result (as the agentbus TUI does) stays editable.
	second, _ := call(t, cs, "task_create", map[string]any{"as": "Sam", "channel": "tasks/work", "subject": "two"})
	id2 := int64(second["id"].(float64))
	done := "completed"
	if _, err := b.TaskUpdate("Sam", bus.TaskPatch{ID: id2, Status: &done}); err != nil {
		t.Fatal(err)
	}
	if out, res := call(t, cs, "task_update", map[string]any{"as": "Sam", "task_id": id2, "description": "more"}); res.IsError {
		t.Fatalf("edit of a result-less completed task: %v", out)
	}
}

func TestSendRequiresSubject(t *testing.T) {
	cs := testSession(t)
	call(t, cs, "register", map[string]any{"name": "Sam"})
	call(t, cs, "create_channel", map[string]any{"as": "Sam", "name": "general", "kind": "ordinary"})
	for _, subject := range []string{"   ", "\u200b\ufeff \u200b"} {
		out, res := call(t, cs, "send", map[string]any{"as": "Sam", "channel": "general", "subject": subject, "content": "x"})
		if !res.IsError || out["code"] != "validation" || out["message"] != "subject is required" {
			t.Fatalf("subject %q: want subject-required error, got %v", subject, out)
		}
	}
	if out, res := call(t, cs, "send", map[string]any{"as": "Sam", "channel": "general", "subject": "Title", "content": "x"}); res.IsError {
		t.Fatalf("send with subject: %v", out)
	}
	_, h := call(t, cs, "history", map[string]any{"as": "Sam", "channel": "general"})
	if text := h.Content[0].(*mcp.TextContent).Text; strings.Count(text, `"seq"`) != 1 {
		t.Fatalf("history should hold exactly one message: %s", text)
	}
}

func TestCreateStandingListReportsStanding(t *testing.T) {
	cs := testSession(t)
	call(t, cs, "register", map[string]any{"name": "Sam"})
	_, res := call(t, cs, "create_channel", map[string]any{"as": "Sam", "name": "tasks/repo-x", "kind": "memory", "standing": true})
	var c bus.Channel
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &c); err != nil || !c.Standing {
		t.Fatalf("create_channel = %+v, %v", res.Content[0], err)
	}
}

func TestRegisterReturnsTaskListsAndOpenTasks(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	writeRepoFile(t, dir, `{"identity":"proj"}`)
	cs := testSessionIn(t, dir)
	call(t, cs, "register", map[string]any{"name": "Sam"})
	call(t, cs, "create_channel", map[string]any{"as": "Sam", "name": "tasks/work", "kind": "memory"})
	call(t, cs, "task_create", map[string]any{"as": "Sam", "channel": "tasks/work", "subject": "do it", "description": "how", "claim": true})
	reg, _ := call(t, cs, "register", map[string]any{"name": "Sam"})
	lists, _ := reg["task_lists"].(map[string]any)
	if lists["repo"] != "tasks/repo-proj" || lists["agent"] != "tasks/agent-Sam" || reg["human"] != config.Default().TUIName {
		t.Fatal(reg)
	}
	mine, _ := reg["my_tasks"].([]any)
	if len(mine) != 1 {
		t.Fatal(reg)
	}
	if tk := mine[0].(map[string]any); tk["subject"] != "do it" || tk["channel"] != "tasks/work" || tk["description"] != nil {
		t.Fatal(tk)
	}

	sub, _ := call(t, cs, "register", map[string]any{"name": "child", "parent": "Sam"})
	for _, k := range []string{"task_lists", "my_tasks", "human"} {
		if _, ok := sub[k]; ok {
			t.Fatalf("a subagent has no %s: %v", k, sub)
		}
	}

	if err := os.Remove(filepath.Join(dir, ".local", "agentbus.json")); err != nil {
		t.Fatal(err)
	}
	reg, _ = call(t, cs, "register", map[string]any{"name": "Sam"})
	lists, _ = reg["task_lists"].(map[string]any)
	if _, ok := lists["repo"]; ok || lists["agent"] != "tasks/agent-Sam" {
		t.Fatal(reg)
	}
}
