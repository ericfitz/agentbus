package mcpserver

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"strings"
	"sync"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/cli"
	"github.com/ericfitz/agentbus/internal/codexwake"
	"github.com/ericfitz/agentbus/internal/config"
)

// codexClientName is the clientInfo.name Codex sends in the MCP initialize.
const codexClientName = "codex-mcp-client"

// Seams for tests.
var (
	wakeGOOS       = runtime.GOOS
	wakeSocketPath = codexwake.SocketPath
	wakeFindCodex  = func(ctx context.Context) (codexwake.Queuer, error) {
		c, err := codexwake.FindCodex(ctx)
		if err != nil {
			return nil, err
		}
		return c, nil
	}
	wakeTiming = codexwake.DefaultTiming
	// wakeBeforePrompt runs first in the bridge's Prompt, with the name; a
	// test blocks in it to hold an evaluation at that point.
	wakeBeforePrompt = func(string) {}
)

// wakeOff is why the bridge is off for this register, or "".
func wakeOff(cfg config.Config, goos, client, name, parent, sessionKey string) string {
	switch {
	case !cfg.CodexWake:
		return "codex_wake is false"
	case goos == "windows":
		return "not supported on windows"
	case client != codexClientName:
		return "client is not Codex"
	case parent != "" || strings.Contains(name, "/"):
		return "subagent identity"
	case sessionKey == "":
		return "no session key"
	case !codexwake.ValidThreadID(sessionKey):
		return "session key is not a Codex thread id"
	}
	return ""
}

// wakeRun is one register decision: a running bridge, or an off record that
// keeps a repeat register of the same identity from deciding again.
type wakeRun struct {
	name, key string
	bridge    *codexwake.Bridge // nil when off at register
	cancel    context.CancelFunc
	done      chan struct{} // closed when the bridge goroutine has ended
	socket    string        // set by the bridge goroutine before Run starts
}

// wakeManager runs at most one Codex wake bridge for the process.
type wakeManager struct {
	ctx context.Context
	b   *bus.Bus
	cfg config.Config
	log *slog.Logger

	mu  sync.Mutex
	cur *wakeRun
	// subOff holds the reasons already logged for subagent registers made
	// while no bridge decision exists, so each logs once per process.
	subOff  map[string]bool
	stopped bool
	wg      sync.WaitGroup
}

func newWakeManager(ctx context.Context, b *bus.Bus, cfg config.Config, log *slog.Logger) *wakeManager {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &wakeManager{ctx: ctx, b: b, cfg: cfg, log: log}
}

func (m *wakeManager) logOff(as, reason string) {
	m.log.Info("codex wake off", "as", as, "reason", reason)
}

// registered is called after every successful register. It never blocks: the
// socket lookup, the codex probe and the connection run in the bridge's own
// goroutine, which first waits for the bridge it replaces to end.
func (m *wakeManager) registered(name, parent, sessionKey, client string) {
	if m == nil {
		return
	}
	m.registerLocked(name, parent, sessionKey, client)
	// A name freed by a Codex thread and taken by another client: its old
	// target row must not outlive it. Outside m.mu, as it writes the bus.
	if parent == "" && client != codexClientName && m.cfg.CodexWake && wakeGOOS != "windows" {
		m.dropTarget(name)
	}
}

func (m *wakeManager) registerLocked(name, parent, sessionKey, client string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return
	}
	if parent != "" {
		// A subagent register changes nothing; with no decision made yet it
		// is logged as the reason, once per process per reason.
		if m.cur == nil {
			reason := wakeOff(m.cfg, wakeGOOS, client, name, parent, sessionKey)
			if !m.subOff[reason] {
				if m.subOff == nil {
					m.subOff = map[string]bool{}
				}
				m.subOff[reason] = true
				m.logOff(name, reason)
			}
		}
		return
	}
	if m.cur != nil && m.cur.name == name && m.cur.key == sessionKey {
		return
	}
	prev := m.cur
	if prev != nil && prev.cancel != nil {
		prev.cancel()
	}
	run := &wakeRun{name: name, key: sessionKey, done: make(chan struct{})}
	m.cur = run
	if reason := wakeOff(m.cfg, wakeGOOS, client, name, parent, sessionKey); reason != "" {
		m.logOff(name, reason)
		close(run.done)
		return
	}
	ctx, cancel := context.WithCancel(m.ctx)
	run.cancel = cancel
	socketPath, find, timing := wakeSocketPath, wakeFindCodex, wakeTiming()
	run.bridge = codexwake.New(codexwake.Deps{
		As:       name,
		ThreadID: sessionKey,
		Find:     find,
		Dial: func(ctx context.Context) (*codexwake.Client, error) {
			return codexwake.Dial(ctx, codexwake.DialOptions{SocketPath: run.socket, Version: Version, ThreadID: sessionKey, Log: m.log})
		},
		Wait: func(ctx context.Context) error {
			msgs, err := m.b.Wait(ctx, name, nil, false, cli.WakeMatch(m.b, name), 0)
			if len(msgs) > 0 {
				return nil
			}
			if err == nil {
				err = errors.New("wait ended without a message")
			}
			return err
		},
		Prompt: func() (string, bool, bool) {
			wakeBeforePrompt(name)
			if !m.b.Owns(name) {
				return "", false, false
			}
			return cli.IdleWakePrompt(m.b, m.cfg, name)
		},
		// Consumes the marker `agentbus unpark` writes for a typed prompt (#84).
		HumanTurn: func() bool { return m.b.TakeCodexHumanTurn(name) },
		// #82: the target row carries the headless count, so the cap holds
		// across processes and reloads.
		Loaded: func() error { return m.b.ArmCodexWakeTarget(name, sessionKey, run.socket) },
		Headless: func() (int, error) {
			t, _, err := m.b.CodexWakeTargetFor(name)
			return t.HeadlessWakes, err
		},
		Counted: func() error {
			if err := m.b.ArmCodexWakeTarget(name, sessionKey, run.socket); err != nil {
				return err
			}
			return m.b.CountCodexBridgeWake(name)
		},
		Log:    m.log,
		Timing: timing,
	})
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer close(run.done)
		defer cancel()
		if prev != nil {
			select {
			case <-prev.done:
			case <-ctx.Done():
				return
			}
		}
		sock, err := socketPath(ctx)
		if err != nil {
			if ctx.Err() == nil {
				m.logOff(name, "no daemon socket")
				m.log.Debug("codex wake socket lookup failed", "as", name, "err", err)
			}
			return
		}
		run.socket = sock
		if reason := run.bridge.Run(ctx); reason != "" {
			m.logOff(name, reason)
		}
	}()
}

// dropTarget deletes name's target row; a failure is logged once per cause.
func (m *wakeManager) dropTarget(name string) {
	if err := m.b.DropCodexWakeTarget(name); err != nil {
		m.log.Warn("codex wake target not dropped", "as", name, "err", err)
	}
}

// received is called after a successful receive as as. It clears the loop
// guard when as is the running bridge's identity, and the durable
// unanswered count for any Codex identity (#82).
func (m *wakeManager) received(as string) {
	if m == nil {
		return
	}
	if m.cfg.CodexWake && wakeGOOS != "windows" && !strings.Contains(as, "/") {
		if err := m.b.NoteCodexWakeReceive(as); err != nil {
			m.log.Debug("codex wake receive not recorded", "as", as, "err", err)
		}
	}
	m.mu.Lock()
	run := m.cur
	m.mu.Unlock()
	if run != nil && run.bridge != nil && run.name == as {
		run.bridge.NoteReceive()
	}
}

// stop cancels the bridge, which kills a running command, and waits for it.
// Nothing starts after stop.
func (m *wakeManager) stop() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.stopped = true
	run := m.cur
	m.mu.Unlock()
	if run != nil && run.cancel != nil {
		run.cancel()
	}
	m.wg.Wait()
}
