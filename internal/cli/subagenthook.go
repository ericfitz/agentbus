package cli

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
)

var slugRun = regexp.MustCompile(`[^a-z0-9]+`)

// subagentName is the name the hook suggests for the subagent: a slug of its
// agent type with a suffix from its agent_id (the same on SubagentStop, so
// the stop hook finds the row), or a short random one when agent_id has no
// letters or digits, so two subagents in one parent never share a session row.
// The suffix is the id's last 8 characters: a Codex id is a time-ordered
// UUID whose first ones are the same for subagents spawned together.
func subagentName(agentType, agentID string) string {
	base := strings.Trim(slugRun.ReplaceAllString(strings.ToLower(agentType), "-"), "-")
	if len(base) > 40 {
		base = strings.Trim(base[:40], "-")
	}
	if base == "" {
		base = "subagent"
	}
	if id := slugRun.ReplaceAllString(strings.ToLower(agentID), ""); id != "" {
		return base + "-" + id[max(0, len(id)-8):]
	}
	var b [2]byte
	_, _ = rand.Read(b[:])
	return base + "-" + hex.EncodeToString(b[:])
}

// Seams for tests: the identity lookup and the liveness query.
var (
	subagentIdentity    = hookSessionIdentity
	subagentSessionLive = func(b *bus.Bus, name string) (bool, error) { return b.SessionLive(name) }
)

// SubagentHook is the SubagentStart and SubagentStop hook `agentbus install`
// installs in Claude Code, and the SubagentStart hook it installs in Codex
// (ADR 0016). A SubagentStop ends the subagent's session row (#112);
// everything below describes SubagentStart. Claude subagents share the
// parent's MCP process, so without a register of their own they act as the
// parent; a Codex subagent has its own process and is nobody until it
// registers. Both send the parent conversation's session_id. The
// hook cannot see the dispatch prompt, so when its session (resolved by
// session_id first, through session_bindings for a lapsed row, then by the
// harness process for a keyless row; ADR 0035, ADR 0017) is registered it prints additionalContext telling the subagent
// to register (with that parent and a distinct name) only if its own prompt
// asks it to use agentbus. It fails open: any error or an unregistered
// parent prints nothing.
func SubagentHook(cfg config.Config, in io.Reader, out, warn io.Writer) {
	hi, ok := ReadHookInput(in, hookInputWait)
	if !ok {
		return
	}
	if hi.Cwd == "" {
		hi.Cwd, _ = os.Getwd()
	}
	h, herr := findHarness() // before the bus opens: outside the hook's deadline
	b, done, err := hookBus(cfg)
	if err != nil {
		_, _ = fmt.Fprintln(warn, "agentbus subagent-hook:", err)
		return
	}
	defer done()
	parent, _ := subagentIdentity(b, hi, h, herr, hi.Cwd, io.Discard)
	if parent == "" {
		return
	}
	switch hi.HookEvent {
	case "SubagentStart":
	case "SubagentStop":
		if err := b.EndSubagent(parent, subagentName(hi.AgentType, hi.AgentID)); err != nil {
			_, _ = fmt.Fprintln(warn, "agentbus subagent-hook:", err)
		}
		return
	default:
		return // fail open: an unknown or missing event does nothing
	}
	if live, err := subagentSessionLive(b, parent); err != nil || !live {
		return
	}
	ctx := subagentNote(parent, subagentName(hi.AgentType, hi.AgentID))
	_ = json.NewEncoder(out).Encode(map[string]any{"hookSpecificOutput": map[string]string{
		"hookEventName":     "SubagentStart",
		"additionalContext": ctx,
	}})
}

// subagentNote is the ADR 0016 sentence for a subagent of parent: register
// with that parent and the distinct name only if its own prompt asks for
// agentbus. parent passes bus.NameRule; name is a slug.
func subagentNote(parent, name string) string {
	return fmt.Sprintf("Agentbus: If your prompt says to use agentbus, call register with "+
		"parent=%q and name=%q (or those your prompt names), then follow the using-agentbus "+
		"skill. Do not start agentbus wait or watch; use receive. Otherwise ignore this.",
		parent, name)
}
