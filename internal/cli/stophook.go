package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
)

// StopHook is the Stop hook `agentbus install` installs in every
// harness (ADR 0012). When messages the session has not been handed yet are
// waiting for the session this hook runs for (resolved by session_id first, through session_bindings for a lapsed row, then by the harness process for a keyless row; ADR 0035, ADR 0017), it prints
// {"decision":"block","reason":...} so the harness keeps the agent working;
// otherwise it prints nothing and the agent stops. It fails open: any error
// (no bus, not registered here, bad input) lets the agent stop. It never
// blocks a stop the harness is already continuing because of a Stop hook,
// so two agents cannot keep each other awake at turn end.
func StopHook(cfg config.Config, in io.Reader, out, warn io.Writer) {
	stopHook(cfg, in, out, warn, func(out io.Writer, reason string) {
		_ = json.NewEncoder(out).Encode(map[string]string{"decision": "block", "reason": reason})
	})
}

// StopHookClaude is StopHook for Claude Code with `-format claude`: the same
// input handling, guards and reason text, but the wake goes out as
// {"hookSpecificOutput":{"hookEventName":"Stop","additionalContext":...}}.
// Claude Code continues the turn on it without labeling the stop "Stop hook
// reported a problem", which it does for decision:block.
func StopHookClaude(cfg config.Config, in io.Reader, out, warn io.Writer) {
	stopHook(cfg, in, out, warn, func(out io.Writer, reason string) {
		_ = json.NewEncoder(out).Encode(map[string]any{"hookSpecificOutput": map[string]string{
			"hookEventName": "Stop", "additionalContext": reason,
		}})
	})
}

// StopHookCodex is StopHook for Codex with `-format codex`: the same envelope,
// input handling and guards, but it stays silent when the status nudge alone
// would be the reason. Codex answers a blocked stop with a new model turn that
// restates the final answer, and it has no non-blocking way to hand the model
// text at Stop, so the nudge rides only with a message wake here, and reaches
// the model otherwise through UnparkHookCodex on the next prompt (#100).
func StopHookCodex(cfg config.Config, in io.Reader, out, warn io.Writer) {
	stopHookWith(cfg, in, out, warn, false, func(out io.Writer, reason string) {
		_ = json.NewEncoder(out).Encode(map[string]string{"decision": "block", "reason": reason})
	})
}

// stopHook is the logic every envelope shares; emit writes the envelope for a
// non-empty reason. The status nudge alone may be that reason.
func stopHook(cfg config.Config, in io.Reader, out, warn io.Writer, emit func(out io.Writer, reason string)) {
	stopHookWith(cfg, in, out, warn, true, emit)
}

// stopHookWith is stopHook; nudgeAlone says whether the status nudge, with no
// message waiting, may be the reason.
func stopHookWith(cfg config.Config, in io.Reader, out, warn io.Writer, nudgeAlone bool, emit func(out io.Writer, reason string)) {
	hi, _ := ReadHookInput(in, hookInputWait) // missing or odd input: the zero value
	if hi.StopHookActive || hi.StopHookActiveGrok {
		return
	}
	if hi.Cwd == "" {
		hi.Cwd, _ = os.Getwd()
	}
	h, herr := findHarness() // before the bus opens: outside the hook's deadline
	b, done, err := hookBus(cfg)
	if err != nil {
		capDrainOnRefusal(cfg, err, time.Now())
		_, _ = fmt.Fprintln(warn, "agentbus stop-hook:", err)
		return
	}
	defer done()
	as := hookSessionIdentity(b, hi, h, herr, hi.Cwd, io.Discard)
	if as == "" {
		return // no live row, binding or keyless harness row for this session, and the cwd name is another's
	}
	if reason := stopReasonFor(b, cfg, as, true, nudgeAlone); reason != "" {
		emit(out, reason)
	}
}

// stopReason is the text that keeps a stopping agent working: the status
// nudge and/or the new-message wake instruction for as, or "" to let it stop.
// It carries counts, channel names (unless withChannels is false: spec 4.3
// gives Antigravity counts only) and the wake command, never message content
// or subjects. Every harness shares it; only the envelope differs.
// During an upgrade drain it is "" once as has replied ready, in phase final,
// and for a row older than final_at; before the reply the ordinary report
// still runs once, which is how a busy agent learns of the drain.
func stopReason(b *bus.Bus, cfg config.Config, as string, withChannels bool) string {
	return stopReasonFor(b, cfg, as, withChannels, true)
}

// stopReasonFor is stopReason; with nudgeAlone false a status nudge with no
// new message to wake for yields "" (Codex, #100).
func stopReasonFor(b *bus.Bus, cfg config.Config, as string, withChannels, nudgeAlone bool) string {
	if b.DrainSilencesStop(as) {
		return "" // an upgrade drain: never nudge or loop (see DrainSilencesStop)
	}
	nudge := statusNudge(b, cfg, as, time.Now())
	head, _, _ := wakeHead(b, cfg, as, withChannels)
	if head == "" {
		// Not subscribed here (not an agentbus session), or nothing new: the
		// nudge, when there is one, is the whole reason (unless nudgeAlone is false).
		if !nudgeAlone {
			return ""
		}
		return nudge
	}
	head += " "
	// ADR 0025: one tail for every harness. Codex runs no background wait; its idle wake is the app-server bridge (ADR 0038).
	tail := fmt.Sprintf("Then, except on Codex, make sure a background `agentbus wait -as %s` is running "+
		"(start one; it replaces any running wait) so the next message wakes you, and stop. If it exits 2, read stderr; do not loop.", as)
	reason := head + tail
	if nudge != "" {
		reason = nudge + " " + reason
	}
	return reason
}

// statusNudge is the nudge for as: "" unless as is a top-level, unparked
// name with a live registered session. A cwd-derived name that never
// registered (an unrelated session on a global hook) gets none, and any read
// error means none (fail open).
func statusNudge(b *bus.Bus, cfg config.Config, as string, now time.Time) string {
	if strings.Contains(as, "/") || b.Parked(as) {
		return ""
	}
	if live, err := b.SessionLive(as); err != nil || !live {
		return ""
	}
	st, err := b.LatestStatus(as)
	if err != nil {
		return ""
	}
	return nudgeLine(st, now, cfg.StatusStaleMinutes)
}

// nudgeLine is the Stop hook's status reminder: for a nil st, that the
// session has none; for a working status (planning, implementing, reviewing)
// at least staleMin minutes old, a prompt to confirm or update it. "" means
// no nudge, including when staleMin is 0 (nudging off).
func nudgeLine(st *bus.AgentStatus, now time.Time, staleMin int) string {
	if staleMin <= 0 {
		return ""
	}
	if st == nil {
		return "Agentbus: you have no status; call set_status."
	}
	switch st.Tag {
	case "planning", "implementing", "reviewing":
	default:
		return ""
	}
	age := now.Sub(time.UnixMilli(st.SetAt))
	if age <= time.Duration(staleMin)*time.Minute {
		return ""
	}
	text := st.Text
	if r := []rune(text); len(r) > nudgeTextRunes {
		text = string(r[:nudgeTextRunes-1]) + "…"
	}
	return fmt.Sprintf("Agentbus: your status is \"%s: %s\" (%s); if that is no longer true, call set_status.",
		st.Tag, text, bus.ShortAge(age))
}

// nudgeTextRunes is the longest status text, in runes, the nudge quotes.
const nudgeTextRunes = 80

// wakeHead is the new-message sentence for as, or "" when no unreceived
// message passes WakeMatch or the bus cannot say. It has no trailing space.
// hasCoordinator is true when any peeked message came from the upgrade
// coordinator; coordinatorOnly when all did and the peek is below
// receive_max_count (a peek at the limit cannot prove "only").
func wakeHead(b *bus.Bus, cfg config.Config, as string, withChannels bool) (head string, hasCoordinator, coordinatorOnly bool) {
	// A nanosecond timeout makes Wait check once and return.
	// A parked session keeps only its direct messages (ADR 0025 decision 3).
	// A parked agent keeps only its DMs: restrict the peek to the inbox, because
	// the peek's receive_max_count limit applies before the match and a channel
	// backlog would otherwise hide a DM behind it.
	var only []string
	if b.Parked(as) {
		only = []string{bus.DMChannel(as)}
	}
	msgs, err := b.Wait(context.Background(), as, only, false, WakeMatch(b, as), time.Nanosecond)
	if err != nil || len(msgs) == 0 {
		return "", false, false
	}
	seen := map[string]bool{}
	var chans []string
	coordinatorOnly = len(msgs) < cfg.ReceiveMaxCount
	for _, m := range msgs {
		if m.Sender == bus.CoordinatorName {
			hasCoordinator = true
		} else {
			coordinatorOnly = false
		}
		if !seen[m.Channel] {
			seen[m.Channel] = true
			chans = append(chans, m.Channel)
		}
	}
	sort.Strings(chans)
	where := ""
	if withChannels {
		where = " on " + strings.Join(chans, ", ")
	}
	return wakeSentence(cfg, as, len(msgs), where), hasCoordinator, coordinatorOnly
}

// wakeSentence is the head text for n unreceived messages; where is "" or
// " on <channels>". A count at the receive cap carries a "+".
func wakeSentence(cfg config.Config, as string, n int, where string) string {
	count := fmt.Sprint(n)
	if n >= cfg.ReceiveMaxCount {
		count += "+"
	}
	return fmt.Sprintf("Agentbus: %s new message(s) for %s%s. %s", count, as, where, wakeHeadEnd)
}

// UnloadedWakePrompt is the text of the turn the outliving waker queues for
// as: the wake head alone, no status nudge and no channel names (human
// decision, 2026-12-15). It counts only unreceived direct messages on as's
// inbox that as did not send and the upgrade coordinator did not send, and is
// "" when there are none or on any error. It checks neither the upgrade drain
// nor liveness; the waker does.
func UnloadedWakePrompt(b *bus.Bus, cfg config.Config, as string) string {
	inbox := bus.DMChannel(as)
	match := func(m bus.Message) bool {
		return m.Channel == inbox && m.Sender != as && m.Sender != bus.CoordinatorName
	}
	// Peek only the inbox: the peek's limit applies before the match, so a
	// channel backlog would hide a DM. (A run of coordinator DMs as long as
	// receive_max_count ahead of a peer DM could still mask it; drains send
	// a handful.)
	msgs, err := b.Wait(context.Background(), as, []string{inbox}, false, match, time.Nanosecond)
	if err != nil || len(msgs) == 0 {
		return ""
	}
	return wakeSentence(cfg, as, len(msgs), "")
}

// WakeMatch is the wake predicate of `agentbus wait -as as` with no filter.
func WakeMatch(b *bus.Bus, as string) func(bus.Message) bool { return parkedMatch(b, as, nil) }

// wakeHeadEnd is the end of every wake head; UnparkHook recognizes it.
const wakeHeadEnd = "Call receive (ack the previous batch) and handle what concerns you."

// IdleWakePrompt is the text of the turn the Codex wake bridge queues for as,
// or "" when it must not wake now: during an upgrade drain silence, with no
// live session for as, on any error, and when no unreceived message passes
// WakeMatch. A status nudge alone is never a prompt. It is the nudge (when
// there is one), a space, and the head without channels; every result begins
// with "Agentbus: ". Channel names are chosen by peers (tag subscriptions) and
// the text lands in a user-role turn, so it names none (human decision 8).
// hasCoordinator and coordinatorOnly are wakeHead's flags (rule 12).
func IdleWakePrompt(b *bus.Bus, cfg config.Config, as string) (text string, hasCoordinator, coordinatorOnly bool) {
	if b.DrainSilencesStop(as) {
		return "", false, false
	}
	if live, err := b.SessionLive(as); err != nil || !live {
		return "", false, false
	}
	head, hasCoordinator, coordinatorOnly := wakeHead(b, cfg, as, false)
	if head == "" {
		return "", false, false
	}
	if nudge := statusNudge(b, cfg, as, time.Now()); nudge != "" {
		return nudge + " " + head, hasCoordinator, coordinatorOnly
	}
	return head, hasCoordinator, coordinatorOnly
}

// wakePromptRE is the shape of IdleWakePrompt: an optional status nudge, then
// "Agentbus: N new message(s) for <name>." and the fixed ending. N may carry a
// "+". Names have no "/", which rejects the old text listing "on dm/<name>".
var wakePromptRE = regexp.MustCompile(`^(?:Agentbus: [^\r\n]*?\. )?Agentbus: [0-9]+\+? new message\(s\) for [^\r\n/]+\. ` +
	regexp.QuoteMeta(wakeHeadEnd) + `$`)

// isWakePrompt reports whether prompt is a turn the wake bridge queued: one
// line of the shape IdleWakePrompt produces.
func isWakePrompt(prompt string) bool {
	return wakePromptRE.MatchString(strings.TrimSpace(prompt))
}
