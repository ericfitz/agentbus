package bus

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"

	"github.com/ericfitz/agentbus/internal/procs"
)

// CoordinatorName is the identity a coordinated upgrade speaks as. It is
// reserved: no session may register it, as a name or as the top of a parent.
// Its messages are written by the bus itself, with no session row.
const CoordinatorName = "agentbus-upgrade"

// coordinatorContext is the context stamped on the coordinator's messages.
const coordinatorContext = "upgrade"

// DrainPhase is where a coordinated upgrade stands.
type DrainPhase string

const (
	DrainNone     DrainPhase = "none"
	DrainDraining DrainPhase = "draining"
	DrainFinal    DrainPhase = "final"
)

// maxReplyRunes bounds DrainParticipant.Reply.
const maxReplyRunes = 200

// DrainParticipant is one agent a drain waits on.
type DrainParticipant struct {
	Sender  string `json:"sender"`
	Ready   bool   `json:"ready"`
	ReadyAt int64  `json:"ready_at,omitempty"`
	Reply   string `json:"reply,omitempty"` // first line of the ready message, at most 200 runes, unsafe runes dropped
	Live    bool   `json:"live"`            // a live session row holds the name
	Old     bool   `json:"old"`             // that row was registered at or before FinalAt (false while FinalAt is 0)
}

// State is "ready" while draining for a participant that replied, else "gone"
// (not Live), else "pending". In any other phase it is "stopping" (Old), else
// "restarted" (Live), else "exited".
func (p DrainParticipant) State(phase DrainPhase) string {
	if phase == DrainDraining {
		switch {
		case p.Ready:
			return "ready"
		case !p.Live:
			return "gone"
		default:
			return "pending"
		}
	}
	switch {
	case p.Old:
		return "stopping"
	case p.Live:
		return "restarted"
	default:
		return "exited"
	}
}

// DrainStatus is the drain as a reader sees it. A completed drain is phase
// none with EndedAt set; a canceled one is phase none with FinalAt and
// EndedAt both 0 (CancelDrain never sets EndedAt).
type DrainStatus struct {
	ID           int64              `json:"id"` // 0: no drain has run
	Phase        DrainPhase         `json:"phase"`
	StartedAt    int64              `json:"started_at,omitempty"`
	DeadlineAt   int64              `json:"deadline_at,omitempty"`
	FinalAt      int64              `json:"final_at,omitempty"`
	EndedAt      int64              `json:"ended_at,omitempty"`
	StartedBuild string             `json:"started_build,omitempty"`
	Participants []DrainParticipant `json:"participants"`  // after a completed or canceled drain, still that drain's rows until the next start
	LiveSessions int                `json:"live_sessions"` // live session rows of any kind, the TUI's included
}

// drainRow is the upgrade_drain row.
type drainRow struct {
	id, startedAt, deadlineAt, finalAt, endedAt int64
	phase                                       DrainPhase
	build                                       string
}

// readDrainRow reads the drain row and counts the read in b.drainRowReads;
// a test reads the delta to pin how many drain-row reads one poll makes.
func (b *Bus) readDrainRow(q queryRower) (drainRow, error) {
	b.drainRowReads.Add(1)
	return scanDrainRow(q)
}

// scanDrainRow reads the drain row without counting it: for code that has no
// Bus (DrainControl) or that runs before the Bus is in use (Open's clamp).
func scanDrainRow(q queryRower) (drainRow, error) {
	var r drainRow
	var phase string
	err := q.QueryRow("SELECT drain_id, phase, started_at, deadline_at, final_at, ended_at, started_build FROM upgrade_drain WHERE id=1").
		Scan(&r.id, &phase, &r.startedAt, &r.deadlineAt, &r.finalAt, &r.endedAt, &r.build)
	if err != nil {
		return drainRow{}, internal(waitErr(err)) // a spent ctx is a give-up, like Begin and Query
	}
	if r.phase, err = parseDrainPhase(phase); err != nil {
		return drainRow{}, err
	}
	return r, nil
}

// parseDrainPhase rejects a phase this build does not know.
func parseDrainPhase(s string) (DrainPhase, error) {
	switch p := DrainPhase(s); p {
	case DrainNone, DrainDraining, DrainFinal:
		return p, nil
	}
	return "", internal(fmt.Errorf("unknown upgrade drain phase %q", s))
}

// Message texts. The two final DMs share their tail.
const (
	noticeSubject = "Agentbus upgrade: drain started"
	noticeContent = "Agentbus is shutting down for an upgrade. Every agent: reach a pause point, then reply to the direct message agentbus-upgrade sent you by sending to dm/agentbus-upgrade. A reply on general does not count. New sessions cannot register until the upgrade finishes."

	drainDMSubject = "Agentbus upgrade: pause and reply"

	finalDMSubject = "Agentbus upgrade: restart now"
	finalDMUnix    = "Agentbus is restarting now for the upgrade. Restart your session or reload the agentbus MCP server: in Claude Code, /mcp reconnect keeps the conversation, and --resume also keeps your name and inbox. Then register again with the same name and session_key. If you cannot do that yourself, tell the user. "
	finalDMWindows = "Your agentbus server is shutting down for the upgrade. Stop using agentbus and tell the user to install the new version; agentbus upgrade prints the install command once every old process has exited. Then reconnect or resume your session and register again with the same name and session_key. "
	finalDMTail    = "Do not start agentbus wait again until you have registered (a wait started before then may exit 5). If your agentbus tools already work (discover returns a result, not restart_required or a connection error), you have restarted since this was sent: ignore it."

	finishedSubject = "Agentbus upgrade finished"
	finishedContent = "The agentbus upgrade is over. Ignore the earlier drain message. If your agentbus tools do not work, restart your session or reconnect the agentbus server and register again with the same name and session_key."

	reminderSubject = "Agentbus upgrade: reminder, pause and reply"

	cancelSubject = "Agentbus upgrade canceled"
	cancelContent = "The agentbus upgrade was canceled. Carry on with your work and ignore the earlier drain message. If your agentbus server already stopped, reconnect it and register again."
)

// drainDMContent is the first direct message each participant gets. It does
// not tell the reader to ignore it: a participant that runs /clear or
// compacts during the drain registers again and must still reply.
func drainDMContent(minutes int) string {
	return fmt.Sprintf("Agentbus is shutting down for an upgrade. As soon as you can: finish or checkpoint your current step and write anything you need to keep (handoff, memory, task updates). If you run subagents, bring each one to a pause point and stop its agentbus use first. Then reply to this message: send to %s with reply_to set to this message's seq; any text is fine and the user sees it. After replying, make no agentbus calls except receive, and keep your background agentbus wait running: a final message will tell you when to restart. In %d minutes agentbus restarts whether or not you have replied.",
		DMChannel(CoordinatorName), minutes)
}

// reminderContent is the one reminder a pending participant gets at 75% of
// the drain: how long is left, what happens at the deadline and how to reply.
func reminderContent(left time.Duration) string {
	when := "under a minute"
	if left >= time.Minute {
		n := int((left + 30*time.Second) / time.Minute)
		when = fmt.Sprintf("%d minutes", n)
		if n == 1 {
			when = "1 minute"
		}
	}
	return fmt.Sprintf("Reminder: agentbus has not heard from you about the upgrade. About %s are left. At the deadline agentbus restarts and your agent is restarted whether or not you have replied. As soon as you can, reach a pause point and reply: send to %s with reply_to set to the earlier upgrade message's seq; any text is fine and the user sees it.",
		when, DMChannel(CoordinatorName))
}

// finalDMContent is the restart order, chosen by the flipping process's OS.
func finalDMContent(goos string) string {
	if goos == "windows" {
		return finalDMWindows + finalDMTail
	}
	return finalDMUnix + finalDMTail
}

var upgradeTags = []string{"maintenance", "upgrade"}

// coordinatorSend writes one coordinator message inside tx. It skips the
// inspection hook, rate limit, capacity check and receipt: the bus is the
// sender and there is no session.
func (b *Bus) coordinatorSend(tx *sql.Tx, channel, subject, content string, tags []string) (int64, error) {
	seq, err := b.insertMessage(tx, CoordinatorName, coordinatorContext, SendInput{
		Channel: channel, Subject: subject, Content: content, Tags: tags,
	}, "ordinary")
	if err != nil {
		return 0, internal(err)
	}
	return seq, nil
}

// ensureOrdinaryChannel creates the ordinary channel name inside tx if it is
// missing; an existing row is left alone.
func ensureOrdinaryChannel(tx *sql.Tx, name string) error {
	if _, err := tx.Exec("INSERT OR IGNORE INTO channels(name,kind,created_seq,evicted_before_seq) VALUES(?,'ordinary',(SELECT coalesce(max(seq),0) FROM messages),0)", name); err != nil {
		return internal(err)
	}
	return nil
}

// OpenedAt is the unix millisecond time this process opened the bus.
func (b *Bus) OpenedAt() int64 { return b.openedAt }

// DrainedErr reports whether a drain has reached final since this process
// opened the bus: this process is one the drain asked to stop. A read error
// is returned, never folded into false: a caller that read it as "not
// drained" would fail open (ADR 0037 ruling 20).
func (b *Bus) DrainedErr() (bool, error) {
	r, err := b.readDrainRow(b.db)
	if err != nil {
		return false, err
	}
	return r.finalAt > 0 && b.OpenedAt() <= r.finalAt, nil
}

// FinalExitGrace is how long after final_at a drained server stays up even
// if its final DM was never handed out.
var FinalExitGrace = 60 * time.Second

// DrainExit tells a drained MCP server whether it may exit. It advances the
// drain first, so the deadline forces final even when only MCP servers run.
// drained is false for a process the drain did not ask to stop. delivered is
// true when this process owns at least one participant row and, for every
// one it owns, the final DM has been handed out by receive: the dm/<sender>
// subscription's cursor or pending batch end is at or past a nonzero
// final_dm_seq. graceLeft is FinalExitGrace minus the time since final_at.
func (b *Bus) DrainExit() (drained, delivered bool, graceLeft time.Duration, err error) {
	r, err := b.advanceDrain()
	if err != nil {
		return false, false, 0, err
	}
	if err := b.recordDrainOwned(r.id, r.phase != DrainNone); err != nil {
		return false, false, 0, err
	}
	if r.finalAt == 0 || b.OpenedAt() > r.finalAt {
		return false, false, 0, nil
	}
	graceLeft = FinalExitGrace - time.Duration(b.nowMs()-r.finalAt)*time.Millisecond
	rows, err := b.db.Query(`SELECT p.final_dm_seq, coalesce(max(sub.cursor_seq, sub.pending_end_seq), 0)
FROM sessions s JOIN upgrade_participants p ON p.sender = s.sender
LEFT JOIN subscriptions sub ON sub.sender = s.sender AND sub.channel = 'dm/' || s.sender
WHERE s.owner = ?`, b.owner)
	if err != nil {
		return false, false, 0, internal(err)
	}
	defer func() { _ = rows.Close() }()
	owned := 0
	delivered = true
	for rows.Next() {
		var final, handed int64
		if err := rows.Scan(&final, &handed); err != nil {
			return false, false, 0, internal(err)
		}
		owned++
		if final == 0 || handed < final {
			delivered = false
		}
	}
	if err := rows.Err(); err != nil {
		return false, false, 0, internal(err)
	}
	// A recorded name whose row now belongs to another owner, registered
	// after final_at, has restarted elsewhere: nothing is left to deliver.
	// A name with no row keeps the full grace. Names this process still
	// owns were judged above.
	b.guardMu.Lock()
	names := make([]string, 0, len(b.drainOwned))
	for n := range b.drainOwned {
		names = append(names, n)
	}
	b.guardMu.Unlock()
	for _, n := range names {
		var owner string
		var regAt int64
		err := b.db.QueryRow("SELECT owner, registered_at FROM sessions WHERE sender=?", n).Scan(&owner, &regAt)
		if errors.Is(err, sql.ErrNoRows) {
			delivered = false
			continue
		}
		if err != nil {
			return false, false, 0, internal(err)
		}
		if owner == b.owner {
			continue
		}
		owned++
		if regAt <= r.finalAt {
			delivered = false
		}
	}
	return true, owned > 0 && delivered, graceLeft, nil
}

// recordDrainOwned keeps the participant names whose rows this process owns
// (when record is set), so DrainExit can tell a restarted session from a
// vanished one. The query runs first; then one guardMu section empties the
// recorded names when id is not the drain they were recorded in and adds the
// new ones.
func (b *Bus) recordDrainOwned(id int64, record bool) error {
	var names []string
	if record {
		rows, err := b.db.Query("SELECT s.sender FROM sessions s JOIN upgrade_participants p ON p.sender = s.sender WHERE s.owner = ?", b.owner)
		if err != nil {
			return internal(err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				return internal(err)
			}
			names = append(names, n)
		}
		if err := rows.Err(); err != nil {
			return internal(err)
		}
	}
	b.guardMu.Lock()
	defer b.guardMu.Unlock()
	if b.drainOwnedID != id {
		b.drainOwnedID = id
		b.drainOwned = nil
	}
	if b.drainOwned == nil && len(names) > 0 {
		b.drainOwned = map[string]struct{}{}
	}
	for _, n := range names {
		b.drainOwned[n] = struct{}{}
	}
	return nil
}

// DrainStatus advances the drain when a transition is due, then reports it.
// It needs no registration. A completed drain is phase none with EndedAt set;
// a canceled one is phase none with FinalAt and EndedAt 0. After either,
// Participants still lists that drain's rows until the next start.
func (b *Bus) DrainStatus() (DrainStatus, error) {
	if _, err := b.advanceDrain(); err != nil {
		return DrainStatus{}, err
	}
	return b.readDrainStatus()
}

type partRow struct {
	sender  string
	readyAt int64
	reply   string
}

// readParticipants reads every upgrade_participants row; the control path
// shares it, so it takes only the querier.
func readParticipants(q querier) ([]partRow, error) {
	rows, err := q.Query("SELECT sender, ready_at, ready_text FROM upgrade_participants ORDER BY sender")
	if err != nil {
		return nil, internal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []partRow
	for rows.Next() {
		var p partRow
		if err := rows.Scan(&p.sender, &p.readyAt, &p.reply); err != nil {
			return nil, internal(err)
		}
		out = append(out, p)
	}
	return out, internal(rows.Err())
}

// liveRows maps every live session row's sender to its registered_at.
func (b *Bus) liveRows(q dbOrTx) (map[string]int64, error) {
	cutoff, err := b.liveCutoff(q)
	if err != nil {
		return nil, err
	}
	rows, err := q.Query("SELECT sender, registered_at FROM sessions WHERE heartbeat >= ?", cutoff)
	if err != nil {
		return nil, internal(err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]int64{}
	for rows.Next() {
		var s string
		var at int64
		if err := rows.Scan(&s, &at); err != nil {
			return nil, internal(err)
		}
		out[s] = at
	}
	return out, internal(rows.Err())
}

// readDrainStatus reads one drain. It reads the row, the participants and
// the live rows with no transaction, then reads the row again: if the drain
// id, phase or final_at moved, the three reads straddled a transition and it
// starts over, at most three times. It is best effort: after three straddled
// passes the last, possibly mixed, result is returned.
func (b *Bus) readDrainStatus() (DrainStatus, error) {
	var st DrainStatus
	for range 3 {
		r, err := b.readDrainRow(b.db)
		if err != nil {
			return DrainStatus{}, err
		}
		parts, err := readParticipants(b.db)
		if err != nil {
			return DrainStatus{}, err
		}
		live, err := b.liveRows(b.db)
		if err != nil {
			return DrainStatus{}, err
		}
		if b.afterDrainStatusRead != nil {
			b.afterDrainStatusRead()
		}
		st = DrainStatus{
			ID: r.id, Phase: r.phase, StartedAt: r.startedAt, DeadlineAt: r.deadlineAt,
			FinalAt: r.finalAt, EndedAt: r.endedAt, StartedBuild: r.build,
			Participants: []DrainParticipant{}, LiveSessions: len(live),
		}
		for _, p := range parts {
			at, isLive := live[p.sender]
			st.Participants = append(st.Participants, DrainParticipant{
				Sender: p.sender, Ready: p.readyAt > 0, ReadyAt: p.readyAt, Reply: p.reply,
				Live: isLive, Old: isLive && r.finalAt > 0 && at <= r.finalAt,
			})
		}
		again, err := b.readDrainRow(b.db)
		if err != nil {
			return DrainStatus{}, err
		}
		if again.id == r.id && again.phase == r.phase && again.finalAt == r.finalAt {
			break
		}
	}
	return st, nil
}

// advanceDrain applies every transition that is due and returns the drain row
// it ended on, so a caller needs no read of its own. It reads without a
// transaction (every Begin takes the write lock) and opens one only when a
// transition is due; a transition another process makes first is a no-op.
// Once the drain is not yet due and past three quarters of its time it also
// sends the reminder DM to pending participants; that takes no transaction
// unless a reminder is owed, and its failure is not an error (the next check
// retries it).
func (b *Bus) advanceDrain() (drainRow, error) {
	// Each pass either moves the phase on or returns; the bound only guards
	// against a bug looping forever.
	var r drainRow
	var err error
	for range 4 {
		r, err = b.readDrainRow(b.db)
		if err != nil {
			return drainRow{}, err
		}
		switch r.phase {
		case DrainDraining:
			due := b.nowMs() >= r.deadlineAt
			var st DrainStatus
			if !due {
				var err error
				st, err = b.readDrainStatus()
				if err != nil {
					return drainRow{}, err
				}
				due = true
				for _, p := range st.Participants {
					if p.State(DrainDraining) == "pending" {
						due = false
						break
					}
				}
			}
			if !due {
				if b.nowMs() >= r.startedAt+3*(r.deadlineAt-r.startedAt)/4 {
					// Optional: it waits briefly for the write lock on its own
					// view, so a held lock neither fails the caller nor spends
					// its context before the caller's own reads.
					ctx, cancel := context.WithTimeout(b.db.ctx, reminderLockWait)
					_ = b.WithContext(ctx).remindPending(r, st.Participants)
					cancel()
				}
				return r, nil
			}
			if err := b.flipFinal(r.id); err != nil {
				return drainRow{}, err
			}
		case DrainFinal:
			st, err := b.readDrainStatus()
			if err != nil {
				return drainRow{}, err
			}
			for _, p := range st.Participants {
				if p.Old {
					return r, nil
				}
			}
			if err := b.endFinal(r.id); err != nil {
				return drainRow{}, err
			}
		default:
			return r, nil
		}
	}
	// The last pass made a transition: report the row it left.
	return b.readDrainRow(b.db)
}

// reminderOwed reports whether sender is still waiting to reply (a participant
// row with no ready_at) and its DM channel holds no reminder newer than its
// first drain DM. Comparing against drain_dm_seq keeps it once per drain with
// no schema change, and an evicted first DM leaves the reminder owed once.
func reminderOwed(q queryRower, sender string) (bool, error) {
	var owed bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM upgrade_participants p WHERE p.sender=? AND p.ready_at=0
  AND NOT EXISTS(SELECT 1 FROM messages m WHERE m.channel=? AND m.sender=? AND m.subject=? AND m.seq > p.drain_dm_seq))`,
		sender, DMChannel(sender), CoordinatorName, reminderSubject).Scan(&owed)
	return owed, internal(err)
}

// reminderLockWait bounds how long a reminder waits for the write lock.
// shortcut: 50 ms, a busy writer skips the reminder until the next check;
// raise it only if reminders are seen to go missing under load.
const reminderLockWait = 50 * time.Millisecond

// remindPending sends the 75% reminder DM to each pending participant that has
// not had it. advanceDrain runs on every wait poll in every process, so it
// reads first and begins a transaction only when a reminder is owed; the
// transaction re-checks the drain and each participant under the write lock.
func (b *Bus) remindPending(r drainRow, parts []DrainParticipant) error {
	var todo []string
	for _, p := range parts {
		if p.State(DrainDraining) != "pending" {
			continue
		}
		owed, err := reminderOwed(b.db, p.Sender)
		if err != nil {
			return err
		}
		if owed {
			todo = append(todo, p.Sender)
		}
	}
	if len(todo) == 0 {
		return nil
	}
	tx, err := b.db.Begin()
	if err != nil {
		return internal(err)
	}
	defer func() { _ = tx.Rollback() }()
	cur, err := scanDrainRow(tx)
	if err != nil {
		return err
	}
	if cur.id != r.id || cur.phase != DrainDraining || b.nowMs() >= cur.deadlineAt {
		return nil
	}
	content := reminderContent(time.Duration(cur.deadlineAt-b.nowMs()) * time.Millisecond)
	sent := false
	for _, s := range todo {
		owed, err := reminderOwed(tx, s)
		if err != nil {
			return err
		}
		if !owed {
			continue
		}
		if _, err := b.coordinatorSend(tx, DMChannel(s), reminderSubject, content, upgradeTags); err != nil {
			return err
		}
		sent = true
	}
	if !sent {
		return nil
	}
	return internal(tx.Commit())
}

// flipFinal moves draining to final for drain id. The one caller whose update
// affects a row sends the final DMs, in the same transaction.
func (b *Bus) flipFinal(id int64) error {
	tx, err := b.db.Begin()
	if err != nil {
		return internal(err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec("UPDATE upgrade_drain SET phase='final', final_at=max(?, started_at) WHERE id=1 AND phase='draining' AND drain_id=?", b.nowMs(), id)
	if err != nil {
		return internal(err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return internal(err)
	} else if n == 0 {
		return nil
	}
	parts, err := b.readParticipantsTx(tx)
	if err != nil {
		return err
	}
	// Every participant gets the order, live row or not: one that left during
	// the drain reads it when it returns.
	content := finalDMContent(runtime.GOOS)
	for _, p := range parts {
		seq, err := b.coordinatorSend(tx, DMChannel(p), finalDMSubject, content, []string{"maintenance", "upgrade", "needs-human"})
		if err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE upgrade_participants SET final_dm_seq=? WHERE sender=?", seq, p); err != nil {
			return internal(err)
		}
	}
	return internal(tx.Commit())
}

func (b *Bus) readParticipantsTx(tx *sql.Tx) ([]string, error) {
	rows, err := readParticipants(tx)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.sender
	}
	return out, nil
}

// endFinal returns final to none once no old participant row remains.
// The caller whose update affects the row posts the closing line on general,
// so an agent that reads the stale drain notice later is released.
func (b *Bus) endFinal(id int64) error {
	tx, err := b.db.Begin()
	if err != nil {
		return internal(err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec("UPDATE upgrade_drain SET phase='none', ended_at=? WHERE id=1 AND phase='final' AND drain_id=?", b.nowMs(), id)
	if err != nil {
		return internal(err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return internal(err)
	} else if n == 0 {
		return nil
	}
	if _, err := b.coordinatorSend(tx, "general", finishedSubject, finishedContent, upgradeTags); err != nil {
		return err
	}
	parts, err := b.readParticipantsTx(tx)
	if err != nil {
		return err
	}
	for _, p := range parts {
		if _, err := b.coordinatorSend(tx, DMChannel(p), finishedSubject, finishedContent, upgradeTags); err != nil {
			return err
		}
	}
	return internal(tx.Commit())
}

// StartDrain starts a drain for build, or attaches to the one running
// (started is false). Two callers at once: one starts, one attaches.
func (b *Bus) StartDrain(build string) (DrainStatus, bool, error) {
	started, err := b.startDrain(build)
	if err != nil {
		return DrainStatus{}, false, err
	}
	st, err := b.trailingDrainStatus()
	return st, started, err
}

// trailingDrainStatus is the status read that follows a committed drain
// transaction. It runs on Background: the commit landed, so a deadline that
// ends the view's wait here must not turn a drain that started (or was
// canceled, or forced) into a reported failure. Every step is idempotent, so
// a Background read is safe to wait out.
func (b *Bus) trailingDrainStatus() (DrainStatus, error) {
	return b.background().DrainStatus()
}

func (b *Bus) startDrain(build string) (bool, error) {
	// A leftover final drain whose old processes are gone completes first, so
	// this call can start the next one.
	if _, err := b.advanceDrain(); err != nil {
		return false, err
	}
	tx, err := b.db.Begin()
	if err != nil {
		return false, internal(err)
	}
	defer func() { _ = tx.Rollback() }()
	// The drain clock is monotonic across drains (ADR 0037 ruling 3): a
	// process or row clamped to the previous final_at+1 must not outlast the
	// next flip, so this drain starts no earlier than that, and flipFinal
	// sets final_at no earlier than started_at. A canceled drain folds its
	// final_at into started_at, so started_at+1 carries the floor too.
	prev, err := b.readDrainRow(tx)
	if err != nil {
		return false, err
	}
	now := max(b.nowMs(), prev.finalAt+1, prev.startedAt+1)
	minutes := b.cfg.UpgradeDrainMinutes
	res, err := tx.Exec(`INSERT INTO upgrade_drain(id, drain_id, phase, started_at, deadline_at, final_at, ended_at, started_build)
VALUES (1, 1, 'draining', ?, ?, 0, 0, ?)
ON CONFLICT(id) DO UPDATE SET drain_id = drain_id + 1, phase = 'draining', started_at = excluded.started_at,
  deadline_at = excluded.deadline_at, final_at = 0, ended_at = 0, started_build = excluded.started_build
WHERE upgrade_drain.phase = 'none'`, now, now+int64(minutes)*int64(time.Minute/time.Millisecond), build)
	if err != nil {
		return false, internal(err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return false, internal(err)
	} else if n == 0 {
		return false, nil
	}
	cutoff, err := b.liveCutoff(tx)
	if err != nil {
		return false, err
	}
	rows, err := tx.Query("SELECT sender FROM sessions WHERE heartbeat >= ? AND instr(sender, '/') = 0 AND context <> ? ORDER BY sender", cutoff, TUIContext)
	if err != nil {
		return false, internal(err)
	}
	var senders []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			_ = rows.Close()
			return false, internal(err)
		}
		senders = append(senders, s)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, internal(err)
	}
	_ = rows.Close()
	if _, err := tx.Exec("DELETE FROM upgrade_participants"); err != nil {
		return false, internal(err)
	}
	if err := ensureOrdinaryChannel(tx, DMChannel(CoordinatorName)); err != nil {
		return false, err
	}
	if _, err := b.coordinatorSend(tx, "general", noticeSubject, noticeContent, upgradeTags); err != nil {
		return false, err
	}
	dm := drainDMContent(minutes)
	for _, s := range senders {
		seq, err := b.coordinatorSend(tx, DMChannel(s), drainDMSubject, dm, upgradeTags)
		if err != nil {
			return false, err
		}
		if _, err := tx.Exec("INSERT INTO upgrade_participants(sender, drain_dm_seq) VALUES(?,?)", s, seq); err != nil {
			return false, internal(err)
		}
	}
	return true, internal(tx.Commit())
}

// ForceDrain ends the wait now: draining becomes final. It is a validation
// error when no drain is running and changes nothing in final.
func (b *Bus) ForceDrain() (DrainStatus, error) {
	r, err := b.advanceDrain()
	if err != nil {
		return DrainStatus{}, err
	}
	switch r.phase {
	case DrainNone:
		return DrainStatus{}, errf("validation", false, "no upgrade drain is running")
	case DrainDraining:
		if err := b.flipFinal(r.id); err != nil {
			return DrainStatus{}, err
		}
	case DrainFinal:
		// already final: nothing to flip
	}
	return b.trailingDrainStatus()
}

// CancelDrain returns any phase to none and clears FinalAt, so no process
// counts as drained. The cleared final_at is folded into started_at first, so
// the drain clock stays monotonic. A notice goes to general and a DM to every
// participant, live or not: one that left during the drain reads it when it
// returns.
func (b *Bus) CancelDrain() (st DrainStatus, canceled bool, err error) {
	canceled, err = b.cancelDrain()
	if err != nil {
		return DrainStatus{}, false, err
	}
	st, err = b.trailingDrainStatus()
	return st, canceled, err
}

func (b *Bus) cancelDrain() (bool, error) {
	tx, err := b.db.Begin()
	if err != nil {
		return false, internal(err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec("UPDATE upgrade_drain SET phase='none', started_at=max(started_at, final_at), final_at=0 WHERE id=1 AND phase <> 'none'")
	if err != nil {
		return false, internal(err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return false, internal(err)
	} else if n == 0 {
		return false, nil
	}
	parts, err := b.readParticipantsTx(tx)
	if err != nil {
		return false, err
	}
	if _, err := b.coordinatorSend(tx, "general", cancelSubject, cancelContent, upgradeTags); err != nil {
		return false, err
	}
	for _, p := range parts {
		if _, err := b.coordinatorSend(tx, DMChannel(p), cancelSubject, cancelContent, upgradeTags); err != nil {
			return false, err
		}
	}
	return true, internal(tx.Commit())
}

// noteDrainReply marks a participant ready when it sends to the coordinator's
// inbox while the drain is draining. The first send wins; a send after final,
// a second send and a send by a non-participant change nothing. It runs in
// Send's transaction, after the message is stored.
func (b *Bus) noteDrainReply(tx *sql.Tx, as string, in SendInput, seq int64) error {
	if in.Channel != DMChannel(CoordinatorName) {
		return nil
	}
	_, err := tx.Exec("UPDATE upgrade_participants SET ready_at=?, ready_seq=?, ready_text=? WHERE sender=? AND ready_at=0 AND (SELECT phase FROM upgrade_drain WHERE id=1)='draining'",
		b.nowMs(), seq, replyLine(in.Content), as)
	return internal(err)
}

// replyLine is the first non-blank line of s, unsafe runes dropped, at most
// maxReplyRunes runes.
func replyLine(s string) string {
	s = strings.TrimSpace(strings.ToValidUTF8(s, ""))
	line, _, _ := strings.Cut(s, "\n")
	line = strings.Map(func(r rune) rune {
		if unsafeLineRune(r) {
			return -1
		}
		return r
	}, line)
	if rs := []rune(line); len(rs) > maxReplyRunes {
		line = string(rs[:maxReplyRunes])
	}
	return strings.TrimSpace(line)
}

// upgradeRefusal is the register refusal during a drain.
func upgradeRefusal(phase DrainPhase) error {
	return errf("upgrade_in_progress", true, "agentbus is upgrading (phase %s): new sessions cannot register until it finishes. Tell the user. \"agentbus upgrade --status\" shows progress; register again when it reports no drain.", phase)
}

// participantForKey is the one key-to-participant predicate: the participant
// a conversation's session key names, through its live top-level row (live
// true) or else through session_bindings. found is false when neither names
// a participant.
func (b *Bus) participantForKey(q dbOrTx, key string) (sender string, live, found bool, err error) {
	if key == "" {
		return "", false, false, nil
	}
	cutoff, err := b.liveCutoff(q)
	if err != nil {
		return "", false, false, err
	}
	var l int
	err = q.QueryRow(`SELECT sender, live FROM (
  SELECT s.sender AS sender, 1 AS live FROM sessions s JOIN upgrade_participants p ON p.sender=s.sender
    WHERE s.session_key=? AND instr(s.sender,'/')=0 AND s.heartbeat >= ?
  UNION ALL
  SELECT sb.sender, 0 FROM session_bindings sb JOIN upgrade_participants p ON p.sender=sb.sender
    WHERE sb.session_key=?) ORDER BY live DESC LIMIT 1`, key, cutoff, key).Scan(&sender, &l)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, false, nil
	}
	if err != nil {
		return "", false, false, internal(err)
	}
	return sender, l == 1, true, nil
}

// isParticipant reports whether sender is in the drain's participant set.
func isParticipant(q queryRower, sender string) (bool, error) {
	var n int
	if err := q.QueryRow("SELECT count(*) FROM upgrade_participants WHERE sender=?", sender).Scan(&n); err != nil {
		return false, internal(err)
	}
	return n > 0, nil
}

// drainGate refuses a register that a drain does not admit (phases draining
// and final). Called inside RegisterSession's transaction, after the stale
// rows are deleted and before anything is written, so a refusal leaves the
// handoff, bindings and rows untouched.
func (b *Bus) drainGate(tx *sql.Tx, o RegisterOptions, keyed bool) error {
	r, err := b.readDrainRow(tx)
	if err != nil {
		return err
	}
	if r.phase == DrainNone || o.Context == TUIContext {
		return nil
	}
	refuse := upgradeRefusal(r.phase)
	if o.Parent != "" {
		top, _, _ := strings.Cut(o.Parent, "/")
		ok, err := isParticipant(tx, top)
		if err != nil {
			return err
		}
		if !ok {
			return refuse
		}
		return nil
	}
	if keyed {
		sender, live, found, err := b.participantForKey(tx, o.SessionKey)
		if err != nil {
			return err
		}
		if found {
			// A register under another name would mint a name outside the
			// participant set; a live row's own rename is refused likewise.
			if o.Name != sender && (o.Rename || !live) {
				return refuse
			}
			if !live {
				// registerKeyed walks to a free name when sender is taken, which
				// would mint a non-participant; it adopts only this process's
				// own keyless row.
				var owner, k, ctx string
				err := tx.QueryRow("SELECT owner, session_key, context FROM sessions WHERE sender=?", sender).Scan(&owner, &k, &ctx)
				if err == nil && (owner != b.owner || k != "" || ctx == TUIContext) {
					return refuse
				}
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return internal(err)
				}
				// registerKeyed takes case 4 here too (no row holds the key) and
				// rekeys this process's newest row, which must be a participant.
				if o.Clear || o.ClearOnNewKey {
					ok, err := b.clearPredecessorIsParticipant(tx, o)
					if err != nil {
						return err
					}
					if !ok {
						return refuse
					}
				}
			}
			return nil
		}
		if !o.Clear && !o.ClearOnNewKey {
			return refuse
		}
		ok, err := b.clearPredecessorIsParticipant(tx, o)
		if err != nil {
			return err
		}
		if !ok {
			return refuse
		}
		return nil
	}
	// Keyless: this process already owns the row named Name, and it is in P.
	var n int
	if err := tx.QueryRow("SELECT count(*) FROM sessions s JOIN upgrade_participants p ON p.sender=s.sender WHERE s.sender=? AND s.owner=? AND instr(s.sender,'/')=0", o.Name, b.owner).Scan(&n); err != nil {
		return internal(err)
	}
	if n > 0 {
		return nil
	}
	if r.phase != DrainFinal {
		return refuse
	}
	// Phase final: a participant restarted in a new process (a harness with
	// no session hook) is admitted once no session row holds its name. While
	// the old row lives under another owner the register would walk to name2,
	// a non-participant, so the refusal stays.
	ok, err := isParticipant(tx, o.Name)
	if err != nil {
		return err
	}
	if !ok {
		return refuse
	}
	var rows int
	if err := tx.QueryRow("SELECT (SELECT count(*) FROM sessions WHERE sender=?) + (SELECT count(*) FROM session_bindings WHERE sender=?)", o.Name, o.Name).Scan(&rows); err != nil {
		return internal(err)
	}
	// A name bound to a session key belongs to that conversation: its own
	// --resume would be refused while a keyless process holds the row.
	if rows > 0 {
		return refuse
	}
	return nil
}

// clearPredecessorIsParticipant reports whether a Clear or ClearOnNewKey
// register of a key no top-level non-TUI row holds would rekey a participant:
// registerKeyed takes case 4 only when no row holds the key, and rekeys this
// process's newest top-level row. False when a row holds the key, there is no
// predecessor, it is not a participant, or o.Rename names another row.
func (b *Bus) clearPredecessorIsParticipant(tx *sql.Tx, o RegisterOptions) (bool, error) {
	var held int
	if err := tx.QueryRow("SELECT count(*) FROM sessions WHERE instr(sender,'/')=0 AND context<>? AND session_key=?", TUIContext, o.SessionKey).Scan(&held); err != nil {
		return false, internal(err)
	}
	if held > 0 {
		return false, nil
	}
	// The same predecessor registerKeyed picks (case 4).
	q := "SELECT sender FROM sessions WHERE instr(sender,'/')=0 AND context<>? AND owner=?"
	if !o.Clear {
		q += " AND session_key<>''"
	}
	var pred string
	err := tx.QueryRow(q+" ORDER BY registered_at DESC, sender LIMIT 1", TUIContext, b.owner).Scan(&pred)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, internal(err)
	}
	ok, err := isParticipant(tx, pred)
	if err != nil || !ok {
		return false, err
	}
	return !o.Rename || o.Name == pred, nil
}

// DrainAdmitsHook reports whether a SessionStart hook for sessionKey and
// harness h may hand a workspace to register: always when no drain runs, else
// only for a participant (its key's live row or binding, or the live
// top-level row of harness h, is in the participant set). An error means the
// answer is unknown, never "no drain": every error return has admit == false
// and the caller must not treat it as admission.
func (b *Bus) DrainAdmitsHook(sessionKey string, h procs.Ref) (phase DrainPhase, admit bool, err error) {
	r, err := b.advanceDrain()
	if err != nil {
		return DrainNone, false, err
	}
	if r.phase == DrainNone {
		return r.phase, true, nil
	}
	if sender, live, found, err := b.participantForKey(b.db, sessionKey); err != nil {
		return r.phase, false, err
	} else if found {
		if live {
			return r.phase, true, nil
		}
		// A binding whose name a live row holds is not suggested (see
		// SuggestedNameForSessionKey), and the gate would refuse the name the
		// hook falls back to: do not admit it.
		var n int
		cutoff, err := b.liveCutoff(b.db)
		if err != nil {
			return r.phase, false, err
		}
		if err := b.db.QueryRow("SELECT count(*) FROM sessions WHERE sender=? AND heartbeat >= ?", sender, cutoff).Scan(&n); err != nil {
			return r.phase, false, internal(err)
		}
		if n == 0 {
			return r.phase, true, nil
		}
	}
	name, err := b.IdentityForHarness(h)
	if err != nil {
		return r.phase, false, err
	}
	if name != "" {
		ok, err := isParticipant(b.db, name)
		if err != nil {
			return r.phase, false, err
		}
		return r.phase, ok, nil
	}
	return r.phase, false, nil
}
