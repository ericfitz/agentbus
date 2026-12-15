package codexwake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	clientName = "agentbus"
	readLimit  = 16 << 20
)

// Variables so tests can shorten them.
var (
	requestTimeout = 10 * time.Second
	loadedPageSize = 100
	maxLoadedPages = 1000
)

var errClosed = errors.New("codex app-server connection closed")

// DialOptions configures Dial.
type DialOptions struct {
	SocketPath string
	Version    string       // agentbus version, sent as clientInfo.version
	ThreadID   string       // the thread ThreadStatus reads and Changed watches
	Log        *slog.Logger // where the client's warnings go; nil discards them
}

// Client is a read-only connection to the Codex app-server daemon. It sends
// only initialize, initialized, thread/loaded/list and thread/read, and never
// answers a request from the server.
type Client struct {
	o    DialOptions
	ws   *websocket.Conn
	ctx  context.Context
	stop context.CancelFunc

	wmu sync.Mutex // serializes writes

	mu      sync.Mutex
	nextID  int64
	pending map[string]chan frame
	warned  map[string]bool

	changed chan struct{}
	done    chan struct{}
	err     error // why the connection ended; set before done closes
}

// Dial connects to the control socket, then initializes. On error no
// connection is left open; that includes a canceled ctx, which aborts Dial
// and closes whatever it had opened. Once Dial has returned, ctx no longer
// governs the connection: canceling the parent ctx does not close it (call
// Close, or watch Done).
func Dial(ctx context.Context, o DialOptions) (*Client, error) {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	hc := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", o.SocketPath)
		},
	}}
	ws, _, err := websocket.Dial(ctx, "ws://localhost/", &websocket.DialOptions{HTTPClient: hc})
	if err != nil {
		hc.CloseIdleConnections()
		return nil, fmt.Errorf("codex app-server dial: %w", err)
	}
	ws.SetReadLimit(readLimit)
	cctx, stop := context.WithCancel(context.Background())
	c := &Client{
		o:       o,
		ws:      ws,
		ctx:     cctx,
		stop:    stop,
		pending: map[string]chan frame{},
		warned:  map[string]bool{},
		changed: make(chan struct{}, 1),
		done:    make(chan struct{}),
	}
	go c.readLoop()

	ictx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	if _, err := c.call(ictx, methodInitialize, initializeParams{
		ClientInfo:   clientInfo{Name: clientName, Version: o.Version},
		Capabilities: initializeCapabilities{OptOutNotificationMethods: optOutMethods},
	}); err != nil {
		_ = c.Close()
		return nil, err
	}
	if err := c.notify(ictx, methodInitialized); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// LoadedThreads lists the ids of every loaded thread, following nextCursor.
func (c *Client) LoadedThreads(ctx context.Context) ([]string, error) {
	var ids []string
	var cursor *string
	seen := map[string]bool{}
	for range maxLoadedPages {
		raw, err := c.call(ctx, methodLoadedList, loadedListParams{Cursor: cursor, Limit: loadedPageSize})
		if err != nil {
			return nil, err
		}
		var r loadedListResult
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, fmt.Errorf("thread/loaded/list: malformed response: %w", err)
		}
		ids = append(ids, r.Data...)
		if r.NextCursor == nil || *r.NextCursor == "" {
			return ids, nil
		}
		if seen[*r.NextCursor] {
			return nil, errors.New("thread/loaded/list: cursor did not advance")
		}
		seen[*r.NextCursor] = true
		cursor = r.NextCursor
	}
	return nil, errors.New("thread/loaded/list: too many pages")
}

// ThreadStatus reads the status type of the thread named in DialOptions.
func (c *Client) ThreadStatus(ctx context.Context) (Status, error) {
	return c.StatusOf(ctx, c.o.ThreadID)
}

// StatusOf reads the status type of any thread on this connection.
func (c *Client) StatusOf(ctx context.Context, threadID string) (Status, error) {
	raw, err := c.call(ctx, methodThreadRead, threadReadParams{ThreadID: threadID})
	if err != nil {
		return "", err
	}
	var r threadReadResult
	if err := json.Unmarshal(raw, &r); err != nil {
		return "", fmt.Errorf("thread/read: malformed response: %w", err)
	}
	if r.Thread == nil || r.Thread.Status == nil {
		return "", errors.New("thread/read: response has no thread.status")
	}
	var typ string
	if err := json.Unmarshal(r.Thread.Status.Type, &typ); err != nil || typ == "" {
		return "", errors.New("thread/read: thread.status.type is not a string")
	}
	return Status(typ), nil
}

// Changed yields a token (capacity 1, so bursts coalesce) for each
// thread/status/changed that names the thread.
func (c *Client) Changed() <-chan struct{} { return c.changed }

// Done is closed once the connection has ended.
func (c *Client) Done() <-chan struct{} { return c.done }

// Close ends the connection and waits for the reader to stop.
func (c *Client) Close() error {
	c.stop()
	err := c.ws.CloseNow()
	<-c.done
	return err
}

func (c *Client) write(ctx context.Context, b []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.ws.Write(ctx, websocket.MessageText, b)
}

func (c *Client) notify(ctx context.Context, method string) error {
	b, err := json.Marshal(map[string]any{"method": method})
	if err != nil {
		return err
	}
	if err := c.write(ctx, b); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	return nil
}

// call sends a request and waits for its response. A timeout closes the
// connection, since the response could still arrive and desynchronize us.
func (c *Client) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	select {
	case <-c.done:
		return nil, c.endErr()
	default:
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	ch := make(chan frame, 1)
	c.mu.Lock()
	c.nextID++
	idb := strconv.FormatInt(c.nextID, 10)
	c.pending[idb] = ch
	c.mu.Unlock()
	drop := func() {
		c.mu.Lock()
		delete(c.pending, idb)
		c.mu.Unlock()
	}

	b, err := json.Marshal(map[string]any{"id": json.RawMessage(idb), "method": method, "params": params})
	if err != nil {
		drop()
		return nil, err
	}
	if err := c.write(ctx, b); err != nil {
		drop()
		_ = c.Close()
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	select {
	case f := <-ch:
		if f.Error != nil {
			return nil, f.Error
		}
		return f.Result, nil
	case <-c.done:
		drop()
		return nil, c.endErr()
	case <-ctx.Done():
		drop()
		_ = c.Close()
		return nil, fmt.Errorf("%s: %w", method, ctx.Err())
	}
}

func (c *Client) endErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	return errClosed
}

func (c *Client) readLoop() {
	var rerr error
	for {
		_, data, err := c.ws.Read(c.ctx)
		if err != nil {
			rerr = err
			break
		}
		c.dispatch(data)
	}
	c.mu.Lock()
	if c.ctx.Err() != nil {
		c.err = errClosed
	} else {
		c.err = fmt.Errorf("codex app-server connection lost: %w", rerr)
	}
	c.mu.Unlock()
	_ = c.ws.CloseNow()
	close(c.done)
}

func (c *Client) dispatch(data []byte) {
	var f frame
	if err := json.Unmarshal(data, &f); err != nil {
		return
	}
	hasID := len(f.ID) > 0 && string(f.ID) != "null"
	switch {
	case f.Method != "" && hasID:
		// A server request (for example an approval). Never answered.
		c.mu.Lock()
		first := !c.warned[f.Method]
		c.warned[f.Method] = true
		c.mu.Unlock()
		if first {
			c.o.Log.Warn("codex app-server sent a request; ignoring it", "method", f.Method)
		}
	case f.Method != "":
		if f.Method != notifStatusChanged {
			return
		}
		var p statusChangedParams
		if json.Unmarshal(f.Params, &p) != nil || p.ThreadID != c.o.ThreadID {
			return
		}
		select {
		case c.changed <- struct{}{}:
		default:
		}
	case hasID:
		key := string(f.ID)
		c.mu.Lock()
		ch := c.pending[key]
		delete(c.pending, key)
		c.mu.Unlock()
		if ch != nil {
			ch <- f
		}
	}
}
