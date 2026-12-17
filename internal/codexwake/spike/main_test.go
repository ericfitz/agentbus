package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const (
	testThreadID = "019a1b2c-3d4e-7f50-8a6b-7c8d9e0f1a2b"
	otherThread  = "019a1b2c-3d4e-7f50-8a6b-aaaaaaaaaaaa"
)

type stub struct {
	t        *testing.T
	sock     string
	cwd      string
	loaded   []string
	listed   []string
	mu       sync.Mutex
	status   string
	methods  []string
	params   map[string]json.RawMessage
	onTurn   func(s *stub)
	userName string
	home     string
}

func newStub(t *testing.T, cwd string) *stub {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets: skipped on Windows")
	}
	dir, err := os.MkdirTemp("/tmp", "abw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	s := &stub{
		t: t, sock: filepath.Join(dir, "s.sock"), cwd: cwd,
		loaded: []string{testThreadID, otherThread}, listed: []string{testThreadID},
		status: "idle", params: map[string]json.RawMessage{},
		home: "/home/placeholder", userName: "placeholder",
	}
	if h, err := os.UserHomeDir(); err == nil && h != "" && h != "/" {
		s.home = h
	}
	if u, err := user.Current(); err == nil && len(u.Username) > 3 {
		s.userName = u.Username
	}
	ln, err := net.Listen("unix", s.sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(s.handle), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return s
}

func (s *stub) setStatus(v string) {
	s.mu.Lock()
	s.status = v
	s.mu.Unlock()
}

func (s *stub) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.methods)
}

func (s *stub) count(method string) int {
	n := 0
	for _, m := range s.seen() {
		if m == method {
			n++
		}
	}
	return n
}

func (s *stub) param(method string) json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.params[method]
}

func (s *stub) handle(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Leak", s.home+" "+s.userName+" "+testThreadID)
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = c.CloseNow() }()
	c.SetReadLimit(16 << 20)
	for {
		_, data, err := c.Read(r.Context())
		if err != nil {
			return
		}
		var req struct {
			ID     *json.Number    `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(data, &req) != nil {
			return
		}
		s.mu.Lock()
		s.methods = append(s.methods, req.Method)
		s.params[req.Method] = req.Params
		status := s.status
		s.mu.Unlock()
		if req.ID == nil {
			continue
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{
				"userAgent": "codex-test/1.0 (" + s.userName + " at " + s.home + ")",
				"codexHome": s.home + "/.codex",
			}
		case "thread/loaded/list":
			result = map[string]any{"data": s.loaded}
		case "thread/list":
			var th []map[string]any
			for _, id := range s.listed {
				th = append(th, map[string]any{"id": id, "cwd": s.cwd})
			}
			result = map[string]any{"data": th}
		case "thread/read":
			result = map[string]any{"thread": map[string]any{
				"id": testThreadID, "sessionId": testThreadID, "cwd": s.cwd,
				"path":              s.home + "/.codex/sessions/rollout-" + testThreadID + ".jsonl",
				"status":            map[string]any{"type": status},
				"note":              "SECRETMARK " + s.home + " " + s.userName + " " + testThreadID,
				"k-" + testThreadID: 1,
			}}
		case "turn/start":
			result = map[string]any{"turn": map[string]any{"id": "019a1b2c-3d4e-7f50-8a6b-bbbbbbbbbbbb"}}
			if s.onTurn != nil {
				s.onTurn(s)
			}
		default:
			result = map[string]any{}
		}
		out, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
		if c.Write(r.Context(), websocket.MessageText, out) != nil {
			return
		}
	}
}

func testOpts(s *stub, cwd string) options {
	return options{
		cwd: cwd, socket: s.sock, url: "ws://localhost/",
		listen: 20 * time.Millisecond, pollEvery: 10 * time.Millisecond,
		idleFor: 40 * time.Millisecond, maxWait: 2 * time.Second,
		stderr: &bytes.Buffer{},
	}
}

func runIt(t *testing.T, o options) (string, error) {
	t.Helper()
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err := run(ctx, o, &out)
	return out.String(), err
}

func TestRefusesThreadOutsideCwd(t *testing.T) {
	dir := t.TempDir()
	s := newStub(t, "/elsewhere")
	o := testOpts(s, dir)
	o.fire = true
	out, err := runIt(t, o)
	if strings.Contains(out, "SECRETMARK") {
		t.Fatalf("the foreign thread's reply was recorded:\n%s", out)
	}
	if err == nil || !strings.Contains(err.Error(), "/elsewhere") || !strings.Contains(err.Error(), dir) {
		t.Fatalf("want error naming both paths, got %v", err)
	}
	if n := s.count("turn/start"); n != 0 {
		t.Fatalf("turn/start sent %d times", n)
	}
}

func TestNoTurnStartWithoutFire(t *testing.T) {
	dir := t.TempDir()
	s := newStub(t, dir)
	if _, err := runIt(t, testOpts(s, dir)); err != nil {
		t.Fatal(err)
	}
	if n := s.count("turn/start"); n != 0 {
		t.Fatalf("turn/start sent %d times", n)
	}
}

func TestNoTurnStartWhenNotIdle(t *testing.T) {
	dir := t.TempDir()
	s := newStub(t, dir)
	s.setStatus("active")
	o := testOpts(s, dir)
	o.fire = true
	_, err := runIt(t, o)
	if err == nil || !strings.Contains(err.Error(), "not idle") {
		t.Fatalf("want not idle error, got %v", err)
	}
	if n := s.count("turn/start"); n != 0 {
		t.Fatalf("turn/start sent %d times", n)
	}
}

func TestFireStartsTurn(t *testing.T) {
	dir := t.TempDir()
	s := newStub(t, dir)
	s.onTurn = func(s *stub) {
		s.setStatus("active")
		time.AfterFunc(30*time.Millisecond, func() { s.setStatus("idle") })
	}
	o := testOpts(s, dir)
	o.fire = true
	if _, err := runIt(t, o); err != nil {
		t.Fatal(err)
	}
	if n := s.count("turn/start"); n != 1 {
		t.Fatalf("turn/start sent %d times", n)
	}
	var p struct {
		ThreadID    string `json:"threadId"`
		TurnTrigger string `json:"turnTrigger"`
		Input       []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"input"`
	}
	if err := json.Unmarshal(s.param("turn/start"), &p); err != nil {
		t.Fatal(err)
	}
	if p.ThreadID != testThreadID || p.TurnTrigger != "agentbus" || len(p.Input) != 1 ||
		p.Input[0].Type != "text" || p.Input[0].Text != fireText {
		t.Fatalf("unexpected turn/start params: %s", s.param("turn/start"))
	}
}

func TestOnlyAllowedMethodsSent(t *testing.T) {
	dir := t.TempDir()
	s := newStub(t, dir)
	s.onTurn = func(s *stub) { s.setStatus("idle") }
	o := testOpts(s, dir)
	o.fire = true
	if _, err := runIt(t, o); err != nil {
		t.Fatal(err)
	}
	allowed := []string{"initialize", "initialized", "thread/list", "thread/loaded/list", "thread/read", "turn/start"}
	for _, m := range s.seen() {
		if !slices.Contains(allowed, m) {
			t.Errorf("method %q is not allowed", m)
		}
	}
}

func TestFindsThreadByCwd(t *testing.T) {
	dir := t.TempDir()
	s := newStub(t, dir)
	if _, err := runIt(t, testOpts(s, dir)); err != nil {
		t.Fatal(err)
	}
	var p struct {
		Cwd string `json:"cwd"`
	}
	if err := json.Unmarshal(s.param("thread/list"), &p); err != nil || p.Cwd != dir {
		t.Fatalf("thread/list params %s (err %v), want cwd %s", s.param("thread/list"), err, dir)
	}

	s2 := newStub(t, dir)
	s2.listed = []string{testThreadID, otherThread}
	if _, err := runIt(t, testOpts(s2, dir)); err == nil {
		t.Fatal("two matches must be an error")
	}

	s3 := newStub(t, dir)
	s3.loaded = []string{otherThread}
	if _, err := runIt(t, testOpts(s3, dir)); err == nil {
		t.Fatal("a match missing from thread/loaded/list must be an error")
	}
}

func TestRecordsUnloadedThreadReadOnly(t *testing.T) {
	dir := t.TempDir()
	s := newStub(t, dir)
	s.loaded = []string{otherThread}
	o := testOpts(s, dir)
	o.thread = testThreadID
	out, err := runIt(t, o)
	if err != nil {
		t.Fatalf("read-only unloaded thread: %v", err)
	}
	if !strings.Contains(out, `"method":"thread/loaded/list"`) || !strings.Contains(out, `"cwd"`) {
		t.Fatalf("list and thread/read reply not recorded:\n%s", out)
	}
	foundReply := false
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, `"dir":"recv"`) && strings.Contains(l, `"data":["00000000-0000-7000-8000-000000000002"]`) {
			foundReply = true
		}
	}
	if !foundReply {
		t.Fatalf("thread/loaded/list reply (recv frame) not recorded:\n%s", out)
	}
	if n := s.count("turn/start"); n != 0 {
		t.Fatalf("turn/start sent %d times", n)
	}

	s2 := newStub(t, dir)
	s2.loaded = []string{otherThread}
	o2 := testOpts(s2, dir)
	o2.thread = testThreadID
	o2.fire = true
	if _, err := runIt(t, o2); err == nil {
		t.Fatal("-fire on an unloaded thread must be an error")
	}
	if n := s2.count("turn/start"); n != 0 {
		t.Fatalf("turn/start sent %d times", n)
	}
}

func TestRecordsAndRedacts(t *testing.T) {
	dir := t.TempDir()
	s := newStub(t, dir)
	o := testOpts(s, dir)
	errBuf := &bytes.Buffer{}
	o.stderr = errBuf
	out, err := runIt(t, o)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errBuf.String(), "thread: "+testThreadID) {
		t.Fatalf("stderr lacks the thread id: %q", errBuf.String())
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i, l := range lines {
		var v map[string]any
		if err := json.Unmarshal([]byte(l), &v); err != nil {
			t.Fatalf("line %d is not JSON: %v", i+1, err)
		}
	}
	first := lines[0]
	for _, want := range []string{`"dir":"http"`, `"url"`, `"status"`, `"responseHeaders"`} {
		if !strings.Contains(first, want) {
			t.Errorf("first line lacks %s: %s", want, first)
		}
	}
	userAgent := "codex-test/1.0 (" + s.userName + " at " + s.home + ")"
	for _, bad := range []string{s.home, s.userName, testThreadID, otherThread, userAgent, "k-" + testThreadID} {
		if strings.Contains(out, bad) {
			t.Errorf("output contains %q", bad)
		}
	}
	if !strings.Contains(out, "00000000-0000-7000-8000-000000000001") {
		t.Errorf("target thread fake id missing")
	}
	if !strings.Contains(out, `"userAgent":"redacted"`) {
		t.Errorf("userAgent not redacted")
	}
}

func TestParseSocketPath(t *testing.T) {
	got, err := parseSocketPath([]byte(`{"status":"running","socketPath":"/x/y.sock","cliVersion":"1"}`))
	if err != nil || got != "/x/y.sock" {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := parseSocketPath([]byte(`{"status":"stopped"}`)); err == nil {
		t.Fatal("missing socketPath must be an error")
	}
	if _, err := parseSocketPath([]byte(`not json`)); err == nil {
		t.Fatal("bad JSON must be an error")
	}
}

func TestLeaksDetectsPrivateData(t *testing.T) {
	if got := leaks([]byte(`{"a":"abc-secret-id"}`), []string{"nope", "secret-id"}); got != "secret-id" {
		t.Fatalf("got %q", got)
	}
	if got := leaks([]byte(`{"a":"/home/user x"}`), []string{"/home/user", "user"}); got != "" {
		t.Fatalf("placeholders must not count as leaks, got %q", got)
	}
}

func TestParseArgsRejects(t *testing.T) {
	base := []string{"-cwd", "/x", "-out", "/y"}
	if _, _, err := parseArgs(base, &bytes.Buffer{}); err != nil {
		t.Fatalf("valid args rejected: %v", err)
	}
	cases := map[string][]string{
		"positional": append(slices.Clone(base), "extra"),
		"zero":       append(slices.Clone(base), "-listen", "0s"),
		"negative":   append(slices.Clone(base), "-listen", "-1s"),
		"no out":     {"-cwd", "/x"},
		"unknown":    append(slices.Clone(base), "-bogus"),
	}
	for name, args := range cases {
		if _, _, err := parseArgs(args, &bytes.Buffer{}); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestRecordToFailureKeepsRedactedFrames(t *testing.T) {
	dir := t.TempDir()
	s := newStub(t, "/elsewhere")
	o := testOpts(s, dir)
	errBuf := &bytes.Buffer{}
	o.stderr = errBuf
	outFile := filepath.Join(dir, "rec.jsonl")
	if err := os.WriteFile(outFile, []byte("previous\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := recordTo(context.Background(), o, outFile); err == nil {
		t.Fatal("want error")
	}
	if b, _ := os.ReadFile(outFile); string(b) != "previous\n" {
		t.Fatalf("previous recording changed: %q", b)
	}
	b, err := os.ReadFile(outFile + ".failed")
	if err != nil {
		t.Fatalf("no .failed file: %v", err)
	}
	if !strings.Contains(string(b), "outside -cwd") || strings.Contains(string(b), "SECRETMARK") {
		t.Fatalf("unexpected .failed content:\n%s", b)
	}
	if !strings.Contains(errBuf.String(), outFile+".failed") {
		t.Fatalf("stderr does not name the kept file: %q", errBuf.String())
	}
	if m, _ := filepath.Glob(filepath.Join(dir, ".spike-*")); len(m) != 0 {
		t.Fatalf("temp file left behind: %v", m)
	}
	// A later success replaces outFile.
	s2 := newStub(t, dir)
	if err := recordTo(context.Background(), testOpts(s2, dir), outFile); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(outFile); !strings.Contains(string(b), `"dir":"http"`) {
		t.Fatalf("new recording not in place: %q", b)
	}
}

func TestRecordToLeakLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	s := newStub(t, "/elsewhere") // run fails on the cwd check as well
	o := testOpts(s, dir)
	old := leakCheck
	leakCheck = func([]byte, []string) string { return "x" }
	t.Cleanup(func() { leakCheck = old })
	outFile := filepath.Join(dir, "rec.jsonl")
	err := recordTo(context.Background(), o, outFile)
	if !errors.Is(err, errLeak) {
		t.Fatalf("want errLeak, got %v", err)
	}
	if m, _ := filepath.Glob(filepath.Join(dir, "*")); len(m) != 0 {
		t.Fatalf("files left behind: %v", m)
	}
}

func TestClientParamsFlagSendsLimitAndOptOut(t *testing.T) {
	dir := t.TempDir()
	s := newStub(t, dir)
	o := testOpts(s, dir)
	o.clientParams = true
	if _, err := runIt(t, o); err != nil {
		t.Fatal(err)
	}
	var init struct {
		Capabilities struct {
			Opt []string `json:"optOutNotificationMethods"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(s.param("initialize"), &init); err != nil {
		t.Fatal(err)
	}
	want := []string{"thread/goal/updated", "account/updated", "remoteControl/status/changed", "thread/closed"}
	if !slices.Equal(init.Capabilities.Opt, want) {
		t.Errorf("optOutNotificationMethods = %v, want %v", init.Capabilities.Opt, want)
	}
	var lp struct {
		Limit int `json:"limit"`
	}
	if err := json.Unmarshal(s.param("thread/loaded/list"), &lp); err != nil || lp.Limit != 100 {
		t.Errorf("thread/loaded/list params = %s (err %v), want limit 100", s.param("thread/loaded/list"), err)
	}

	// Without the flag the frames are unchanged.
	s2 := newStub(t, dir)
	if _, err := runIt(t, testOpts(s2, dir)); err != nil {
		t.Fatal(err)
	}
	if got := string(s2.param("thread/loaded/list")); got != "{}" {
		t.Errorf("plain thread/loaded/list params = %s, want {}", got)
	}
	if strings.Contains(string(s2.param("initialize")), "capabilities") {
		t.Errorf("plain initialize carries capabilities: %s", s2.param("initialize"))
	}
}
