package bus

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// redeliveryHardCeilingBytes bounds a redelivered batch's own size, independent
// of result_default_kib (which can change between calls and must not shrink
// "the same batch").
const redeliveryHardCeilingBytes = 4 * 1024 * 1024

// maxBatchTokenLen is the fixed length of every batch token: randomToken's
// 24 hex characters plus the ":o0"/":o1" include_own suffix makeBatchToken
// appends. Used as a placeholder when reserving space for a new-selection
// token that hasn't been generated yet (C2) — a redelivery reuses an
// existing token instead, so it never needs the placeholder.
const maxBatchTokenLen = 24 + len(":o1")

// maxNoticesPerReceive bounds how many Expired and Gaps entries (each,
// independently) one receive call reports. Without a bound, a sender with
// enough idle or evicted-behind subscriptions could make the metadata alone
// (channel names up to 128 bytes each, per validateName) approach or exceed
// the 4 MiB hard ceiling, entirely independent of any message (C2). Expiry
// deletes and gap cursor advances apply ONLY to the reported subset; the
// remainder are left untouched (still idle, still gapped) to surface on a
// later call. Subscriptions are always processed in channel-name order (the
// loading query is ORDER BY channel), so which ones get reported first is
// deterministic.
const maxNoticesPerReceive = 256

type ReceiveInput struct {
	Ack         string   `json:"ack,omitempty"`
	Count       int      `json:"count,omitempty"`
	WaitSeconds int      `json:"wait_seconds,omitempty"`
	Channels    []string `json:"channels,omitempty"`
	IncludeOwn  bool     `json:"include_own,omitempty"`
	// NoPollGuard exempts a caller that legitimately long-polls forever (the
	// TUI's receive loop) from the polling guard. Not settable over MCP.
	NoPollGuard bool `json:"-"`
}

type Gap struct {
	Channel string `json:"channel"`
	From    int64  `json:"from"`
	To      int64  `json:"to"`
}

type ReceiveResult struct {
	Messages    []Message `json:"messages"`
	Batch       string    `json:"batch,omitempty"`
	Redelivered bool      `json:"redelivered,omitempty"`
	AckIgnored  bool      `json:"ack_ignored,omitempty"`
	Gaps        []Gap     `json:"gaps,omitempty"`
	Expired     []string  `json:"expired,omitempty"`
	Notice      string    `json:"notice,omitempty"`
	Instruction string    `json:"instruction,omitempty"`
}

// pollingGuardEmptyWaits is how many consecutive empty waited receives an
// identity may make before receive errors instead of returning an empty
// result. Every empty wake-up costs the agent its whole context; the error
// is the only signal strong enough to break a poll loop.
const pollingGuardEmptyWaits = 3

// notePoll records the outcome of a receive for the polling guard: delivered
// resets as's count, empty increments it. Returns the new count.
// ponytail: in-process map, per-process counts; move to the sessions table if
// agents ever spread one identity across processes.
func (b *Bus) notePoll(as string, delivered bool) int {
	b.pollMu.Lock()
	defer b.pollMu.Unlock()
	if delivered {
		delete(b.emptyWaits, as)
		return 0
	}
	if b.emptyWaits == nil {
		b.emptyWaits = map[string]int{}
	}
	b.emptyWaits[as]++
	return b.emptyWaits[as]
}

func (b *Bus) Subscribe(as, channel, from string) error {
	if err := b.auth(b.db, as); err != nil {
		return err
	}
	if from == "" {
		from = "now"
	}
	if from != "now" && from != "oldest" {
		return errf("validation", false, "from must be now or oldest")
	}
	if _, ok := dmOwner(channel); ok && !b.isObserver(as) {
		return errf("validation", false, "direct-message channels cannot be subscribed to; register manages your inbox")
	}
	if kind, err := b.ChannelKind(channel); err != nil {
		return err
	} else if kind == "memory" && !IsTaskChannel(channel) && !b.isObserver(as) {
		return errf("validation", false, "memory channels are searched, not pushed; use search (ADR 0025)")
	}
	tx, err := b.db.Begin()
	if err != nil {
		return internal(err)
	}
	defer func() { _ = tx.Rollback() }()
	// Re-verify ownership on the transaction that is about to write (R3).
	if err := b.auth(tx, as); err != nil {
		return err
	}
	var evicted int64
	if err := tx.QueryRow("SELECT evicted_before_seq FROM channels WHERE name=?", channel).Scan(&evicted); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errf("not_found", false, "channel %q does not exist", channel)
		}
		return internal(err)
	}
	var cursor int64
	if from == "oldest" {
		cursor = max(evicted-1, 0)
	} else if err := tx.QueryRow("SELECT coalesce(max(seq),0) FROM messages").Scan(&cursor); err != nil {
		return internal(err)
	}
	if _, err := tx.Exec("INSERT OR IGNORE INTO subscriptions(sender,channel,cursor_seq,last_activity) VALUES(?,?,?,?)", as, channel, cursor, b.nowMs()); err != nil {
		return internal(err)
	}
	return internal(tx.Commit())
}

// memoryHidden reports whether channel is a memory channel (not a task list)
// that as, a non-observer, must never be pushed (ADR 0025 decision 7). A
// leftover subscription to one is treated as not subscribed: skipped, and
// left in place for register to drop. A lookup error hides the channel.
func (b *Bus) memoryHidden(q rowQuerier, as, channel string) bool {
	if IsTaskChannel(channel) || b.isObserver(as) {
		return false
	}
	var kind string
	err := q.QueryRow("SELECT kind FROM channels WHERE name=?", channel).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return false // the orphan sweep deals with it
	}
	return err != nil || kind == "memory"
}

// memoryKindHidden is memoryHidden for a caller that already has the
// channel's kind ("" when the channel row is missing).
func (b *Bus) memoryKindHidden(as, channel, kind string) bool {
	return kind == "memory" && !IsTaskChannel(channel) && !b.isObserver(as)
}

type rowQuerier interface {
	QueryRow(query string, args ...any) *sql.Row
}

// DropMemorySubscriptions deletes every memory, non-task subscription as
// holds (ADR 0025 decision 7). The observer keeps its own.
func (b *Bus) DropMemorySubscriptions(as string) error {
	if err := b.auth(b.db, as); err != nil {
		return err
	}
	if b.isObserver(as) {
		return nil
	}
	_, err := b.db.Exec(`DELETE FROM subscriptions WHERE sender=? AND channel IN
		(SELECT name FROM channels WHERE kind='memory' AND name<>'tasks' AND substr(name,1,6)<>'tasks/')`, as)
	return internal(err)
}

func (b *Bus) Unsubscribe(as, channel string) error {
	if err := b.auth(b.db, as); err != nil {
		return err
	}
	if _, ok := dmOwner(channel); ok && !b.isObserver(as) {
		return errf("validation", false, "direct-message channels cannot be unsubscribed from")
	}
	if channel == tagSource {
		return errf("validation", false, "unsubscribe from tag sets with tags, not channel=%q", tagSource)
	}
	tx, err := b.db.Begin()
	if err != nil {
		return internal(err)
	}
	defer func() { _ = tx.Rollback() }()
	// Re-verify ownership on the transaction that is about to write (R3).
	if err := b.auth(tx, as); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM subscriptions WHERE sender=? AND channel=?", as, channel); err != nil {
		return internal(err)
	}
	return internal(tx.Commit())
}

type subRow struct {
	channel      string
	cursor       int64
	pendingToken string
	pendingEnd   int64
	tags         bool // the tags/ pseudo row (tagSource)
}

// A batch token carries the include_own flag it was created with (":o1"/":o0"
// suffix, no new column) so redelivery can replay the ORIGINAL selection
// predicate instead of whatever include_own the redelivering call happens to
// pass. Ack matching still compares the whole token string, unaffected.
func makeBatchToken(includeOwn bool) (string, error) {
	tok, err := randomToken()
	if err != nil {
		return "", err
	}
	if includeOwn {
		return tok + ":o1", nil
	}
	return tok + ":o0", nil
}

func tokenIncludesOwn(token string) bool {
	return strings.HasSuffix(token, ":o1")
}

func (b *Bus) Receive(as string, in ReceiveInput) (ReceiveResult, error) {
	return b.ReceiveContext(context.Background(), as, in)
}

// ReceiveContext is Receive whose wait_seconds wait ends early, with ctx.Err(),
// when ctx is canceled (a drained MCP server must not stay up inside a wait).
//
// A cancelable ctx also binds the call's own waits (the auth read and each
// poll's write lock), so a held lock does not keep a canceled receive inside
// SQLite's busy handler. An error that arrives once ctx is done is ctx.Err(),
// bare, whatever mapped error the interrupted statement produced: a
// validation or polling refusal included. The caller is a canceled MCP request
// or a draining server (ruling 7), so nobody reads the replaced error.
func (b *Bus) ReceiveContext(ctx context.Context, as string, in ReceiveInput) (ReceiveResult, error) {
	if ctx.Done() != nil {
		b = b.WithContext(ctx)
	}
	res, err := b.receiveLoop(ctx, as, in)
	if err != nil && ctx.Err() != nil {
		return ReceiveResult{}, ctx.Err()
	}
	return res, err
}

func (b *Bus) receiveLoop(ctx context.Context, as string, in ReceiveInput) (ReceiveResult, error) {
	if err := b.auth(b.db, as); err != nil {
		return ReceiveResult{}, err
	}
	if in.Count <= 0 {
		in.Count = b.cfg.ReceiveDefaultCount
	}
	if in.Count > b.cfg.ReceiveMaxCount {
		in.Count = b.cfg.ReceiveMaxCount
	}
	if in.WaitSeconds < 0 {
		return ReceiveResult{}, errf("validation", false, "wait_seconds must not be negative")
	}
	if in.WaitSeconds > b.cfg.ReceiveMaxWaitSeconds {
		return ReceiveResult{}, errf("validation", false, "wait_seconds must not exceed %d; to wait longer run `agentbus wait` in a background shell (except on Codex) instead of calling receive again", b.cfg.ReceiveMaxWaitSeconds)
	}
	// Wall-clock deadline: b.Now may be a test clock that does not advance.
	deadline := time.Now().Add(time.Duration(in.WaitSeconds) * time.Second)
	first := true
	ackIgnored := false
	for {
		res, err := b.receiveOnce(as, in)
		if first {
			ackIgnored = res.AckIgnored
			first = false
		} else {
			// The ack, if any, was only ever applied on the first pass; carry its
			// AckIgnored verdict forward so a later empty poll doesn't lose it.
			res.AckIgnored = ackIgnored
		}
		if err != nil || len(res.Messages) > 0 || len(res.Gaps) > 0 || len(res.Expired) > 0 || in.WaitSeconds == 0 {
			if err == nil && len(res.Messages) > 0 {
				b.notePoll(as, true)
			}
			return res, err
		}
		if time.Now().After(deadline) {
			if !in.NoPollGuard && b.notePoll(as, false) >= pollingGuardEmptyWaits {
				return ReceiveResult{}, errf("polling", false, "%d consecutive waited receives returned nothing: you are polling. Stop calling receive to wait; run `agentbus wait` in a background shell (except on Codex) and call receive when it exits or prints a line", pollingGuardEmptyWaits)
			}
			return res, nil
		}
		in.Ack = "" // applied on the first pass only
		select {
		case <-ctx.Done():
			return ReceiveResult{}, ctx.Err()
		case <-time.After(receivePollInterval):
		}
	}
}

func (b *Bus) receiveOnce(as string, in ReceiveInput) (ReceiveResult, error) {
	res := ReceiveResult{Messages: []Message{}}
	now := b.nowMs()
	tx, err := b.db.Begin()
	if err != nil {
		return res, internal(err)
	}
	defer func() { _ = tx.Rollback() }()

	// Re-verify ownership on every iteration of the long-poll (R3): a
	// process stalled past the 30s heartbeat window may have lost this name
	// to a newer registration between Receive's preflight check and this
	// particular poll, and each poll opens its own transaction here.
	if err := b.auth(tx, as); err != nil {
		return res, err
	}

	// Load every subscription for this sender, not just ones matching the
	// channels filter: a pending batch is redelivered unconditionally (spec
	// step 3), regardless of which channels this call asked about, so a
	// subscription outside the filter must still be seen when it has one.
	rows, err := tx.Query("SELECT channel, cursor_seq, last_activity, pending_token, pending_end_seq FROM subscriptions WHERE sender=? ORDER BY channel", as)
	if err != nil {
		return res, internal(err)
	}
	inFilter := func(ch string) bool {
		if len(in.Channels) == 0 {
			return true
		}
		for _, c := range in.Channels {
			if c == ch {
				return true
			}
		}
		return false
	}
	var subs []subRow
	idle := int64(b.cfg.CursorIdleHours) * 3_600_000
	for rows.Next() {
		var s subRow
		var last int64
		if err := rows.Scan(&s.channel, &s.cursor, &last, &s.pendingToken, &s.pendingEnd); err != nil {
			_ = rows.Close()
			return res, internal(err)
		}
		s.tags = s.channel == tagSource
		// A row left over from when this identity was the TUI observer (or
		// from before it lost that role) is not something as can read now:
		// treat it as not subscribed rather than as expired, and leave it
		// untouched so a later observer session still finds it.
		if !b.dmReadable(as, s.channel) || b.memoryHidden(tx, as, s.channel) {
			continue
		}
		// Outside the filter with nothing pending: not involved in this call,
		// leave it untouched (no activity touch, no expiry check).
		if !inFilter(s.channel) && s.pendingToken == "" {
			continue
		}
		if last < now-idle && s.channel != DMChannel(as) {
			// C2: cap how many get reported (and thus reaped, below); past
			// the cap, leave the subscription alone so it can still not be
			// delivered to (it's genuinely idle) without inflating this
			// call's metadata. It surfaces again on a later call.
			if len(res.Expired) < maxNoticesPerReceive {
				res.Expired = append(res.Expired, s.channel)
			}
			continue
		}
		subs = append(subs, s)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return res, internal(err)
	}
	_ = rows.Close()

	for _, ch := range res.Expired {
		if _, err := tx.Exec("DELETE FROM subscriptions WHERE sender=? AND channel=?", as, ch); err != nil {
			return res, internal(err)
		}
		// The tag sets ride the tags/ row's cursor; without it they would
		// never deliver again, so they go with it. tags/ in Expired means
		// the tag subscriptions lapsed from inactivity, not that any one
		// set expired; the agent must re-subscribe with tags (or
		// re-register) to get them back.
		if ch == tagSource {
			if _, err := tx.Exec("DELETE FROM tag_subscriptions WHERE sender=?", as); err != nil {
				return res, internal(err)
			}
		}
	}
	for _, s := range subs {
		if _, err := tx.Exec("UPDATE subscriptions SET last_activity=? WHERE sender=? AND channel=?", now, as, s.channel); err != nil {
			return res, internal(err)
		}
	}

	if in.Ack != "" {
		// Ack only the rows that survived the readability filter above, one
		// by one: a batch token spans several channels, and a pending row
		// left over from when as could read a DM inbox (it was the TUI
		// observer and no longer is) must not advance just because it shares
		// the token. An unknown or already-applied token matches nothing.
		acked := false
		for i := range subs {
			if subs[i].pendingToken != in.Ack {
				continue
			}
			if _, err := tx.Exec("UPDATE subscriptions SET cursor_seq=pending_end_seq, pending_token='', pending_end_seq=0 WHERE sender=? AND channel=?", as, subs[i].channel); err != nil {
				return res, internal(err)
			}
			subs[i].cursor, subs[i].pendingToken, subs[i].pendingEnd = subs[i].pendingEnd, "", 0
			acked = true
		}
		res.AckIgnored = !acked
	}

	// Gaps: cursor below the channel's retention boundary. Resume from the
	// oldest survivor and drop a now-unreachable pending batch for that channel.
	gapsDeferred := false
	// A subscription whose channel no longer exists (dropped by a reaper that
	// predates the orphan sweep, or by any future path that misses it) is
	// meaningless: delete it here rather than fail every receive forever.
	kept := subs[:0]
	for _, s := range subs {
		if s.tags {
			kept = append(kept, s)
			continue
		}
		var n int
		if err := tx.QueryRow("SELECT count(*) FROM channels WHERE name=?", s.channel).Scan(&n); err != nil {
			return res, internal(err)
		}
		if n == 0 {
			if _, err := tx.Exec("DELETE FROM subscriptions WHERE sender=? AND channel=?", as, s.channel); err != nil {
				return res, internal(err)
			}
			continue
		}
		kept = append(kept, s)
	}
	subs = kept
	// ponytail: one SELECT per subscription here rather than a single
	// IN-list lookup; fine while a sender's subscription count is small
	// (typical: a handful of channels), batch it if that ever changes.
	for i := range subs {
		if subs[i].tags {
			continue
		}
		var evicted int64
		if err := tx.QueryRow("SELECT evicted_before_seq FROM channels WHERE name=?", subs[i].channel).Scan(&evicted); err != nil {
			return res, internal(err)
		}
		if subs[i].cursor < evicted-1 {
			// C2/C3: cap how many gaps get reported (and their cursors
			// advanced) per call; past the cap, leave the cursor where it
			// is so the gap surfaces again on a later call rather than
			// inflating this call's metadata. gapsDeferred then suppresses
			// ALL delivery below (C3): this subscription's survivors past
			// the gap must not be delivered (and its pending state must not
			// be touched) until its gap has actually been reported —
			// otherwise a later ack could advance past the gap unreported.
			if len(res.Gaps) >= maxNoticesPerReceive {
				gapsDeferred = true
				continue
			}
			res.Gaps = append(res.Gaps, Gap{Channel: subs[i].channel, From: subs[i].cursor + 1, To: evicted - 1})
			subs[i].cursor = evicted - 1
			if _, err := tx.Exec("UPDATE subscriptions SET cursor_seq=? WHERE sender=? AND channel=?", subs[i].cursor, as, subs[i].channel); err != nil {
				return res, internal(err)
			}
			if subs[i].pendingToken != "" && subs[i].pendingEnd <= subs[i].cursor {
				subs[i].pendingToken, subs[i].pendingEnd = "", 0
				if _, err := tx.Exec("UPDATE subscriptions SET pending_token='', pending_end_seq=0 WHERE sender=? AND channel=?", as, subs[i].channel); err != nil {
					return res, internal(err)
				}
			}
		}
	}

	// The tag source's sets. A tags/ row with no sets left (a partial
	// cleanup) is inert this round.
	var sets []tagSet
	if slices.ContainsFunc(subs, func(s subRow) bool { return s.tags }) {
		if sets, err = b.tagSets(tx, as); err != nil {
			return res, err
		}
		if len(sets) == 0 {
			subs = slices.DeleteFunc(subs, func(s subRow) bool { return s.tags })
		}
	}
	// srcOf attributes a delivered message to its source row: its channel
	// when directly subscribed, else the tags/ row. Pending/ack bookkeeping
	// and matched_tags both key on it.
	direct := map[string]bool{}
	for _, s := range subs {
		if !s.tags {
			direct[s.channel] = true
		}
	}
	srcOf := func(m Message) string {
		if direct[m.Channel] {
			return m.Channel
		}
		return tagSource
	}
	attribute := func(msgs []Message) {
		for i := range msgs {
			if srcOf(msgs[i]) == tagSource {
				msgs[i].MatchedTags = matchedTags(sets, msgs[i])
			}
		}
	}

	// The notice must be known before the reserve computation below (C2), so
	// it's read here rather than after message selection as before.
	if err := tx.QueryRow("SELECT message FROM notices WHERE kind='capacity'").Scan(&res.Notice); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return res, internal(err)
	}

	var pending, inScope []subRow
	for _, s := range subs {
		if s.pendingToken != "" {
			pending = append(pending, s)
		}
		if inFilter(s.channel) {
			inScope = append(inScope, s)
		}
	}
	// ownClause excludes the sender's own messages unless includeOwn is set.
	ownClause := func(includeOwn bool) string {
		if includeOwn {
			return ""
		}
		return " AND sender<>?"
	}
	// srcCond is one source's clause: a channel row selects its channel
	// past its cursor; the tag row selects tag matches (tagCond) past the
	// shared cursor. bounded adds the pending batch's end.
	srcCond := func(s subRow, bounded bool) (string, []any) {
		q, a := "(channel=? AND seq>?", []any{s.channel, s.cursor}
		if s.tags {
			tq, ta := tagCond(as, s.cursor)
			q, a = "("+tq, ta
		}
		if bounded {
			return q + " AND seq<=?)", append(a, s.pendingEnd)
		}
		return q + ")", a
	}
	build := func(set []subRow, bounded bool, own string, limit bool) (string, []any) {
		var conds []string
		var a []any
		for _, s := range set {
			c, ca := srcCond(s, bounded)
			conds = append(conds, c)
			a = append(a, ca...)
		}
		q := "SELECT " + messageCols("messages") + " FROM messages WHERE (" + strings.Join(conds, " OR ") + ") AND tombstone=0" + own + " ORDER BY seq"
		if own != "" {
			a = append(a, as)
		}
		if limit {
			q += " LIMIT ?"
			a = append(a, in.Count)
		}
		return q, a
	}
	ownNew := ownClause(in.IncludeOwn)

	// reserve returns the exact serialized size of the result this branch
	// will return, with Messages cleared, so message selection can be
	// trimmed against limit-reserve (C2): gaps, expired-channel names, the
	// notice, and batch/instruction are all variable length and a fixed
	// guess can under-reserve for them (e.g. many idle/evicted
	// subscriptions in one call).
	reserve := func(batch, instruction string, redelivered bool) int {
		r := res
		r.Messages = nil
		r.Batch = batch
		r.Instruction = instruction
		r.Redelivered = redelivered
		return marshalLen(r)
	}

	switch {
	case gapsDeferred:
		// C3: at least one gap notice couldn't be reported this call, so no
		// message delivery or pending-batch write can safely happen this
		// round either — see the comment on gapsDeferred above.
		res.Instruction = "Some gap notices exceeded this call's limit; call receive again to see the rest before message delivery resumes."
	case len(pending) > 0:
		// The redelivery token already exists at its final length, so no
		// placeholder is needed for it, unlike the new-selection case below.
		batch := pending[0].pendingToken
		instruction := fmt.Sprintf("This batch was delivered before and not acknowledged. Pass ack=%q on your next receive to advance past it.", batch)
		limit := redeliveryHardCeilingBytes - reserve(batch, instruction, true)
		if limit <= 0 {
			// C2: the reserve alone exceeds the hard ceiling (e.g. a huge
			// batch of gaps/expired channels). Return metadata only, leaving
			// the pending batch untouched for a later poll, rather than fail.
			break
		}
		// Replay the ORIGINAL include_own the batch was created with, decoded
		// from the shared token (all channels in one pending batch always
		// share one token), not whatever this call's in.IncludeOwn happens to
		// be: the caller cannot change what a batch already means.
		q, a := build(pending, true, ownClause(tokenIncludesOwn(batch)), false)
		msgs, err := queryMessages(tx, q, a)
		if err != nil {
			return res, err
		}
		res.Messages = trimToBytes(msgs, envelopeBytes, limit)
		attribute(res.Messages)
		res.Batch = batch
		res.Redelivered = true
		res.Instruction = instruction
		// Never let an ack of this token skip anything not actually shown here:
		// re-stamp each channel's pending_end_seq to the highest seq actually
		// redelivered (falling back to its cursor, i.e. nothing new, if this
		// round shows it none at all), whether that's lower than before because
		// the byte ceiling cut the tail or because a message in range was
		// tombstoned (superseded) since the original delivery.
		shown := map[string]int64{}
		for _, m := range res.Messages {
			shown[srcOf(m)] = m.Seq
		}
		for _, s := range pending {
			newEnd := shown[s.channel]
			if newEnd == 0 {
				newEnd = s.cursor
			}
			if newEnd != s.pendingEnd {
				if _, err := tx.Exec("UPDATE subscriptions SET pending_end_seq=? WHERE sender=? AND channel=?", newEnd, as, s.channel); err != nil {
					return res, internal(err)
				}
			}
		}
	case len(inScope) > 0:
		// The real token doesn't exist yet (only generated below, once we
		// know at least one message will be delivered), so reserve against a
		// max-length placeholder of the same shape.
		placeholderBatch := strings.Repeat("x", maxBatchTokenLen)
		instruction := fmt.Sprintf("Pass ack=%q on your next receive to acknowledge this batch.", placeholderBatch)
		limit := min(b.cfg.ResultDefaultKiB*1024, trimHardCeilingBytes) - reserve(placeholderBatch, instruction, false)
		if limit <= 0 {
			// C2: as above, return metadata only rather than fail.
			break
		}
		q, a := build(inScope, false, ownNew, true)
		msgs, err := queryMessages(tx, q, a)
		if err != nil {
			return res, err
		}
		res.Messages = trimToBytes(msgs, envelopeBytes, limit)
		attribute(res.Messages)
		if len(res.Messages) > 0 {
			tok, err := makeBatchToken(in.IncludeOwn)
			if err != nil {
				return res, internal(err)
			}
			res.Batch = tok
			ends := map[string]int64{}
			for _, m := range res.Messages {
				ends[srcOf(m)] = m.Seq
			}
			for ch, end := range ends {
				if _, err := tx.Exec("UPDATE subscriptions SET pending_token=?, pending_end_seq=? WHERE sender=? AND channel=?", res.Batch, end, as, ch); err != nil {
					return res, internal(err)
				}
			}
			res.Instruction = fmt.Sprintf("Pass ack=%q on your next receive to acknowledge this batch.", res.Batch)
		}
	}

	// Hard-cap safety net (C2): by construction this can never fire.
	// Expired/Gaps are bounded to maxNoticesPerReceive each (~128-byte
	// channel names, per validateName), and every branch above trims
	// messages against limit = (4 MiB or result_default_kib) - the exact
	// reserve for everything else in res, so the largest single legal
	// envelope (max_message_kib ≤ 1024 KiB, enforced by config validation)
	// always has room. If some future change breaks one of those
	// invariants, fail loudly rather than ship a result over the ceiling.
	if n := marshalLen(res); n > trimHardCeilingBytes {
		return res, internal(fmt.Errorf("serialized receive result of %d bytes exceeds the %d byte hard ceiling", n, trimHardCeilingBytes))
	}

	if err := tx.Commit(); err != nil {
		return res, internal(err)
	}
	return res, nil
}

type querier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

func queryMessages(tx querier, q string, args []any) ([]Message, error) {
	rows, err := tx.Query(q, args...)
	if err != nil {
		return nil, internal(err)
	}
	defer func() { _ = rows.Close() }()
	msgs, err := scanMessages(rows)
	return msgs, internal(err)
}
