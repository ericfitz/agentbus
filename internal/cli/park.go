package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/procs"
)

// ErrNoIdentity is Park's error when -as was not given and this session has
// not registered, while another session holds the directory's name.
var ErrNoIdentity = errors.New("this session has not registered, and another session holds this repository's name; register first or pass -as")

// parkIdentity is the name `park` and `unpark` act on: as when given, else the
// session this process runs for (sessionIdentity, ADR 0017); "" when there is
// none. A failed bus read is an ErrIdentityRead and no name (ADR 0035).
//
// h and herr are the harness lookup the caller made (findHarness) before it
// opened the bus; with as given the caller skips the lookup and they are unused.
func parkIdentity(b *bus.Bus, as string, h procs.Ref, herr error, cwd string, warn io.Writer) (string, error) {
	if as != "" {
		return as, nil
	}
	name, _, err := sessionIdentityFor(b, h, herr, cwd, warn)
	return name, err
}

// errHarnessNotLooked is harnessUnlessNamed's error when as was given and no
// lookup ran.
var errHarnessNotLooked = errors.New("no harness lookup: -as was given")

// harnessUnlessNamed looks the harness up for a caller that has no -as; with
// as given nothing consults it, so no lookup runs and the result is a zero Ref
// with errHarnessNotLooked, never a zero Ref that reads as a harness found.
func harnessUnlessNamed(as string) (procs.Ref, error) {
	if as != "" {
		return procs.Ref{}, errHarnessNotLooked
	}
	return findHarness()
}

// Park is `agentbus park` (ADR 0025 decision 3, ADR 0040): only as's direct
// messages and @mentions of it wake it until an unpark. Parking a parked
// session succeeds. Without as it parks the session this process runs for, or
// fails with ErrNoIdentity (or ErrIdentityRead when the bus could not be read:
// nothing is parked).
func Park(cfg config.Config, as, cwd string, out, warn io.Writer) error {
	h, herr := harnessUnlessNamed(as) // before the bus opens: outside the hook's deadline
	b, done, err := hookBus(cfg)
	if err != nil {
		return err
	}
	defer done()
	name, err := parkIdentity(b, as, h, herr, cwd, warn)
	if err != nil {
		return err
	}
	if name == "" {
		return ErrNoIdentity
	}
	if as != "" {
		// An explicit -as must name a session that is running; a typo would
		// otherwise park a name nobody holds.
		if live, err := b.SessionLive(name); err != nil {
			return err
		} else if !live {
			return fmt.Errorf("%q has no live session; register first (or check the name)", name)
		}
	}
	if err := b.Park(name); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "parked %s: only direct messages and @mentions wake it until it is unparked\n", name)
	return err
}

// UnparkHook is `agentbus unpark`, run by the UserPromptSubmit hook, for a
// hook that has read its stdin: without -as it resolves the session by hi's
// session key first (hookSessionIdentity). It prints nothing and reports
// nothing: any failure (no bus, no identity, a name that cannot be parked)
// leaves the prompt untouched. A prompt that is the wake bridge's own text
// (isWakePrompt) unparks nothing. Unparking an unparked session is a no-op.
func UnparkHook(cfg config.Config, as string, hi HookInput, cwd string, warn io.Writer) {
	unparkHook(cfg, as, hi, cwd, warn, nil)
}

// UnparkHookCodex is `agentbus unpark -format codex`: UnparkHook, and then,
// for a human prompt from a resolved session that has a status nudge, one
// {"hookSpecificOutput":{"hookEventName":"UserPromptSubmit","additionalContext":nudge}}
// object on out, which Codex adds to the prompt's context. The Codex Stop hook
// does not carry the nudge alone (StopHookCodex, #100). In every other case
// out gets nothing: never a decision, and nothing that is not that one JSON
// object. The nudge is evaluated after the unpark and is silent during an
// upgrade drain, as the Stop hook is (DrainSilencesStop).
func UnparkHookCodex(cfg config.Config, as string, hi HookInput, cwd string, out, warn io.Writer) {
	unparkHook(cfg, as, hi, cwd, warn, func(b *bus.Bus, name string) {
		if !humanPrompt(hi) || b.DrainSilencesStop(name) {
			return
		}
		nudge := statusNudge(b, cfg, name, time.Now())
		if nudge == "" {
			return
		}
		body, err := json.Marshal(map[string]any{"hookSpecificOutput": map[string]string{
			"hookEventName": "UserPromptSubmit", "additionalContext": nudge,
		}})
		if err != nil {
			return
		}
		_, _ = out.Write(append(body, '\n'))
	})
}

// unparkHook is UnparkHook; after, when not nil, runs with the bus and the
// resolved name once the unpark and the human-turn note are done.
func unparkHook(cfg config.Config, as string, hi HookInput, cwd string, warn io.Writer, after func(b *bus.Bus, name string)) {
	if isWakePrompt(hi.Prompt) {
		return // the Codex wake bridge's own turn: a park survives it (#77)
	}
	h, herr := harnessUnlessNamed(as) // before the bus opens: outside the hook's deadline
	b, done, err := hookBus(cfg)
	if err != nil {
		return
	}
	defer done()
	name := as
	if name == "" {
		var ierr error
		name, ierr = hookSessionIdentity(b, hi, h, herr, cwd, warn)
		if ierr != nil {
			_, _ = fmt.Fprintln(warn, "agentbus:", ierr)
		}
	}
	if name != "" {
		_ = b.Unpark(name)
		if humanPrompt(hi) {
			_ = b.NoteHumanTurn(name) // the Codex wake bridge's headless cap restarts (#84)
			// Esc at a permission prompt or an API error runs no Stop hook:
			// the user's next prompt ends the auto needs-human status (#109).
			_, _ = b.ClearPromptStatus(name)
		}
		if after != nil {
			after(b, name)
		}
	}
}

// humanPrompt reports whether hi is a person typing: a top-level turn (no
// AgentType) whose non-empty prompt is not agentbus text (the "Agentbus: "
// prefix, or a wake head anywhere in it).
func humanPrompt(hi HookInput) bool {
	p := strings.TrimSpace(hi.Prompt)
	return hi.AgentType == "" && p != "" &&
		!strings.HasPrefix(p, "Agentbus: ") && !strings.Contains(p, wakeHeadEnd)
}

// parkedMatch wraps match, the wake predicate, for a session that may be
// parked (ADR 0025, ADR 0040): while b.Parked(as) a message must be on dm/<as>
// or mention as (mentions), and also pass match (nil accepts everything). The
// park file is read per message, so a running wait or watch sees park and
// unpark as they happen.
func parkedMatch(b *bus.Bus, as string, match func(bus.Message) bool) func(bus.Message) bool {
	inbox := bus.DMChannel(as)
	return func(m bus.Message) bool {
		if b.Parked(as) && m.Channel != inbox && !mentions(m, as) {
			return false
		}
		return match == nil || match(m)
	}
}

// mentions reports whether m, a chat-channel message, mentions as (ADR 0040):
// its content holds "@"+as, case-sensitive, with no letter or digit before the
// "@" and, after as, no letter, digit, "-" or "_" and no "." or "/" followed
// by a letter or digit (so @Sam/impl, a subagent, does not mention Sam).
// Subject is not scanned. DM, task and memory channels never mention. A
// message delivered through a tag subscription counts as subscribed.
func mentions(m bus.Message, as string) bool {
	if strings.HasPrefix(m.Channel, bus.DMPrefix) || bus.IsTaskChannel(m.Channel) ||
		m.Channel == "memory" || strings.HasPrefix(m.Channel, "memory/") {
		return false
	}
	needle := "@" + as
	for off := 0; ; {
		i := strings.Index(m.Content[off:], needle)
		if i < 0 {
			return false
		}
		i += off
		off = i + 1
		if r, _ := utf8.DecodeLastRuneInString(m.Content[:i]); i > 0 && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			continue
		}
		rest := m.Content[i+len(needle):]
		r, n := utf8.DecodeRuneInString(rest)
		if rest == "" {
			return true
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' {
			continue
		}
		if r == '.' || r == '/' {
			if r2, _ := utf8.DecodeRuneInString(rest[n:]); unicode.IsLetter(r2) || unicode.IsDigit(r2) {
				continue
			}
		}
		return true
	}
}

// hookInputWait bounds how long a hook waits for its stdin JSON.
const hookInputWait = 500 * time.Millisecond
