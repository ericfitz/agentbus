package bus

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/ericfitz/agentbus/internal/buildver"
)

const (
	cleanupChunk   = 1000
	vacuumPages    = 256
	embedBatchesPT = 4 // embedding batches per tick
)

// Lease names. Both rows rank holders the same way (ADR 0034, ADR 0039).
const (
	leaseMaintenance = "maintenance"
	leaseCodexWake   = "codex-wake"
)

// LeaseKind says what kind of process holds the maintenance lease.
type LeaseKind string

const (
	LeaseKindMCP LeaseKind = "mcp"
	LeaseKindTUI LeaseKind = "tui"
)

// SetLeaseIdentity sets the kind and build version this process presents when
// it competes for the maintenance lease. Call it before the first Tick. An
// unknown kind is a programmer error and panics.
func (b *Bus) SetLeaseIdentity(kind LeaseKind, version string) {
	if kind != LeaseKindMCP && kind != LeaseKindTUI {
		panic(fmt.Sprintf("bus: unknown lease kind %q", kind))
	}
	b.leaseKind, b.leaseVersion = kind, version
}

// EmbeddingKeyMissing reports whether an embedding endpoint is configured
// but no API key resolved for it. A process in that state should not hold
// the lease, because it cannot embed.
func (b *Bus) EmbeddingKeyMissing() bool {
	return b.cfg.EmbeddingEndpoint != "" && (b.embedder == nil || b.embedder.key == "")
}

func leaseKindRank(k string) int {
	switch LeaseKind(k) {
	case LeaseKindTUI:
		return 2
	case LeaseKindMCP:
		return 1
	}
	return 0
}

// outranks reports whether holder A (version, kind) strictly outranks B:
// version first, then kind. Equal rank never outranks.
func outranks(aVer, aKind, bVer, bKind string) bool {
	if c := buildver.Compare(aVer, bVer); c != 0 {
		return c > 0
	}
	return leaseKindRank(aKind) > leaseKindRank(bKind)
}

// takeLease claims or renews the maintenance lease. It takes the lease when
// it is expired, already ours, or held by a lower-ranked process. The take is
// one conditional update on the owner just read (a take from another owner
// also requires the expires_at just read, as claimLease explains), so two
// processes racing cannot both win. A schema-15 binary only ever overwrites owner and
// expires_at, which leaves holder_owner stale; a row whose holder_owner is
// not its owner ranks as lowest, so any stamped process outranks it.
func (b *Bus) takeLease() bool {
	return b.takeNamedLease(leaseMaintenance, 2*int64(b.cfg.CleanupIntervalSeconds)*1000)
}

// takeNamedLease reads the row of lease name and applies claimLease with
// time to live ttlMs.
func (b *Bus) takeNamedLease(name string, ttlMs int64) bool {
	now := b.nowMs()
	var owner, hVer, hKind, hOwner string
	var expires int64
	if err := b.db.QueryRow("SELECT owner, expires_at, holder_version, holder_kind, holder_owner FROM leases WHERE name=?", name).
		Scan(&owner, &expires, &hVer, &hKind, &hOwner); err != nil {
		return false
	}
	return b.claimNamedLease(name, ttlMs, now, owner, expires, hVer, hKind, hOwner)
}

// claimLease is claimNamedLease for the maintenance lease.
func (b *Bus) claimLease(now int64, owner string, expires int64, hVer, hKind, hOwner string) bool {
	return b.claimNamedLease(leaseMaintenance, 2*int64(b.cfg.CleanupIntervalSeconds)*1000, now, owner, expires, hVer, hKind, hOwner)
}

// claimNamedLease decides from a read of the row of lease name and, if this
// process may take it, applies one conditional update that sets the expiry
// ttlMs after now. A take from another owner also requires expires_at to be
// unchanged since the read, so a stale read of an expired row cannot steal a
// lease its holder just renewed; our own renewal needs only the owner check.
func (b *Bus) claimNamedLease(name string, ttlMs, now int64, owner string, expires int64, hVer, hKind, hOwner string) bool {
	// Only a row some other binary rewrote (holder_owner stale) ranks as
	// unstamped. A dev build records an empty version under its own owner;
	// it keeps its kind so two dev processes of one kind do not flap.
	if hOwner != owner {
		hVer, hKind = "", ""
	}
	own := owner == b.owner
	if !own && leaseLive(expires, now) && !outranks(b.leaseVersion, string(b.leaseKind), hVer, hKind) {
		return false
	}
	q := "UPDATE leases SET owner=?, expires_at=?, holder_version=?, holder_kind=?, holder_pid=?, holder_owner=? WHERE name=? AND owner=?"
	args := []any{b.owner, now + ttlMs, b.leaseVersion, string(b.leaseKind), os.Getpid(), b.owner, name, owner}
	if !own {
		q += " AND expires_at=?"
		args = append(args, expires)
	}
	r, err := b.db.Exec(q, args...)
	if err != nil {
		return false
	}
	n, err := r.RowsAffected()
	if err != nil || n != 1 {
		return false
	}
	if name == leaseCodexWake {
		b.codexLeaseTaken.Store(true)
	} else {
		b.leaseTaken.Store(true)
	}
	return true
}

// Tick runs one maintenance pass if this process holds the lease. Every
// step is bounded by a context carrying the tick's wall-clock deadline, but
// SQL statements stay non-context: the deadline is enforced between chunks
// and for HTTP; a SQL statement may overrun it. busy_timeout (5 s) bounds
// only how long a statement waits for the lock, not how long it runs once
// it has it (incremental_vacuum in particular). A Begin waits up to three
// times that (busyretry.go). Harmless: every step is idempotent.
func (b *Bus) Tick(ctx context.Context) {
	if b.incompatible.Load() != 0 {
		return
	}
	if !b.takeLease() {
		return
	}
	// Stamp the tick even when the deadline cuts it short; the guard keeps a
	// process that lost the lease mid-tick from writing.
	defer func() {
		_, _ = b.db.Exec("UPDATE leases SET last_tick_at=? WHERE name='maintenance' AND owner=?", b.nowMs(), b.owner)
	}()
	deadline := time.Now().Add(time.Duration(b.cfg.CleanupIntervalSeconds) * time.Second / 2)
	tickCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	now := b.nowMs()
	// On failure the cutoff is 0, so the session sweep deletes nothing and
	// the other steps run; the wake stays pending for the next sample.
	cutoff, err := b.liveCutoff(b.db)
	if err != nil {
		b.warnLimited("maintenance:wake grace:"+normText(err.Error()), "maintenance tick", "step", "wake grace", "err", err)
	}
	steps := []struct {
		name string
		fn   func() error
	}{
		{"stale sessions", func() error {
			return b.loopChunks(tickCtx, func() (int, error) {
				return b.deleteChunk("sessions", "heartbeat < ?", []any{cutoff})
			})
		}},
		{"hook handoffs", func() error {
			return b.loopChunks(tickCtx, func() (int, error) {
				return b.deleteChunk("hook_handoffs", "expires_at < ?", []any{now})
			})
		}},
		// A binding a live session row still holds stays however old.
		{"session bindings", func() error {
			return b.loopChunks(tickCtx, func() (int, error) {
				return b.deleteChunk("session_bindings",
					"updated_at < ? AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.session_key = session_bindings.session_key)",
					[]any{now - int64(b.cfg.CursorIdleHours)*3_600_000})
			})
		}},
		// A wake target (ADR 0039) is valid only while a binding maps its
		// thread to its sender; a build older than schema 18 renames and
		// prunes without touching the table, so this makes such rows go.
		{"codex wake targets", func() error {
			return b.loopChunks(tickCtx, func() (int, error) {
				return b.deleteChunk("codex_wake_targets",
					"NOT EXISTS (SELECT 1 FROM session_bindings sb WHERE sb.session_key = codex_wake_targets.thread_id AND sb.sender = codex_wake_targets.sender)",
					nil)
			})
		}},
		{"human-turn claims", func() error { return b.sweepHumanTurnClaims(b.Now()) }},
		// After "stale sessions" so an owner whose session just expired
		// counts as dead in the same tick.
		{"abandoned tasks", func() error { return b.reclaimAllAbandonedTasks(tickCtx) }},
		{"resource leases", b.WithContext(tickCtx).settleLeasesIfAny},
		{"receipts", func() error {
			return b.loopChunks(tickCtx, func() (int, error) {
				return b.deleteChunk("receipts", "expires_at < ?", []any{now})
			})
		}},
		{"age cleanup", func() error {
			return b.loopChunks(tickCtx, func() (int, error) {
				return b.deleteOrdinaryChunk("created_at < ?", []any{now - int64(b.cfg.MessageRetentionHours)*3_600_000})
			})
		}},
		{"tombstone purge", func() error {
			return b.loopChunks(tickCtx, func() (int, error) {
				r, err := b.db.Exec("DELETE FROM messages WHERE seq IN (SELECT seq FROM messages WHERE tombstone=1 AND tombstone_at < ? LIMIT ?)",
					now-int64(b.cfg.TombstoneMinHours)*3_600_000, cleanupChunk)
				if err != nil {
					return 0, err
				}
				n, err := r.RowsAffected()
				if err != nil {
					return 0, err
				}
				return int(n), nil
			})
		}},
		{"empty channels", b.reapEmptyChannels},
		{"task expiry", func() error { return b.taskExpiry(tickCtx, now) }},
		{"standing task cleanup", func() error { return b.standingTaskCleanup(tickCtx, now) }},
		{"memory expiry", func() error {
			if b.cfg.MemoryExpiryHours <= 0 {
				return nil
			}
			cutoff := now - int64(b.cfg.MemoryExpiryHours)*3_600_000
			return b.loopChunks(tickCtx, func() (int, error) { return b.memoryExpiryChunk(cutoff) })
		}},
		{"memory hygiene", func() error { return b.memoryHygiene(tickCtx, now) }},
		{"capacity", func() error { return b.evictToBudget(tickCtx, deadline) }},
		{"vacuum", func() error {
			_, err := b.db.Exec(fmt.Sprintf("PRAGMA incremental_vacuum(%d)", vacuumPages))
			return err
		}},
		{"embeddings", func() error {
			// embedSoon (the post-write immediate pass) takes embedMu before
			// running embedBatch in the background; without the same lock
			// here, Tick and a concurrent embedSoon pass can both call the
			// embedding endpoint for the same batch at once, doubling HTTP
			// cost for no benefit (A4). A skipped tick pass is harmless:
			// embedSoon or the next tick picks up the same backlog.
			if !b.embedMu.TryLock() {
				return nil
			}
			defer b.embedMu.Unlock()
			// Derived from embedCtx so Close cancels this pass (silent, like
			// embedSoon's), with the tick's deadline (logged as before). The
			// caller's ctx is hooked directly, not tickCtx: tickCtx fires at
			// the same instant as ectx's own deadline and would race it into
			// Canceled.
			ectx, ecancel := context.WithDeadline(b.embedCtx, deadline)
			defer ecancel()
			stop := context.AfterFunc(ctx, ecancel)
			defer stop()
			// A text the endpoint rejects on its own is recorded and skipped
			// inside embedBatch (ADR 0018), so it cannot block this loop.
			for i := 0; i < embedBatchesPT && ectx.Err() == nil; i++ {
				n, err := b.embedBatch(ectx)
				if err != nil {
					// embedBatch has logged the diagnostics (redacted, with row
					// ids), including when the tick deadline cut it short;
					// returning the error would log a raw duplicate.
					return nil
				}
				if n == 0 {
					return nil
				}
			}
			return nil
		}},
	}
	for _, s := range steps {
		if tickCtx.Err() != nil {
			b.log.Info("maintenance deadline reached", "at", s.name)
			return
		}
		began := time.Now()
		if err := s.fn(); err != nil {
			b.logStepFailure(s.name, err, time.Since(began))
		}
	}
}

// loopChunks repeats step until it reports fewer than cleanupChunk rows
// affected (nothing left to do) or ctx's deadline passes.
func (b *Bus) loopChunks(ctx context.Context, step func() (int, error)) error {
	for ctx.Err() == nil {
		n, err := step()
		if err != nil || n < cleanupChunk {
			return err
		}
	}
	return nil
}

// deleteOrdinaryChunk deletes up to cleanupChunk ordinary messages matching cond,
// oldest first, and raises each affected channel's retention boundary.
func (b *Bus) deleteOrdinaryChunk(cond string, args []any) (int, error) {
	tx, err := b.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.Query("SELECT seq, channel FROM messages WHERE memory_id IS NULL AND "+cond+" ORDER BY seq LIMIT ?", append(args, cleanupChunk)...)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	var seqs []any
	maxByChannel := map[string]int64{}
	for rows.Next() {
		var s int64
		var ch string
		if err := rows.Scan(&s, &ch); err != nil {
			return 0, err
		}
		seqs = append(seqs, s)
		maxByChannel[ch] = s
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(seqs) == 0 {
		return 0, nil
	}
	if _, err := tx.Exec("DELETE FROM messages WHERE seq IN (?"+strings.Repeat(",?", len(seqs)-1)+")", seqs...); err != nil {
		return 0, err
	}
	for ch, m := range maxByChannel {
		if _, err := tx.Exec("UPDATE channels SET evicted_before_seq=max(evicted_before_seq, ?) WHERE name=?", m+1, ch); err != nil {
			return 0, err
		}
	}
	return len(seqs), tx.Commit()
}

// deleteChunk deletes at most cleanupChunk rows from table matching cond,
// via rowid (every table here has an implicit or explicit rowid).
func (b *Bus) deleteChunk(table, cond string, args []any) (int, error) {
	r, err := b.db.Exec("DELETE FROM "+table+" WHERE rowid IN (SELECT rowid FROM "+table+" WHERE "+cond+" LIMIT ?)", append(args, cleanupChunk)...)
	if err != nil {
		return 0, err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

// taskExpiry is the tick's task-expiry step (ADR 0013, design doc section
// 1): every task channel not marked standing (#119) whose last activity
// (taskLastActivitySQL) is older than task_expiry_hours is deleted through the internal
// deleteChannel helper with expiryCutoff set, taking all its tasks
// whatever their status and all subscriptions — a running TUI subscribes
// to every channel, so DeleteChannel's usual live-subscriber refusal would
// otherwise keep every task channel alive forever. 0 disables. Channel
// names are collected first (this query, outside any transaction) and
// deleted one at a time by expireStaleChannels; deleteChannel re-checks
// each one's activity against the same cutoff inside its own transaction,
// closing the gap a plain re-check here would leave against a task write
// landing between this SELECT and that call.
func (b *Bus) taskExpiry(ctx context.Context, now int64) error {
	if b.cfg.TaskExpiryHours <= 0 {
		return nil
	}
	cutoff := now - int64(b.cfg.TaskExpiryHours)*3_600_000
	names, err := channelNames(b.db, `SELECT name FROM channels WHERE (name='tasks' OR name LIKE 'tasks/%') AND standing=0 AND `+taskLastActivitySQL("channels")+` < ?`, cutoff)
	if err != nil {
		return err
	}
	return b.expireStaleChannels(ctx, names, cutoff)
}

// expireStaleChannels deletes each of names via deleteChannel, checking ctx
// between each since deleteChannel is not chunked (a task channel's whole
// row set goes in one transaction, like DeleteChannel always has). A
// not_found (the channel was deleted concurrently, by another process or an
// earlier step, between taskExpiry's selection and this call) is skipped
// rather than aborting the rest of the list; any other error still returns.
// deleted false with a nil error means deleteChannel's own re-check found
// the channel no longer stale, which is logged as a survival, not an
// expiry.
func (b *Bus) expireStaleChannels(ctx context.Context, names []string, cutoff int64) error {
	for _, n := range names {
		if ctx.Err() != nil {
			return nil
		}
		c, deleted, err := b.deleteChannel(n, "", cutoff)
		if err != nil {
			var be *Error
			if errors.As(err, &be) && be.Code == "not_found" {
				continue
			}
			return err
		}
		if !deleted {
			continue
		}
		b.log.Info("task channel expired", "channel", n, "messages", c.Messages)
	}
	return nil
}

// standingTaskCleanup tombstones the completed tasks of each standing list
// that were last revised more than task_expiry_hours ago (#119); 0 disables. A
// task with a live subtask is kept, so a parent goes on a later tick than its
// subtasks. One transaction per list.
func (b *Bus) standingTaskCleanup(ctx context.Context, now int64) error {
	if b.cfg.TaskExpiryHours <= 0 {
		return nil
	}
	cutoff := now - int64(b.cfg.TaskExpiryHours)*3_600_000
	names, err := b.standingListsDue(cutoff)
	if err != nil {
		return err
	}
	for _, n := range names {
		if ctx.Err() != nil {
			return nil
		}
		if err := b.dropOldCompletedTasks(n, cutoff); err != nil {
			return err
		}
	}
	return nil
}

// standingListsDue is the standing lists that hold a task
// dropOldCompletedTasks would remove, so an idle tick takes no write lock.
func (b *Bus) standingListsDue(cutoff int64) ([]string, error) {
	return channelNames(b.db, `SELECT name FROM channels c WHERE standing=1 AND EXISTS (SELECT 1 FROM messages m
	  WHERE m.channel=c.name AND m.memory_id IS NOT NULL AND m.tombstone=0 AND m.created_at < ?
	  AND CASE WHEN json_valid(m.content) THEN json_extract(m.content, '$.status')='completed' ELSE 0 END
	  AND NOT EXISTS (SELECT 1 FROM messages s WHERE s.channel=c.name AND s.memory_id IS NOT NULL AND s.tombstone=0
	    AND CASE WHEN json_valid(s.content) THEN json_extract(s.content, '$.parent')=m.memory_id ELSE 0 END))`, cutoff)
}

func (b *Bus) dropOldCompletedTasks(channel string, cutoff int64) error {
	tx, err := b.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	ts, err := loadTasks(tx, channel)
	if err != nil {
		return err
	}
	parents := map[int64]bool{}
	for _, t := range ts {
		parents[t.Parent] = true
	}
	removed := 0
	for _, t := range ts {
		if t.Status != "completed" || t.UpdatedAt >= cutoff || parents[t.ID] {
			continue
		}
		ok, err := b.tombstoneMemoryRow(tx, t.ID, t.seq)
		if err != nil {
			return err
		}
		if ok {
			removed++
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if removed > 0 {
		b.log.Info("completed tasks removed", "channel", channel, "count", removed)
	}
	return nil
}

// memoryExpiryChunk is the memory-expiry step's unit of work, called
// through loopChunks: it tombstones up to cleanupChunk live memories
// (messages.memory_id is set, tombstone=0, outside every task channel)
// whose memory_access.accessed_at is older than cutoff, via
// tombstoneMemoryRow — the same write delete_memory does, so readers see
// the deletion and the tombstone is purged by the existing tombstone-purge
// step. Tasks are excluded twice over, independently: the channel<>'tasks'
// filter below (design doc section 2, "non-task channel"), and the INNER
// join to memory_access, which a task row never has (insertMessage skips
// one for a task channel) — so a live memory with no memory_access row can
// never be expired even if the filter were ever wrong (section 2,
// "defensive"). Returns the number of rows this chunk selected (not the
// smaller number actually tombstoned, if any raced with a concurrent edit
// or delete), so loopChunks keeps calling while a full chunk keeps turning
// up.
func (b *Bus) memoryExpiryChunk(cutoff int64) (int, error) {
	tx, err := b.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.Query(`SELECT m.memory_id, m.seq FROM messages m JOIN memory_access a ON a.memory_id=m.memory_id
	  WHERE m.tombstone=0 AND m.channel<>'tasks' AND m.channel NOT LIKE 'tasks/%' AND a.accessed_at<? LIMIT ?`, cutoff, cleanupChunk)
	if err != nil {
		return 0, err
	}
	type liveMemory struct{ id, seq int64 }
	var candidates []liveMemory
	for rows.Next() {
		var c liveMemory
		if err := rows.Scan(&c.id, &c.seq); err != nil {
			_ = rows.Close()
			return 0, err
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()
	expired := 0
	for _, c := range candidates {
		ok, err := b.tombstoneMemoryRow(tx, c.id, c.seq)
		if err != nil {
			return 0, err
		}
		if ok {
			expired++
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if expired > 0 {
		b.log.Info("memories expired", "count", expired)
	}
	return len(candidates), nil
}

func (b *Bus) budget() int64 {
	if b.budgetOverride > 0 {
		return b.budgetOverride
	}
	return int64(b.cfg.SQLiteBudgetMiB) << 20
}

// evictToBudget deletes ordinary messages oldest-first, then sets or clears
// the capacity notice. A sweep only starts once usage exceeds budget itself
// (not merely the lower target it sweeps down to); notice clearing runs
// independently of whether a sweep ran at all. The sweep loop also checks
// ctx (A5): looping on the wall-clock deadline alone means a caller whose
// ctx is canceled mid-sweep (Tick on client disconnect) still runs up to a
// full chunk-and-vacuum cycle before the deadline check catches it.
func (b *Bus) evictToBudget(ctx context.Context, deadline time.Time) error {
	budget := b.budget()
	target := budget - budget*int64(b.cfg.CleanupFreePercent)/100
	u, err := b.Usage()
	if err != nil {
		return err
	}
	if u > budget {
		for ctx.Err() == nil && time.Now().Before(deadline) {
			if u <= target {
				break
			}
			n, err := b.deleteOrdinaryChunk("1=1", nil)
			if err != nil {
				return err
			}
			if n == 0 {
				break
			}
			if _, err := b.db.Exec(fmt.Sprintf("PRAGMA incremental_vacuum(%d)", vacuumPages)); err != nil {
				return err
			}
			if u, err = b.Usage(); err != nil {
				return err
			}
		}
	}
	if u, err = b.Usage(); err != nil {
		return err
	}
	if u > budget {
		_, err = b.db.Exec("INSERT OR REPLACE INTO notices(kind,message,set_at) VALUES('capacity',?,?)", b.capacityNotice(), b.nowMs())
		return err
	}
	_, err = b.db.Exec("DELETE FROM notices WHERE kind='capacity'")
	return err
}

func (b *Bus) capacityNotice() string {
	return fmt.Sprintf("Agentbus capacity exhausted: sqlite_budget_mib=%d in %s is filled by live memories and protected tombstones, which are never evicted automatically. Either raise sqlite_budget_mib in that file and restart your agents, or run `agentbus reset` to discard all bus data.",
		b.cfg.SQLiteBudgetMiB, b.cfg.Path)
}

// checkCapacity runs before a write: evict inline if over budget; fail if still over.
func (b *Bus) checkCapacity() error {
	u, err := b.Usage()
	if err != nil {
		return internal(err)
	}
	if u <= b.budget() {
		return nil
	}
	if err := b.evictToBudget(context.Background(), time.Now().Add(2*time.Second)); err != nil {
		return internal(err)
	}
	u, err = b.Usage()
	if err != nil {
		return internal(err)
	}
	if u > b.budget() {
		return errf("capacity_exhausted", false, "%s", b.capacityNotice())
	}
	return nil
}

// embedSoon runs one best-effort embedding pass in the background so a new
// memory is searchable quickly. Overlapping calls collapse into one pass.
func (b *Bus) embedSoon() {
	if b.embedder == nil || !b.embedMu.TryLock() {
		return
	}
	// The pass outlives the call that triggered it, so it must not run under a
	// view's ctx: that ctx ends with the call, and every embedBatch query
	// would fail.
	b = b.background()
	go func() {
		defer b.embedMu.Unlock()
		// Each request has its own embedRequestTimeout; the pass as a whole
		// may make one per row when a batch is rejected (ADR 0018).
		ctx, cancel := context.WithTimeout(b.embedCtx, (embedBatchSize+1)*embedRequestTimeout)
		defer cancel()
		// A failure is logged, with diagnostics, inside embedBatch.
		_, _ = b.embedBatch(ctx)
	}()
}

// backfillGraceFrom starts the grace period for memory_access rows a
// pre-1.22.0 binary still running after the upgrade inserted with
// grace_from=0 (#58 item 1). Read first: an idle tick takes no write lock.
func (b *Bus) backfillGraceFrom(now int64) error {
	var zero bool
	if err := b.db.QueryRow("SELECT EXISTS(SELECT 1 FROM memory_access WHERE grace_from=0)").Scan(&zero); err != nil {
		return err
	}
	if !zero {
		return nil
	}
	_, err := b.db.Exec("UPDATE memory_access SET grace_from=?, grace_served_base=served_count WHERE grace_from=0", now)
	return err
}

// memoryHygiene soft-prunes memories by the two #53 rules. The incorrect
// rule runs to completion first, so a row eligible for both is recorded as
// "incorrect". A rule with either of its keys at 0 is skipped. Pruning only
// sets pruned_at and pruned_reason: the message row, its FTS row and its
// memory_access row stay, so the TUI can still show it and ADR 0013's
// expiry still removes it.
func (b *Bus) memoryHygiene(ctx context.Context, now int64) error {
	if err := b.backfillGraceFrom(now); err != nil {
		return err
	}
	if err := b.sweepOrphanMemoryAccess(ctx); err != nil {
		return err
	}
	if b.cfg.MemoryIncorrectPruneHours > 0 && b.cfg.MemoryIncorrectPruneServes > 0 {
		cutoff := now - int64(b.cfg.MemoryIncorrectPruneHours)*3_600_000
		err := b.loopChunks(ctx, func() (int, error) {
			return b.pruneChunk(now, "incorrect",
				"incorrect_at IS NOT NULL AND incorrect_at < ? AND served_count - incorrect_served_base > ? AND (used_at IS NULL OR used_at < incorrect_at)",
				cutoff, b.cfg.MemoryIncorrectPruneServes)
		})
		if err != nil {
			return err
		}
	}
	if b.cfg.MemoryNoiseGraceHours > 0 && b.cfg.MemoryNoiseServes > 0 {
		cutoff := now - int64(b.cfg.MemoryNoiseGraceHours)*3_600_000
		return b.loopChunks(ctx, func() (int, error) {
			return b.pruneChunk(now, "noise",
				"used_count = 0 AND served_count - grace_served_base >= ? AND grace_from < ?",
				b.cfg.MemoryNoiseServes, cutoff)
		})
	}
	return nil
}

// pruneChunk soft-prunes up to cleanupChunk unpruned memory_access rows
// matching cond (whose placeholders args fill) in one statement, returning
// the rows affected so loopChunks knows whether another chunk may remain.
func (b *Bus) pruneChunk(now int64, reason, cond string, args ...any) (int, error) {
	full := append([]any{now, reason}, args...)
	full = append(full, cleanupChunk)
	r, err := b.db.Exec("UPDATE memory_access SET pruned_at=?, pruned_reason=? WHERE memory_id IN (SELECT memory_id FROM memory_access WHERE pruned_at IS NULL AND "+cond+" LIMIT ?)", full...)
	if err != nil {
		return 0, err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return 0, err
	}
	if n > 0 {
		b.log.Info("memories pruned", "reason", reason, "count", n)
	}
	return int(n), nil
}

// sweepOrphanMemoryAccess deletes memory_access rows whose memory_id has no
// message of any kind (#61): channel deletes before 1.23.0 left them behind.
// A memory that still has a message row, live, pruned or tombstoned awaiting
// purge, is never touched. A read-only check comes first so an idle tick
// takes no write lock; the delete runs in chunks and is idempotent. Like
// every other chunk step, a statement in flight finishes when the tick's
// context ends; loopChunks checks the context only between chunks, so a
// canceled tick stops without starting another delete.
func (b *Bus) sweepOrphanMemoryAccess(ctx context.Context) error {
	const orphan = "NOT EXISTS (SELECT 1 FROM messages m WHERE m.memory_id=memory_access.memory_id)"
	var found bool
	if err := b.db.QueryRow("SELECT EXISTS(SELECT 1 FROM memory_access WHERE " + orphan + ")").Scan(&found); err != nil {
		return err
	}
	if !found {
		return nil
	}
	return b.loopChunks(ctx, func() (int, error) {
		r, err := b.db.Exec("DELETE FROM memory_access WHERE memory_id IN (SELECT memory_id FROM memory_access WHERE "+orphan+" LIMIT ?)", cleanupChunk)
		if err != nil {
			return 0, err
		}
		n, err := r.RowsAffected()
		if err != nil {
			return 0, err
		}
		if n > 0 {
			b.log.Info("orphan memory_access rows removed", "count", n)
		}
		return int(n), nil
	})
}
