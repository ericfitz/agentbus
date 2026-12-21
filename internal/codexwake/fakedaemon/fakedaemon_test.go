package fakedaemon

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const testTimeout = 5 * time.Second

func dial(t *testing.T, d *Daemon) *websocket.Conn {
	t.Helper()
	ws, _, err := tryDial(d)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = ws.CloseNow() })
	return ws
}

func tryDial(d *Daemon) (*websocket.Conn, *http.Response, error) {
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	hc := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var nd net.Dialer
			return nd.DialContext(ctx, "unix", d.SocketPath())
		},
	}}
	return websocket.Dial(ctx, "ws://localhost/", &websocket.DialOptions{HTTPClient: hc})
}

func send(t *testing.T, ws *websocket.Conn, frame string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	if err := ws.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
		t.Fatalf("write %s: %v", frame, err)
	}
}

func recv(t *testing.T, ws *websocket.Conn) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	_, data, err := ws.Read(ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("frame %s: %v", data, err)
	}
	if _, bad := m["jsonrpc"]; bad {
		t.Fatalf("frame has a jsonrpc field: %s", data)
	}
	return m
}

// call sends a request and returns the response with the matching id,
// skipping notifications.
func call(t *testing.T, ws *websocket.Conn, id int, method, params string) map[string]any {
	t.Helper()
	frame := `{"id":` + itoa(id) + `,"method":"` + method + `"`
	if params != "" {
		frame += `,"params":` + params
	}
	send(t, ws, frame+"}")
	for {
		m := recv(t, ws)
		if v, ok := m["id"]; ok && int(v.(float64)) == id {
			return m
		}
	}
}

// setStatus fails the test if SetStatus errs.
func setStatus(t testing.TB, d *Daemon, id, status string) {
	t.Helper()
	if err := d.SetStatus(id, status); err != nil {
		t.Errorf("SetStatus(%q, %q): %v", id, status, err)
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func handshake(t *testing.T, ws *websocket.Conn) {
	t.Helper()
	m := call(t, ws, 1, "initialize", `{"clientInfo":{"name":"t","version":"0"}}`)
	if m["error"] != nil {
		t.Fatalf("initialize: %v", m)
	}
	send(t, ws, `{"method":"initialized"}`)
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// recorded returns the frame at 1-based line n of the spike recording.
func recorded(t *testing.T, n int) map[string]any {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "testdata", "spike-0.177.4.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for i := 1; sc.Scan(); i++ {
		if i != n {
			continue
		}
		var line struct {
			Frame map[string]any `json:"frame"`
		}
		if err := json.Unmarshal(sc.Bytes(), &line); err != nil {
			t.Fatal(err)
		}
		return line.Frame
	}
	t.Fatalf("spike:%d not found", n)
	return nil
}

func TestHandshakeMatchesRecorded(t *testing.T) {
	d := Start(t)
	ws, resp, err := tryDial(d)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = ws.CloseNow() }()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	if got := recorded(t, 1)["status"]; got != float64(101) {
		t.Fatalf("recording says %v", got)
	}
	if p := resp.Header.Get("Sec-WebSocket-Protocol"); p != "" {
		t.Errorf("subprotocol %q negotiated", p)
	}
	d.mu.Lock()
	r := d.lastRequest
	d.mu.Unlock()
	if r.URL.Path != "/" {
		t.Errorf("path = %q", r.URL.Path)
	}
	for _, h := range []string{"Authorization", "Sec-WebSocket-Protocol"} {
		if v := r.Header.Get(h); v != "" {
			t.Errorf("request header %s = %q", h, v)
		}
	}
}

func TestResponsesMatchRecordedShapes(t *testing.T) {
	d := Start(t)
	const id = "00000000-0000-7000-8000-000000000001"
	d.AddThread(id, "idle")
	d.AddThread("00000000-0000-7000-8000-000000000003", "active")
	ws := dial(t, d)

	check := func(name string, got map[string]any, line int) {
		t.Helper()
		want := recorded(t, line)
		if !reflect.DeepEqual(keys(got), keys(want)) {
			t.Errorf("%s envelope keys %v, recorded %v", name, keys(got), keys(want))
		}
		g, w := got["result"].(map[string]any), want["result"].(map[string]any)
		if !reflect.DeepEqual(keys(g), keys(w)) {
			t.Errorf("%s result keys %v, recorded %v", name, keys(g), keys(w))
		}
	}
	check("initialize", call(t, ws, 1, "initialize", `{"clientInfo":{"name":"t","version":"0"}}`), 3)
	send(t, ws, `{"method":"initialized"}`)
	check("thread/loaded/list", call(t, ws, 2, "thread/loaded/list", `{}`), 7)
	read := call(t, ws, 3, "thread/read", `{"threadId":"`+id+`"}`)
	check("thread/read", read, 9)

	// The thread object carries every key the real daemon sends, so a client
	// that starts to read one finds it.
	thread := func(m map[string]any) map[string]any {
		return m["result"].(map[string]any)["thread"].(map[string]any)
	}
	if got, want := keys(thread(read)), keys(thread(recorded(t, 9))); !reflect.DeepEqual(got, want) {
		t.Errorf("thread keys %v, recorded %v", got, want)
	}
	status := func(m map[string]any) map[string]any { return thread(m)["status"].(map[string]any) }
	if got := status(read); !reflect.DeepEqual(got, map[string]any{"type": "idle"}) {
		t.Errorf("idle status = %v", got)
	}
	active := call(t, ws, 4, "thread/read", `{"threadId":"00000000-0000-7000-8000-000000000003"}`)
	got := status(active)
	if got["type"] != "active" {
		t.Errorf("active status = %v", got)
	}
	if _, ok := got["activeFlags"]; !ok {
		t.Errorf("active status lacks activeFlags: %v", got)
	}
}

func TestNotificationBeforeInitialized(t *testing.T) {
	d := Start(t)
	ws := dial(t, d)
	send(t, ws, `{"id":1,"method":"initialize","params":{"clientInfo":{"name":"t","version":"0"}}}`)
	if m := recv(t, ws); m["id"] != float64(1) || m["result"] == nil {
		t.Fatalf("first frame = %v", m)
	}
	m := recv(t, ws)
	if m["method"] != "remoteControl/status/changed" {
		t.Fatalf("second frame = %v", m)
	}
	if _, ok := m["id"]; ok {
		t.Errorf("notification has an id: %v", m)
	}
}

func TestRequestBeforeInitializeRefused(t *testing.T) {
	d := Start(t)
	ws := dial(t, d)
	for i, req := range []struct{ method, params string }{
		{"thread/read", `{"threadId":"x"}`},
		{"thread/loaded/list", `{}`},
	} {
		m := call(t, ws, 1+i, req.method, req.params)
		e, _ := m["error"].(map[string]any)
		if e == nil || e["code"] != float64(codeNotInitialized) || e["message"] != "Not initialized" {
			t.Fatalf("%s before initialize: reply %v, want code -32002", req.method, m)
		}
	}
}

func TestUnknownMethodRefusedAndRecorded(t *testing.T) {
	d := Start(t)
	ws := dial(t, d)
	handshake(t, ws)
	for i, method := range []string{"turn/start", "thread/resume", "nope"} {
		m := call(t, ws, 10+i, method, `{"threadId":"x"}`)
		e, _ := m["error"].(map[string]any)
		if e == nil || e["code"] != float64(-32601) {
			t.Errorf("%s: reply %v, want code -32601", method, m)
		}
	}
	want := []string{"initialize", "initialized", "turn/start", "thread/resume", "nope"}
	if got := d.Methods(); !slices.Equal(got, want) {
		t.Errorf("Methods() = %v, want %v", got, want)
	}
	if n := len(d.Requests("turn/start")); n != 1 {
		t.Errorf("Requests(turn/start) = %d entries", n)
	}
}

func TestSetStatusNotifies(t *testing.T) {
	d := Start(t)
	const id = "00000000-0000-7000-8000-000000000001"
	d.AddThread(id, "idle")
	ws := dial(t, d)
	handshake(t, ws)
	// Drain the remoteControl notification.
	if m := recv(t, ws); m["method"] != "remoteControl/status/changed" {
		t.Fatalf("got %v", m)
	}

	setStatus(t, d, id, "active")
	m := recv(t, ws)
	if m["method"] != "thread/status/changed" {
		t.Fatalf("got %v", m)
	}
	rec := recorded(t, 15)
	if !reflect.DeepEqual(keys(m), keys(rec)) {
		t.Errorf("keys %v, recorded %v", keys(m), keys(rec))
	}
	p := m["params"].(map[string]any)
	if p["threadId"] != id {
		t.Errorf("threadId = %v", p["threadId"])
	}
	if want := map[string]any{"type": "active", "activeFlags": []any{}}; !reflect.DeepEqual(p["status"], want) {
		t.Errorf("status = %v", p["status"])
	}

	setStatus(t, d, id, "idle")
	m = recv(t, ws)
	recIdle := recorded(t, 18)
	if !reflect.DeepEqual(keys(m), keys(recIdle)) {
		t.Errorf("idle keys %v, recorded %v", keys(m), keys(recIdle))
	}
	if m["method"] != "thread/status/changed" {
		t.Errorf("idle method = %v", m["method"])
	}
	pi := m["params"].(map[string]any)
	if pi["threadId"] != id {
		t.Errorf("idle threadId = %v", pi["threadId"])
	}
	if want := map[string]any{"type": "idle"}; !reflect.DeepEqual(pi["status"], want) {
		t.Errorf("idle notification = %v", m)
	}
	if recStatus := recIdle["params"].(map[string]any)["status"]; !reflect.DeepEqual(pi["status"], recStatus) {
		t.Errorf("idle status %v, recorded %v", pi["status"], recStatus)
	}

	d.Notify(false)
	setStatus(t, d, id, "systemError")
	// The first frame must be the read response, not a notification.
	send(t, ws, `{"id":5,"method":"thread/read","params":{"threadId":"`+id+`"}}`)
	r := recv(t, ws)
	if r["id"] != float64(5) || r["method"] != nil {
		t.Fatalf("first frame after Notify(false) = %v", r)
	}
	st := r["result"].(map[string]any)["thread"].(map[string]any)["status"].(map[string]any)
	if st["type"] != "systemError" {
		t.Errorf("status after Notify(false) = %v", st)
	}
}

func TestRemoveThreadReadsNotLoaded(t *testing.T) {
	d := Start(t)
	const id = "00000000-0000-7000-8000-000000000001"
	d.AddThread(id, "idle")
	ws := dial(t, d)
	handshake(t, ws)
	if err := d.RemoveThread(id); err != nil {
		t.Fatal(err)
	}
	list := call(t, ws, 2, "thread/loaded/list", `{}`)
	if data := list["result"].(map[string]any)["data"].([]any); len(data) != 0 {
		t.Errorf("loaded list = %v", data)
	}
	r := call(t, ws, 3, "thread/read", `{"threadId":"`+id+`"}`)
	st := r["result"].(map[string]any)["thread"].(map[string]any)["status"].(map[string]any)
	if st["type"] != "notLoaded" {
		t.Errorf("status = %v", st)
	}
}

func TestUnlistKeepsStatusReadable(t *testing.T) {
	d := Start(t)
	const id = "00000000-0000-7000-8000-000000000001"
	d.AddThread(id, "idle")
	ws := dial(t, d)
	handshake(t, ws)
	d.Unlist(id)
	list := call(t, ws, 2, "thread/loaded/list", `{}`)
	if data := list["result"].(map[string]any)["data"].([]any); len(data) != 0 {
		t.Errorf("loaded list = %v", data)
	}
	r := call(t, ws, 3, "thread/read", `{"threadId":"`+id+`"}`)
	st := r["result"].(map[string]any)["thread"].(map[string]any)["status"].(map[string]any)
	if st["type"] != "idle" {
		t.Errorf("status = %v, want idle", st)
	}
	d.AddThread(id, "idle")
	list = call(t, ws, 4, "thread/loaded/list", `{}`)
	if data := list["result"].(map[string]any)["data"].([]any); len(data) != 1 {
		t.Errorf("loaded list after AddThread = %v", data)
	}
}

func TestUnknownThreadReadErrors(t *testing.T) {
	d := Start(t)
	ws := dial(t, d)
	handshake(t, ws)
	const id = "00000000-0000-7000-8000-0000000000ff"
	m := call(t, ws, 2, "thread/read", `{"threadId":"`+id+`"}`)
	e, _ := m["error"].(map[string]any)
	if e == nil || e["code"] != float64(-32600) || e["message"] != "thread not loaded: "+id {
		t.Fatalf("reply = %v", m)
	}

	d.AddThread(id, "idle")
	d.FailRead(&RPCError{Code: -32000, Message: "boom"})
	m = call(t, ws, 3, "thread/read", `{"threadId":"`+id+`"}`)
	e, _ = m["error"].(map[string]any)
	if e == nil || e["code"] != float64(-32000) || e["message"] != "boom" {
		t.Fatalf("FailRead reply = %v", m)
	}
	d.FailRead(nil)
	m = call(t, ws, 4, "thread/read", `{"threadId":"`+id+`"}`)
	if m["error"] != nil || m["result"] == nil {
		t.Fatalf("restored reply = %v", m)
	}
}

func TestFailInitialize(t *testing.T) {
	d := Start(t)
	d.FailInitialize("nope")
	ws := dial(t, d)
	m := call(t, ws, 1, "initialize", `{}`)
	e, _ := m["error"].(map[string]any)
	if e == nil || e["message"] != "nope" {
		t.Fatalf("reply = %v", m)
	}
	// Still not initialized.
	if m := call(t, ws, 2, "thread/loaded/list", `{}`); m["error"] == nil {
		t.Errorf("list after failed initialize: %v", m)
	}
	d.FailInitialize("")
	ws2 := dial(t, d)
	if m := call(t, ws2, 1, "initialize", `{}`); m["error"] != nil {
		t.Errorf("restored initialize: %v", m)
	}
}

func TestLoadedListPaginates(t *testing.T) {
	d := Start(t)
	ids := []string{"a", "b", "c"}
	for _, id := range ids {
		d.AddThread(id, "idle")
	}
	ws := dial(t, d)
	handshake(t, ws)
	first := call(t, ws, 2, "thread/loaded/list", `{"limit":2}`)["result"].(map[string]any)
	if got := first["data"].([]any); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Errorf("first page = %v", got)
	}
	cur, ok := first["nextCursor"].(string)
	if !ok || cur == "" {
		t.Fatalf("first page nextCursor = %v", first["nextCursor"])
	}
	second := call(t, ws, 3, "thread/loaded/list", `{"limit":2,"cursor":"`+cur+`"}`)["result"].(map[string]any)
	if got := second["data"].([]any); len(got) != 1 || got[0] != "c" {
		t.Errorf("second page = %v", got)
	}
	if second["nextCursor"] != nil {
		t.Errorf("second page nextCursor = %v", second["nextCursor"])
	}
	if m := call(t, ws, 4, "thread/loaded/list", `{"cursor":"zz"}`); m["error"] == nil {
		t.Errorf("bad cursor accepted: %v", m)
	}
}

func TestDropStopRestart(t *testing.T) {
	d := Start(t)
	ws := dial(t, d)
	handshake(t, ws)
	if n := d.Connections(); n != 1 {
		t.Fatalf("Connections() = %d", n)
	}
	d.DropConnections()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	// The remoteControl notification may still be buffered; the read
	// must fail within a frame or two.
	var readErr error
	for i := 0; i < 3 && readErr == nil; i++ {
		_, _, readErr = ws.Read(ctx)
	}
	if readErr == nil {
		t.Fatal("reads after DropConnections never failed")
	}
	ws2 := dial(t, d)
	handshake(t, ws2)
	if n := d.Connections(); n != 2 {
		t.Errorf("Connections() = %d, want 2", n)
	}

	d.Stop()
	if _, err := os.Stat(d.SocketPath()); err != nil {
		t.Fatalf("socket file gone after Stop: %v", err)
	}
	if ws3, _, err := tryDial(d); err == nil {
		_ = ws3.CloseNow()
		t.Fatal("dial succeeded after Stop")
	}
	d.Stop() // idempotent

	if err := d.Restart(); err != nil {
		t.Fatal(err)
	}
	ws4 := dial(t, d)
	handshake(t, ws4)
}

func TestSendRawFrame(t *testing.T) {
	d := Start(t)
	ws := dial(t, d)
	// dial returns once the client has the 101; the daemon registers the
	// connection a moment later, and Send only reaches registered ones.
	for deadline := time.Now().Add(testTimeout); d.Open() != 1; {
		if time.Now().After(deadline) {
			t.Fatal("connection never registered")
		}
		time.Sleep(time.Millisecond)
	}
	d.Send(`{"method":"x/y","params":{}}`)
	if m := recv(t, ws); m["method"] != "x/y" {
		t.Errorf("got %v", m)
	}
}

func TestCleanupRemovesSocketDir(t *testing.T) {
	var dir string
	t.Run("inner", func(t *testing.T) {
		d := Start(t)
		dir = filepath.Dir(d.SocketPath())
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("dir missing while running: %v", err)
		}
	})
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("socket dir %s survives cleanup (err=%v)", dir, err)
	}
}

func TestRepliesRecorded(t *testing.T) {
	d := Start(t)
	ws := dial(t, d)
	handshake(t, ws)
	if len(d.Replies()) != 0 {
		t.Fatalf("Replies() = %v before any", d.Replies())
	}
	send(t, ws, `{"id":7,"result":{}}`)
	send(t, ws, `not json`)
	// Frames are handled in order: once this answers, both are recorded.
	call(t, ws, 9, "thread/loaded/list", `{}`)
	got := d.Replies()
	if len(got) != 2 || string(got[0]) != `{"id":7,"result":{}}` || string(got[1]) != "not json" {
		t.Errorf("Replies() = %q", got)
	}
}

func TestDuplicateInitializeRefused(t *testing.T) {
	d := Start(t)
	ws := dial(t, d)
	handshake(t, ws)
	m := call(t, ws, 5, "initialize", `{}`)
	e, _ := m["error"].(map[string]any)
	if e == nil || e["code"] != float64(-32600) {
		t.Fatalf("reply = %v", m)
	}
}

func TestInitializedBeforeInitializeRefused(t *testing.T) {
	d := Start(t)
	ws := dial(t, d)
	send(t, ws, `{"method":"initialized"}`)
	m := recv(t, ws)
	e, _ := m["error"].(map[string]any)
	if e == nil || e["code"] != float64(codeNotInitialized) || m["id"] != nil {
		t.Fatalf("reply = %v, want code -32002 and a null id", m)
	}
}

// TestStatusNeverPrecedesInitializeResponse changes a status at the one
// moment that could let a notification overtake the initialize response: just
// before the response is written. The hook makes that moment certain.
func TestStatusNeverPrecedesInitializeResponse(t *testing.T) {
	d := Start(t)
	d.AddThread("t", "idle")
	d.hookBeforeInitReply = func() { setStatus(t, d, "t", "active") }
	ws := dial(t, d)
	send(t, ws, `{"id":1,"method":"initialize","params":{}}`)
	if m := recv(t, ws); m["id"] != float64(1) {
		t.Fatalf("first frame = %v, want the initialize response", m)
	}
}

// TestStatusNeverPrecedesRemoteControl changes a status after the initialize
// response and before remoteControl/status/changed is written: the daemon
// sends remoteControl first, and no thread/status/changed may come before it.
func TestStatusNeverPrecedesRemoteControl(t *testing.T) {
	d := Start(t)
	d.AddThread("t", "idle")
	d.hookAfterInitReply = func() { setStatus(t, d, "t", "active") }
	ws := dial(t, d)
	send(t, ws, `{"id":1,"method":"initialize","params":{}}`)
	if m := recv(t, ws); m["id"] != float64(1) {
		t.Fatalf("first frame = %v, want the initialize response", m)
	}
	if m := recv(t, ws); m["method"] != "remoteControl/status/changed" {
		t.Fatalf("second frame = %v, want remoteControl/status/changed", m)
	}
	send(t, ws, `{"method":"initialized"}`)
	// The read answers with the status the hook set; a notification would
	// come first if one had been queued behind remoteControl.
	r := call(t, ws, 2, "thread/read", `{"threadId":"t"}`)
	st := r["result"].(map[string]any)["thread"].(map[string]any)["status"].(map[string]any)
	if st["type"] != "active" {
		t.Errorf("status = %v, want active", st)
	}
}

func TestOpenCountsLiveConnections(t *testing.T) {
	d := Start(t)
	if n := d.Open(); n != 0 {
		t.Fatalf("Open() = %d before any connection", n)
	}
	ws := dial(t, d)
	handshake(t, ws)
	if n := d.Open(); n != 1 {
		t.Fatalf("Open() = %d, want 1", n)
	}
	_ = ws.CloseNow()
	deadline := time.Now().Add(testTimeout)
	for d.Open() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("Open() = %d after the client closed", d.Open())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if n := d.Connections(); n != 1 {
		t.Fatalf("Connections() = %d, want 1 (cumulative)", n)
	}
}

func TestRemoveThreadUnknownErrors(t *testing.T) {
	d := Start(t)
	if err := d.RemoveThread("nope"); err == nil || !strings.Contains(err.Error(), `"nope"`) {
		t.Fatalf("RemoveThread(unknown) = %v, want an error naming the id", err)
	}
	d.AddThread("a", "idle")
	if err := d.RemoveThread("a"); err != nil {
		t.Fatalf("RemoveThread(known) = %v", err)
	}
	if err := d.RemoveThread("a"); err != nil {
		t.Fatalf("RemoveThread(removed, still known) = %v", err)
	}
}

func TestSetStatusUnknownErrors(t *testing.T) {
	d := Start(t)
	ws := dial(t, d)
	handshake(t, ws)
	if err := d.SetStatus("nope", "active"); err == nil || !strings.Contains(err.Error(), `"nope"`) {
		t.Fatalf("SetStatus(unknown) = %v, want an error naming the id", err)
	}
	// The failed call must not have added the thread or sent a notification.
	list := call(t, ws, 2, "thread/loaded/list", `{}`)
	if data := list["result"].(map[string]any)["data"].([]any); len(data) != 0 {
		t.Errorf("loaded list = %v, want empty", data)
	}
	r := call(t, ws, 3, "thread/read", `{"threadId":"nope"}`)
	if r["error"] == nil {
		t.Errorf("thread/read of a thread SetStatus refused = %v", r)
	}
}

func TestRestartReturnsListenError(t *testing.T) {
	d := Start(t)
	if err := d.Restart(); err != nil {
		t.Fatalf("Restart of a running daemon = %v", err)
	}
	d.Stop()
	if err := os.RemoveAll(filepath.Dir(d.SocketPath())); err != nil {
		t.Fatal(err)
	}
	if err := d.Restart(); err == nil || !strings.Contains(err.Error(), "restart") {
		t.Fatalf("Restart into a missing directory = %v, want an error", err)
	}
}

// TestTwoClientsAtOnce uses two connections together: each gets its own
// handshake, both see a status change, and one dropping leaves the other.
func TestTwoClientsAtOnce(t *testing.T) {
	d := Start(t)
	d.AddThread("t", "idle")
	a, b := dial(t, d), dial(t, d)
	handshake(t, a)
	handshake(t, b)
	if n := d.Open(); n != 2 {
		t.Fatalf("Open() = %d, want 2", n)
	}
	for _, ws := range []*websocket.Conn{a, b} {
		if m := recv(t, ws); m["method"] != "remoteControl/status/changed" {
			t.Fatalf("got %v", m)
		}
	}
	setStatus(t, d, "t", "active")
	for name, ws := range map[string]*websocket.Conn{"a": a, "b": b} {
		if m := recv(t, ws); m["method"] != "thread/status/changed" {
			t.Fatalf("client %s got %v", name, m)
		}
	}
	// Each connection answers its own ids.
	ra := call(t, a, 7, "thread/loaded/list", `{}`)
	rb := call(t, b, 7, "thread/read", `{"threadId":"t"}`)
	if ra["result"].(map[string]any)["data"] == nil || rb["result"].(map[string]any)["thread"] == nil {
		t.Fatalf("replies crossed: %v %v", ra, rb)
	}
	_ = a.CloseNow()
	deadline := time.Now().Add(testTimeout)
	for d.Open() != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("Open() = %d after one client closed, want 1", d.Open())
		}
		time.Sleep(5 * time.Millisecond)
	}
	setStatus(t, d, "t", "idle")
	if m := recv(t, b); m["method"] != "thread/status/changed" {
		t.Fatalf("surviving client got %v", m)
	}
}

// TestStopWhileClientsDial stops the daemon while goroutines dial it. Stop
// must return (no WaitGroup misuse, no deadlock) and, under -race, report no
// race between a handshake finishing and Stop waiting.
func TestStopWhileClientsDial(t *testing.T) {
	for range 20 {
		d := Start(t)
		var wg sync.WaitGroup
		stopDialing := make(chan struct{})
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stopDialing:
						return
					default:
					}
					if ws, _, err := tryDial(d); err == nil {
						_ = ws.CloseNow()
					}
				}
			}()
		}
		time.Sleep(5 * time.Millisecond)
		stopped := make(chan struct{})
		go func() { d.Stop(); close(stopped) }()
		select {
		case <-stopped:
		case <-time.After(testTimeout):
			t.Fatal("Stop did not return while clients dialed")
		}
		close(stopDialing)
		wg.Wait()
		if n := d.Open(); n != 0 {
			t.Fatalf("Open() = %d after Stop", n)
		}
	}
}

// TestHandshakeFinishingAfterStopIsClosed holds a connection between its
// handshake and its registration, stops the daemon, and then lets it go.
// Stop has already returned; the late connection must be closed, not served
// (and not Added to the WaitGroup Stop waited on).
func TestHandshakeFinishingAfterStopIsClosed(t *testing.T) {
	d := Start(t)
	reached, release := make(chan struct{}), make(chan struct{})
	d.hookBeforeRegister = func() { close(reached); <-release }
	ws := dial(t, d)
	<-reached
	d.Stop()
	close(release)
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	_, _, err := ws.Read(ctx)
	if err == nil || ctx.Err() != nil {
		t.Fatalf("a connection that finished its handshake after Stop stayed open (read err %v)", err)
	}
	if n := d.Open(); n != 0 {
		t.Fatalf("Open() = %d after Stop", n)
	}
}

// TestHandshakeFinishingAfterRestartIsClosed: a connection accepted by the
// first server and held before registration must not join the restarted one.
func TestHandshakeFinishingAfterRestartIsClosed(t *testing.T) {
	d := Start(t)
	reached, release := make(chan struct{}), make(chan struct{})
	d.hookBeforeRegister = func() { close(reached); <-release }
	ws := dial(t, d)
	<-reached
	d.Stop()
	if err := d.Restart(); err != nil {
		t.Fatal(err)
	}
	close(release)
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	_, _, err := ws.Read(ctx)
	if err == nil || ctx.Err() != nil {
		t.Fatalf("a connection accepted before Restart stayed open (read err %v)", err)
	}
	if n := d.Open(); n != 0 {
		t.Fatalf("Open() = %d, want 0", n)
	}
}
