package codexwake

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/ericfitz/agentbus/internal/codexwake/fakedaemon"
)

const tid = "00000000-0000-7000-8000-000000000001"

func dial(t *testing.T, d *fakedaemon.Daemon) *Client {
	t.Helper()
	c, err := Dial(context.Background(), DialOptions{SocketPath: d.SocketPath(), Version: "test", ThreadID: tid})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func shortRequestTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	old := requestTimeout
	requestTimeout = d
	t.Cleanup(func() { requestTimeout = old })
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if f() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestDialInitializes(t *testing.T) {
	d := fakedaemon.Start(t)
	dial(t, d)
	eventually(t, "initialized", func() bool { return len(d.Requests("initialized")) == 1 })
	if m := d.Methods(); !slices.Equal(m, []string{"initialize", "initialized"}) {
		t.Fatalf("methods = %v", m)
	}
	var p struct {
		ClientInfo   struct{ Name, Version string }
		Capabilities struct {
			OptOutNotificationMethods []string `json:"optOutNotificationMethods"`
		}
	}
	if err := json.Unmarshal(d.Requests("initialize")[0], &p); err != nil {
		t.Fatal(err)
	}
	if p.ClientInfo.Name != "agentbus" || p.ClientInfo.Version != "test" {
		t.Fatalf("clientInfo = %+v", p.ClientInfo)
	}
	want := []string{"thread/goal/updated", "account/updated", "remoteControl/status/changed", "thread/closed"}
	if !slices.Equal(p.Capabilities.OptOutNotificationMethods, want) {
		t.Fatalf("optOut = %v", p.Capabilities.OptOutNotificationMethods)
	}
}

// TestDialFramesCarryNoJSONRPC checks the bytes the client really sent.
func TestDialFramesCarryNoJSONRPC(t *testing.T) {
	s := startScripted(t)
	c, err := Dial(context.Background(), DialOptions{SocketPath: s.path, Version: "t", ThreadID: tid})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	eventually(t, "initialized frame", func() bool { return len(s.frames()) == 2 })
	for i, want := range []string{"initialize", "initialized"} {
		var m map[string]json.RawMessage
		if err := json.Unmarshal([]byte(s.frames()[i]), &m); err != nil {
			t.Fatal(err)
		}
		if _, bad := m["jsonrpc"]; bad {
			t.Fatalf("frame %d carries jsonrpc: %s", i, s.frames()[i])
		}
		if string(m["method"]) != `"`+want+`"` {
			t.Fatalf("frame %d = %s, want method %s", i, s.frames()[i], want)
		}
	}
}

func TestDialToleratesEarlyNotification(t *testing.T) {
	d := fakedaemon.Start(t)
	// The fake sends remoteControl/status/changed right after the initialize
	// response, before the client's initialized.
	c := dial(t, d)
	select {
	case <-c.Done():
		t.Fatal("connection ended")
	default:
	}
}

func TestDialFailsWhenInitializeRefused(t *testing.T) {
	d := fakedaemon.Start(t)
	d.FailInitialize("nope")
	_, err := Dial(context.Background(), DialOptions{SocketPath: d.SocketPath(), Version: "t", ThreadID: tid})
	var re *RPCError
	if !errors.As(err, &re) || !strings.Contains(re.Message, "nope") {
		t.Fatalf("err = %v", err)
	}
	if n := d.Connections(); n != 1 {
		t.Fatalf("connections = %d, want 1", n)
	}

	// The server side sees the client hang up.
	sc := startScripted(t)
	sc.failInit = true
	if _, err := Dial(context.Background(), DialOptions{SocketPath: sc.path, Version: "t", ThreadID: tid}); err == nil {
		t.Fatal("Dial succeeded")
	}
	select {
	case <-sc.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("connection left open after a failed Dial")
	}
}

func TestDialNoListener(t *testing.T) {
	d := fakedaemon.Start(t)
	d.Stop()
	start := time.Now()
	_, err := Dial(context.Background(), DialOptions{SocketPath: d.SocketPath(), Version: "t", ThreadID: tid})
	if err == nil {
		t.Fatal("Dial succeeded with no listener")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("Dial took %v", time.Since(start))
	}
}

func TestLoadedThreadsFollowsCursor(t *testing.T) {
	d := fakedaemon.Start(t)
	ids := []string{"a", "b", "c"}
	for _, id := range ids {
		d.AddThread(id, "idle")
	}
	old := loadedPageSize
	loadedPageSize = 2
	t.Cleanup(func() { loadedPageSize = old })
	c := dial(t, d)
	got, err := c.LoadedThreads(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, ids) {
		t.Fatalf("got %v", got)
	}
	if n := len(d.Requests("thread/loaded/list")); n != 2 {
		t.Fatalf("pages = %d, want 2", n)
	}
}

func TestThreadStatus(t *testing.T) {
	for _, s := range []string{"idle", "active", "notLoaded", "systemError", "weird"} {
		t.Run(s, func(t *testing.T) {
			d := fakedaemon.Start(t)
			d.AddThread(tid, s)
			c := dial(t, d)
			got, err := c.ThreadStatus(context.Background())
			if err != nil || string(got) != s {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
}

// scripted is a daemon whose thread/read reply is chosen by the test. A nil
// reply makes it stay silent.
type scripted struct {
	path     string
	read     chan json.RawMessage // result for thread/read; nil entry = no answer
	frame    chan []byte          // extra frames the server writes
	failInit bool
	closed   chan struct{} // closed when the handler's connection ends

	mu   sync.Mutex
	raw  []string                   // every frame received, in order
	list func(call int) (any, bool) // thread/loaded/list result; nil: no answer
	nlst int
}

func (s *scripted) frames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.raw...)
}

func startScripted(t *testing.T) *scripted {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a Unix socket")
	}
	dir, err := os.MkdirTemp("/tmp", "abs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	s := &scripted{path: filepath.Join(dir, "s"), read: make(chan json.RawMessage, 8), frame: make(chan []byte, 8), closed: make(chan struct{})}
	ln, err := net.Listen("unix", s.path)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(s.handle), ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return s
}

func (s *scripted) handle(w http.ResponseWriter, r *http.Request) {
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = ws.CloseNow() }()
	defer close(s.closed)
	ctx := r.Context()
	for {
		_, data, err := ws.Read(ctx)
		if err != nil {
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.Unmarshal(data, &req)
		s.mu.Lock()
		s.raw = append(s.raw, string(data))
		s.mu.Unlock()
		switch req.Method {
		case "thread/loaded/list":
			s.mu.Lock()
			s.nlst++
			n, f := s.nlst, s.list
			s.mu.Unlock()
			if f == nil {
				continue
			}
			res, _ := f(n)
			b, _ := json.Marshal(map[string]any{"id": req.ID, "result": res})
			_ = ws.Write(ctx, websocket.MessageText, b)
		case "initialize":
			if s.failInit {
				b, _ := json.Marshal(map[string]any{"id": req.ID, "error": map[string]any{"code": -32603, "message": "refused"}})
				_ = ws.Write(ctx, websocket.MessageText, b)
				continue
			}
			b, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{}})
			_ = ws.Write(ctx, websocket.MessageText, b)
		case "thread/read":
			res := <-s.read
			if res == nil {
				continue
			}
			b, _ := json.Marshal(map[string]any{"id": req.ID, "result": res})
			_ = ws.Write(ctx, websocket.MessageText, b)
		}
	}
}

func TestThreadStatusMalformed(t *testing.T) {
	for name, res := range map[string]string{
		"no thread":    `{}`,
		"no status":    `{"thread":{"id":"x"}}`,
		"numeric type": `{"thread":{"status":{"type":5}}}`,
		"empty type":   `{"thread":{"status":{"type":""}}}`,
		"null type":    `{"thread":{"status":{"type":null}}}`,
		"not object":   `[]`,
	} {
		t.Run(name, func(t *testing.T) {
			s := startScripted(t)
			c, err := Dial(context.Background(), DialOptions{SocketPath: s.path, Version: "t", ThreadID: tid})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			s.read <- json.RawMessage(res)
			st, err := c.ThreadStatus(context.Background())
			if err == nil {
				t.Fatalf("got status %q and nil error", st)
			}
		})
	}
}

func TestThreadStatusRPCError(t *testing.T) {
	d := fakedaemon.Start(t)
	d.FailRead(&fakedaemon.RPCError{Code: -32603, Message: "no rollout"})
	c := dial(t, d)
	_, err := c.ThreadStatus(context.Background())
	var re *RPCError
	if !errors.As(err, &re) || re.Message != "no rollout" || re.Code != -32603 {
		t.Fatalf("err = %v", err)
	}
}

func TestChangedCoalesces(t *testing.T) {
	d := fakedaemon.Start(t)
	d.AddThread(tid, "idle")
	d.AddThread("other", "idle")
	c := dial(t, d)
	for _, s := range []string{"active", "idle", "active", "idle", "active"} {
		d.SetStatus(tid, s)
	}
	eventually(t, "a token", func() bool { return len(c.Changed()) == 1 })
	// A later barrier proves the earlier frames were all processed.
	d.SetStatus("other", "active")
	d.Send(`{"method":"turn/started","params":{"threadId":"` + tid + `"}}`)
	if _, err := c.ThreadStatus(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-c.Changed()
	select {
	case <-c.Changed():
		t.Fatal("second token, or a token for another thread or method")
	default:
	}
	d.SetStatus("other", "idle")
	d.Send(`{"method":"turn/started","params":{"threadId":"` + tid + `"}}`)
	if _, err := c.ThreadStatus(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.Changed():
		t.Fatal("token for another thread or method")
	default:
	}
}

func TestClientSendsOnlyAllowedMethods(t *testing.T) {
	d := fakedaemon.Start(t)
	d.AddThread(tid, "idle")
	c := dial(t, d)
	if _, err := c.LoadedThreads(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ThreadStatus(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = c.Changed()
	_ = c.Done()
	_ = c.Close()
	allowed := []string{"initialize", "initialized", "thread/loaded/list", "thread/read"}
	for _, m := range d.Methods() {
		if !slices.Contains(allowed, m) {
			t.Fatalf("sent %q; allowed %v", m, allowed)
		}
	}
	for _, m := range allowed {
		if len(d.Requests(m)) == 0 {
			t.Fatalf("test never exercised %q", m)
		}
	}
}

func TestClientSurvivesLargeFrame(t *testing.T) {
	d := fakedaemon.Start(t)
	d.AddThread(tid, "idle")
	c := dial(t, d)
	d.Send(`{"method":"item/agentMessage/delta","params":{"delta":"` + strings.Repeat("x", 1<<20) + `"}}`)
	st, err := c.ThreadStatus(context.Background())
	if err != nil || st != StatusIdle {
		t.Fatalf("got %q, %v", st, err)
	}
	select {
	case <-c.Done():
		t.Fatal("connection ended")
	default:
	}
}

func TestClientIgnoresUnknownAndServerRequests(t *testing.T) {
	d := fakedaemon.Start(t)
	d.AddThread(tid, "idle")
	c := dial(t, d)
	d.Send(`{"method":"some/unknown","params":{}}`)
	d.Send(`{"id":99,"method":"item/commandExecution/requestApproval","params":{}}`)
	d.Send(`not json at all`)
	if _, err := c.ThreadStatus(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Barrier: the first response was read after the server request, so a
	// reply would already be on the wire; a second round trip makes the fake
	// process it before we look.
	if _, err := c.ThreadStatus(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, r := range d.Replies() {
		t.Fatalf("client sent an unrequested frame: %s", r)
	}
}

// The server-request warning goes to the injected logger (so to agentbus.log),
// once per method, not to the global slog.
func TestServerRequestWarningUsesInjectedLogger(t *testing.T) {
	d := fakedaemon.Start(t)
	d.AddThread(tid, "idle")
	rec := &logRec{}
	c, err := Dial(context.Background(), DialOptions{SocketPath: d.SocketPath(), Version: "t", ThreadID: tid, Log: slog.New(rec)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	d.Send(`{"id":98,"method":"item/commandExecution/requestApproval","params":{}}`)
	d.Send(`{"id":99,"method":"item/commandExecution/requestApproval","params":{}}`)
	for i := 0; i < 2; i++ { // barrier: the server frames were read before these replies
		if _, err := c.ThreadStatus(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := rec.count(slog.LevelWarn, "ignoring it"); n != 1 {
		t.Fatalf("warnings on the injected logger = %d, want 1", n)
	}
}

func TestLoadedThreadsCursorDoesNotAdvance(t *testing.T) {
	s := startScripted(t)
	s.list = func(int) (any, bool) {
		return map[string]any{"data": []string{"a"}, "nextCursor": "same"}, true
	}
	c, err := Dial(context.Background(), DialOptions{SocketPath: s.path, Version: "t", ThreadID: tid})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if _, err := c.LoadedThreads(context.Background()); err == nil || !strings.Contains(err.Error(), "did not advance") {
		t.Fatalf("err = %v", err)
	}
	if n := s.nlst; n != 2 {
		t.Fatalf("pages fetched = %d, want 2", n)
	}
}

func TestLoadedThreadsPageCap(t *testing.T) {
	s := startScripted(t)
	s.list = func(n int) (any, bool) {
		return map[string]any{"data": []string{}, "nextCursor": strconv.Itoa(n)}, true
	}
	c, err := Dial(context.Background(), DialOptions{SocketPath: s.path, Version: "t", ThreadID: tid})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if _, err := c.LoadedThreads(context.Background()); err == nil || !strings.Contains(err.Error(), "too many pages") {
		t.Fatalf("err = %v", err)
	}
}

func TestRequestTimeoutClosesConnection(t *testing.T) {
	shortRequestTimeout(t, 150*time.Millisecond)
	s := startScripted(t)
	c, err := Dial(context.Background(), DialOptions{SocketPath: s.path, Version: "t", ThreadID: tid})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	s.read <- nil // never answered
	start := time.Now()
	if _, err := c.ThreadStatus(context.Background()); err == nil {
		t.Fatal("expected a timeout error")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("took %v", time.Since(start))
	}
	select {
	case <-c.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("Done did not close")
	}
}

func TestCloseEndsDone(t *testing.T) {
	d := fakedaemon.Start(t)
	d.AddThread(tid, "idle")
	c := dial(t, d)
	_ = c.Close()
	select {
	case <-c.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("Done did not close")
	}
	errc := make(chan error, 1)
	go func() { _, err := c.ThreadStatus(context.Background()); errc <- err }()
	select {
	case err := <-errc:
		if err == nil {
			t.Fatal("call after Close succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("call after Close hung")
	}
	if err := c.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		t.Logf("second Close: %v", err)
	}
}

func TestConnectionLossEndsDone(t *testing.T) {
	d := fakedaemon.Start(t)
	c := dial(t, d)
	d.DropConnections()
	select {
	case <-c.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("Done did not close after the daemon dropped us")
	}
}
