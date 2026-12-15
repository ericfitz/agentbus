package bus

import (
	"database/sql"
	"errors"
	"path/filepath"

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
