package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/procs"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func wantRestartRequired(t *testing.T, res *mcp.CallToolResult, tool string) {
	t.Helper()
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !res.IsError || !ok {
		t.Fatalf("%s: want a refusal, got %+v", tool, res)
	}
	var env struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		Retryable bool   `json:"retryable"`
	}
	if err := json.Unmarshal([]byte(tc.Text), &env); err != nil {
		t.Fatalf("%s: %q: %v", tool, tc.Text, err)
	}
	if env.Code != "restart_required" || env.Retryable || env.Message != restartRequiredMessage {
		t.Fatalf("%s: envelope %+v", tool, env)
	}
}

func TestRefuseWhenDrained(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	e := sessionAndBus(t, cfg)
	reg, res := call(t, e.cs, "register", map[string]any{"name": "Sam", "session_key": "K-sam"})
	mustOK(t, reg, res)
	if _, _, err := e.hb.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	// While draining nothing is refused.
	if _, res := call(t, e.cs, "list_channels", map[string]any{"as": "Sam"}); res.IsError {
		t.Fatalf("list_channels refused while draining: %+v", res.Content[0])
	}
	if _, err := e.hb.ForceDrain(); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"list_channels", "send", "register", "set_status", "discover"} {
		_, res := call(t, e.cs, tool, map[string]any{"as": "Sam", "name": "Sam", "channel": "general", "content": "x", "text": "x"})
		wantRestartRequired(t, res, tool)
	}
	out, res := call(t, e.cs, "receive", map[string]any{"as": "Sam"})
	mustOK(t, out, res)
	var sawFinal bool
	for _, m := range out["messages"].([]any) {
		if m.(map[string]any)["sender"] == bus.CoordinatorName && m.(map[string]any)["subject"] != "Agentbus upgrade: pause and reply" {
			sawFinal = true
		}
	}
	if !sawFinal {
		t.Fatalf("receive lacks the final DM: %v", out)
	}
	// A process opened after final_at is refused nothing.
	time.Sleep(5 * time.Millisecond)
	e2 := sessionAndBus(t, cfg)
	// Still in final: the new process (opened after final_at, so not drained)
	// is not refused with restart_required. A keyless call is rejected for its
	// missing "as" instead, which only happens past the drain check; this
	// fails if DrainedErr ignores OpenedAt.
	if _, res := call(t, e2.cs, "discover", map[string]any{}); res.IsError {
		tc := res.Content[0].(*mcp.TextContent).Text
		if strings.Contains(tc, "restart_required") {
			t.Fatalf("new process refused during final: %s", tc)
		}
	}
	// Pat is not a participant: while Sam holds the old row it is refused with
	// upgrade_in_progress, never restart_required.
	e3 := sessionAndBus(t, cfg)
	_, res = call(t, e3.cs, "register", map[string]any{"name": "Pat"})
	if !res.IsError {
		t.Fatalf("register Pat succeeded during final")
	}
	var env struct{ Code string }
	tc := res.Content[0].(*mcp.TextContent).Text
	if err := json.Unmarshal([]byte(tc), &env); err != nil {
		t.Fatalf("register Pat: %q: %v", tc, err)
	}
	if env.Code != "upgrade_in_progress" {
		t.Fatalf("register Pat code = %q, want upgrade_in_progress: %s", env.Code, tc)
	}
	// Sam is a participant (registering it ends final, so Pat is tried
	// first): the new process registers Sam with the same
	// session_key (a restart) and is refused nothing.
	reg, res = call(t, e2.cs, "register", map[string]any{"name": "Sam", "session_key": "K-sam"})
	mustOK(t, reg, res)
	if reg["as"] != "Sam" {
		t.Fatalf("register as = %v, want Sam", reg["as"])
	}
	if _, res := call(t, e2.cs, "list_channels", map[string]any{"as": "Sam"}); res.IsError {
		t.Fatalf("list_channels as Sam refused: %+v", res.Content[0])
	}
}

func TestWatchDrain(t *testing.T) {
	type st struct {
		drained, delivered bool
		left               time.Duration
		err                error
	}
	run := func(t *testing.T, state func() st, wait time.Duration) (exits int32) {
		t.Helper()
		var n atomic.Int32
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			watchDrain(ctx, time.Millisecond, 20*time.Millisecond, func() (bool, bool, time.Duration, error) {
				s := state()
				return s.drained, s.delivered, s.left, s.err
			}, func() { n.Add(1) })
		}()
		select {
		case <-done:
		case <-time.After(wait):
			cancel()
			<-done
		}
		return n.Load()
	}
	t.Run("exits once after delivered holds for linger", func(t *testing.T) {
		start := time.Now()
		var calls atomic.Int32
		n := run(t, func() st { calls.Add(1); return st{true, true, time.Hour, nil} }, 2*time.Second)
		if n != 1 {
			t.Fatalf("exit called %d times", n)
		}
		if time.Since(start) < 20*time.Millisecond {
			t.Fatal("exited before the linger")
		}
	})
	t.Run("delivered that flickers does not exit", func(t *testing.T) {
		var calls atomic.Int32
		n := run(t, func() st { return st{true, calls.Add(1)%2 == 0, time.Hour, nil} }, 200*time.Millisecond)
		if n != 0 {
			t.Fatalf("exit called %d times", n)
		}
	})
	t.Run("exits when the grace runs out", func(t *testing.T) {
		if n := run(t, func() st { return st{true, false, 0, nil} }, 2*time.Second); n != 1 {
			t.Fatalf("exit called %d times", n)
		}
	})
	t.Run("never exits when not drained", func(t *testing.T) {
		if n := run(t, func() st { return st{false, true, -time.Hour, nil} }, 100*time.Millisecond); n != 0 {
			t.Fatalf("exit called %d times", n)
		}
	})
	t.Run("a state error does not exit", func(t *testing.T) {
		if n := run(t, func() st { return st{true, true, -time.Hour, errors.New("boom")} }, 100*time.Millisecond); n != 0 {
			t.Fatalf("exit called %d times", n)
		}
	})
	t.Run("canceling ends it without exit", func(t *testing.T) {
		if n := run(t, func() st { return st{true, false, time.Hour, nil} }, 50*time.Millisecond); n != 0 {
			t.Fatalf("exit called %d times", n)
		}
	})
}

// A drained server blocked inside receive with wait_seconds must exit on the
// linger rule, not when the wait ends (up to receive_max_wait_seconds later).
func TestDrainedServerExitsWhileReceiveWaits(t *testing.T) {
	dir := t.TempDir()
	writeConfig(t, dir, `{}`)
	cfg := config.Default()
	cfg.DataDirectory = dir
	hb, err := bus.Open(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hb.Close() })
	p := spawn(t, dir)
	if _, e := p.call(t, "register", map[string]any{"name": "Sam"}); e != "" {
		t.Fatal(e)
	}
	if _, _, err := hb.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if _, e := p.call(t, "send", map[string]any{"subject": "s", "as": "Sam", "channel": bus.DMChannel(bus.CoordinatorName), "content": "ready"}); e != "" {
		t.Fatal(e)
	}
	if st, err := hb.ForceDrain(); err != nil || st.Phase != bus.DrainFinal {
		t.Fatalf("%+v %v", st, err)
	}
	out, e := p.call(t, "receive", map[string]any{"as": "Sam"}) // hands out the final DM
	if e != "" {
		t.Fatal(e)
	}
	batch, _ := out["batch"].(string)
	if batch == "" {
		t.Fatalf("no batch token: %v", out)
	}
	exited := make(chan struct{})
	go func() {
		_ = p.cs.Wait()
		close(exited)
	}()
	// Acks the final DM and then waits the full 60 s for more.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		_, _ = p.cs.CallTool(ctx, &mcp.CallToolParams{Name: "receive", Arguments: map[string]any{"as": "Sam", "ack": batch, "wait_seconds": 60}})
	}()
	select {
	case <-exited:
	case <-time.After(25 * time.Second):
		t.Fatal("the drained server was still running 25 s after its final DM was read, with a receive wait in flight")
	}
}

func TestHarnessMismatchMessage(t *testing.T) {
	a := procs.Ref{Pid: 10, Start: 111}
	if got := harnessMismatchMessage(a, procs.Ref{Pid: 20, Start: 111}); strings.Contains(got, "started") || !strings.Contains(got, "10") || !strings.Contains(got, "20") {
		t.Fatalf("different pids: %q", got)
	}
	got := harnessMismatchMessage(a, procs.Ref{Pid: 10, Start: 222})
	if !strings.Contains(got, "started 111") || !strings.Contains(got, "started 222") {
		t.Fatalf("equal pids must name the start times: %q", got)
	}
}

// The middleware fails open: anything it cannot read as a tools/call, and
// every other method, reaches the next handler even on a drained server.
func TestRefuseWhenDrainedFallsThrough(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	e := sessionAndBus(t, cfg)
	reg, res := call(t, e.cs, "register", map[string]any{"name": "Sam"})
	mustOK(t, reg, res)
	if _, _, err := e.hb.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.hb.ForceDrain(); err != nil {
		t.Fatal(err)
	}
	if !drainedNow(t, e.b) {
		t.Fatal("setup: the server's bus is not drained")
	}
	var calls int
	next := func(context.Context, string, mcp.Request) (mcp.Result, error) {
		calls++
		return &mcp.CallToolResult{}, nil
	}
	h := refuseWhenDrained(e.b)(next)
	// Control: a well-formed tools/call is refused and next is not called.
	raw := &mcp.ServerRequest[*mcp.CallToolParamsRaw]{Params: &mcp.CallToolParamsRaw{Name: "send"}}
	got, err := h(context.Background(), "tools/call", raw)
	if err != nil || calls != 0 {
		t.Fatalf("control: calls=%d err=%v", calls, err)
	}
	wantRestartRequired(t, got.(*mcp.CallToolResult), "send")
	// Parameters of another type under tools/call.
	other := &mcp.ServerRequest[*mcp.ListToolsParams]{Params: &mcp.ListToolsParams{}}
	if _, err := h(context.Background(), "tools/call", other); err != nil || calls != 1 {
		t.Fatalf("other params: calls=%d err=%v", calls, err)
	}
	// Another method.
	if _, err := h(context.Background(), "tools/list", other); err != nil || calls != 2 {
		t.Fatalf("tools/list: calls=%d err=%v", calls, err)
	}
}

// A refusal that cannot be marshaled goes to the next handler.
func TestRefuseWhenDrainedMarshalFailureFallsThrough(t *testing.T) { // no t.Parallel: replaces a seam
	saved := marshalRefusal
	marshalRefusal = func(any) ([]byte, error) { return nil, errors.New("marshal boom") }
	t.Cleanup(func() { marshalRefusal = saved })
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	e := sessionAndBus(t, cfg)
	reg, res := call(t, e.cs, "register", map[string]any{"name": "Sam"})
	mustOK(t, reg, res)
	if _, _, err := e.hb.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.hb.ForceDrain(); err != nil {
		t.Fatal(err)
	}
	if !drainedNow(t, e.b) {
		t.Fatal("setup: the server's bus is not drained")
	}
	want := &mcp.CallToolResult{}
	var calls int
	next := func(context.Context, string, mcp.Request) (mcp.Result, error) {
		calls++
		return want, nil
	}
	h := refuseWhenDrained(e.b)(next)
	raw := &mcp.ServerRequest[*mcp.CallToolParamsRaw]{Params: &mcp.CallToolParamsRaw{Name: "send"}}
	got, err := h(context.Background(), "tools/call", raw)
	if err != nil || calls != 1 || got != mcp.Result(want) {
		t.Fatalf("calls=%d err=%v got=%v, want next's result after one call", calls, err, got)
	}
}

// breakDrainRow makes the drain row unreadable by renaming its table; the
// returned func puts it back.
func breakDrainRow(t *testing.T, e *projEnv) (restore func()) {
	t.Helper()
	if _, err := e.raw.Exec("ALTER TABLE upgrade_drain RENAME TO upgrade_drain_gone"); err != nil {
		t.Fatal(err)
	}
	return func() {
		if _, err := e.raw.Exec("ALTER TABLE upgrade_drain_gone RENAME TO upgrade_drain"); err != nil {
			t.Fatal(err)
		}
	}
}

// An unreadable drain state refuses every tool call but receive with a
// retryable internal envelope that says to retry, never reaches the next
// handler, and is not cached: the next call after a good read passes.
func TestRefuseWhenDrainedReadErrorRefusesRetryable(t *testing.T) {
	e := newProjEnv(t)
	var calls int
	next := func(context.Context, string, mcp.Request) (mcp.Result, error) {
		calls++
		return &mcp.CallToolResult{}, nil
	}
	h := refuseWhenDrained(e.b)(next)
	tool := func(name string) mcp.Request {
		return &mcp.ServerRequest[*mcp.CallToolParamsRaw]{Params: &mcp.CallToolParamsRaw{Name: name}}
	}
	restore := breakDrainRow(t, e)
	for _, name := range []string{"send", "list_channels", "register"} {
		got, err := h(context.Background(), "tools/call", tool(name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		res := got.(*mcp.CallToolResult)
		if !res.IsError || len(res.Content) != 1 {
			t.Fatalf("%s: want a refusal, got %+v", name, res)
		}
		tc, ok := res.Content[0].(*mcp.TextContent)
		if !ok {
			t.Fatalf("%s: want text content, got %+v", name, res.Content[0])
		}
		var env struct {
			Code      string `json:"code"`
			Message   string `json:"message"`
			Retryable bool   `json:"retryable"`
		}
		if err := json.Unmarshal([]byte(tc.Text), &env); err != nil {
			t.Fatalf("%s: %q: %v", name, tc.Text, err)
		}
		if env.Code != "internal" || !env.Retryable || !strings.Contains(strings.ToLower(env.Message), "retry") ||
			!strings.Contains(env.Message, "upgrade state") || strings.Contains(strings.ToLower(env.Message), "restart") {
			t.Fatalf("%s: envelope %+v", name, env)
		}
	}
	if calls != 0 {
		t.Fatalf("next reached %d times on a read error", calls)
	}
	// receive still passes, so the final DM can be read.
	if _, err := h(context.Background(), "tools/call", tool("receive")); err != nil || calls != 1 {
		t.Fatalf("receive: calls=%d err=%v", calls, err)
	}
	// The read works again: nothing was cached, the call passes.
	restore()
	if _, err := h(context.Background(), "tools/call", tool("send")); err != nil || calls != 2 {
		t.Fatalf("after recovery: calls=%d err=%v", calls, err)
	}
}

// drainedNow is DrainedErr that fails the test on a read error.
func drainedNow(t *testing.T, b *bus.Bus) bool {
	t.Helper()
	d, err := b.DrainedErr()
	if err != nil {
		t.Fatal(err)
	}
	return d
}
