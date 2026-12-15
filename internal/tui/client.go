package tui

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/mcpserver"
)

// client is the TUI's bus session: one registration, a subscription to every
// channel, and the heartbeat/tick loops the mcp server also runs.
type client struct {
	b          *bus.Bus
	cfg        config.Config
	as         string
	ctx        context.Context
	cancel     context.CancelFunc
	wg         *sync.WaitGroup
	mu         sync.Mutex
	subscribed map[string]bool
	// stopWaker stops the outliving Codex waker (#82); a no-op when it is off.
	stopWaker func()
	// ticking is false when this TUI cannot embed (endpoint set, no key), so
	// it does not compete for the maintenance lease; the health page says so.
	ticking bool
}

// newClient opens the bus, registers name (resuming an earlier session of
// the same name so its cursors survive a restart), and subscribes to every
// existing channel from "now".
func newClient(cfg config.Config, name string, log *slog.Logger) (*client, error) {
	b, err := bus.Open(cfg, log)
	if err != nil {
		return nil, err
	}
	reg, err := b.Register(name, "", bus.TUIContext, true)
	if err != nil {
		_ = b.Close()
		return nil, err
	}
	// The TUI is the one observer: it must read and subscribe to every DM
	// inbox to show the direct-message rail. No MCP tool grants this, so no
	// agent can obtain it.
	b.SetObserver(reg.Sender)
	b.SetLeaseIdentity(bus.LeaseKindTUI, mcpserver.Version)
	tick := !b.EmbeddingKeyMissing()
	ctx, cancel := context.WithCancel(context.Background())
	c := &client{b: b, cfg: cfg, as: reg.Sender, ctx: ctx, cancel: cancel, subscribed: map[string]bool{}, ticking: tick}
	c.wg = mcpserver.StartBackgroundLoops(ctx, b, cfg, log, 10*time.Second, tick)
	// A TUI with no embedding key still competes for the codex-wake lease.
	c.stopWaker = mcpserver.StartUnloadedWaker(ctx, b, cfg, log)
	chans, err := b.ListChannels(c.as)
	if err != nil {
		_ = c.close()
		return nil, err
	}
	for _, ch := range chans {
		if err := c.subscribeOn(b, ch, "now"); err != nil {
			_ = c.close()
			return nil, err
		}
	}
	return c, nil
}

// actionWait bounds how long one key-driven bus write waits on a held
// database lock before giving up with a retryable error.
var actionWait = 3 * time.Second

// newActionContext makes an action's deadline context. A variable so a test
// can observe when, and under which lock, the deadline starts.
var newActionContext = context.WithTimeout

// acting returns a view of the bus bound to one action's deadline, for one
// bus call: the caller calls the cancel func when that call returns. A
// multi-call action takes a fresh view per call so the first call's time
// does not eat the second's.
func (c *client) acting() (*bus.Bus, context.CancelFunc) {
	ctx, cancel := newActionContext(c.ctx, actionWait)
	return c.b.WithContext(ctx), cancel
}

// subscribe is idempotent per channel name. It is key-driven, so its bus call
// is bounded by actionWait. The deadline starts after c.mu is held, so time
// spent waiting for the lock does not eat the bus call's budget, and an
// already-subscribed channel makes no bus call and creates none.
func (c *client) subscribe(ch bus.Channel, from string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.subscribed[ch.Name] {
		return nil
	}
	b, cancel := c.acting()
	defer cancel()
	return c.subscribeLocked(b, ch, from)
}

// subscribeOn is subscribe on a caller-chosen bus (startup and the automatic
// subscribes use the base bus, with no action deadline).
func (c *client) subscribeOn(b *bus.Bus, ch bus.Channel, from string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.subscribeLocked(b, ch, from)
}

// subscribeLocked subscribes ch on b unless it already is; c.mu is held.
func (c *client) subscribeLocked(b *bus.Bus, ch bus.Channel, from string) error {
	if c.subscribed[ch.Name] {
		return nil
	}
	if err := b.Subscribe(c.as, ch.Name, from); err != nil {
		return err
	}
	c.subscribed[ch.Name] = true
	return nil
}

// isSubscribed reports whether ch is currently subscribed.
func (c *client) isSubscribed(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.subscribed[name]
}

// forget records name as explicitly unsubscribed (after Unsubscribe), rather
// than deleting the map entry: setChannels must be able to tell "known but
// off" apart from "never subscribed" so it does not resubscribe from
// "oldest" and replay the whole retained history on the next status tick.
func (c *client) forget(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.subscribed[name] = false
}

// known reports whether name has ever been subscribed (on or off).
func (c *client) known(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.subscribed[name]
	return ok
}

// receiveLoop long-polls Receive, acking the previous batch each time, and
// hands every non-empty batch to send. It returns once the context is
// canceled; a Receive in flight at that moment ends on its own when close()
// shuts the database (the bus returns an error, which is ignored after
// cancellation). Own messages are included so the human's sends arrive
// through the same path as everyone else's.
func (c *client) receiveLoop(send func(tea.Msg)) {
	ack := ""
	for c.ctx.Err() == nil {
		res, err := c.b.Receive(c.as, bus.ReceiveInput{
			Ack:         ack,
			Count:       c.cfg.ReceiveMaxCount,
			WaitSeconds: c.cfg.ReceiveMaxWaitSeconds,
			IncludeOwn:  true,
			NoPollGuard: true,
		})
		if err != nil {
			if c.ctx.Err() != nil {
				return
			}
			send(receiveErrMsg{err})
			select {
			case <-c.ctx.Done():
				return
			case <-time.After(time.Second):
			}
			continue
		}
		ack = res.Batch
		if len(res.Messages) > 0 || len(res.Gaps) > 0 || len(res.Expired) > 0 || res.Notice != "" {
			send(batchMsg{res})
		}
	}
}

// close stops the background loops, waits for them, then closes the bus:
// the same order as mcpserver.Run, so no loop runs against a closed bus.
func (c *client) close() error {
	c.cancel()
	if c.stopWaker != nil {
		c.stopWaker() // kills a running codex queue and releases the lease
	}
	c.wg.Wait()
	// Quitting frees the TUI's name at once rather than after the expiry.
	endErr := c.b.EndSessions()
	return errors.Join(endErr, c.b.Close())
}
