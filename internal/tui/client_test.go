package tui

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
)

func testConfig(t *testing.T) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = cfg.DataDirectory + "/config.json"
	cfg.ReceiveMaxWaitSeconds = 1
	return cfg
}

func discardLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// agent registers a second identity on the same database, as an agent
// process would, so tests can post messages the TUI must see.
func agent(t *testing.T, cfg config.Config, name string) (*bus.Bus, string) {
	t.Helper()
	b, err := bus.Open(cfg, discardLog())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	r, err := b.Register(name, "", "test", false)
	if err != nil {
		t.Fatal(err)
	}
	return b, r.Sender
}

func TestNewClientRegistersAndSubscribesToEveryChannel(t *testing.T) {
	cfg := testConfig(t)
	ab, sam := agent(t, cfg, "Sam")
	for _, ch := range []string{"dev", "dev-notes"} {
		kind := "ordinary"
		if ch == "dev-notes" {
			kind = "memory"
		}
		if _, err := ab.CreateChannel(sam, ch, kind); err != nil {
			t.Fatal(err)
		}
	}
	c, err := newClient(cfg, "eric", discardLog())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.close() }()
	if c.as != "eric" {
		t.Fatalf("as = %q", c.as)
	}
	if !c.subscribed["dev"] || !c.subscribed["dev-notes"] {
		t.Fatalf("subscribed = %v", c.subscribed)
	}
	live, err := c.b.LiveSessionCount()
	if err != nil || live != 2 {
		t.Fatalf("live sessions = %d, %v", live, err)
	}
}

func TestReceiveLoopDeliversBatchesAndStopsOnClose(t *testing.T) {
	cfg := testConfig(t)
	ab, sam := agent(t, cfg, "Sam")
	if _, err := ab.CreateChannel(sam, "dev", "ordinary"); err != nil {
		t.Fatal(err)
	}
	c, err := newClient(cfg, "eric", discardLog())
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan tea.Msg, 16)
	done := make(chan struct{})
	go func() { c.receiveLoop(func(m tea.Msg) { got <- m }); close(done) }()
	if _, err := ab.Send(sam, bus.SendInput{Channel: "dev", Content: "hello"}); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-got:
		b, ok := m.(batchMsg)
		if !ok || len(b.res.Messages) != 1 || b.res.Messages[0].Content != "hello" {
			t.Fatalf("got %#v", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no batch delivered")
	}
	if err := c.close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("receive loop did not stop after close")
	}
}

func TestTUIClientWithoutKeyDoesNotTick(t *testing.T) {
	cfg := testConfig(t)
	cfg.CleanupIntervalSeconds = 1
	cfg.EmbeddingEndpoint = "http://127.0.0.1:1/v1/embeddings"
	cfg.EmbeddingModel = "m"
	cfg.EmbeddingAPIKeyEnv = "AGENTBUS_TEST_NO_SUCH_KEY"
	cfg.EmbeddingAPIKeyFile = ""
	c, err := newClient(cfg, "eric", discardLog())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.close() }()
	if c.ticking {
		t.Fatal("a TUI with an endpoint and no key must not tick")
	}
	// The first tick fires within one interval; wait it out and check that
	// the loops really never took the lease (tick is passed through).
	time.Sleep(1500 * time.Millisecond)
	st, err := c.b.StatusReport()
	if err != nil {
		t.Fatal(err)
	}
	if st.Maintenance.ExpiresAt != 0 || st.Maintenance.Self {
		t.Fatalf("a TUI without an embedding key took the lease: %+v", st.Maintenance)
	}
}

func TestTUIClientWithoutEndpointTicks(t *testing.T) {
	cfg := testConfig(t)
	cfg.CleanupIntervalSeconds = 1
	c, err := newClient(cfg, "eric", discardLog())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.close() }()
	if !c.ticking {
		t.Fatal("a TUI with no embedding endpoint must tick")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		st, err := c.b.StatusReport()
		if err != nil {
			t.Fatal(err)
		}
		if st.Maintenance.Self {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("a ticking TUI never took the lease: %+v", st.Maintenance)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// holdWriteLock takes the database's write lock on a second connection (not
// the bus's pool) and returns the release function.
func holdWriteLock(t *testing.T, cfg config.Config) func() {
	t.Helper()
	dsn, err := bus.SQLiteDSN(cfg.DataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin() // _txlock=immediate takes the write lock now
	if err != nil {
		t.Fatal(err)
	}
	var once bool
	release := func() {
		if once {
			return
		}
		once = true
		_ = tx.Rollback()
		_ = db.Close()
	}
	t.Cleanup(release)
	return release
}

func TestDeleteChannelGivesUpOnHeldLock(t *testing.T) {
	f := newFixture(t)
	old := actionWait
	actionWait = 100 * time.Millisecond
	t.Cleanup(func() { actionWait = old })
	f.moveTo(t, "dev")
	f.key("esc")
	f.key("d")
	release := holdWriteLock(t, f.c.cfg)
	start := time.Now()
	f.key("y")
	if d := time.Since(start); d > time.Second {
		t.Fatalf("confirm key took %v", d)
	}
	if !strings.HasPrefix(f.m.toast, "delete: internal: gave up waiting for the agentbus database") {
		t.Fatalf("toast = %q", f.m.toast)
	}
	release()
	if !f.c.isSubscribed("dev") {
		t.Fatal("dev no longer subscribed")
	}
	inRail := false
	for _, c := range f.m.channels {
		inRail = inRail || c.Name == "dev"
	}
	if !inRail {
		t.Fatal("dev not listed in the rail")
	}
	chans, err := f.ab.ListChannels(f.sam)
	if err != nil {
		t.Fatal(err)
	}
	onBus := false
	for _, c := range chans {
		onBus = onBus || c.Name == "dev"
	}
	if !onBus {
		t.Fatal("dev deleted on the bus")
	}
}

func TestSendToastOnHeldLock(t *testing.T) {
	f := newFixture(t)
	old := actionWait
	actionWait = 100 * time.Millisecond
	t.Cleanup(func() { actionWait = old })
	release := holdWriteLock(t, f.c.cfg)
	f.key("ship it")
	start := time.Now()
	f.key("enter")
	if d := time.Since(start); d > time.Second {
		t.Fatalf("send took %v", d)
	}
	if !strings.HasPrefix(f.m.toast, "send: internal: gave up waiting") {
		t.Fatalf("toast = %q", f.m.toast)
	}
	release()
	f.receive(t)
	if n := len(f.m.msgs["dev"]); n != 0 {
		t.Fatalf("dev has %d messages after a given-up send", n)
	}
}

// An automatic subscribe (the expiry resubscribe, a channel a status refresh
// found) is not key-driven, so it is not bounded by actionWait: a lock held
// past actionWait but released inside the busy budget must not drop it.
func TestAutomaticSubscribeOutlastsActionWait(t *testing.T) {
	f := newFixture(t)
	old := actionWait
	actionWait = 100 * time.Millisecond
	t.Cleanup(func() { actionWait = old })
	f.c.forget("dev") // as the expiry path does before resubscribing
	release := holdWriteLock(t, f.c.cfg)
	time.AfterFunc(400*time.Millisecond, release)
	msg := f.m.subscribeCmd(bus.Channel{Name: "dev"}, "now")()
	sm, ok := msg.(subscribedMsg)
	if !ok {
		t.Fatalf("msg = %T", msg)
	}
	if sm.err != nil {
		t.Fatalf("automatic subscribe gave up: %v", sm.err)
	}
	if !f.c.isSubscribed("dev") {
		t.Fatal("dev is not subscribed after the resubscribe")
	}
}

// capLog records every log line's message and attributes.
type capLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *capLog) Enabled(context.Context, slog.Level) bool { return true }
func (l *capLog) Handle(_ context.Context, r slog.Record) error {
	var sb strings.Builder
	sb.WriteString(r.Message)
	r.Attrs(func(a slog.Attr) bool {
		fmt.Fprintf(&sb, " %s=%q", a.Key, a.Value.String())
		return true
	})
	l.mu.Lock()
	l.lines = append(l.lines, sb.String())
	l.mu.Unlock()
	return nil
}
func (l *capLog) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *capLog) WithGroup(string) slog.Handler      { return l }
func (l *capLog) has(sub string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.lines {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
func (l *capLog) all() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

func waitLog(t *testing.T, l *capLog, sub string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !l.has(sub) {
		if time.Now().After(deadline) {
			t.Fatalf("no log line containing %q:\n%s", sub, l.all())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestTUIClientStartsAndStopsTheUnloadedWaker(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ticking bool
		mod     func(*config.Config)
	}{
		{"embedding off", true, func(*config.Config) {}},
		{"endpoint without key", false, func(c *config.Config) {
			c.EmbeddingEndpoint = "http://127.0.0.1:1/v1/embeddings"
			c.EmbeddingModel = "m"
			c.EmbeddingAPIKeyEnv = "AGENTBUS_TEST_NO_SUCH_KEY"
			c.EmbeddingAPIKeyFile = ""
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PATH", t.TempDir())
			t.Setenv("CODEX_HOME", t.TempDir())
			cfg := testConfig(t)
			cfg.CodexWakeUnloaded = true
			tc.mod(&cfg)
			cl := &capLog{}
			c, err := newClient(cfg, "eric", slog.New(cl))
			if err != nil {
				t.Fatal(err)
			}
			if c.ticking != tc.ticking {
				t.Fatalf("ticking = %v", c.ticking)
			}
			if runtime.GOOS == "windows" {
				// No waker on Windows (ADR 0039): the key is ignored with no
				// log line, and close has nothing to stop (#96).
				if c.b.HoldsCodexWakeLease() {
					t.Fatal("a Windows TUI holds the codex-wake lease")
				}
				if err := c.close(); err != nil {
					t.Fatal(err)
				}
				if cl.has("codex unloaded wake") {
					t.Fatalf("the waker logged on Windows:\n%s", cl.all())
				}
				return
			}
			// The waker started (whatever ticking is) and its probe found no socket.
			waitLog(t, cl, `codex unloaded wake off reason="no daemon socket"`)
			if c.b.HoldsCodexWakeLease() {
				t.Fatal("a TUI with nothing to probe holds the codex-wake lease")
			}
			if err := c.close(); err != nil {
				t.Fatal(err)
			}
			// close stopped the waker (the line comes from the stop func).
			if !cl.has("codex unloaded wake stopped") {
				t.Fatalf("close did not stop the waker:\n%s", cl.all())
			}
		})
	}
}
