package bus

import (
	"database/sql"
	"errors"
)

// Status is the admin view of the whole bus: it does not require a
// registration, unlike Discover/ListChannels.
type Status struct {
	Sessions         []Session `json:"sessions"`
	Channels         []Channel `json:"channels"`
	UsageBytes       int64     `json:"usage_bytes"`
	BudgetBytes      int64     `json:"budget_bytes"`
	Notice           string    `json:"notice,omitempty"`
	EmbeddingBacklog int64     `json:"embedding_backlog"`
	// EmbeddingRejected counts rows the endpoint rejected on their own
	// under the current model; they are not in the backlog (ADR 0018).
	EmbeddingRejected int64 `json:"embedding_rejected"`
	// EmbeddingRejectedLast is the endpoint's reason for the most recent
	// rejection, so a run of them can be told apart from bad rows.
	EmbeddingRejectedLast string `json:"embedding_rejected_last,omitempty"`
	// EmbeddingError is the last embedding pass's error, from whichever
	// process ran it, and EmbeddingErrorAt when (unix ms); empty once a pass
	// succeeds (ADR 0018).
	EmbeddingError   string `json:"embedding_error,omitempty"`
	EmbeddingErrorAt int64  `json:"embedding_error_at,omitempty"`
	ConfigPath       string `json:"config_path"`
	DataDirectory    string `json:"data_directory"`
	// Maintenance describes the maintenance lease and its recorded holder.
	Maintenance Maintenance `json:"maintenance"`
	// Upgrade is the coordinated-upgrade drain (ADR 0037).
	Upgrade DrainStatus `json:"upgrade"`
}

// Maintenance is the state of the maintenance lease. The holder fields are
// empty (and HolderKind is "unknown") when the recorded holder ranks as
// unstamped: its holder_owner does not match the lease owner, so another
// binary rewrote the row. Both are empty on a lease nobody has held.
type Maintenance struct {
	HolderKind      string `json:"holder_kind,omitempty"`
	HolderVersion   string `json:"holder_version,omitempty"`
	HolderPID       int64  `json:"holder_pid,omitempty"`
	ExpiresAt       int64  `json:"expires_at"`
	LastTickAt      int64  `json:"last_tick_at"`
	Self            bool   `json:"self"`
	IntervalSeconds int    `json:"interval_seconds"`
}

// Live reports whether the lease is still held at nowMs. A lease is live
// through its expires_at millisecond: the same rule takeLease applies.
func (m Maintenance) Live(nowMs int64) bool { return leaseLive(m.ExpiresAt, nowMs) }

// leaseLive is the one expiry rule for the maintenance lease.
func leaseLive(expiresAt, nowMs int64) bool { return expiresAt >= nowMs }

// maintenanceStatus reads the maintenance lease row.
func (b *Bus) maintenanceStatus() (Maintenance, error) {
	m := Maintenance{IntervalSeconds: b.cfg.CleanupIntervalSeconds}
	var owner, hVer, hKind, hOwner string
	var hPID int64
	err := b.db.QueryRow("SELECT owner, expires_at, holder_version, holder_kind, holder_pid, holder_owner, last_tick_at FROM leases WHERE name='maintenance'").
		Scan(&owner, &m.ExpiresAt, &hVer, &hKind, &hPID, &hOwner, &m.LastTickAt)
	if errors.Is(err, sql.ErrNoRows) {
		return m, nil
	}
	if err != nil {
		return m, internal(err)
	}
	m.Self = owner != "" && owner == b.owner
	switch {
	case owner == "":
		// Never held, or released: no holder to report.
	case hOwner != owner:
		m.HolderKind = "unknown"
	default:
		m.HolderKind, m.HolderVersion, m.HolderPID = hKind, hVer, hPID
	}
	return m, nil
}

// liveSessions is the shared query behind Discover and StatusReport.
func (b *Bus) liveSessions(db dbOrTx) ([]Session, error) {
	cutoff, err := b.liveCutoff(db)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query("SELECT sender, context, registered_at, harness, harness_version, last_call FROM sessions WHERE heartbeat >= ? ORDER BY sender", cutoff)
	if err != nil {
		return nil, internal(err)
	}
	defer func() { _ = rows.Close() }()
	out := []Session{}
	for rows.Next() {
		var s Session
		if err := rows.Scan(&s.Sender, &s.Context, &s.RegisteredAt, &s.Harness, &s.HarnessVersion, &s.LastCall); err != nil {
			return nil, internal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err)
	}
	st, err := latestStatuses(db)
	if err != nil {
		return nil, err
	}
	for i := range out {
		if s, ok := st[out[i].Sender]; ok {
			out[i].Status = &s
		}
	}
	return out, nil
}

// listChannels is the shared query behind ListChannels and StatusReport.
// hidePruned drops pruned memories from the message count: true for agents
// (ListChannels), false for the human count (StatusReport), ADR 0033 item 21.
// last_activity (ADR 0013) is computed only for a task channel, via
// taskLastActivitySQL; NULL (so Channel.LastActivity's zero value, omitted
// by omitempty) for every other channel.
func (b *Bus) listChannels(db querier, hidePruned bool) ([]Channel, error) {
	countFilter := ""
	if hidePruned {
		countFilter = notPruned("m")
	}
	rows, err := db.Query(`SELECT c.name, c.kind, c.standing,
	  (SELECT count(*) FROM messages m WHERE m.channel=c.name AND m.tombstone=0` + countFilter + `),
	  (SELECT coalesce(max(seq),0) FROM messages m WHERE m.channel=c.name),
	  CASE WHEN c.name='tasks' OR c.name LIKE 'tasks/%' THEN ` + taskLastActivitySQL("c") + ` ELSE NULL END
	  FROM channels c ORDER BY c.name`)
	if err != nil {
		return nil, internal(err)
	}
	defer func() { _ = rows.Close() }()
	out := []Channel{}
	for rows.Next() {
		var c Channel
		var la sql.NullInt64
		if err := rows.Scan(&c.Name, &c.Kind, &c.Standing, &c.Messages, &c.LatestSeq, &la); err != nil {
			return nil, internal(err)
		}
		c.LastActivity = la.Int64 // 0 when la is NULL (not a task channel)
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err)
	}
	return out, nil
}

// LiveSessionCount is the number of sessions with a current heartbeat,
// usable without a registration (unlike Discover, which requires auth and
// discovery_enabled).
func (b *Bus) LiveSessionCount() (int, error) {
	cutoff, err := b.liveCutoff(b.db)
	if err != nil {
		return 0, err
	}
	var n int
	err = b.db.QueryRow("SELECT count(*) FROM sessions WHERE heartbeat >= ?", cutoff).Scan(&n)
	if err != nil {
		return 0, internal(err)
	}
	return n, nil
}

// StatusReport is the admin view; it does not require a registration.
func (b *Bus) StatusReport() (Status, error) {
	st := Status{ConfigPath: b.cfg.Path, DataDirectory: b.cfg.DataDirectory, BudgetBytes: b.budget()}
	var err error
	if st.UsageBytes, err = b.Usage(); err != nil {
		return st, err
	}
	if st.Sessions, err = b.liveSessions(b.db); err != nil {
		return st, err
	}
	if st.Channels, err = b.listChannels(b.db, false); err != nil {
		return st, err
	}
	if err := b.db.QueryRow("SELECT message FROM notices WHERE kind='capacity'").Scan(&st.Notice); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return st, internal(err)
	}
	// No embedder configured means nothing is ever embedded, so "backlog"
	// stays 0 rather than counting every live memory (which would happen if
	// we queried with model="", since no embeddings row ever uses that key).
	if b.embedder != nil {
		if err := b.db.QueryRow("SELECT count(*) "+unembeddedFrom, b.embedder.model).Scan(&st.EmbeddingBacklog); err != nil {
			return st, internal(err)
		}
		if err := b.db.QueryRow("SELECT count(*) FROM embed_failures f JOIN messages m ON m.seq=f.seq WHERE f.model=? AND m.tombstone=0", b.embedder.model).Scan(&st.EmbeddingRejected); err != nil {
			return st, internal(err)
		}
		err := b.db.QueryRow("SELECT f.error FROM embed_failures f JOIN messages m ON m.seq=f.seq WHERE f.model=? AND m.tombstone=0 ORDER BY f.failed_at DESC, f.seq DESC LIMIT 1", b.embedder.model).Scan(&st.EmbeddingRejectedLast)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return st, internal(err)
		}
		err = b.db.QueryRow("SELECT message, set_at FROM notices WHERE kind='embedding'").Scan(&st.EmbeddingError, &st.EmbeddingErrorAt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return st, internal(err)
		}
	}
	if st.Maintenance, err = b.maintenanceStatus(); err != nil {
		return st, err
	}
	if st.Upgrade, err = b.DrainStatus(); err != nil {
		return st, err
	}
	return st, nil
}

// Reset wipes every table in one transaction. The file is never unlinked, so
// a live process sees its session row gone and fails its next auth with
// not_registered on its own; Reset never touches running processes directly.
// sqlite_sequence (messages.seq's AUTOINCREMENT counter) is deliberately
// left alone: seq must stay monotonic across a reset, or another process's
// in-flight embedding HTTP call — keyed only by seq — could land its old
// vector on whatever new message reuses that now-recycled seq number.
func (b *Bus) Reset() error {
	tx, err := b.db.Begin()
	if err != nil {
		return internal(err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, t := range []string{"embeddings", "embed_failures", "message_tags", "tag_subscription_tags", "tag_subscriptions", "messages", "memory_access", "subscriptions", "sessions", "channels", "receipts", "notices", "statuses", "session_bindings", "hook_handoffs", "upgrade_participants", "codex_wake_targets", "resource_lease_waiters", "resource_leases"} {
		if _, err := tx.Exec("DELETE FROM " + t); err != nil {
			return internal(err)
		}
	}
	if _, err := tx.Exec("UPDATE upgrade_drain SET phase='none', started_at=0, deadline_at=0, final_at=0, ended_at=0, started_build=''"); err != nil {
		return internal(err)
	}
	if _, err := tx.Exec("INSERT INTO messages_fts(messages_fts) VALUES('rebuild')"); err != nil {
		return internal(err)
	}
	if _, err := tx.Exec("UPDATE leases SET owner='', expires_at=0, holder_version='', holder_kind='', holder_pid=0, holder_owner='', last_tick_at=0"); err != nil {
		return internal(err)
	}
	// A live process must not restore the sessions this wipe removed
	// (ADR 0022); the new generation makes it forget them.
	if _, err := tx.Exec("INSERT INTO meta(key,value) VALUES('reset_generation',1) ON CONFLICT(key) DO UPDATE SET value=value+1"); err != nil {
		return internal(err)
	}
	if err := tx.Commit(); err != nil {
		return internal(err)
	}
	if err := b.ensureDefaults(); err != nil {
		return err
	}
	// Park files are advisory state: failing to remove them must not fail a
	// reset that already wiped the database.
	if err := b.clearParks(); err != nil {
		b.log.Warn("reset: could not clear park files", "err", err)
	}
	if err := b.clearHumanTurns(); err != nil {
		b.log.Warn("reset: could not clear human-turn markers", "err", err)
	}
	return nil
}

// SessionLive reports whether name has a session with a current heartbeat.
// Like LiveSessionCount it needs no registration, so a hook can ask it
// before the hook's own process has an identity.
func (b *Bus) SessionLive(name string) (bool, error) {
	cutoff, err := b.liveCutoff(b.db)
	if err != nil {
		return false, err
	}
	var n int
	err = b.db.QueryRow("SELECT count(*) FROM sessions WHERE sender=? AND heartbeat >= ?", name, cutoff).Scan(&n)
	if err != nil {
		return false, internal(err)
	}
	return n > 0, nil
}
