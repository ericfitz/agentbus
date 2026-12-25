package bus

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/ericfitz/agentbus/internal/procs"
	"golang.org/x/text/unicode/norm"
)

type Registration struct {
	Sender  string           `json:"as"`
	Resumed bool             `json:"resumed"`
	Pending []PendingChannel `json:"pending"`
	// Subscribed and SubscribeFailed report the persistent channel list the
	// MCP server applied after registering (from .local/agentbus.json). The
	// bus itself never sets them.
	Subscribed      []string          `json:"subscribed"`
	SubscribeFailed map[string]string `json:"subscribe_failed,omitempty"`
	// MemoryChannels lists the persistent memory channels (task lists
	// excepted), which register does not subscribe: memories are searched,
	// not pushed (ADR 0008).
	MemoryChannels []string `json:"memory_channels"`
	// IgnoredChannels lists the persistent-list entries register skipped
	// because they name a task list ("tasks" or "tasks/..."): task lists
	// are no longer a default and are not subscribed from
	// .local/agentbus.json (ADR 0013). register does not rewrite the file;
	// the caller is told to remove these entries itself. Omitted when empty.
	IgnoredChannels []string `json:"ignored_channels,omitempty"`
	// Others lists the other live identities (what discover returns, minus
	// this one), so a session need not call discover to learn it is not alone.
	// Omitted when discovery is disabled.
	Others []Session `json:"others,omitempty"`
	// TaskLists, MyTasks and Human are set by FillTasks for a top-level
	// agent; the MCP server calls it.
	TaskLists *TaskLists `json:"task_lists,omitempty"`
	MyTasks   []OpenTask `json:"my_tasks,omitempty"`
	// MyTasksOmitted is how many open tasks were trimmed from MyTasks.
	MyTasksOmitted int    `json:"my_tasks_omitted,omitempty"`
	Human          string `json:"human,omitempty"`
	// TagSubscriptions reports the persistent tag sets register applied (.local/agentbus.json).
	TagSubscriptions [][]string `json:"tag_subscriptions,omitempty"`
	// RepoTags lists the repository's own approved tags (.local/agentbus.json
	// "tags"), additions to AllowedTags. Omitted when empty.
	RepoTags []string `json:"repo_tags,omitempty"`
	// AllowedTags is the machine's allowed tag list (config tags). Omitted when empty.
	AllowedTags []string `json:"allowed_tags,omitempty"`
	// IgnoredTags lists "tags" entries that are not valid tags. Omitted when empty.
	IgnoredTags []string `json:"ignored_tags,omitempty"`
	// Rules is the text of the repository's rules_file, and IgnoredRules why
	// it could not be read (.local/agentbus.json). The MCP server sets both;
	// the bus never does. Each is omitted when empty.
	Rules        string `json:"rules,omitempty"`
	IgnoredRules string `json:"ignored_rules,omitempty"`
	// RulesNote frames Rules for the agent; set only when Rules is non-empty.
	RulesNote string `json:"rules_note,omitempty"`
}

type PendingChannel struct {
	Channel string `json:"channel"`
	Pending int64  `json:"pending"`
}

type Session struct {
	Sender       string `json:"sender"`
	Context      string `json:"context"`
	RegisteredAt int64  `json:"registered_at"`
	// Harness and HarnessVersion are the name and version the session's MCP
	// client sent in the initialize handshake (ADR 0015), refreshed at each
	// register. Omitted when the client sent none.
	Harness        string `json:"harness,omitempty"`
	HarnessVersion string `json:"harness_version,omitempty"`
	// Status is the session's latest status (issue #43); nil when it never
	// set one.
	Status *AgentStatus `json:"status,omitempty"`
	// LastCall is the unix-ms time of the identity's last agentbus tool call,
	// accurate to about 30 seconds (NoteCall); omitted until its first call.
	LastCall int64 `json:"last_call,omitempty"`
}

// cleanClientField makes a clientInfo string safe to store and show:
// invalid UTF-8 and every UnsafeLineRune are dropped and the result is cut to 128 bytes on a rune
// boundary. clientInfo is advisory display text, so it is cleaned, never
// rejected (an odd client must still register).
func cleanClientField(s string) string {
	s = strings.Map(func(r rune) rune {
		if UnsafeLineRune(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(strings.ToValidUTF8(s, "")))
	if len(s) > 128 {
		s = strings.ToValidUTF8(s[:128], "")
	}
	return s
}

// validateName enforces NameRule as a validation error.
func validateName(name string) error {
	if err := NameRule(name); err != nil {
		return errf("validation", false, "name %v", err)
	}
	return nil
}

// NameRule is the identity name rule shared by Register and the CLI: 1-128
// UTF-8 bytes, no '/', and lineRule (no control, line separator or bidi
// formatting characters). The error is a plain
// sentence without the "name" subject so callers can supply their own.
func NameRule(name string) error {
	if len(name) == 0 || len(name) > 128 {
		return errors.New("must be 1-128 bytes")
	}
	if strings.ContainsRune(name, '/') {
		return errors.New("must not contain '/'")
	}
	if err := lineRule(name); err != nil {
		return err
	}
	return lookRule(name)
}

// lookRule refuses a name that would mislead where it is drawn: one with
// nothing visible, or with a symbol that looks like '/' ("Sam\u2215x" is not a
// child of Sam). A letter that looks like '/', such as Katakana no, is allowed.
func lookRule(name string) error {
	toks := skeleton(name, true)
	if len(toks) == 0 {
		return errors.New("must have a visible character")
	}
	if strings.Contains(norm.NFKC.String(name), "/") || slices.ContainsFunc(toks, func(t skelToken) bool { return t.optional && strings.Contains(string(t.runes), "/") }) {
		return errors.New("must not contain a character that looks like '/'")
	}
	return nil
}

// validateParent bounds parent to 512 UTF-8 bytes under lineRule. Unlike name, parent MAY contain '/': it is itself a display
// name such as "Sam/impl", each part of which follows lookRule.
func validateParent(parent string) error {
	if len(parent) > 512 {
		return errf("validation", false, "parent must be at most 512 bytes")
	}
	if err := lineRule(parent); err != nil {
		return errf("validation", false, "parent %v", err)
	}
	if parent == "" {
		return nil
	}
	for _, part := range strings.Split(parent, "/") {
		if err := lookRule(part); err != nil {
			return errf("validation", false, "parent part %q %v", part, err)
		}
	}
	return nil
}

// validateContext bounds context to 1024 UTF-8 bytes under lineRule. The spec does not set a bound on context; this cap is a
// controller ruling (M12.2) so a single register call cannot make
// discover/list results exceed the 4 MiB hard ceiling — recorded here as
// human-visible per the review process.
func validateContext(context string) error {
	if len(context) > 1024 {
		return errf("validation", false, "context must be at most 1024 bytes")
	}
	if err := lineRule(context); err != nil {
		return errf("validation", false, "context %v", err)
	}
	return nil
}

// SetHarness records h, the harness process this process serves, on every
// session it registers from now on (ADR 0017). Only the MCP server calls
// it, once at startup, before any register.
func (b *Bus) SetHarness(h procs.Ref) { b.harness = h }

// Harness is the harness process recorded by SetHarness (zero if none).
func (b *Bus) Harness() procs.Ref { return b.harness }

// IdentityForHarness is the live top-level session registered from harness
// h (ADR 0017), the most recent if there are several, or "" if none. See
// HarnessSession.
func (b *Bus) IdentityForHarness(h procs.Ref) (string, error) {
	name, _, err := b.HarnessSession(h)
	return name, err
}

// HarnessSession is the most recently registered live top-level session
// registered from harness h (ADR 0017), or "" if none, and whether that row
// carries a session key. Subagent sessions (parent/name) share their
// parent's harness and are skipped. Like SessionLive it needs no
// registration, so a hook or a wait can ask before it knows its identity.
// Where the platform cannot tell start times, both sides are 0 and the pid
// alone decides.
func (b *Bus) HarnessSession(h procs.Ref) (name string, keyed bool, err error) {
	if h.Pid <= 0 {
		return "", false, nil
	}
	cutoff, err := b.liveCutoff(b.db)
	if err != nil {
		return "", false, err
	}
	var key string
	err = b.db.QueryRow("SELECT sender, session_key FROM sessions WHERE harness_pid=? AND harness_start=? AND instr(sender,'/')=0 AND heartbeat >= ? ORDER BY registered_at DESC, sender LIMIT 1",
		h.Pid, h.Start, cutoff).Scan(&name, &key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, internal(err)
	}
	return name, key != "", nil
}

// SessionHarness is the harness process recorded on name's live session
// (zero for one registered before ADR 0017 or where the platform cannot
// tell); live is false when name has no live session.
func (b *Bus) SessionHarness(name string) (h procs.Ref, live bool, err error) {
	cutoff, err := b.liveCutoff(b.db)
	if err != nil {
		return procs.Ref{}, false, err
	}
	err = b.db.QueryRow("SELECT harness_pid, harness_start FROM sessions WHERE sender=? AND heartbeat >= ?",
		name, cutoff).Scan(&h.Pid, &h.Start)
	if errors.Is(err, sql.ErrNoRows) {
		return procs.Ref{}, false, nil
	}
	if err != nil {
		return procs.Ref{}, false, internal(err)
	}
	return h, true, nil
}

// TUIContext is the context the TUI registers with; register over MCP
// refuses any name a live session with this context holds (ADR 0025
// decision 9).
const TUIContext = "tui"

// LiveTUISession reports whether name is held by a live TUI session of
// another process. MCP register refuses the TUI context to agents, so only
// the TUI writes it.
func (b *Bus) LiveTUISession(name string) (bool, error) {
	cutoff, err := b.liveCutoff(b.db)
	if err != nil {
		return false, err
	}
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM sessions WHERE sender=? AND context=? AND owner<>? AND heartbeat >= ?", name, TUIContext, b.owner, cutoff).Scan(&n); err != nil {
		return false, internal(err)
	}
	return n > 0, nil
}

// Register is RegisterWithClient for an in-process caller with no MCP
// clientInfo (the TUI, tests). It may rename: the refusal in ADR 0025
// decision 8 guards agents sharing one MCP process.
func (b *Bus) Register(name, parent, context string, resume bool) (Registration, error) {
	return b.RegisterWithClient(name, parent, context, resume, true, "", "")
}

// RegisterOptions is everything a register call carries.
type RegisterOptions struct {
	Name, Parent, Context   string
	Resume, Rename          bool
	Harness, HarnessVersion string // MCP clientInfo (ADR 0015)
	SessionKey              string // "" is keyless (case 6); ignored when Parent != "" (case 7)
	Clear                   bool   // case 4: the handoff's source was "clear"
	ClearOnNewKey           bool   // case 4: a single-conversation CLI that sends no source
	ConsumeHandoff          int64  // CreatedAt of the hook_handoffs row the caller read for SessionKey; 0 for none
}

// RegisterWithClient registers like Register and records harness and
// harnessVersion (the MCP initialize clientInfo name and version, ADR 0015)
// on the session, replacing whatever an earlier register stored. rename
// lets a top-level register replace the process's live top-level name; without
// it that register is refused (ADR 0025 decision 8). It is keyless.
func (b *Bus) RegisterWithClient(name, parent, context string, resume, rename bool, harness, harnessVersion string) (Registration, error) {
	return b.RegisterSession(RegisterOptions{Name: name, Parent: parent, Context: context, Resume: resume, Rename: rename, Harness: harness, HarnessVersion: harnessVersion})
}

// RegisterSession is the registration state machine (session-key spec 3.3).
// Keyless and subagent registers (cases 6 and 7) keep ADR 0025 behavior; a
// top-level register with a SessionKey takes cases 2 to 5.
func (b *Bus) RegisterSession(o RegisterOptions) (Registration, error) {
	if err := b.errRestartRequired(); err != nil {
		return Registration{}, err
	}
	name, parent, context, resume := o.Name, o.Parent, o.Context, o.Resume
	harness, harnessVersion := cleanClientField(o.Harness), cleanClientField(o.HarnessVersion)
	o.Harness, o.HarnessVersion = harness, harnessVersion
	if err := validateName(name); err != nil {
		return Registration{}, err
	}
	if err := validateParent(parent); err != nil {
		return Registration{}, err
	}
	if err := validateContext(context); err != nil {
		return Registration{}, err
	}
	if reservedName(name) {
		return Registration{}, errf("validation", false, "the name %q is reserved for agentbus", name)
	}
	if slices.ContainsFunc(strings.Split(parent, "/"), reservedName) {
		return Registration{}, errf("validation", false, "the parent %q is reserved for agentbus", parent)
	}
	keyed := parent == "" && o.SessionKey != ""
	if keyed && !ValidSessionKey(o.SessionKey) {
		return Registration{}, errf("validation", false, "invalid session key")
	}
	// A drain that is due moves on before the gate reads it, so a stale
	// drain nobody polled does not refuse a register.
	if _, err := b.advanceDrain(); err != nil {
		return Registration{}, err
	}
	now := b.nowMs()
	tx, err := b.db.Begin()
	if err != nil {
		return Registration{}, internal(err)
	}
	defer func() { _ = tx.Rollback() }()
	// Unlike Open, which fails open, a register that cannot read the drain row
	// fails: it would otherwise write an unclamped registered_at.
	regAt, err := b.registeredAtFor(tx, now)
	if err != nil {
		return Registration{}, err
	}
	cutoff, err := b.liveCutoff(tx)
	if err != nil {
		return Registration{}, err
	}
	if _, err := tx.Exec("DELETE FROM sessions WHERE heartbeat < ?", cutoff); err != nil {
		return Registration{}, internal(err)
	}
	if err := b.drainGate(tx, o, keyed); err != nil {
		return Registration{}, err
	}
	gen, err := resetGeneration(tx)
	if err != nil {
		return Registration{}, err
	}
	var (
		display string
		reused  bool
		dropped []string
		epoch   int64
	)
	if keyed {
		display, reused, epoch, dropped, err = b.registerKeyed(tx, o, now, regAt)
	} else {
		display, reused, dropped, err = b.registerKeyless(tx, o, now, regAt)
	}
	if err != nil {
		return Registration{}, err
	}
	// A Codex wake target (ADR 0039) names one thread: a rename drops its
	// row, and so does a register of the name under another key (a keyless
	// register has key ''). A subagent register touches nothing.
	if parent == "" {
		for _, d := range dropped {
			if _, err := tx.Exec("DELETE FROM codex_wake_targets WHERE sender=?", d); err != nil {
				return Registration{}, internal(err)
			}
			if err := moveLeases(tx, d, display); err != nil {
				return Registration{}, err
			}
		}
		if _, err := tx.Exec("DELETE FROM codex_wake_targets WHERE sender=? AND thread_id<>?", display, o.SessionKey); err != nil {
			return Registration{}, internal(err)
		}
	}
	if !resume {
		// resume=false means no backlog at all, inbox included (human
		// decision, ADR 0004): drop every subscription, including the inbox
		// row, so ensureInbox below recreates it at the current head rather
		// than leaving an old cursor in place.
		if _, err := tx.Exec("DELETE FROM subscriptions WHERE sender=?", display); err != nil {
			return Registration{}, internal(err)
		}
		if _, err := tx.Exec("DELETE FROM tag_subscriptions WHERE sender=?", display); err != nil {
			return Registration{}, internal(err)
		}
	} else {
		// The tick no longer reaps idle subscriptions itself (that would erase
		// the evidence Receive needs to report them as expired), so a resuming
		// registration must drop its own idle-expired ones before listing
		// pending channels, or an expired subscription would show up as pending.
		idle := int64(b.cfg.CursorIdleHours) * 3_600_000
		if _, err := tx.Exec("DELETE FROM subscriptions WHERE sender=? AND last_activity < ? AND channel<>?", display, now-idle, DMChannel(display)); err != nil {
			return Registration{}, internal(err)
		}
	}
	// Sets without their tags/ row (idle-swept above) are dead; drop them so a
	// persistent re-apply starts them fresh.
	if _, err := tx.Exec("DELETE FROM tag_subscriptions WHERE sender=? AND NOT EXISTS (SELECT 1 FROM subscriptions WHERE sender=? AND channel=?)", display, display, tagSource); err != nil {
		return Registration{}, internal(err)
	}
	// Count subscriptions before ensureInbox mints this call's own inbox
	// subscription, so a brand-new identity's first register still reports
	// resumed=false even though Pending will go on to list dm/<name>.
	var priorSubs int
	if err := tx.QueryRow("SELECT count(*) FROM subscriptions WHERE sender=?", display).Scan(&priorSubs); err != nil {
		return Registration{}, internal(err)
	}
	// resume=true starts a newly created inbox at 0 (any DM queued before
	// this identity's first inbox-aware register is still delivered);
	// resume=false starts it at the current head, per resume=false's
	// "no backlog" meaning. An existing row keeps its cursor either
	// way (ensureInbox).
	inboxCursor := int64(0)
	if !resume {
		if err := tx.QueryRow("SELECT coalesce(max(seq),0) FROM messages").Scan(&inboxCursor); err != nil {
			return Registration{}, internal(err)
		}
	}
	if err := b.ensureInbox(tx, display, now, inboxCursor); err != nil {
		return Registration{}, err
	}
	rows, err := tx.Query(`SELECT s.channel,
	  (SELECT count(*) FROM messages m WHERE m.channel=s.channel AND m.seq>s.cursor_seq AND m.tombstone=0 AND m.sender<>s.sender),
	  coalesce((SELECT c.kind FROM channels c WHERE c.name=s.channel),'')
	  FROM subscriptions s WHERE s.sender=? ORDER BY s.channel`, display)
	if err != nil {
		return Registration{}, internal(err)
	}
	reg := Registration{Sender: display, Pending: []PendingChannel{}, Subscribed: []string{}}
	for rows.Next() {
		var p PendingChannel
		var kind string
		if err := rows.Scan(&p.Channel, &p.Pending, &kind); err != nil {
			_ = rows.Close()
			return Registration{}, internal(err)
		}
		// A subscription row this identity cannot currently read (e.g. left
		// over from a past observer session) must not surface as pending. The
		// tags/ pseudo row is not a channel either.
		if !b.dmReadable(display, p.Channel) || p.Channel == tagSource {
			continue
		}
		// ADR 0025 decision 7: a leftover memory subscription is not pending.
		// Skipped rather than dropped here: the TUI registers before
		// SetObserver and must keep its memory rows and cursors.
		if b.memoryKindHidden(display, p.Channel, kind) {
			continue
		}
		reg.Pending = append(reg.Pending, p)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return Registration{}, internal(err)
	}
	_ = rows.Close()
	reg.Resumed = reused || priorSubs > 0
	if b.cfg.DiscoveryEnabled {
		live, err := b.liveSessions(tx)
		if err != nil {
			return Registration{}, err
		}
		reg.Others = []Session{}
		for _, s := range live {
			if s.Sender != display {
				reg.Others = append(reg.Others, s)
			}
		}
	}
	// Forget the dropped names before the commit: once it lands, a Heartbeat
	// blocked on the write lock could re-insert a dropped row and still pass
	// restore's remembered check. If the commit fails the rows are still in
	// the database, so they are remembered again.
	forgotten := make([]sessionRow, 0, len(dropped))
	for _, d := range dropped {
		if r, ok := b.rememberedRow(d); ok {
			forgotten = append(forgotten, r)
		}
		b.forget(d)
	}
	if err := tx.Commit(); err != nil {
		for _, r := range forgotten {
			b.remember(r)
		}
		return Registration{}, internal(err)
	}
	if b.afterRegisterCommit != nil {
		b.afterRegisterCommit()
	}
	r := sessionRow{sender: display, context: context, harness: harness, harnessVersion: harnessVersion,
		harnessPid: b.harness.Pid, harnessStart: b.harness.Start, registeredAt: regAt, generation: gen}
	if keyed {
		r.sessionKey, r.bindingEpoch = o.SessionKey, epoch
	}
	b.remember(r)
	// A park left by a session that died must not outlive its name (ADR 0025
	// decision 3). A subagent name has a '/', which cannot be parked.
	if parent == "" {
		if err := b.Unpark(display); err != nil {
			b.warnLimited("clear park:"+display+":"+normText(err.Error()), "register: clearing park", "name", display, "err", err)
		}
	}
	// A rename's dropped names go too; none of them is a subagent name.
	for _, d := range dropped {
		if err := b.Unpark(d); err != nil {
			b.warnLimited("clear park:"+d+":"+normText(err.Error()), "register: clearing park", "name", d, "err", err)
		}
	}
	// Pending is bounded by the number of subscriptions, not by anything a
	// caller controls, but a session resuming thousands of subscriptions
	// could still exceed the hard ceiling; trim it to the same whole-record
	// budget as ListChannels/Discover. No separate reserve is subtracted
	// for Sender/Resumed: Sender is bounded by parent (validateParent, <=512
	// bytes) + "/" + name (validateName, <=128 bytes) + a small numeric
	// disambiguation suffix, and Resumed is a bool, both negligible next to
	// the ceiling.
	reg.Pending = trimToBytes(reg.Pending, pendingBytes, min(b.cfg.ResultDefaultKiB*1024, trimHardCeilingBytes))
	return reg, nil
}

// registerRefusal is the ADR 0025 decision 8 refusal: a process that already
// holds the top-level name held is asked to register name without rename.
func registerRefusal(held, name string) *Error {
	return errf("validation", false, "this session is already registered as %q; keep using %q. A subagent registers with parent=%q. Pass rename=true only to rename %q to %q on purpose (it ends %q)", held, held, held, held, name, held)
}

// registeredAtFor is the registered_at a row written now gets. While a drain
// has a final_at, a process that opened after it (not drained) registers
// rows after the flip whatever the clock says, so a backward clock step
// cannot make them old (ADR 0037 ruling 3). A read error is returned.
func (b *Bus) registeredAtFor(q queryRower, now int64) (int64, error) {
	r, err := b.readDrainRow(q)
	if err != nil {
		return 0, err
	}
	if r.finalAt > 0 && b.openedAt > r.finalAt {
		return max(now, r.finalAt+1), nil
	}
	return now, nil
}

// registerKeyless is cases 6 and 7: ADR 0025 behavior, unchanged.
func (b *Bus) registerKeyless(tx *sql.Tx, o RegisterOptions, now, regAt int64) (display string, reused bool, dropped []string, err error) {
	name, parent, context, rename, harness, harnessVersion := o.Name, o.Parent, o.Context, o.Rename, o.Harness, o.HarnessVersion
	base, sep := name, ""
	if parent != "" {
		// Each name on the way down: "SAM/x" looks like a child of Sam.
		for i, r := range parent + "/" {
			if r != '/' {
				continue
			}
			if err := b.refuseLookalikeName(tx, "parent", parent[:i], now); err != nil {
				return "", false, nil, err
			}
		}
		base, sep = parent+"/"+name, "-"
		// "Sam/PAT" is not a lookalike of pat as a whole, but it reads as the
		// human's. The first part was checked above.
		for _, part := range strings.Split(base, "/")[1:] {
			if lookalikeKey(part) == lookalikeKey(b.cfg.TUIName) {
				return "", false, nil, errf("validation", false, "%q in %q looks like the human's name (tui_name)", part, base)
			}
		}
	}
	// A process that holds several keyed conversations (Antigravity Desktop
	// or IDE tabs sharing one MCP server) cannot tell which one a keyless
	// register is for, and the one-name-per-process rule below would end the
	// others (issue #68). Refuse it, with or without rename; nothing is written.
	if parent == "" {
		rows, err := tx.Query("SELECT sender, session_key<>'' FROM sessions WHERE owner=? AND instr(sender,'/')=0 AND context<>? ORDER BY sender", b.owner, TUIContext)
		if err != nil {
			return "", false, nil, internal(err)
		}
		var names []string
		nKeyed := 0
		for rows.Next() {
			var s string
			var k bool
			if err := rows.Scan(&s, &k); err != nil {
				_ = rows.Close()
				return "", false, nil, internal(err)
			}
			names = append(names, s)
			if k {
				nKeyed++
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return "", false, nil, internal(err)
		}
		_ = rows.Close()
		// One keyed row alone is ADR 0035 decision 10 (the register clears its
		// key); a keyed row beside any other top-level row is several conversations.
		if nKeyed >= 1 && len(names) >= 2 {
			return "", false, nil, errf("validation", false, "this process holds %d conversations (%s), each registered with a session_key, so a register without session_key cannot tell which one you are. Register with the session_key from your session-start instructions.", len(names), strings.Join(names, ", "))
		}
	}
	// Walk base, base2, base3, ... to the first name that is free or that
	// this process already holds. Reusing our own row makes register
	// idempotent: Claude Code keeps the MCP server across /clear, so a
	// re-register from the same process must not mint a fresh suffix.
	//
	// ponytail: one SELECT per candidate suffix; fine while collisions are
	// rare (a handful of concurrent sessions sharing a base name), would need
	// a single batched lookup if register ever sees deep suffix chains.
	display, reused, err = b.freeName(tx, base, sep, now, func(owner, _, _ string) bool { return owner == b.owner })
	if err != nil {
		return "", false, nil, err
	}
	// A subagent shares its parent's MCP process, so a parentless register
	// from one would rename the parent; refuse it unless the caller says it
	// means to rename (ADR 0025 decision 8).
	if parent == "" && !rename {
		var held string
		err := tx.QueryRow("SELECT sender FROM sessions WHERE owner=? AND instr(sender,'/')=0 AND sender<>? ORDER BY registered_at DESC LIMIT 1", b.owner, display).Scan(&held)
		if err == nil {
			return "", false, nil, registerRefusal(held, name)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", false, nil, internal(err)
		}
	}
	if reused {
		// registered_at moves too: IdentityForHarness takes the most recent
		// register from a harness, and re-registering an older name (after
		// a /clear) makes it the current one again (ADR 0017).
		//
		// A keyless register over this process's own keyed row makes it an
		// ordinary keyless row: the key is cleared and its binding retired
		// (ADR 0035 decision 10), so the harness-PID fallback finds it and
		// a restore brings it back as the keyless row it now is.
		var oldKey string
		if err := tx.QueryRow("SELECT session_key FROM sessions WHERE sender=?", display).Scan(&oldKey); err != nil {
			return "", false, nil, internal(err)
		}
		if _, err := tx.Exec("UPDATE sessions SET context=?, heartbeat=?, registered_at=?, harness=?, harness_version=?, harness_pid=?, harness_start=?, session_key='', binding_epoch=0 WHERE sender=?",
			context, now, regAt, harness, harnessVersion, b.harness.Pid, b.harness.Start, display); err != nil {
			return "", false, nil, internal(err)
		}
		if oldKey != "" {
			if _, err := tx.Exec("DELETE FROM session_bindings WHERE session_key=? AND sender=?", oldKey, display); err != nil {
				return "", false, nil, internal(err)
			}
		}
	} else if err := b.refuseLookalikeName(tx, "name", display, now); err != nil {
		return "", false, nil, err
	} else if _, err := tx.Exec("INSERT INTO sessions(sender,context,owner,heartbeat,registered_at,harness,harness_version,harness_pid,harness_start) VALUES(?,?,?,?,?,?,?,?,?)",
		display, context, b.owner, now, regAt, harness, harnessVersion, b.harness.Pid, b.harness.Start); err != nil {
		return "", false, nil, internal(err)
	}
	// One top-level name per process (ADR 0025 decision 6): a top-level
	// register drops this process's other top-level rows. Subagent rows
	// (parent/name) and every subscription stay, so an old name resumes.
	if parent == "" {
		old, err := tx.Query("SELECT sender FROM sessions WHERE owner=? AND instr(sender,'/')=0 AND sender<>?", b.owner, display)
		if err != nil {
			return "", false, nil, internal(err)
		}
		for old.Next() {
			var s string
			if err := old.Scan(&s); err != nil {
				_ = old.Close()
				return "", false, nil, internal(err)
			}
			dropped = append(dropped, s)
		}
		if err := old.Err(); err != nil {
			_ = old.Close()
			return "", false, nil, internal(err)
		}
		_ = old.Close()
		if _, err := tx.Exec("DELETE FROM sessions WHERE owner=? AND instr(sender,'/')=0 AND sender<>?", b.owner, display); err != nil {
			return "", false, nil, internal(err)
		}
		// A dropped keyed row's binding goes with it (ADR 0035 decision 10),
		// or Heartbeat would keep it alive and restore could revive the name.
		for _, d := range dropped {
			if _, err := tx.Exec("DELETE FROM session_bindings WHERE sender=? AND owner=?", d, b.owner); err != nil {
				return "", false, nil, internal(err)
			}
		}
	}
	return display, reused, dropped, nil
}

// freeName walks base, base2, base3, ... (sep before the number) to the first
// name that is free, or whose row own accepts (reused). A suffixed name that
// is the human's, or looks like another live or remembered name, counts as
// taken; base itself does not, so the caller refuses it.
func (b *Bus) freeName(tx *sql.Tx, base, sep string, now int64, own func(owner, key, context string) bool) (name string, reused bool, err error) {
	name = base
	for n := 2; ; n++ {
		var owner, key, context string
		err := tx.QueryRow("SELECT owner, session_key, context FROM sessions WHERE sender=?", name).Scan(&owner, &key, &context)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if name == base {
				return name, false, nil
			}
			if name == b.cfg.TUIName {
				break
			}
			// Unlike in refuseLookalikeName, a name used before does not pass:
			// right for one asked for, not for one picked here.
			clash, err := lookalikeOf(tx, name, knownNames+" AND sender<>?3", b.cfg.TUIName, now-rememberedNameMs, name)
			if err != nil || clash == "" {
				return name, false, err
			}
		case err != nil:
			return "", false, internal(err)
		case own(owner, key, context):
			return name, true, nil
		}
		name = fmt.Sprintf("%s%s%d", base, sep, n)
	}
}

// registerKeyed is cases 2 to 5 (session-key spec 3.3) for a top-level
// register with a session key. It runs in the registration transaction,
// writes the session row and session_bindings, and consumes the handoff.
func (b *Bus) registerKeyed(tx *sql.Tx, o RegisterOptions, now, regAt int64) (display string, reused bool, epoch int64, dropped []string, err error) {
	key := o.SessionKey
	type held struct {
		sender, owner, key string
		epoch              int64
	}
	scan := func(q string, args ...any) (held, bool, error) {
		var h held
		err := tx.QueryRow(q, args...).Scan(&h.sender, &h.owner, &h.key, &h.epoch)
		if errors.Is(err, sql.ErrNoRows) {
			return held{}, false, nil
		}
		if err != nil {
			return held{}, false, internal(err)
		}
		return h, true, nil
	}
	const cols = "SELECT sender, owner, session_key, binding_epoch FROM sessions WHERE instr(sender,'/')=0 AND context<>?"
	var prevEpoch int64
	if e := tx.QueryRow("SELECT binding_epoch FROM session_bindings WHERE session_key=?", key).Scan(&prevEpoch); e != nil && !errors.Is(e, sql.ErrNoRows) {
		return "", false, 0, nil, internal(e)
	}
	row, hasRow, err := scan(cols+" AND session_key=?", TUIContext, key)
	if err != nil {
		return "", false, 0, nil, err
	}
	// ClearOnNewKey says a new key means a /clear in a single-conversation
	// process; with two or more keyed conversations held it cannot (issue #68).
	var multi bool
	if o.ClearOnNewKey {
		var n int
		if err := tx.QueryRow("SELECT count(*) FROM sessions WHERE owner=? AND instr(sender,'/')=0 AND session_key<>'' AND context<>?", b.owner, TUIContext).Scan(&n); err != nil {
			return "", false, 0, nil, internal(err)
		}
		multi = n >= 2
	}
	rowEpoch := int64(0)
	if hasRow { // case 2
		rowEpoch = row.epoch
		if o.Name != row.sender {
			if !o.Rename {
				return "", false, 0, nil, registerRefusal(row.sender, o.Name)
			}
			if _, err := tx.Exec("DELETE FROM sessions WHERE sender=?", row.sender); err != nil {
				return "", false, 0, nil, internal(err)
			}
			dropped = append(dropped, row.sender)
		} else {
			display, reused = row.sender, true
		}
	} else if o.Clear || (o.ClearOnNewKey && !multi) { // case 4
		q := cols + " AND owner=?"
		if !o.Clear {
			q += " AND session_key<>''"
		}
		pred, ok, err := scan(q+" ORDER BY registered_at DESC, sender LIMIT 1", TUIContext, b.owner)
		if err != nil {
			return "", false, 0, nil, err
		}
		if ok {
			if pred.key != "" {
				// The predecessor key is retired: no owner, a fresh epoch.
				if _, err := tx.Exec("UPDATE session_bindings SET owner='', binding_epoch=binding_epoch+1, updated_at=? WHERE session_key=?", now, pred.key); err != nil {
					return "", false, 0, nil, internal(err)
				}
			}
			if o.Rename && o.Name != pred.sender {
				if _, err := tx.Exec("DELETE FROM sessions WHERE sender=?", pred.sender); err != nil {
					return "", false, 0, nil, internal(err)
				}
				dropped = append(dropped, pred.sender)
			} else {
				// The key swap below must not meet the unique index on the
				// old row: it is rewritten in place.
				display, reused = pred.sender, true
			}
		}
	}
	if display == "" { // cases 3 and 5 (and a rename): walk to a free name
		// This process's own keyless row is adopted.
		display, reused, err = b.freeName(tx, o.Name, "", now, func(owner, key, ctx string) bool {
			return owner == b.owner && key == "" && ctx != TUIContext
		})
		if err != nil {
			return "", false, 0, nil, err
		}
	}
	epoch = max(rowEpoch, prevEpoch) + 1
	if reused {
		if _, err := tx.Exec("UPDATE sessions SET context=?, owner=?, heartbeat=?, registered_at=?, harness=?, harness_version=?, harness_pid=?, harness_start=?, session_key=?, binding_epoch=? WHERE sender=?",
			o.Context, b.owner, now, regAt, o.Harness, o.HarnessVersion, b.harness.Pid, b.harness.Start, key, epoch, display); err != nil {
			return "", false, 0, nil, internal(err)
		}
	} else if err := b.refuseLookalikeName(tx, "name", display, now); err != nil {
		return "", false, 0, nil, err
	} else if _, err := tx.Exec("INSERT INTO sessions(sender,context,owner,heartbeat,registered_at,harness,harness_version,harness_pid,harness_start,session_key,binding_epoch) VALUES(?,?,?,?,?,?,?,?,?,?,?)",
		display, o.Context, b.owner, now, regAt, o.Harness, o.HarnessVersion, b.harness.Pid, b.harness.Start, key, epoch); err != nil {
		return "", false, 0, nil, internal(err)
	}
	// One row per key, one binding per key: a second register of the key
	// bumps the epoch on the same binding row, and of two owners registering
	// at once the later transaction owns it.
	if _, err := tx.Exec(`INSERT INTO session_bindings(session_key,sender,owner,binding_epoch,updated_at) VALUES(?,?,?,?,?)
ON CONFLICT(session_key) DO UPDATE SET sender=excluded.sender, owner=excluded.owner, binding_epoch=excluded.binding_epoch, updated_at=excluded.updated_at`,
		key, display, b.owner, epoch, now); err != nil {
		return "", false, 0, nil, internal(err)
	}
	if o.ConsumeHandoff != 0 {
		// Tied to created_at so a SessionStart that overwrote the row after
		// the caller read it keeps its newer row for the next register.
		if _, err := tx.Exec("DELETE FROM hook_handoffs WHERE session_key=? AND created_at=?", key, o.ConsumeHandoff); err != nil {
			return "", false, 0, nil, internal(err)
		}
	}
	return display, reused, epoch, dropped, nil
}

// pendingBytes measures the serialized size of a PendingChannel; it holds
// only a string and an int, so json.Marshal cannot fail.
func pendingBytes(p PendingChannel) int {
	j, _ := json.Marshal(p)
	return len(j)
}

// sessionBytes measures the serialized size of a Session; it holds only
// strings and ints, so json.Marshal cannot fail.
func sessionBytes(s Session) int {
	j, _ := json.Marshal(s)
	return len(j)
}

// auth succeeds only for a live session row registered by this process. It
// runs against either b.db (a cheap preflight check) or a *sql.Tx, so every
// mutating transaction can re-verify ownership immediately after opening:
// a process that stalls past the 30s heartbeat window may have lost its
// name to a newer registration between a preflight check and the write.
func (b *Bus) auth(q execQuerier, as string) error {
	if err := b.errRestartRequired(); err != nil {
		return err
	}
	if as == "" {
		return errf("validation", false, "as is required: pass the display name returned by register")
	}
	// A row registered before the reservation existed stops working here.
	if reservedName(as) {
		return errf("not_registered", false, "%q is reserved for agentbus; register under another name", as)
	}
	var n int
	if err := q.QueryRow("SELECT count(*) FROM sessions WHERE sender=? AND owner=?", as, b.owner).Scan(&n); err != nil {
		// A ctx already done maps like a wait that ended mid-call (ruling 6).
		return internal(waitErr(err))
	}
	if n == 0 && b.restoreOne(q, as) {
		// The row was swept while this process was alive (ADR 0022) and is back.
		n = 1
	}
	if n == 0 {
		return errf("not_registered", false, "%q is not registered in this process; call register", as)
	}
	return nil
}

// Owns reports whether this process holds a live session row for as: the
// ownership check without the error, for callers that must not act on a name
// another process owns (the unpark middleware).
func (b *Bus) Owns(as string) bool { return b.auth(b.db, as) == nil }

// sessionRow is the row a process last wrote for one of its sessions: what
// it needs to put the row back after another process swept it (ADR 0022).
type sessionRow struct {
	sender, context, harness, harnessVersion string
	harnessPid                               int
	harnessStart, registeredAt               int64
	// generation is the reset generation the row was registered under.
	generation int64
	// sessionKey and bindingEpoch are set for a keyed top-level row; restore
	// puts it back only while session_bindings still names this process at
	// this epoch.
	sessionKey   string
	bindingEpoch int64
}

// resetGeneration is the number Reset bumps; a missing row reads as 0.
func resetGeneration(q queryRower) (int64, error) {
	var g int64
	err := q.QueryRow("SELECT value FROM meta WHERE key='reset_generation'").Scan(&g)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, internal(err)
	}
	return g, nil
}

// execQuerier is what a restore needs of b.db or a *sql.Tx.
type execQuerier interface {
	queryRower
	Query(query string, args ...any) (*sql.Rows, error)
	Exec(query string, args ...any) (sql.Result, error)
}

// rememberedNameMs is how long an offline name keeps lookalikes out after its
// last activity (a register, a receive or the hourly heartbeat refresh): 14 days (human decision, 2026-12-24).
const rememberedNameMs = 14 * 24 * 3_600_000

// knownNames selects the names a new one (?3) must not look like: the live
// ones, the human's (?1, unless ?3 is it) and those remembered since ?2.
const knownNames = "SELECT sender FROM sessions UNION SELECT ?1 WHERE ?1<>?3 UNION SELECT sender FROM subscriptions WHERE last_activity>=?2"

// refuseLookalikeName refuses a new name that looks like a live or remembered
// one or like the human's (tui_name), which is protected even while no
// agentbus TUI has run (#116). A name that is itself live or was ever
// subscribed is a re-register and passes. what is "name" or "parent".
func (b *Bus) refuseLookalikeName(q execQuerier, what, name string, now int64) error {
	clash, err := lookalikeOf(q, name, knownNames+" OR sender=?3", b.cfg.TUIName, now-rememberedNameMs, name)
	if err != nil || clash == "" {
		return err
	}
	return b.lookalikeRefusal(what, name, clash)
}

// lookalikeRefusal names clash only when discovery is enabled: it may be an
// agent or an agent's inbox.
func (b *Bus) lookalikeRefusal(what, name, clash string) error {
	if !b.cfg.DiscoveryEnabled {
		return errf("validation", false, "%s %q looks like an existing name", what, name)
	}
	return errf("validation", false, "%s %q looks like existing %q", what, name, clash)
}

// lookalikeOf is the first of the single-column names the query returns whose
// lookalikeKey equals name's, or "" when there is none or name is among them.
func lookalikeOf(q execQuerier, name, query string, args ...any) (string, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return "", internal(err)
	}
	defer func() { _ = rows.Close() }()
	key, clash := lookalikeKey(name), ""
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return "", internal(err)
		}
		if s == name {
			return "", nil
		}
		if clash == "" && lookalikeKey(s) == key {
			clash = s
		}
	}
	if err := rows.Err(); err != nil {
		return "", internal(err)
	}
	return clash, nil
}

func (b *Bus) remember(r sessionRow) {
	b.rememberedMu.Lock()
	defer b.rememberedMu.Unlock()
	if b.remembered == nil {
		b.remembered = map[string]sessionRow{}
	}
	b.remembered[r.sender] = r
}

func (b *Bus) forget(name string) {
	b.rememberedMu.Lock()
	defer b.rememberedMu.Unlock()
	delete(b.remembered, name)
}

func (b *Bus) rememberedRow(name string) (sessionRow, bool) {
	b.rememberedMu.Lock()
	defer b.rememberedMu.Unlock()
	r, ok := b.remembered[name]
	return r, ok
}

// restore puts r back if its name is free, with its original registered_at
// and a fresh heartbeat. A name another owner holds is forgotten, never
// overwritten (ADR 0022). It reports whether this process owns the row after.
func (b *Bus) restore(q execQuerier, r sessionRow) (bool, error) {
	// The generation check is part of the INSERT, so a Reset cannot commit
	// between the check and the write and leave a row that outlives it. A
	// keyed row also needs its binding to still name this process at this
	// epoch (session-key spec 3.3), which fences a stale owner out.
	var res sql.Result
	var err error
	if r.sessionKey == "" {
		res, err = q.Exec("INSERT INTO sessions(sender,context,owner,heartbeat,registered_at,harness,harness_version,harness_pid,harness_start) SELECT ?,?,?,?,?,?,?,?,? WHERE coalesce((SELECT value FROM meta WHERE key='reset_generation'),0)=? ON CONFLICT(sender) DO NOTHING",
			r.sender, r.context, b.owner, b.nowMs(), r.registeredAt, r.harness, r.harnessVersion, r.harnessPid, r.harnessStart, r.generation)
	} else {
		res, err = q.Exec(`INSERT INTO sessions(sender,context,owner,heartbeat,registered_at,harness,harness_version,harness_pid,harness_start,session_key,binding_epoch)
SELECT ?,?,?,?,?,?,?,?,?,?,?
WHERE coalesce((SELECT value FROM meta WHERE key='reset_generation'),0) = ?
  AND EXISTS (SELECT 1 FROM session_bindings WHERE session_key = ? AND owner = ? AND binding_epoch = ?)
ON CONFLICT(sender) DO NOTHING`,
			r.sender, r.context, b.owner, b.nowMs(), r.registeredAt, r.harness, r.harnessVersion, r.harnessPid, r.harnessStart, r.sessionKey, r.bindingEpoch,
			r.generation, r.sessionKey, b.owner, r.bindingEpoch)
	}
	if err != nil {
		return false, internal(err)
	}
	if n, _ := res.RowsAffected(); n == 1 {
		// EndSessions may have run since the caller read the entry; do not
		// leave a row behind for a session it ended.
		if _, ok := b.rememberedRow(r.sender); !ok {
			_, err := q.Exec("DELETE FROM sessions WHERE sender=? AND owner=?", r.sender, b.owner)
			return false, internal(err)
		}
		return true, nil
	}
	gen, err := resetGeneration(q)
	if err != nil {
		return false, err
	}
	if gen != r.generation {
		// A reset wiped the bus; it meant every live process to register again.
		b.forget(r.sender)
		return false, nil
	}
	var owner string
	if err := q.QueryRow("SELECT owner FROM sessions WHERE sender=?", r.sender).Scan(&owner); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			if r.sessionKey != "" {
				// The binding moved on (a newer register of the key, or a
				// retired key): this process must not bring the name back.
				// A binding pruned while the row was swept lands here too;
				// the agent then re-registers (accepted).
				var n int
				if err := q.QueryRow("SELECT count(*) FROM session_bindings WHERE session_key=? AND owner=? AND binding_epoch=?", r.sessionKey, b.owner, r.bindingEpoch).Scan(&n); err != nil {
					return false, internal(err)
				}
				if n == 0 {
					b.forget(r.sender)
				}
			}
			return false, nil
		}
		return false, internal(err)
	}
	if owner != b.owner {
		b.forget(r.sender)
		return false, nil
	}
	return true, nil
}

// restoreOne is auth's single restore attempt for name; any failure leaves
// the caller to report not_registered.
func (b *Bus) restoreOne(q execQuerier, name string) bool {
	r, ok := b.rememberedRow(name)
	if !ok {
		return false
	}
	ok, err := b.restore(q, r)
	if err != nil {
		b.warnLimited("restore:"+name+":"+normText(err.Error()), "restore session", "name", name, "err", err)
	}
	return ok
}

// NoteCall records a tool call as as: it sets sessions.last_call to now unless
// the stored value is under 30 seconds old. It writes nothing while this
// process is too old for the database.
// shortcut: 30s granularity, upgrade if last seen needs to be exact.
func (b *Bus) NoteCall(as string) error {
	if b.errRestartRequired() != nil {
		return nil
	}
	now := b.nowMs()
	if _, err := b.db.Exec("UPDATE sessions SET last_call=? WHERE sender=? AND last_call < ?", now, as, now-30000); err != nil {
		return internal(err)
	}
	return nil
}

// Heartbeat refreshes every session this process owns, then puts back any
// it remembers that a sweep removed while it was alive, e.g. across a sleep
// (ADR 0022). Rows lost to a newer registration are forgotten, so auth fails
// for them afterwards.
func (b *Bus) Heartbeat() error {
	b.checkCompatible()
	if b.incompatible.Load() != 0 {
		return nil // too old for the database: write nothing, restore nothing
	}
	// First, so a wake is recorded before this process's own rows look fresh.
	// A failed write stays pending for the next call; the heartbeat goes on.
	if err := b.noteClock(b.db); err != nil {
		b.warnLimited("record wake:"+normText(err.Error()), "record wake", "err", err)
	}
	now := b.nowMs()
	if _, err := b.db.Exec("UPDATE sessions SET heartbeat=? WHERE owner=?", now, b.owner); err != nil {
		return internal(err)
	}
	b.rememberedMu.Lock()
	rows := make([]sessionRow, 0, len(b.remembered))
	for _, r := range b.remembered {
		rows = append(rows, r)
	}
	b.rememberedMu.Unlock()
	// Try every name: one failure must not leave the others swept.
	var errs []error
	for _, r := range rows {
		if _, err := b.restore(b.db, r); err != nil {
			errs = append(errs, err)
		}
	}
	// After the restore loop, so a swept row that was just restored has its
	// binding refreshed too, before the next tick can prune it.
	// A binding this live process holds must outlive the tick that sweeps its
	// row after a long sleep, or restore could not bring the name back. Only
	// rows older than an hour are rewritten, to keep this off the hot path.
	if _, err := b.db.Exec("UPDATE session_bindings SET updated_at=? WHERE owner=? AND updated_at < ? AND EXISTS (SELECT 1 FROM sessions s WHERE s.sender=session_bindings.sender AND s.owner=?)", now, b.owner, now-3_600_000, b.owner); err != nil {
		errs = append(errs, internal(err))
	}
	// The same hourly refresh for the inbox subscription, which remembers the
	// name after the session ends (rememberedNameMs).
	if _, err := b.db.Exec("UPDATE subscriptions SET last_activity=? WHERE channel=?||sender AND last_activity < ? AND sender IN (SELECT sender FROM sessions WHERE owner=?)", now, DMPrefix, now-3_600_000, b.owner); err != nil {
		errs = append(errs, internal(err))
	}
	return errors.Join(errs...)
}

// EndSessions deletes every session this process owns, so a process that
// shuts down cleanly frees its names at once instead of holding them until
// the attachment expiry. Subscriptions stay: the identity resumes later. It
// also forgets them, so a later Heartbeat does not restore them.
func (b *Bus) EndSessions() error {
	if err := b.errRestartRequired(); err != nil {
		return err
	}
	b.rememberedMu.Lock()
	b.remembered = nil
	b.rememberedMu.Unlock()
	if _, err := b.db.Exec("DELETE FROM sessions WHERE owner=?", b.owner); err != nil {
		return internal(err)
	}
	return nil
}

// EndSubagent ends the session row "parent/name" if there is one, from any
// process (the SubagentStop hook, #112). The row stays, owned by nobody and
// stale, so the owning process's heartbeat finds a foreign owner and
// forgets it instead of restoring it; the next sweep deletes it. Leases are
// settled in the same transaction: its queue places drop and a lease it
// holds passes on, with the usual lost notice.
//
// shortcut: if a register or maintenance sweep deletes the ended row before
// the owner's next heartbeat sees it, the owner restores the row as live (its
// leases stay settled); upgrade if ended subagents are seen lingering.
func (b *Bus) EndSubagent(parent, name string) error {
	if err := b.errRestartRequired(); err != nil {
		return err
	}
	sender := parent + "/" + name
	tx, err := b.db.Begin()
	if err != nil {
		return internal(err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec("UPDATE sessions SET owner='', heartbeat=0 WHERE sender=?", sender)
	if err != nil {
		return internal(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	if err := b.settleLeases(tx, b.nowMs()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return internal(err)
	}
	b.forget(sender)
	return nil
}

func (b *Bus) Discover(as string) ([]Session, error) {
	if err := b.auth(b.db, as); err != nil {
		return nil, err
	}
	if !b.cfg.DiscoveryEnabled {
		// Code "validation" (not e.g. a dedicated "disabled" code): this is a
		// caller-visible input-shape problem exactly like any other bad
		// argument — discover simply isn't a callable operation while
		// discovery_enabled=false — so it shares validation's retryable=false
		// semantics rather than warranting a new error code.
		return nil, errf("validation", false, "discovery is disabled by configuration")
	}
	sessions, err := b.liveSessions(b.db)
	if err != nil {
		return nil, err
	}
	return trimToBytes(sessions, sessionBytes, min(b.cfg.ResultDefaultKiB*1024, trimHardCeilingBytes)), nil
}

// reservedName reports whether the part of s before its first "/" is a name
// agentbus keeps for itself (#112).
func reservedName(s string) bool {
	head, _, _ := strings.Cut(s, "/")
	return skeletonIs(head, CoordinatorName, LeaseSenderName, TaskSenderName)
}

//go:generate go run confusables_gen.go

// skeletonIs reports whether s looks like one of reserved. Each reduces to
// a skeleton: NFKC, code points Unicode lists as confusable with ASCII
// replaced by that ASCII (confusableASCII, #115), default-ignorable and
// format (Cf) code points, variation selectors and whitespace dropped, only letters and digits kept (so
// marks, fillers, dashes, spaces and punctuation vanish), lowercased, i and 1
// read as l and 0 as o. They match when the rune counts are equal and every
// ASCII rune equals the reserved one at its position, with at least one such
// rune; a non-ASCII rune matches anything (a homoglyph wildcard). A
// confusable that is not itself a letter or digit ("│", "∣") may stand for
// its letter or for a dropped separator, so s matches if any choice does.
// A future reserved name with m or w would need care: some look-alikes map
// to two letters ("rn").
func skeletonIs(s string, reserved ...string) bool {
	toks := skeleton(s, false)
	for _, r := range reserved {
		var want []rune
		for _, t := range skeleton(r, false) {
			want = append(want, t.runes...)
		}
		if skeletonMatch(toks, want) {
			return true
		}
	}
	return false
}

// skelToken is one input code point's share of a skeleton; an optional one
// (a symbol confusable) may also be dropped.
type skelToken struct {
	runes    []rune
	optional bool
}

// lookalikeKey is the skeleton fold with punctuation kept, as one string:
// two names with equal keys look alike (#116).
func lookalikeKey(s string) string {
	var b strings.Builder
	for _, t := range skeleton(s, true) {
		b.WriteString(string(t.runes))
	}
	return b.String()
}

// skeleton folds s; keepPunct keeps non-letter, non-digit runes instead of
// dropping them, except ignorable ones (default-ignorable, variation
// selectors, Cf) and whitespace, which never tell two names apart (a
// trailing space or U+2800, which the table maps to a space, is invisible).
func skeleton(s string, keepPunct bool) []skelToken {
	var out []skelToken
	for _, r := range norm.NFKC.String(s) {
		text, optional := string(r), false
		a, ok := confusableASCII[r]
		if !ok && keepPunct {
			// Names differing only in case look alike, so a capital folds as
			// its lowercase form. Not for reserved names, where a rune outside
			// the table is a wildcard and matches more.
			a, ok = confusableASCII[unicode.ToLower(r)]
		}
		if ok {
			text, optional = a, !unicode.IsLetter(r) && !unicode.IsDigit(r)
		}
		var t skelToken
		for _, c := range strings.ToLower(text) {
			ignorable := unicode.Is(unicode.Other_Default_Ignorable_Code_Point, c) || unicode.Is(unicode.Variation_Selector, c) || unicode.Is(unicode.Cf, c) || unicode.IsSpace(c) ||
				c == 0x16FE4 || c == 0x1D159 // blanks Go's tables do not mark: Khitan filler, null notehead
			if ignorable || !keepPunct && !unicode.IsLetter(c) && !unicode.IsDigit(c) {
				continue
			}
			switch c {
			case 'i', '1':
				c = 'l'
			case '0':
				c = 'o'
			}
			t.runes = append(t.runes, c)
		}
		if len(t.runes) > 0 {
			t.optional = optional
			out = append(out, t)
		}
	}
	return out
}

// skeletonMatch walks the tokens once, keeping every reachable (position in
// want, anchored) state; at most 2*(len(want)+1) states, so any input
// length is linear.
func skeletonMatch(toks []skelToken, want []rune) bool {
	type state struct {
		j        int
		anchored bool
	}
	cur := map[state]bool{{}: true}
	for _, t := range toks {
		next := map[state]bool{}
		for st := range cur {
			if t.optional {
				next[st] = true
			}
			j, anchored, ok := st.j, st.anchored, true
			for _, c := range t.runes {
				if j >= len(want) {
					ok = false
					break
				}
				if c < 0x80 {
					ok = ok && c == want[j]
					anchored = true
				}
				j++
			}
			if ok {
				next[state{j, anchored}] = true
			}
		}
		if len(next) == 0 {
			return false
		}
		cur = next
	}
	return cur[state{len(want), true}]
}
