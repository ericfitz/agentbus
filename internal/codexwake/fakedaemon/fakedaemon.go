// Package fakedaemon is a test harness that imitates the status surface of
// the Codex app-server daemon: a WebSocket over a Unix socket speaking the
// JSON-RPC dialect recorded in testdata/spike-0.177.4.jsonl. It answers
// initialize, initialized, thread/loaded/list and thread/read, and refuses
// every other method, recording it so a test can prove it was never sent.
//
// It must not import codexwake: that package's tests import this one.
package fakedaemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// RPCError is an error reply for FailRead.
type RPCError struct {
	Code    int
	Message string
}

const (
	codeMethodNotFound = -32601
	codeInvalidRequest = -32600
	codeInvalidParams  = -32602
	codeInternal       = -32603
	codeNotInitialized = -32002
	readLimit          = 16 << 20
	writeTimeout       = 5 * time.Second
	defaultPageSize    = 100
)

type conn struct {
	ws          *websocket.Conn
	wmu         sync.Mutex
	initialized bool // guarded by Daemon.mu: initialize was answered
}

// Daemon is one fake daemon. Create it with Start.
type Daemon struct {
	dir  string
	path string

	ctx    context.Context
	cancel context.CancelFunc

	mu          sync.Mutex
	ln          net.Listener
	srv         *http.Server
	gen         int // server generation: listen counts up; a connection belongs to the one that accepted it
	wg          sync.WaitGroup
	conns       map[*conn]struct{}
	order       []string          // loaded threads in insertion order
	status      map[string]string // status of every thread ever added
	loaded      map[string]bool
	notify      bool
	failInit    string
	failRead    *RPCError
	requests    map[string][]json.RawMessage
	methods     []string
	replies     []json.RawMessage // frames without a method
	nconn       int
	lastRequest *http.Request // the most recent handshake request

	// Test hooks of this package's own tests; nil in use. They run in the
	// initialize handler, just before and just after its response is written.
	hookBeforeInitReply func()
	hookAfterInitReply  func()
	hookBeforeRegister  func() // in handle: handshake done, connection not yet registered
}

// TempDir makes a short temporary directory under /tmp, removed at cleanup.
// The path is short because t.TempDir paths exceed the 104-byte socket limit
// on macOS. It skips the test on Windows, which has no Unix sockets here.
func TempDir(t testing.TB) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a Unix socket")
	}
	dir, err := os.MkdirTemp("/tmp", "abw")
	if err != nil {
		t.Fatalf("fakedaemon: temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// Start launches a daemon on a fresh socket under /tmp (see TempDir).
// Cleanup stops it and removes the directory.
func Start(t testing.TB) *Daemon {
	t.Helper()
	dir := TempDir(t)
	ctx, cancel := context.WithCancel(context.Background())
	d := &Daemon{
		dir:      dir,
		path:     filepath.Join(dir, "s"),
		ctx:      ctx,
		cancel:   cancel,
		conns:    map[*conn]struct{}{},
		status:   map[string]string{},
		loaded:   map[string]bool{},
		notify:   true,
		requests: map[string][]json.RawMessage{},
	}
	t.Cleanup(func() {
		d.Stop()
		d.cancel()
	})
	if err := d.listen(); err != nil {
		t.Fatalf("fakedaemon: listen: %v", err)
	}
	return d
}

func (d *Daemon) listen() error {
	_ = os.Remove(d.path) // a dead socket file from Stop
	ln, err := net.Listen("unix", d.path)
	if err != nil {
		return err
	}
	// Stop leaves the file behind, like a crashed daemon.
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	d.mu.Lock()
	d.gen++
	gen := d.gen
	d.mu.Unlock()
	srv := &http.Server{
		Handler:           http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { d.handle(w, r, gen) }),
		ReadHeaderTimeout: 5 * time.Second,
	}
	d.mu.Lock()
	d.ln = ln
	d.srv = srv
	d.mu.Unlock()
	go func() { _ = srv.Serve(ln) }()
	return nil
}

// SocketPath is the Unix socket the daemon listens on.
func (d *Daemon) SocketPath() string { return d.path }

// AddThread makes a thread loaded with the given status. The status is a
// ThreadStatus type: idle, active, notLoaded, systemError, or any string.
func (d *Daemon) AddThread(id, status string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.loaded[id] {
		d.order = append(d.order, id)
	}
	d.loaded[id] = true
	d.status[id] = status
}

// RemoveThread unloads a thread: it leaves thread/loaded/list and reads
// notLoaded. It is an error to name a thread that was never added.
func (d *Daemon) RemoveThread(id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.status[id]; !ok {
		return fmt.Errorf("fakedaemon: RemoveThread: unknown thread %q", id)
	}
	for i, v := range d.order {
		if v == id {
			d.order = append(d.order[:i:i], d.order[i+1:]...)
			break
		}
	}
	d.loaded[id] = false
	d.status[id] = "notLoaded"
	return nil
}

// Unlist removes a thread from thread/loaded/list but leaves its status as
// it is, so thread/read still answers (a daemon that disagrees with itself).
// AddThread lists it again.
func (d *Daemon) Unlist(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, v := range d.order {
		if v == id {
			d.order = append(d.order[:i:i], d.order[i+1:]...)
			break
		}
	}
	d.loaded[id] = false
}

// SetStatus changes a thread's status and, unless Notify(false), sends
// thread/status/changed to every initialized connection. It is an error to
// name a thread that was never added (AddThread makes one).
func (d *Daemon) SetStatus(id, status string) error {
	d.mu.Lock()
	if _, ok := d.status[id]; !ok {
		d.mu.Unlock()
		return fmt.Errorf("fakedaemon: SetStatus: unknown thread %q", id)
	}
	d.status[id] = status
	notify := d.notify
	d.mu.Unlock()
	if notify {
		d.broadcast(true, notification("thread/status/changed", map[string]any{
			"status":   statusJSON(status),
			"threadId": id,
		}))
	}
	return nil
}

// Notify turns thread/status/changed notifications on or off (default on).
func (d *Daemon) Notify(on bool) {
	d.mu.Lock()
	d.notify = on
	d.mu.Unlock()
}

// FailInitialize makes initialize answer with an error; "" restores success.
func (d *Daemon) FailInitialize(msg string) {
	d.mu.Lock()
	d.failInit = msg
	d.mu.Unlock()
}

// FailRead makes thread/read answer with e until FailRead(nil).
func (d *Daemon) FailRead(e *RPCError) {
	d.mu.Lock()
	d.failRead = e
	d.mu.Unlock()
}

// Requests returns the params of every request of a method, in order.
func (d *Daemon) Requests(method string) []json.RawMessage {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]json.RawMessage(nil), d.requests[method]...)
}

// Methods returns every method received, in order, refused ones included.
func (d *Daemon) Methods() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.methods...)
}

// Replies returns every frame received that is not a request or
// notification: a client's answer to a server request, or an unparsable
// frame, raw and in order. The bridge must never send one.
func (d *Daemon) Replies() []json.RawMessage {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]json.RawMessage(nil), d.replies...)
}

// Connections is the number of connections accepted so far.
func (d *Daemon) Connections() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.nconn
}

// Open is the number of connections open now (Connections counts every one
// accepted so far).
func (d *Daemon) Open() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.conns)
}

// DropConnections closes every connection; the listener stays up.
func (d *Daemon) DropConnections() {
	d.mu.Lock()
	cs := make([]*conn, 0, len(d.conns))
	for c := range d.conns {
		cs = append(cs, c)
	}
	d.mu.Unlock()
	for _, c := range cs {
		_ = c.ws.CloseNow()
	}
}

// Stop closes the listener and every connection. The socket file stays as a
// dead socket. Stopping a stopped daemon does nothing.
func (d *Daemon) Stop() {
	d.mu.Lock()
	srv := d.srv
	d.srv, d.ln = nil, nil // from here handle admits no new connection
	d.mu.Unlock()
	if srv == nil {
		return
	}
	_ = srv.Close() // closes the listener
	d.DropConnections()
	d.wg.Wait()
}

// Restart listens again on the same path. It does nothing if the daemon is
// running. A listen error is returned.
func (d *Daemon) Restart() error {
	d.mu.Lock()
	running := d.srv != nil
	d.mu.Unlock()
	if running {
		return nil
	}
	if err := d.listen(); err != nil {
		return fmt.Errorf("fakedaemon: restart: %w", err)
	}
	return nil
}

// Send writes a raw frame to every connection.
func (d *Daemon) Send(frame string) {
	d.broadcast(false, []byte(frame))
}

func (d *Daemon) broadcast(initializedOnly bool, frame []byte) {
	d.mu.Lock()
	cs := make([]*conn, 0, len(d.conns))
	for c := range d.conns {
		if !initializedOnly || c.initialized {
			cs = append(cs, c)
		}
	}
	d.mu.Unlock()
	for _, c := range cs {
		c.write(d.ctx, frame)
	}
}

func (c *conn) write(ctx context.Context, frame []byte) {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = c.ws.Write(ctx, websocket.MessageText, frame)
}

// handle serves one connection for the server of generation gen.
func (d *Daemon) handle(w http.ResponseWriter, r *http.Request, gen int) {
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(readLimit)
	c := &conn{ws: ws}
	d.mu.Lock()
	hook := d.hookBeforeRegister
	d.mu.Unlock()
	if hook != nil {
		hook()
	}
	d.mu.Lock()
	if d.srv == nil || d.gen != gen {
		// Stop has begun (or a Restart has started a newer server): a
		// handshake that finished after it must not Add to the WaitGroup
		// while Stop waits on it, and must not join the new server.
		d.mu.Unlock()
		_ = ws.CloseNow()
		return
	}
	d.nconn++
	d.lastRequest = r
	d.conns[c] = struct{}{}
	d.wg.Add(1)
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		delete(d.conns, c)
		d.mu.Unlock()
		_ = ws.CloseNow()
		d.wg.Done()
	}()
	for {
		_, data, err := ws.Read(d.ctx)
		if err != nil {
			return
		}
		d.serve(c, data)
	}
}

type request struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func (d *Daemon) serve(c *conn, data []byte) {
	var req request
	if err := json.Unmarshal(data, &req); err != nil || req.Method == "" {
		d.mu.Lock()
		d.replies = append(d.replies, append(json.RawMessage(nil), data...))
		d.mu.Unlock()
		return
	}
	params := req.Params
	if params == nil {
		params = json.RawMessage("null")
	}
	d.mu.Lock()
	d.methods = append(d.methods, req.Method)
	d.requests[req.Method] = append(d.requests[req.Method], append(json.RawMessage(nil), params...))
	initialized := c.initialized
	d.mu.Unlock()

	hasID := len(req.ID) > 0
	reply := func(result any) {
		if hasID {
			c.write(d.ctx, response(req.ID, result))
		}
	}
	fail := func(code int, msg string) {
		if hasID {
			c.write(d.ctx, errorResponse(req.ID, code, msg))
		}
	}

	switch req.Method {
	case "initialize":
		d.mu.Lock()
		failMsg := d.failInit
		d.mu.Unlock()
		if initialized {
			fail(codeInvalidRequest, "Already initialized")
			return
		}
		if failMsg != "" {
			fail(codeInternal, failMsg)
			return
		}
		d.mu.Lock()
		hook := d.hookBeforeInitReply
		d.mu.Unlock()
		if hook != nil {
			hook()
		}
		reply(map[string]any{
			"codexHome":      "/home/user/.codex",
			"platformFamily": "unix",
			"platformOs":     "macos",
			"userAgent":      "fakedaemon",
		})
		d.mu.Lock()
		hook = d.hookAfterInitReply
		d.mu.Unlock()
		if hook != nil {
			hook()
		}
		// The daemon sends this before it sees the client's initialized.
		c.write(d.ctx, notification("remoteControl/status/changed", map[string]any{
			"environmentId":  nil,
			"installationId": "00000000-0000-7000-8000-000000000002",
			"serverName":     "host.local",
			"status":         "disabled",
		}))
		// Only after the response and this notification are written may a
		// status notification reach the connection, so none can overtake
		// either of them.
		d.mu.Lock()
		c.initialized = true
		d.mu.Unlock()
	case "initialized":
		// A notification: no reply, unless it comes before initialize.
		if !initialized {
			c.write(d.ctx, errorResponse(json.RawMessage("null"), codeNotInitialized, "Not initialized"))
		}
	case "thread/loaded/list":
		if !initialized {
			fail(codeNotInitialized, "Not initialized")
			return
		}
		d.loadedList(req.Params, reply, fail)
	case "thread/read":
		if !initialized {
			fail(codeNotInitialized, "Not initialized")
			return
		}
		d.threadRead(req.Params, reply, fail)
	default:
		fail(codeMethodNotFound, "Method not found: "+req.Method)
	}
}

func (d *Daemon) loadedList(raw json.RawMessage, reply func(any), fail func(int, string)) {
	var p struct {
		Cursor *string `json:"cursor"`
		Limit  *int    `json:"limit"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			fail(codeInvalidParams, "Invalid params: "+err.Error())
			return
		}
	}
	// Codex 0.178.0 accepts limit (testdata/spike-0.178.0-probe.jsonl, line 6).
	start, limit := 0, defaultPageSize
	if p.Cursor != nil {
		n, err := strconv.Atoi(*p.Cursor)
		if err != nil || n < 0 {
			fail(codeInvalidParams, "Invalid cursor: "+*p.Cursor)
			return
		}
		start = n
	}
	if p.Limit != nil {
		if *p.Limit < 1 {
			fail(codeInvalidParams, "Invalid limit")
			return
		}
		limit = *p.Limit
	}
	d.mu.Lock()
	ids := append([]string{}, d.order...)
	d.mu.Unlock()
	if start > len(ids) {
		start = len(ids)
	}
	end := start + limit
	var next any
	if end < len(ids) {
		next = strconv.Itoa(end)
	} else {
		end = len(ids)
	}
	reply(map[string]any{"data": ids[start:end], "nextCursor": next})
}

func (d *Daemon) threadRead(raw json.RawMessage, reply func(any), fail func(int, string)) {
	var p struct {
		ThreadID string `json:"threadId"`
	}
	if err := json.Unmarshal(raw, &p); err != nil || p.ThreadID == "" {
		fail(codeInvalidParams, "Invalid params: threadId required")
		return
	}
	d.mu.Lock()
	failRead := d.failRead
	status, known := d.status[p.ThreadID]
	d.mu.Unlock()
	if failRead != nil {
		fail(failRead.Code, failRead.Message)
		return
	}
	if !known {
		// Codex 0.178.0 (testdata/spike-0.178.0-probe.jsonl, line 8).
		fail(codeInvalidRequest, "thread not loaded: "+p.ThreadID)
		return
	}
	reply(map[string]any{
		"readState": map[string]any{
			"firstUnread": nil,
			"revision":    "00000000-0000-7000-8000-000000000004",
		},
		"thread": map[string]any{
			"agentNickname":                      nil,
			"agentRole":                          nil,
			"attachedToThreadId":                 nil,
			"canAcceptDirectInput":               true,
			"cliVersion":                         "0.177.4",
			"createdAt":                          1797130421,
			"cwd":                                "/work/fake",
			"daybreakEnabled":                    nil,
			"daybreakProgramPropagationEnrolled": false,
			"environments":                       []any{},
			"ephemeral":                          false,
			"extra":                              nil,
			"forkedFromId":                       nil,
			"gitInfo":                            nil,
			"historyMode":                        "paginated",
			"id":                                 p.ThreadID,
			"model":                              "fake-model",
			"modelProvider":                      "openai",
			"name":                               "fake thread",
			"originator":                         "codex-tui",
			"parentThreadId":                     nil,
			"path":                               "/work/fake/rollout.jsonl",
			"preview":                            "fake thread",
			"projectId":                          nil,
			"reasoningEffort":                    "medium",
			"recencyAt":                          1797140244,
			"section":                            nil,
			"sectionEnteredAt":                   nil,
			"sessionId":                          p.ThreadID,
			"source":                             "vscode",
			"status":                             statusJSON(status),
			"threadSource":                       "user",
			"turns":                              []any{},
			"updatedAt":                          1797140270,
		},
	})
}

// statusJSON renders a ThreadStatus the way the daemon does: active carries
// activeFlags, every other type is the bare type.
func statusJSON(status string) map[string]any {
	if status == "active" {
		return map[string]any{"type": "active", "activeFlags": []any{}}
	}
	return map[string]any{"type": status}
}

// The daemon's frames carry no jsonrpc field.
func response(id json.RawMessage, result any) []byte {
	b, _ := json.Marshal(map[string]any{"id": id, "result": result})
	return b
}

func errorResponse(id json.RawMessage, code int, msg string) []byte {
	b, _ := json.Marshal(map[string]any{
		"id":    id,
		"error": map[string]any{"code": code, "message": msg},
	})
	return b
}

func notification(method string, params any) []byte {
	b, _ := json.Marshal(map[string]any{
		"emittedAtMs": time.Now().UnixMilli(),
		"method":      method,
		"params":      params,
	})
	return b
}
