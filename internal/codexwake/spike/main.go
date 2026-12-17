// Command spike records the handshake and frames of the Codex app-server
// daemon's control socket for one thread, read-only unless -fire is given.
// It is the tool to re-record when Codex changes its protocol. It sends only
// initialize, initialized, thread/list, thread/loaded/list, thread/read and
// turn/start, and refuses to touch any thread outside -cwd. With
// -client-params it sends the parameters the agentbus client sends (a page
// limit on thread/loaded/list, the notification opt-out on initialize), to
// learn whether a real daemon accepts them.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	fireText       = "Agentbus wake spike: reply with the single word ok."
	targetFakeID   = "00000000-0000-7000-8000-000000000001"
	readLimit      = 16 << 20
	requestTimeout = 10 * time.Second
)

// Copies of the agentbus client's values (this package cannot import
// internal/codexwake's unexported names): loadedPageSize in client.go and
// optOutMethods in protocol.go. Keep them in step.
const clientLoadedPageSize = 100

var clientOptOutMethods = []string{
	"thread/goal/updated",
	"account/updated",
	"remoteControl/status/changed",
	"thread/closed",
}

type options struct {
	cwd          string
	thread       string
	socket       string
	url          string
	listen       time.Duration
	fire         bool
	clientParams bool          // send the agentbus client's parameters instead of the minimal ones
	pollEvery    time.Duration // thread/read cadence after turn/start
	idleFor      time.Duration // stop once idle this long after turn/start
	maxWait      time.Duration // stop after this long after turn/start
	stderr       io.Writer
}

type record struct {
	ms  int64
	dir string
	raw []byte
}

// session holds one connection and everything recorded on it.
type session struct {
	conn  *websocket.Conn
	start time.Time

	mu      sync.Mutex
	records []record
	pending map[string]chan json.RawMessage
	nextID  int
	done    chan struct{}
	readErr error

	lastRead json.RawMessage // result of the latest thread/read
}

// scrubLastRead replaces the recorded frame that carries the latest
// thread/read result with a placeholder, for a thread that is not ours.
func (s *session) scrubLastRead() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.lastRead) == 0 {
		return
	}
	for i := range s.records {
		if s.records[i].dir == "recv" && bytes.Contains(s.records[i].raw, s.lastRead) {
			s.records[i].raw = []byte(`{"omitted":"thread/read reply of a thread outside -cwd"}`)
		}
	}
}

func (s *session) rec(dir string, raw []byte) {
	s.mu.Lock()
	s.records = append(s.records, record{time.Since(s.start).Milliseconds(), dir, bytes.Clone(raw)})
	s.mu.Unlock()
}

func (s *session) readLoop(ctx context.Context) {
	defer close(s.done)
	for {
		_, data, err := s.conn.Read(ctx)
		if err != nil {
			s.mu.Lock()
			s.readErr = err
			s.mu.Unlock()
			return
		}
		s.rec("recv", data)
		var f struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		// A frame with both id and method is a server-to-client request. It is
		// recorded and never answered.
		if json.Unmarshal(data, &f) != nil || len(f.ID) == 0 || f.Method != "" {
			continue
		}
		s.mu.Lock()
		ch := s.pending[string(f.ID)]
		delete(s.pending, string(f.ID))
		s.mu.Unlock()
		if ch != nil {
			ch <- data
		}
	}
}

func (s *session) send(ctx context.Context, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.rec("send", raw)
	return s.conn.Write(ctx, websocket.MessageText, raw)
}

// call sends a request and returns the result of its response.
func (s *session) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	s.mu.Lock()
	s.nextID++
	id := s.nextID
	ch := make(chan json.RawMessage, 1)
	s.pending[fmt.Sprint(id)] = ch
	s.mu.Unlock()
	if err := s.send(ctx, map[string]any{"id": id, "method": method, "params": params}); err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	rctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	select {
	case data := <-ch:
		var r struct {
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(data, &r); err != nil {
			return nil, fmt.Errorf("%s: %w", method, err)
		}
		if len(r.Error) > 0 {
			return nil, fmt.Errorf("%s: error reply: %s", method, r.Error)
		}
		return r.Result, nil
	case <-s.done:
		return nil, fmt.Errorf("%s: connection closed: %w", method, s.readError())
	case <-rctx.Done():
		return nil, fmt.Errorf("%s: %w", method, rctx.Err())
	}
}

func (s *session) readError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readErr
}

func (s *session) notify(ctx context.Context, method string) error {
	return s.send(ctx, map[string]any{"method": method})
}

// threadState reads a thread and returns its cwd and status type.
func (s *session) threadState(ctx context.Context, id string) (cwd, status string, err error) {
	res, err := s.call(ctx, "thread/read", map[string]any{"threadId": id})
	if err != nil {
		return "", "", err
	}
	s.lastRead = res
	var r struct {
		Thread struct {
			Cwd    string `json:"cwd"`
			Status struct {
				Type string `json:"type"`
			} `json:"status"`
		} `json:"thread"`
	}
	if err := json.Unmarshal(res, &r); err != nil {
		return "", "", fmt.Errorf("thread/read: %w", err)
	}
	return r.Thread.Cwd, r.Thread.Status.Type, nil
}

func sleep(ctx context.Context, d time.Duration, done <-chan struct{}) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
		return errors.New("connection closed")
	}
}

func sameDir(a, b string) bool {
	norm := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return filepath.Clean(p)
	}
	return norm(a) == norm(b)
}

func dialSocket(ctx context.Context, o options) (*websocket.Conn, *http.Response, error) {
	c := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", o.socket)
		},
	}}
	return websocket.Dial(ctx, o.url, &websocket.DialOptions{HTTPClient: c})
}

// run records one session to out. The recording is written when run returns,
// even on error, so a failed run still leaves its frames.
func run(ctx context.Context, o options, out io.Writer) (err error) {
	if o.cwd == "" {
		return errors.New("-cwd is required")
	}
	if o.stderr == nil {
		o.stderr = io.Discard
	}
	s := &session{start: time.Now(), pending: map[string]chan json.RawMessage{}, done: make(chan struct{})}
	target := o.thread
	defer func() {
		if werr := writeRecords(out, s, target); werr != nil {
			if err == nil {
				err = werr
			} else if errors.Is(werr, errLeak) {
				err = errors.Join(err, werr)
			}
		}
	}()

	conn, resp, err := dialSocket(ctx, o)
	if resp != nil {
		hdr, _ := json.Marshal(map[string]any{
			"url": o.url, "status": resp.StatusCode, "responseHeaders": resp.Header,
		})
		s.rec("http", hdr)
	}
	if err != nil {
		return fmt.Errorf("dial %s: %w", o.socket, err)
	}
	s.conn = conn
	conn.SetReadLimit(readLimit)
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
	rctx, stopRead := context.WithCancel(ctx)
	defer stopRead()
	go s.readLoop(rctx)

	initParams := map[string]any{
		"clientInfo": map[string]any{"name": "agentbus-spike", "version": "0"},
	}
	loadedParams := map[string]any{}
	if o.clientParams {
		initParams["capabilities"] = map[string]any{"optOutNotificationMethods": clientOptOutMethods}
		loadedParams["limit"] = clientLoadedPageSize
	}
	if _, err := s.call(ctx, "initialize", initParams); err != nil {
		return err
	}
	if err := s.notify(ctx, "initialized"); err != nil {
		return err
	}
	loadedRes, err := s.call(ctx, "thread/loaded/list", loadedParams)
	if err != nil {
		return err
	}
	var loaded struct {
		Data []string `json:"data"`
	}
	if err := json.Unmarshal(loadedRes, &loaded); err != nil {
		return fmt.Errorf("thread/loaded/list: %w", err)
	}

	if target == "" {
		listRes, err := s.call(ctx, "thread/list", map[string]any{"cwd": o.cwd})
		if err != nil {
			return err
		}
		var list struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(listRes, &list); err != nil {
			return fmt.Errorf("thread/list: %w", err)
		}
		if len(list.Data) != 1 {
			return fmt.Errorf("thread/list for cwd %s matched %d threads, want exactly 1; pass -thread", o.cwd, len(list.Data))
		}
		target = list.Data[0].ID
	}
	isLoaded := false
	for _, id := range loaded.Data {
		if id == target {
			isLoaded = true
		}
	}
	if !isLoaded && o.thread == "" {
		return errors.New("the thread found by cwd is not in thread/loaded/list; open it in a Codex TUI first")
	}
	_, _ = fmt.Fprintf(o.stderr, "thread: %s\n", target)

	cwd, _, err := s.threadState(ctx, target)
	if err != nil {
		return err
	}
	if !sameDir(cwd, o.cwd) {
		s.scrubLastRead()
		return fmt.Errorf("thread cwd %s is not the expected directory %s", cwd, o.cwd)
	}
	if o.fire && !isLoaded {
		return errors.New("-fire refused: the thread is not loaded (not in thread/loaded/list)")
	}

	if err := sleep(ctx, o.listen, s.done); err != nil {
		return err
	}
	if !o.fire {
		return nil
	}

	_, status, err := s.threadState(ctx, target)
	if err != nil {
		return err
	}
	if status != "idle" {
		return fmt.Errorf("thread is not idle (status %q); refusing to fire", status)
	}
	if _, err := s.call(ctx, "turn/start", map[string]any{
		"threadId":    target,
		"input":       []map[string]any{{"type": "text", "text": fireText}},
		"turnTrigger": "agentbus",
	}); err != nil {
		return err
	}
	began := time.Now()
	var idleSince time.Time
	for time.Since(began) < o.maxWait {
		if err := sleep(ctx, o.pollEvery, s.done); err != nil {
			return err
		}
		if _, status, err = s.threadState(ctx, target); err != nil {
			return err
		}
		if status != "idle" {
			idleSince = time.Time{}
			continue
		}
		if idleSince.IsZero() {
			idleSince = time.Now()
		}
		if time.Since(idleSince) >= o.idleFor {
			break
		}
	}
	return nil
}

var uuidRE = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

type redactor struct {
	fakes map[string]string
	repl  *strings.Replacer
}

func newRedactor(target string) *redactor {
	r := &redactor{fakes: map[string]string{}}
	if target != "" {
		r.fakes[strings.ToLower(target)] = targetFakeID
	}
	var pairs []string
	if target != "" {
		pairs = append(pairs, target, targetFakeID)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" && home != "/" {
		pairs = append(pairs, home, "/home/user")
	}
	if u, err := user.Current(); err == nil && u.Username != "" {
		pairs = append(pairs, u.Username, "user")
	}
	if len(pairs) > 0 {
		r.repl = strings.NewReplacer(pairs...)
	}
	return r
}

func (r *redactor) str(v string) string {
	v = uuidRE.ReplaceAllStringFunc(v, func(id string) string {
		k := strings.ToLower(id)
		if f, ok := r.fakes[k]; ok {
			return f
		}
		f := fmt.Sprintf("00000000-0000-7000-8000-%012d", len(r.fakes)+1)
		r.fakes[k] = f
		return f
	})
	if r.repl != nil {
		v = r.repl.Replace(v)
	}
	return v
}

func (r *redactor) walk(v any) any {
	switch x := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, e := range x {
			if k == "userAgent" {
				m[k] = "redacted"
				continue
			}
			m[r.str(k)] = r.walk(e)
		}
		return m
	case []any:
		for i, e := range x {
			x[i] = r.walk(e)
		}
		return x
	case string:
		return r.str(x)
	}
	return v
}

func writeRecords(out io.Writer, s *session, target string) error {
	s.mu.Lock()
	recs := append([]record(nil), s.records...)
	s.mu.Unlock()
	red := newRedactor(target)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	for _, rc := range recs {
		var frame any
		dec := json.NewDecoder(bytes.NewReader(rc.raw))
		dec.UseNumber()
		if err := dec.Decode(&frame); err != nil {
			frame = red.str(string(rc.raw))
		}
		line := struct {
			MS    int64  `json:"ms"`
			Dir   string `json:"dir"`
			Frame any    `json:"frame"`
		}{rc.ms, rc.dir, red.walk(frame)}
		if err := enc.Encode(line); err != nil {
			return err
		}
	}
	if leakCheck(buf.Bytes(), sensitive(target)) != "" {
		return errLeak
	}
	_, err := out.Write(buf.Bytes())
	return err
}

// leakCheck is a variable so a test can force the failure path.
var leakCheck = leaks

var errLeak = errors.New("redaction left private data (the target thread id, home path or user name) in the output; nothing written")

// sensitive lists strings that must not survive redaction.
func sensitive(target string) []string {
	var n []string
	if target != "" {
		n = append(n, target)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" && home != "/" {
		n = append(n, home)
	}
	if u, err := user.Current(); err == nil && u.Username != "" {
		n = append(n, u.Username)
	}
	return n
}

// leaks returns the first needle found in b. A needle contained in the
// redaction placeholders themselves (a user named "user") cannot be checked.
func leaks(b []byte, needles []string) string {
	const placeholders = "/home/user redacted " + targetFakeID
	for _, n := range needles {
		if n != "" && !strings.Contains(placeholders, n) && bytes.Contains(b, []byte(n)) {
			return n
		}
	}
	return ""
}

func parseSocketPath(b []byte) (string, error) {
	var v struct {
		SocketPath string `json:"socketPath"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return "", fmt.Errorf("parse daemon version output: %w", err)
	}
	if v.SocketPath == "" {
		return "", errors.New("daemon version output has no socketPath; is the daemon running?")
	}
	return v.SocketPath, nil
}

const usage = "usage: spike -cwd DIR -out FILE [-thread ID] [-socket PATH] [-url URL] [-listen 45s] [-fire] [-client-params]"

func parseArgs(args []string, errw io.Writer) (options, string, error) {
	var o options
	var outFile string
	fs := flag.NewFlagSet("spike", flag.ContinueOnError)
	fs.SetOutput(errw)
	fs.StringVar(&o.cwd, "cwd", "", "directory of the thread to record (required)")
	fs.StringVar(&o.thread, "thread", "", "thread id (default: the one thread found by cwd)")
	fs.StringVar(&outFile, "out", "", "output JSONL file (required)")
	fs.StringVar(&o.socket, "socket", "", "control socket path (default: from `codex app-server daemon version`)")
	fs.StringVar(&o.url, "url", "ws://localhost/", "WebSocket URL")
	fs.DurationVar(&o.listen, "listen", 45*time.Second, "how long to listen before firing")
	fs.BoolVar(&o.fire, "fire", false, "start one turn with turn/start (only on an idle, loaded thread)")
	fs.BoolVar(&o.clientParams, "client-params", false, "send the agentbus client's thread/loaded/list limit and initialize opt-out list")
	if err := fs.Parse(args); err != nil {
		return o, "", err
	}
	if fs.NArg() > 0 {
		return o, "", fmt.Errorf("unexpected arguments %q; %s", fs.Args(), usage)
	}
	if o.cwd == "" || outFile == "" {
		return o, "", errors.New(usage)
	}
	if o.listen <= 0 {
		return o, "", fmt.Errorf("-listen must be positive, got %s", o.listen)
	}
	o.pollEvery, o.idleFor, o.maxWait = time.Second, 10*time.Second, 120*time.Second
	o.stderr = errw
	return o, outFile, nil
}

func main() {
	o, outFile, err := parseArgs(os.Args[1:], os.Stderr)
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, "spike:", err)
		}
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	if o.socket == "" {
		b, err := exec.CommandContext(ctx, "codex", "app-server", "daemon", "version").Output()
		if err == nil {
			o.socket, err = parseSocketPath(b)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "spike:", err)
			os.Exit(1)
		}
	}
	if err := recordTo(ctx, o, outFile); err != nil {
		fmt.Fprintln(os.Stderr, "spike:", err)
		os.Exit(1)
	}
}

// recordTo runs the recorder into a temporary file next to outFile. On
// success it renames the file to outFile. On failure it never touches outFile:
// frames that passed the leak check are kept as outFile+".failed", and the
// temporary file is removed when nothing was written or the leak check failed.
func recordTo(ctx context.Context, o options, outFile string) error {
	f, err := os.CreateTemp(filepath.Dir(outFile), ".spike-*.tmp")
	if err != nil {
		return err
	}
	runErr := run(ctx, o, f)
	var size int64
	if st, serr := f.Stat(); serr == nil {
		size = st.Size()
	}
	if cerr := f.Close(); runErr == nil {
		runErr = cerr
	}
	if runErr == nil {
		if err := os.Chmod(f.Name(), 0o644); err != nil {
			_ = os.Remove(f.Name())
			return err
		}
		if err := os.Rename(f.Name(), outFile); err != nil {
			_ = os.Remove(f.Name())
			return err
		}
		return nil
	}
	failed := outFile + ".failed"
	if errors.Is(runErr, errLeak) || size == 0 ||
		os.Chmod(f.Name(), 0o644) != nil || os.Rename(f.Name(), failed) != nil {
		_ = os.Remove(f.Name())
		return runErr
	}
	_, _ = fmt.Fprintf(o.stderr, "frames of the failed run kept in %s\n", failed)
	return runErr
}
