package bus

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/ericfitz/agentbus/internal/procs"
)

var (
	// ErrHarnessMismatch is what a guarded wait returns when its identity's
	// session row belongs to a different known harness process than the
	// wait's own (a wrapper such as bwrap or op run sits between them): the
	// caller exits 3 and prints one stderr line.
	ErrHarnessMismatch = errors.New("session belongs to another harness process")
	// ErrSessionMissing is what a guarded wait returns when its identity has
	// no live session row on two consecutive polls: the caller prints a wake
	// line and exits 0, so the agent calls receive (which restores a lapsed
	// row) and re-arms.
	ErrSessionMissing = errors.New("no live session")
	// ErrUpgradeInProgress is what a wait made with GuardUpgrade returns when
	// a coordinated upgrade has reached final for its identity and nothing is
	// left to deliver: the caller exits 5 so the agent restarts.
	ErrUpgradeInProgress = errors.New("agentbus upgrade in progress")
)

// GuardUpgrade makes every later Wait and WaitAbove on b return
// ErrUpgradeInProgress on a pass that found no message to return, when a
// drain has a final_at, no live row named by the top segment of the waiting
// identity was registered after final_at, and either the phase is final or
// that name is a participant and this process opened at or before final_at
// (a process started after a completed drain is never stopped by it). Call it before the wait starts.
func (b *Bus) GuardUpgrade() {
	b.guardMu.Lock()
	defer b.guardMu.Unlock()
	b.upgradeGuard = true
}

// upgradeStop is the GuardUpgrade check: true ends the wait. It advances the
// drain, and fails open: a read error never ends a wait.
func (b *Bus) upgradeStop(as string) bool {
	b.guardMu.Lock()
	guarded := b.upgradeGuard
	b.guardMu.Unlock()
	if !guarded {
		return false
	}
	r, err := b.advanceDrain()
	if err != nil || r.finalAt == 0 {
		return false
	}
	top, _, _ := strings.Cut(as, "/")
	live, err := b.liveRows(b.db)
	if err != nil {
		return false
	}
	if at, ok := live[top]; ok && at > r.finalAt {
		return false // this name has registered again, from a new process
	}
	if r.phase == DrainFinal {
		return true
	}
	if b.openedAt > r.finalAt {
		return false // a process that opened after the flip is not one the drain stops
	}
	ok, err := isParticipant(b.db, top)
	return err == nil && ok
}

// DrainSilencesStop reports whether the Stop hook must print nothing for as:
// the phase is final; or it is draining and the top segment of as is a
// participant that has replied ready; or a drain has a final_at and the live
// row of as was registered at or before it (an old row).
func (b *Bus) DrainSilencesStop(as string) bool {
	r, err := b.advanceDrain()
	if err != nil {
		return false
	}
	if r.phase == DrainFinal {
		return true
	}
	if r.phase == DrainDraining {
		top, _, _ := strings.Cut(as, "/")
		var readyAt int64
		err := b.db.QueryRow("SELECT ready_at FROM upgrade_participants WHERE sender=?", top).Scan(&readyAt)
		return err == nil && readyAt > 0
	}
	if r.finalAt > 0 {
		live, err := b.liveRows(b.db)
		if err != nil {
			return false
		}
		at, ok := live[as]
		return ok && at <= r.finalAt
	}
	return false
}

// GuardWaits makes every later Wait and WaitAbove on b check the waiting
// identity's session row on each poll (spec section 3.6, orphaned waits).
// ErrHarnessMismatch: the row's harness and h are both known (Pid > 0) and
// differ. ErrSessionMissing: no live row on two consecutive polls with no
// message to return. Call it before the wait starts.
func (b *Bus) GuardWaits(h procs.Ref) {
	b.guardMu.Lock()
	defer b.guardMu.Unlock()
	b.guarded, b.guardHarness, b.guardMisses = true, h, 0
}

// guardPoll looks up as's session row after peek. missing is "no live row";
// err is ErrHarnessMismatch when another known harness holds the row. A failed
// lookup never ends a wait and resets the miss count. Unguarded: false, nil.
func (b *Bus) guardPoll(as string) (missing bool, err error) {
	b.guardMu.Lock()
	guarded, gh := b.guarded, b.guardHarness
	b.guardMu.Unlock()
	if !guarded {
		return false, nil
	}
	h, live, err := b.SessionHarness(as)
	if err != nil {
		b.guardMu.Lock()
		b.guardMisses = 0
		b.guardMu.Unlock()
		return false, nil
	}
	if !live {
		return true, nil
	}
	if h.Pid > 0 && gh.Pid > 0 && h != gh {
		return false, ErrHarnessMismatch
	}
	return false, nil
}

// guardMiss is called where the loop is about to sleep: a poll that found the
// row resets the count, and the second consecutive miss is ErrSessionMissing.
func (b *Bus) guardMiss(missing bool) error {
	b.guardMu.Lock()
	defer b.guardMu.Unlock()
	if !b.guarded {
		return nil
	}
	if !missing {
		b.guardMisses = 0
		return nil
	}
	b.guardMisses++
	if b.guardMisses >= 2 {
		b.guardMisses = 0
		return ErrSessionMissing
	}
	return nil
}

// Wait blocks until at least one undelivered message is available for as on
// its subscribed channels (all of them when channels is empty), then returns
// those messages. Messages already handed out in a pending (unacked) receive
// batch do not count: the agent has seen them, so they must not wake it
// again (ADR 0012). It is read-only: cursors, pending batches, activity, and
// sessions are untouched, so a following Receive returns the same messages.
// It does not require as to be registered by this process, only subscribed.
// match, when non-nil, decides which messages count; messages it rejects are
// skipped for the rest of the call, and the scan keeps walking past them
// (also with a tiny timeout) before it honors the deadline. timeout <= 0 waits
// forever. A timeout returns no messages and no error. Canceling ctx ends the wait early with
// ctx.Err(); messages already selected are still returned.
func (b *Bus) Wait(ctx context.Context, as string, channels []string, includeOwn bool, match func(Message) bool, timeout time.Duration) ([]Message, error) {
	if as == "" {
		return nil, errf("validation", false, "as is required")
	}
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	skipBelow := map[string]int64{} // channel or tags/ source -> highest seq already rejected by match
	for {
		// Read the drain before peeking: the flip to final commits the final
		// DMs and the phase together, so a stop seen here means the peek below
		// already sees the final DM (peeking first lost it to a flip in between).
		stop := b.upgradeStop(as)
		msgs, err := b.peek(as, channels, includeOwn, skipBelow, 0)
		if err != nil {
			return nil, err
		}
		if b.afterPeek != nil {
			b.afterPeek()
		}
		missing, err := b.guardPoll(as)
		if err != nil {
			return nil, err
		}
		var out []Message
		for _, m := range msgs {
			if match == nil || match(m) {
				out = append(out, m)
			} else {
				src := m.Channel // peek floors tag-delivered messages by the tag source row
				if len(m.MatchedTags) > 0 {
					src = tagSource
				}
				skipBelow[src] = max(skipBelow[src], m.Seq)
			}
		}
		if len(out) > 0 {
			return out, nil
		}
		if len(msgs) > 0 && ctx.Err() == nil {
			continue // everything rejected: look past it at once
		}
		if !deadline.IsZero() && time.Now().After(deadline) {
			return nil, nil
		}
		if err := b.restartRefusal(); err != nil {
			return nil, err
		}
		if stop {
			return nil, ErrUpgradeInProgress
		}
		if err := b.guardMiss(missing); err != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(WaitPollInterval):
		}
	}
}

// WaitAbove is Wait for a caller that keeps waiting (`agentbus watch`, ADR
// 0021). It blocks until a message with seq > floor that match accepts is
// undelivered for as, then returns the matching messages and the new floor:
// the highest seq examined, rejected messages included, so none is looked at
// again. A peek truncated at receive_max_count raises the floor only to the
// last seq it returned, so the messages past the cut are found next call.
// The single global floor relies on seq being assigned in commit order: a
// transaction that commits later never holds a lower seq than one already
// examined. That holds because the DSN sets _txlock=immediate, so every write
// transaction holds the write lock from BEGIN (SQLiteDSN;
// TestWriteTransactionsStartSerialized). Wake rules and read-only behavior are Wait's. Canceling ctx returns
// ctx.Err().
func (b *Bus) WaitAbove(ctx context.Context, as string, channels []string, includeOwn bool, match func(Message) bool, floor int64) ([]Message, int64, error) {
	if as == "" {
		return nil, floor, errf("validation", false, "as is required")
	}
	for {
		stop := b.upgradeStop(as) // before the peek, as in Wait
		msgs, err := b.peek(as, channels, includeOwn, nil, floor)
		if err != nil {
			return nil, floor, err
		}
		if b.afterPeek != nil {
			b.afterPeek()
		}
		missing, err := b.guardPoll(as)
		if err != nil {
			return nil, floor, err
		}
		var out []Message
		for _, m := range msgs {
			if match == nil || match(m) {
				out = append(out, m)
			}
		}
		if len(msgs) > 0 {
			floor = max(floor, msgs[len(msgs)-1].Seq) // peek orders by seq
		}
		if len(out) > 0 {
			return out, floor, nil
		}
		if len(msgs) > 0 {
			continue // everything rejected: look past it at once
		}
		if err := b.restartRefusal(); err != nil {
			return nil, floor, err
		}
		if stop {
			return nil, floor, ErrUpgradeInProgress
		}
		if err := b.guardMiss(missing); err != nil {
			return nil, floor, err
		}
		select {
		case <-ctx.Done():
			return nil, floor, ctx.Err()
		case <-time.After(WaitPollInterval):
		}
	}
}

// peek selects, without side effects, the messages as has not been handed
// yet: everything past each subscription's cursor and pending batch, the tag
// source (receive's tags/ row) included. skipBelow raises the floor per
// channel or tag source for messages a caller has already rejected; above
// raises it for every channel (0 for none).
func (b *Bus) peek(as string, channels []string, includeOwn bool, skipBelow map[string]int64, above int64) ([]Message, error) {
	rows, err := b.db.Query("SELECT s.channel, s.cursor_seq, s.pending_end_seq, coalesce((SELECT c.kind FROM channels c WHERE c.name=s.channel),'') FROM subscriptions s WHERE s.sender=? ORDER BY s.channel", as)
	if err != nil {
		return nil, internal(err)
	}
	type sub struct {
		channel string
		cursor  int64
		pending int64 // end of the unacked batch receive handed out; 0 when none
	}
	var subs []sub
	for rows.Next() {
		var s sub
		var kind string
		if err := rows.Scan(&s.channel, &s.cursor, &s.pending, &kind); err != nil {
			_ = rows.Close()
			return nil, internal(err)
		}
		// Same guard as receive's delivery loop: a leftover observer-only row
		// (or a CLI `agentbus wait` process, never an observer) must not peek
		// another identity's inbox.
		if !b.dmReadable(as, s.channel) || b.memoryKindHidden(as, s.channel, kind) {
			continue
		}
		if len(channels) > 0 && !contains(channels, s.channel) {
			continue
		}
		subs = append(subs, s)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, internal(err)
	}
	if err := rows.Close(); err != nil {
		return nil, internal(err)
	}
	var conds []string
	var args []any
	var sets []tagSet
	direct := map[string]bool{}
	for _, s := range subs {
		floor := max(s.cursor, s.pending, skipBelow[s.channel], above)
		if s.channel == tagSource {
			if sets, err = b.tagSets(b.db, as); err != nil {
				return nil, err
			}
			if len(sets) == 0 {
				continue
			}
			tq, ta := tagCond(as, floor)
			conds = append(conds, "("+tq+")")
			args = append(args, ta...)
			continue
		}
		direct[s.channel] = true
		conds = append(conds, "(channel=? AND seq>?)")
		args = append(args, s.channel, floor)
	}
	if len(conds) == 0 {
		return nil, errf("not_found", false, "%q has no matching subscriptions; register first", as)
	}
	q := "SELECT " + messageCols("messages") + " FROM messages WHERE (" + strings.Join(conds, " OR ") + ") AND tombstone=0"
	if !includeOwn {
		q += " AND sender<>?"
		args = append(args, as)
	}
	q += " ORDER BY seq LIMIT ?"
	args = append(args, b.cfg.ReceiveMaxCount)
	msgs, err := queryMessages(b.db, q, args)
	if err != nil {
		return nil, err
	}
	for i := range msgs {
		if !direct[msgs[i].Channel] {
			msgs[i].MatchedTags = matchedTags(sets, msgs[i])
		}
	}
	return msgs, nil
}

// UnreceivedPeerDMs is the number of messages on as's DM channel that as has
// not been handed and that neither as, the upgrade coordinator nor the lease
// or task notifier sent, capped at receive_max_count. The exclusions apply in the
// query, before the limit, so bus-sent DMs cannot push a peer DM out of the
// count. As has no subscription to the channel: 0. Read only.
func (b *Bus) UnreceivedPeerDMs(as string) (int, error) {
	ch := DMChannel(as)
	var floor int64
	err := b.db.QueryRow("SELECT max(cursor_seq, pending_end_seq) FROM subscriptions WHERE sender=? AND channel=?", as, ch).Scan(&floor)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, internal(err)
	}
	var n int
	err = b.db.QueryRow(`SELECT count(*) FROM (SELECT 1 FROM messages
		WHERE channel=? AND seq>? AND tombstone=0 AND sender<>? AND sender<>? AND sender<>? AND sender<>?
		ORDER BY seq LIMIT ?)`, ch, floor, as, CoordinatorName, LeaseSenderName, TaskSenderName, b.cfg.ReceiveMaxCount).Scan(&n)
	if err != nil {
		return 0, internal(err)
	}
	return n, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
