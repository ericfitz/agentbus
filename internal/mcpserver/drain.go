package mcpserver

import (
	"context"
	"encoding/json"
	"time"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// restartRequiredMessage is what a drained server tells every tool call but
// receive.
const restartRequiredMessage = "agentbus upgrade (phase final): this server is shutting down. Restart your session or reconnect the agentbus MCP server (in Claude Code: /mcp), then register again with the same name and session_key."

// marshalRefusal is json.Marshal; a test replaces it to fail the refusal.
var marshalRefusal = json.Marshal

// drainUnknownMessage is what a server tells every tool call but receive when
// it cannot read the upgrade state.
const drainUnknownMessage = "agentbus could not read the upgrade state, so it cannot tell whether an upgrade is in progress. Retry this call in a moment."

// refuseWhenDrained answers every tool call except receive with
// restart_required once this process is drained (a drain reached final since
// it opened the bus), and with a retryable internal error when the drain
// state cannot be read (ADR 0037 ruling 20). Nothing is cached: every call
// reads the state. receive stays open in both cases so the final DM can be
// read.
// It fails open in exactly three cases, all about the request: a tools/call
// whose parameters are not *mcp.CallToolParamsRaw, a refusal that cannot be
// marshaled, and every method other than tools/call. A read error does not
// fail open.
func refuseWhenDrained(b *bus.Bus) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "tools/call" {
				if p, ok := req.GetParams().(*mcp.CallToolParamsRaw); ok && p.Name != "receive" {
					drained, err := b.DrainedErr()
					var refusal map[string]any
					switch {
					case err != nil:
						refusal = map[string]any{"code": "internal", "message": drainUnknownMessage, "retryable": true}
					case drained:
						refusal = map[string]any{"code": "restart_required", "message": restartRequiredMessage, "retryable": false}
					}
					if refusal != nil {
						if text, err := marshalRefusal(refusal); err == nil {
							return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: string(text)}}}, nil
						}
					}
				}
			}
			return next(ctx, method, req)
		}
	}
}

// watchDrain polls state every interval and calls exit once, when the process
// is drained and either delivered has held for linger or graceLeft has run
// out. A state error never exits. It returns after exit or when ctx ends.
func watchDrain(ctx context.Context, every, linger time.Duration, state func() (bool, bool, time.Duration, error), exit func()) {
	t := time.NewTicker(every)
	defer t.Stop()
	var since time.Time // when delivered first held, zero when it does not
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		drained, delivered, graceLeft, err := state()
		if err != nil || !drained {
			since = time.Time{}
			continue
		}
		if delivered && since.IsZero() {
			since = time.Now()
		} else if !delivered {
			since = time.Time{}
		}
		if graceLeft <= 0 || (delivered && time.Since(since) >= linger) {
			exit()
			return
		}
	}
}
