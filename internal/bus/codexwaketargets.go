package bus

import (
	"database/sql"
	"errors"
	"path/filepath"
	"time"

	"github.com/ericfitz/agentbus/internal/procs"
)

// CodexWakeTarget is one row of codex_wake_targets (ADR 0039): the durable
// record that lets a live process wake a Codex thread whose own agentbus mcp
// has exited. Times are Unix ms.
type CodexWakeTarget struct {
	Sender, ThreadID, SocketPath string
	// Daemon is the harness of the process that armed the row.
	Daemon                                      procs.Ref
	HumanSeenAt, LastWakeAt                     int64
	HeadlessWakes, WakesUnanswered, FailedWakes int
	Off                                         bool
}

// ArmCodexWakeTarget is the only writer that creates a row. The caller must
// own a live session for sender keyed threadID. A row of another sender for
// the same thread is deleted; a row for a new thread starts fresh; an
// existing row for this thread keeps its counts and human_seen_at (arming
// never lowers a cap) and only refreshes the socket and harness and clears
// off and failed_wakes.
func (b *Bus) ArmCodexWakeTarget(sender, threadID, socketPath string) error {
	if err := b.errRestartRequired(); err != nil {
		return err
	}
	if err := NameRule(sender); err != nil {
		return errf("validation", false, "name %v", err)
	}
	if !ValidSessionKey(threadID) {
		return errf("validation", false, "invalid thread id")
	}
	if !filepath.IsAbs(socketPath) {
		return errf("validation", false, "socket path must be absolute")
	}
	tx, err := b.db.Begin()
	if err != nil {
		return internal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := b.auth(tx, sender); err != nil {
		return err
	}
	var key string
	if err := tx.QueryRow("SELECT session_key FROM sessions WHERE sender=? AND owner=?", sender, b.owner).Scan(&key); err != nil {
		return internal(err)
	}
	if key != threadID {
		return errf("not_registered", false, "%q is not registered in this process under this thread; call register", sender)
	}
	if _, err := tx.Exec("DELETE FROM codex_wake_targets WHERE thread_id=? AND sender<>?", threadID, sender); err != nil {
		return internal(err)
	}
	var have string
	err = tx.QueryRow("SELECT thread_id FROM codex_wake_targets WHERE sender=?", sender).Scan(&have)
	switch {
	case errors.Is(err, sql.ErrNoRows) || (err == nil && have != threadID):
		if _, err := tx.Exec(`INSERT OR REPLACE INTO codex_wake_targets
  (sender, thread_id, socket_path, harness_pid, harness_start, human_seen_at)
  VALUES (?,?,?,?,?,?)`, sender, threadID, socketPath, b.harness.Pid, b.harness.Start, b.nowMs()); err != nil {
			return internal(err)
		}
	case err != nil:
		return internal(err)
	default:
		if _, err := tx.Exec(`UPDATE codex_wake_targets
  SET socket_path=?, harness_pid=?, harness_start=?, off=0, failed_wakes=0 WHERE sender=?`,
			socketPath, b.harness.Pid, b.harness.Start, sender); err != nil {
			return internal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return internal(err)
	}
	return nil
}

// CodexWakeTargetFor reads sender's row; ok is false when there is none.
func (b *Bus) CodexWakeTargetFor(sender string) (CodexWakeTarget, bool, error) {
	var t CodexWakeTarget
	var off int
	err := b.db.QueryRow(`SELECT sender, thread_id, socket_path, harness_pid, harness_start,
  human_seen_at, headless_wakes, last_wake_at, wakes_unanswered, failed_wakes, off
  FROM codex_wake_targets WHERE sender=?`, sender).Scan(&t.Sender, &t.ThreadID, &t.SocketPath,
		&t.Daemon.Pid, &t.Daemon.Start, &t.HumanSeenAt, &t.HeadlessWakes, &t.LastWakeAt,
		&t.WakesUnanswered, &t.FailedWakes, &off)
	if errors.Is(err, sql.ErrNoRows) {
		return CodexWakeTarget{}, false, nil
	}
	if err != nil {
		return CodexWakeTarget{}, false, internal(err)
	}
	t.Off = off != 0
	return t, true, nil
}

// CountCodexBridgeWake counts one headless wake the in-process bridge sent
// (#84). No row is not an error.
func (b *Bus) CountCodexBridgeWake(sender string) error {
	if err := b.errRestartRequired(); err != nil {
		return err
	}
	if _, err := b.db.Exec("UPDATE codex_wake_targets SET headless_wakes=headless_wakes+1 WHERE sender=?", sender); err != nil {
		return internal(err)
	}
	return nil
}

// TakeCodexHumanTurn consumes sender's human-turn marker (#84). When it was
// taken, the row's human_seen_at becomes the marker's mtime and
// headless_wakes restarts at 0. A failed update is logged and the result is
// still true: the marker is gone either way. A process that must refuse
// writes leaves the marker alone and returns false.
func (b *Bus) TakeCodexHumanTurn(sender string) bool {
	if b.errRestartRequired() != nil {
		return false
	}
	at, ok := b.TakeHumanTurnAt(sender)
	if !ok {
		return false
	}
	if _, err := b.db.Exec("UPDATE codex_wake_targets SET human_seen_at=?, headless_wakes=0 WHERE sender=?", at.UnixMilli(), sender); err != nil {
		b.warnLimited("codex wake human turn:"+sender+":"+normText(err.Error()), "codex wake target: recording a human turn", "name", sender, "err", err)
	}
	return true
}

// NoteCodexWakeReceive zeroes wakes_unanswered: the agent received, so the
// last wake was answered. It writes only when the count is not 0, so an
// ordinary receive adds no write.
func (b *Bus) NoteCodexWakeReceive(sender string) error {
	if err := b.errRestartRequired(); err != nil {
		return err
	}
	var n int
	err := b.db.QueryRow("SELECT wakes_unanswered FROM codex_wake_targets WHERE sender=?", sender).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && n == 0) {
		return nil
	}
	if err != nil {
		return internal(err)
	}
	if _, err := b.db.Exec("UPDATE codex_wake_targets SET wakes_unanswered=0 WHERE sender=?", sender); err != nil {
		return internal(err)
	}
	return nil
}

// DropCodexWakeTarget deletes sender's row (a client that is not Codex).
func (b *Bus) DropCodexWakeTarget(sender string) error {
	if err := b.errRestartRequired(); err != nil {
		return err
	}
	if _, err := b.db.Exec("DELETE FROM codex_wake_targets WHERE sender=?", sender); err != nil {
		return internal(err)
	}
	return nil
}

// codexWakeLeaseTTL is how long the codex-wake lease lasts after a take or
// renewal; a holder renews once less than half remains.
const codexWakeLeaseTTL = 150 * time.Second

// failedWakesLimit is the streak of failed commands (any non-zero exit other
// than 2, or a codex that could not start) that sets off.
const failedWakesLimit = 3

// Reasons TakeCodexWakeLeaseWhy gives for not holding the lease.
const (
	LeaseNotHeldOther      = "another process holds the lease"
	LeaseNotHeldRestart    = "this process must restart before it can take the lease"
	LeaseNotHeldUnreadable = "the lease row could not be read"
)

// TakeCodexWakeLease takes or renews the codex-wake lease and reports whether
// this process holds it. It ranks holders as the maintenance lease does. It
// writes nothing while this process owns the row and more than half of the
// time is left. A process that must refuse writes never takes it.
func (b *Bus) TakeCodexWakeLease() bool {
	held, _ := b.TakeCodexWakeLeaseWhy()
	return held
}

// TakeCodexWakeLeaseWhy is TakeCodexWakeLease with the reason it did not
// take the lease: one of the LeaseNotHeld constants, or "" when held.
func (b *Bus) TakeCodexWakeLeaseWhy() (held bool, why string) {
	if b.errRestartRequired() != nil {
		return false, LeaseNotHeldRestart
	}
	ttl := codexWakeLeaseTTL.Milliseconds()
	now := b.nowMs()
	var owner, hVer, hKind, hOwner string
	var expires int64
	if err := b.db.QueryRow("SELECT owner, expires_at, holder_version, holder_kind, holder_owner FROM leases WHERE name=?", leaseCodexWake).
		Scan(&owner, &expires, &hVer, &hKind, &hOwner); err != nil {
		return false, LeaseNotHeldUnreadable
	}
	if owner == b.owner && expires-now > ttl/2 {
		return true, ""
	}
	if b.claimNamedLease(leaseCodexWake, ttl, now, owner, expires, hVer, hKind, hOwner) {
		return true, ""
	}
	return false, LeaseNotHeldOther
}

// HoldsCodexWakeLease reports, read only, whether this process owns an
// unexpired codex-wake lease. It has no production caller and exists for
// tests.
func (b *Bus) HoldsCodexWakeLease() bool {
	var owner string
	var expires int64
	if err := b.db.QueryRow("SELECT owner, expires_at FROM leases WHERE name=?", leaseCodexWake).Scan(&owner, &expires); err != nil {
		return false
	}
	return owner == b.owner && leaseLive(expires, b.nowMs())
}

// ReleaseCodexWakeLease clears the codex-wake row if this process owns it.
// It never clears a row another owner holds, and a process that never took
// the lease writes nothing.
func (b *Bus) ReleaseCodexWakeLease() {
	if !b.codexLeaseTaken.Load() {
		return
	}
	_, _ = b.db.Exec("UPDATE leases SET owner='', expires_at=0, holder_version='', holder_kind='', holder_pid=0, holder_owner='' WHERE name=? AND owner=?", leaseCodexWake, b.owner)
}

// CodexWakeCandidates lists the rows a waker may consider, ordered by
// sender: not off, still bound (a session_bindings row maps the thread to
// this sender; a schema-17 process renames and resets without touching the
// table, so a row whose binding is gone or moved is inert), and with no live
// session row for the sender or the thread.
func (b *Bus) CodexWakeCandidates() ([]CodexWakeTarget, error) {
	cutoff, err := b.liveCutoff(b.db)
	if err != nil {
		return nil, err
	}
	rows, err := b.db.Query(`SELECT t.sender, t.thread_id, t.socket_path, t.harness_pid, t.harness_start,
  t.human_seen_at, t.headless_wakes, t.last_wake_at, t.wakes_unanswered, t.failed_wakes, t.off
  FROM codex_wake_targets t
  WHERE t.off = 0
    AND EXISTS (SELECT 1 FROM session_bindings sb WHERE sb.session_key = t.thread_id AND sb.sender = t.sender)
    AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.heartbeat >= ? AND (s.sender = t.sender OR s.session_key = t.thread_id))
  ORDER BY t.sender`, cutoff)
	if err != nil {
		return nil, internal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []CodexWakeTarget
	for rows.Next() {
		var t CodexWakeTarget
		var off int
		if err := rows.Scan(&t.Sender, &t.ThreadID, &t.SocketPath, &t.Daemon.Pid, &t.Daemon.Start, &t.HumanSeenAt,
			&t.HeadlessWakes, &t.LastWakeAt, &t.WakesUnanswered, &t.FailedWakes, &off); err != nil {
			return nil, internal(err)
		}
		t.Off = off != 0
		out = append(out, t)
	}
	return out, internal(rows.Err())
}

// ClaimCodexWake is the fire's one conditional update. It succeeds, and
// counts the wake, only if the row is still as t read it (thread_id and
// last_wake_at), not off, under both caps, and no live session holds the
// name or the thread. last_wake_at advances by at least 1 ms, so a second
// claim from the same read always fails. True only when one row changed.
func (b *Bus) ClaimCodexWake(t CodexWakeTarget, maxHeadless, maxUnanswered int) (bool, error) {
	if err := b.errRestartRequired(); err != nil {
		return false, err
	}
	cutoff, err := b.liveCutoff(b.db)
	if err != nil {
		return false, err
	}
	r, err := b.db.Exec(`UPDATE codex_wake_targets
  SET last_wake_at = max(?, last_wake_at + 1),
      wakes_unanswered = wakes_unanswered + 1,
      headless_wakes = headless_wakes + 1
  WHERE sender = ? AND thread_id = ? AND last_wake_at = ? AND off = 0
    AND headless_wakes < ? AND wakes_unanswered < ?
    AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.heartbeat >= ? AND (s.sender = ? OR s.session_key = ?))`,
		b.nowMs(), t.Sender, t.ThreadID, t.LastWakeAt, maxHeadless, maxUnanswered, cutoff, t.Sender, t.ThreadID)
	if err != nil {
		return false, internal(err)
	}
	n, err := r.RowsAffected()
	if err != nil {
		return false, internal(err)
	}
	return n == 1, nil
}

// NoteCodexWakeResult records how a fire ended. failed (a non-zero exit other
// than 2, or a codex that could not start) adds to the streak and sets off
// when it reaches failedWakesLimit; not failed resets the streak. It applies only while the row is still bound to threadID, so a
// result from a fire at an old thread cannot land on a row re-armed under a
// new one. It returns the row's off; no matching row is not an error.
func (b *Bus) NoteCodexWakeResult(sender, threadID string, failed bool) (off bool, err error) {
	if err := b.errRestartRequired(); err != nil {
		return false, err
	}
	q := "UPDATE codex_wake_targets SET failed_wakes=0 WHERE sender=? AND thread_id=? RETURNING off"
	args := []any{sender, threadID}
	if failed {
		q = `UPDATE codex_wake_targets
  SET failed_wakes = failed_wakes + 1, off = CASE WHEN failed_wakes + 1 >= ? THEN 1 ELSE off END
  WHERE sender = ? AND thread_id = ? RETURNING off`
		args = []any{failedWakesLimit, sender, threadID}
	}
	var o int
	err = b.db.QueryRow(q, args...).Scan(&o)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, internal(err)
	}
	return o != 0, nil
}

// CodexWakeHosted reports whether the thread of t is hosted by a process
// other than the daemon behind its row (decision 3A), so a daemon-side wake
// would resume a thread something else is running. It reads the unexpired
// hook handoff for the thread: none means not hosted by another; a handoff
// from the row's daemon is the daemon's own; an unknown (0) pid fails closed
// as another host; anything else is hosted while that process is alive.
func (b *Bus) CodexWakeHosted(t CodexWakeTarget, table procs.Table) (bool, error) {
	h, ok, err := b.HookHandoffFor(t.ThreadID)
	if err != nil || !ok {
		return false, err
	}
	hp := h.Harness
	if hp.Pid <= 0 {
		return true, nil
	}
	if hp.Pid == t.Daemon.Pid && (hp.Start == t.Daemon.Start || hp.Start == 0 || t.Daemon.Start == 0) {
		return false, nil
	}
	return procs.Alive(table, hp), nil
}
