package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/procs"
)

// Antigravity hook adapters (spec 4.3). Antigravity hooks resolve only by
// session key (rootConversationId): no process or working-directory fallback
// and no keyless-row check: a keyless row is one registered without a session
// key (by a harness with no session hook, or by one whose hook did not run),
// and Antigravity has a session key (min_compatible_schema is 18, so no
// pre-upgrade server exists). Any invalid, missing or malformed input prints
// nothing and changes nothing. Diagnostics never contain stdin, subjects or
// message bodies.

// agyInput reports whether hi is a well-formed event of the given name with
// valid conversation ids, and whether it came from a subagent.
func agyInput(hi HookInput, ok bool, event string) (sub, valid bool) {
	if !ok || hi.Partial || hi.HookEventName != event ||
		!bus.ValidSessionKey(hi.ConversationID) || !bus.ValidSessionKey(hi.RootConversationID) {
		return false, false
	}
	return hi.ConversationID != hi.RootConversationID, true
}

// agyBus opens the bus for an adapter; nil on failure, after a warning that
// names only the open error. capOnRefusal, set only by the Stop hook, also
// caps the drain a floor-guard refusal names (#78).
// It opens through hookBus, so the hook gives up after hookBusWait; done
// closes the bus and is nil with it.
func agyBus(cfg config.Config, warn io.Writer, capOnRefusal bool) (*bus.Bus, func()) {
	b, done, err := hookBus(cfg)
	if err != nil {
		if capOnRefusal {
			capDrainOnRefusal(cfg, err, time.Now())
		}
		_, _ = fmt.Fprintln(warn, "agentbus:", err)
		return nil, nil
	}
	return b, done
}

// agyInject is the SessionStart output: one systemMessage step.
func agyInject(out io.Writer, text string) {
	type msg struct {
		SystemMessage string `json:"systemMessage"`
	}
	type step struct {
		SystemMessage msg `json:"systemMessage"`
	}
	data, err := json.Marshal(struct {
		InjectSteps []step `json:"injectSteps"`
	}{[]step{{msg{text}}}})
	if err != nil {
		return
	}
	_, _ = out.Write(data)
}

// isExistingAbsDir reports whether dir is an absolute path to a directory.
func isExistingAbsDir(dir string) bool {
	if !filepath.IsAbs(dir) {
		return false
	}
	fi, err := os.Stat(dir)
	return err == nil && fi.IsDir()
}

// IdentityAntigravity is `agentbus identity -format antigravity`
// (SessionStart). A top-level conversation is bound like any keyed
// SessionStart (hook handoff, spec 3.2) and told its name and key. A
// subagent whose root has a live session gets the ADR 0016 opt-in note and
// no handoff.
func IdentityAntigravity(cfg *config.Config, hi HookInput, ok bool, out, warn io.Writer) {
	sub, valid := agyInput(hi, ok, "SessionStart")
	if !valid || cfg == nil {
		return
	}
	cwd := hi.Cwd
	if !isExistingAbsDir(cwd) && len(hi.WorkspacePaths) > 0 {
		cwd = hi.WorkspacePaths[0] // cwd empty, relative or gone
	}
	if !sub && cwd == "" {
		return
	}
	var h procs.Ref
	var herr error
	if !sub {
		h, herr = findHarness() // before the bus opens: outside the hook's deadline
	}
	b, done := agyBus(*cfg, warn, false)
	if b == nil {
		return
	}
	defer done()
	if sub {
		// The live row only, unlike the stop hook and unpark: a subagent
		// pointed at a lapsed parent's name could not register under it.
		parent, err := b.IdentityForSessionKey(hi.RootConversationID)
		if err != nil || parent == "" {
			return
		}
		agyInject(out, subagentNote(parent, subagentName("", "")))
		return
	}
	if herr != nil {
		h = procs.Ref{}
	}
	refuse, derr := drainRefuses(b, hi.RootConversationID, h)
	if derr != nil {
		// The check failed: inject nothing, so the agent does not register
		// into a drain it cannot see (the Antigravity adapter's output for a failed drain check, ruling 9).
		_, _ = fmt.Fprintln(warn, "agentbus:", derr)
		return
	}
	if refuse {
		agyInject(out, upgradeHookLine)
		return
	}
	source := hi.Source
	switch source {
	case "startup", "resume", "clear", "compact":
	default:
		source = "" // an unknown source is no source: classify by product
	}
	if source == "" && agyMultiConversation(hi) {
		// Desktop and IDE hold several conversations: a new key is a new tab,
		// not /clear (ADR 0036 amendment, ADR 0037 human decision 15).
		source = "startup"
	}
	if name, bound := bindSessionStart(b, h, hi.RootConversationID, cwd, hi.WorkspacePaths, source, warn); bound {
		agyInject(out, identityLineKeyed(name, hi.RootConversationID))
	}
}

// StopHookAntigravity is `agentbus stop-hook -format antigravity` (Stop). It
// prints {"decision":"continue","reason":...} for a top-level conversation
// whose key resolves to a name (its live session, else the name
// session_bindings records for it while no live session holds that name; an
// error means none) when stopReason has something to say, and only for the
// first stop of a turn (agy 1.5.25 reports continuationActive false on its
// second stop, so executionNum is checked too).
func StopHookAntigravity(cfg config.Config, hi HookInput, ok bool, out, warn io.Writer) {
	sub, valid := agyInput(hi, ok, "Stop")
	if !valid || sub || hi.ContinuationActive || hi.ExecutionNum != 0 ||
		(hi.TerminationReason != "" && hi.TerminationReason != "NO_TOOL_CALL") {
		return
	}
	b, done := agyBus(cfg, warn, true)
	if b == nil {
		return
	}
	defer done()
	as, err := b.SuggestedNameForSessionKey(hi.RootConversationID)
	if err != nil || as == "" {
		return
	}
	reason := stopReason(b, cfg, as, false, true)
	if reason == "" {
		return
	}
	data, err := json.Marshal(map[string]string{"decision": "continue", "reason": reason})
	if err != nil {
		return
	}
	_, _ = out.Write(data)
}

// UnparkAntigravity is `agentbus unpark -format antigravity` (PreInvocation):
// the first invocation of a top-level conversation unparks the name its key
// resolves to: its live session, else the name session_bindings records for
// it while no live session holds that name. An error or no name does nothing.
// It prints nothing.
func UnparkAntigravity(cfg config.Config, hi HookInput, ok bool) {
	sub, valid := agyInput(hi, ok, "PreInvocation")
	if !valid || sub || hi.InvocationNum != 0 {
		return
	}
	b, done := agyBus(cfg, io.Discard, false)
	if b == nil {
		return
	}
	defer done()
	if as, err := b.SuggestedNameForSessionKey(hi.RootConversationID); err == nil && as != "" {
		_ = b.Unpark(as)
	}
}
