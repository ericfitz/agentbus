package bus

import (
	"database/sql"
	"fmt"
	"strconv"
	"strings"
)

// Agent-facing resource leases with a queue (#107, ADR 0041). They are
// unrelated to the `leases` table and LeaseKind, which elect the maintenance
// and codex-wake leaders.

// LeaseSenderName is the reserved sender of lease notices; registering it is refused.
const LeaseSenderName = "agentbus-lease"

// Message types of the notices the bus sends; send refuses both.
const (
	LeaseGrantedType = "lease_granted"
	LeaseLostType    = "lease_lost"
)

// TTL in seconds: 0 or omitted means the default; 1 to the max is accepted.
const (
	LeaseDefaultTTLSeconds = 900
	LeaseMaxTTLSeconds     = 7200
)

// leaseContext is the context column of the notices the bus sends.
const leaseContext = "lease"

type LeaseAcquireResult struct {
	Lease     string `json:"lease"`
	State     string `json:"state"` // "held" or "queued"
	Holder    string `json:"holder"`
	GrantedAt int64  `json:"granted_at"` // the holder's grant time, unix ms
	ExpiresAt int64  `json:"expires_at"` // the holder's expiry, unix ms
	// Renewed: the caller already held the lease and this call extended it.
	Renewed  bool `json:"renewed"`
	Position int  `json:"position,omitempty"` // queued only; 1 is next
	Waiters  int  `json:"waiters"`            // queue length
}

type LeaseReleaseResult struct {
	Lease string `json:"lease"`
	Was   string `json:"was"` // "held", "queued" or "none"
}

type ResourceLease struct {
	Name      string                `json:"lease"`
	Holder    string                `json:"holder"`
	GrantedAt int64                 `json:"granted_at"`
	ExpiresAt int64                 `json:"expires_at"`
	Waiters   []ResourceLeaseWaiter `json:"waiters"`
}

type ResourceLeaseWaiter struct {
	Name     string `json:"name"`
	QueuedAt int64  `json:"queued_at"`
}

func validateLeaseName(name string) error {
	ok := len(name) <= 128
	for _, seg := range strings.Split(name, "/") {
		if seg == "" || seg == "." || seg == ".." {
			ok = false
		}
		for _, c := range seg {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '.' && c != '_' && c != '-' {
				ok = false
			}
		}
	}
	if !ok {
		return errf("validation", false, "lease must be /-separated segments of a-z, 0-9, ., _ and -, at most 128 bytes")
	}
	return nil
}

func leaseTTLMs(ttlSeconds int) (int64, error) {
	if ttlSeconds == 0 {
		ttlSeconds = LeaseDefaultTTLSeconds
	}
	if ttlSeconds < 0 || ttlSeconds > LeaseMaxTTLSeconds {
		return 0, errf("validation", false, "ttl_seconds must be between 1 and %d (default %d)", LeaseMaxTTLSeconds, LeaseDefaultTTLSeconds)
	}
	return int64(ttlSeconds) * 1000, nil
}

// leaseNotice writes one bus-sent direct message to dm/<to>, creating the inbox if it is missing.
func (b *Bus) leaseNotice(tx *sql.Tx, to, typ, subject, content string, meta map[string]string) error {
	if err := b.insertChannelIfMissing(tx, DMChannel(to), "ordinary"); err != nil {
		return err
	}
	_, err := b.insertMessage(tx, LeaseSenderName, leaseContext, SendInput{
		Channel: DMChannel(to), Type: typ, Subject: subject, Content: content, Metadata: meta,
	}, "ordinary")
	return internal(err)
}

// passLease hands lease to its first waiter (grant notice included) or deletes the row; next is "" when nobody waited.
func (b *Bus) passLease(tx *sql.Tx, lease string, now int64) (next string, err error) {
	var id, queuedAt, ttlMs int64
	err = tx.QueryRow("SELECT id, waiter, queued_at, ttl_ms FROM resource_lease_waiters WHERE name=? ORDER BY id LIMIT 1", lease).Scan(&id, &next, &queuedAt, &ttlMs)
	if err == sql.ErrNoRows {
		_, err = tx.Exec("DELETE FROM resource_leases WHERE name=?", lease)
		return "", internal(err)
	}
	if err != nil {
		return "", internal(err)
	}
	if _, err = tx.Exec("UPDATE resource_leases SET holder=?, granted_at=?, expires_at=? WHERE name=?", next, now, now+ttlMs, lease); err != nil {
		return "", internal(err)
	}
	if _, err = tx.Exec("DELETE FROM resource_lease_waiters WHERE id=?", id); err != nil {
		return "", internal(err)
	}
	waited := max(now-queuedAt, 0)
	content := fmt.Sprintf("You now hold the lease %q. You waited %d seconds; the lease lasts %d seconds from this message. Call lease_acquire again before then to renew it, and lease_release when you are done. If you no longer need it, call lease_release now. No reply is needed.", lease, waited/1000, ttlMs/1000)
	err = b.leaseNotice(tx, next, LeaseGrantedType, "Lease granted: "+lease, content,
		map[string]string{"lease": lease, "wait_ms": strconv.FormatInt(waited, 10)})
	return next, err
}

// moveLeases hands the leases and queue places of from, a name a rename just
// ended, to its new name (#112), keeping times and queue order. Where to is
// already queued on the same lease the earlier place stays; a lease to now
// holds needs no place of its own. No notice is sent.
func moveLeases(tx *sql.Tx, from, to string) error {
	for _, st := range []struct {
		query string
		args  []any
	}{
		{"UPDATE resource_leases SET holder=? WHERE holder=?", []any{to, from}},
		// to queued behind from on a lease: to's place goes.
		{"DELETE FROM resource_lease_waiters WHERE waiter=? AND id > (SELECT min(w.id) FROM resource_lease_waiters w WHERE w.name=resource_lease_waiters.name AND w.waiter=?)", []any{to, from}},
		// to queued ahead of from: from's place goes.
		{"DELETE FROM resource_lease_waiters WHERE waiter=? AND EXISTS (SELECT 1 FROM resource_lease_waiters w WHERE w.name=resource_lease_waiters.name AND w.waiter=?)", []any{from, to}},
		{"UPDATE resource_lease_waiters SET waiter=? WHERE waiter=?", []any{to, from}},
		{"DELETE FROM resource_lease_waiters WHERE waiter=? AND EXISTS (SELECT 1 FROM resource_leases l WHERE l.name=resource_lease_waiters.name AND l.holder=?)", []any{to, to}},
	} {
		if _, err := tx.Exec(st.query, st.args...); err != nil {
			return internal(err)
		}
	}
	return nil
}

// settleLeases drops waiters with no live session, then passes on or deletes every lapsed lease and tells its old holder.
func (b *Bus) settleLeases(tx *sql.Tx, now int64) error {
	cutoff, grace, err := b.livenessCutoff(tx, now)
	if err != nil {
		return err
	}
	const notLive = "NOT EXISTS (SELECT 1 FROM sessions WHERE sender=%s AND heartbeat>=?)"
	if _, err := tx.Exec("DELETE FROM resource_lease_waiters WHERE "+fmt.Sprintf(notLive, "waiter"), cutoff); err != nil {
		return internal(err)
	}
	// During a wake grace the expiry test matches nothing; a holder with no session still lapses.
	expiry := now
	if grace {
		expiry = -1
	}
	rows, err := tx.Query("SELECT name, holder FROM resource_leases WHERE "+fmt.Sprintf(notLive, "holder")+" OR expires_at<=?", cutoff, expiry)
	if err != nil {
		return internal(err)
	}
	type lapsed struct{ name, holder string }
	var ls []lapsed
	for rows.Next() {
		var l lapsed
		if err := rows.Scan(&l.name, &l.holder); err != nil {
			_ = rows.Close()
			return internal(err)
		}
		ls = append(ls, l)
	}
	if err := rows.Err(); err != nil {
		return internal(err)
	}
	_ = rows.Close()
	for _, l := range ls {
		next, err := b.passLease(tx, l.name, now)
		if err != nil {
			return err
		}
		content := fmt.Sprintf("Your lease %q lapsed (it ran out, or your session ended) and is now free. Another agent may take it at any time: stop using the resource, or call lease_acquire again first. No reply is needed.", l.name)
		if next != "" {
			content = fmt.Sprintf("Your lease %q lapsed (it ran out, or your session ended) and now belongs to %q. Stop using the resource. If you still need it, call lease_acquire to join the queue. No reply is needed.", l.name, next)
		}
		if err := b.leaseNotice(tx, l.holder, LeaseLostType, "Lease lost: "+l.name, content, map[string]string{"lease": l.name}); err != nil {
			return err
		}
	}
	return nil
}

// leaseRowsExist reports whether any lease row exists, without a write transaction.
func (b *Bus) leaseRowsExist() (bool, error) {
	var some bool
	if err := b.db.QueryRow("SELECT EXISTS(SELECT 1 FROM resource_leases)").Scan(&some); err != nil {
		return false, internal(err)
	}
	return some, nil
}

// settleLeasesIfAny runs settleLeases in its own transaction when at least one lease row exists.
func (b *Bus) settleLeasesIfAny() error {
	if some, err := b.leaseRowsExist(); err != nil || !some {
		return err
	}
	tx, err := b.db.Begin()
	if err != nil {
		return internal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := b.settleLeases(tx, b.nowMs()); err != nil {
		return err
	}
	return internal(tx.Commit())
}

// LeaseAcquire takes the lease, renews it for its holder, or queues the caller.
func (b *Bus) LeaseAcquire(as, lease string, ttlSeconds int) (LeaseAcquireResult, error) {
	if err := b.auth(b.db, as); err != nil {
		return LeaseAcquireResult{}, err
	}
	if err := validateLeaseName(lease); err != nil {
		return LeaseAcquireResult{}, err
	}
	ttl, err := leaseTTLMs(ttlSeconds)
	if err != nil {
		return LeaseAcquireResult{}, err
	}
	if !b.limits.allow(as, 0, b.Now()) {
		return LeaseAcquireResult{}, errf("rate_limited", true, "send_messages_per_second rate limit exceeded for %s", as)
	}
	tx, err := b.db.Begin()
	if err != nil {
		return LeaseAcquireResult{}, internal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := b.auth(tx, as); err != nil {
		return LeaseAcquireResult{}, err
	}
	now := b.nowMs()
	var heldBefore string
	if err := tx.QueryRow("SELECT holder FROM resource_leases WHERE name=?", lease).Scan(&heldBefore); err != nil && err != sql.ErrNoRows {
		return LeaseAcquireResult{}, internal(err)
	}
	// A queued caller's own poll may settle its grant, which must use the new TTL.
	if _, err := tx.Exec("UPDATE resource_lease_waiters SET ttl_ms=? WHERE name=? AND waiter=?", ttl, lease, as); err != nil {
		return LeaseAcquireResult{}, internal(err)
	}
	if err := b.settleLeases(tx, now); err != nil {
		return LeaseAcquireResult{}, err
	}
	res := LeaseAcquireResult{Lease: lease}
	err = tx.QueryRow("SELECT holder, granted_at, expires_at FROM resource_leases WHERE name=?", lease).Scan(&res.Holder, &res.GrantedAt, &res.ExpiresAt)
	switch {
	case err == sql.ErrNoRows:
		res.State, res.Holder, res.GrantedAt, res.ExpiresAt = "held", as, now, now+ttl
		_, err = tx.Exec("INSERT INTO resource_leases(name,holder,granted_at,expires_at) VALUES(?,?,?,?)", lease, as, now, res.ExpiresAt)
	case err != nil:
		return LeaseAcquireResult{}, internal(err)
	case res.Holder == as:
		res.State, res.Renewed = "held", heldBefore == as
		res.ExpiresAt = now + ttl
		_, err = tx.Exec("UPDATE resource_leases SET expires_at=? WHERE name=?", res.ExpiresAt, lease)
	default:
		res.State = "queued"
		_, err = tx.Exec("INSERT INTO resource_lease_waiters(name,waiter,queued_at,ttl_ms) VALUES(?,?,?,?) ON CONFLICT(name, waiter) DO UPDATE SET ttl_ms=excluded.ttl_ms", lease, as, now, ttl)
	}
	if err != nil {
		return LeaseAcquireResult{}, internal(err)
	}
	if err = tx.QueryRow("SELECT count(*) FROM resource_lease_waiters WHERE name=?", lease).Scan(&res.Waiters); err != nil {
		return LeaseAcquireResult{}, internal(err)
	}
	if res.State == "queued" {
		err = tx.QueryRow("SELECT count(*) FROM resource_lease_waiters WHERE name=? AND id<=(SELECT id FROM resource_lease_waiters WHERE name=? AND waiter=?)", lease, lease, as).Scan(&res.Position)
		if err != nil {
			return LeaseAcquireResult{}, internal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return LeaseAcquireResult{}, internal(err)
	}
	return res, nil
}

// LeaseRelease gives the lease up (it passes to the next waiter) or leaves the queue.
func (b *Bus) LeaseRelease(as, lease string) (LeaseReleaseResult, error) {
	if err := b.auth(b.db, as); err != nil {
		return LeaseReleaseResult{}, err
	}
	if err := validateLeaseName(lease); err != nil {
		return LeaseReleaseResult{}, err
	}
	tx, err := b.db.Begin()
	if err != nil {
		return LeaseReleaseResult{}, internal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := b.auth(tx, as); err != nil {
		return LeaseReleaseResult{}, err
	}
	now := b.nowMs()
	if err := b.settleLeases(tx, now); err != nil {
		return LeaseReleaseResult{}, err
	}
	res := LeaseReleaseResult{Lease: lease, Was: "none"}
	var holder string
	err = tx.QueryRow("SELECT holder FROM resource_leases WHERE name=?", lease).Scan(&holder)
	if err != nil && err != sql.ErrNoRows {
		return LeaseReleaseResult{}, internal(err)
	}
	if err == nil && holder == as {
		if _, err = b.passLease(tx, lease, now); err != nil {
			return LeaseReleaseResult{}, err
		}
		res.Was = "held"
	} else {
		r, err := tx.Exec("DELETE FROM resource_lease_waiters WHERE name=? AND waiter=?", lease, as)
		if err != nil {
			return LeaseReleaseResult{}, internal(err)
		}
		if n, _ := r.RowsAffected(); n > 0 {
			res.Was = "queued"
		}
	}
	if err := tx.Commit(); err != nil {
		return LeaseReleaseResult{}, internal(err)
	}
	return res, nil
}

// LeaseList returns every lease with its queue, sorted by name. With no lease row it takes no write lock (an
// unlocked check); otherwise one transaction settles the lapsed leases and reads both tables.
// shortcut: no cap on leases per identity, queue length or lease_list's result size, upgrade if a use case names a scale.
func (b *Bus) LeaseList(as string) ([]ResourceLease, error) {
	if err := b.auth(b.db, as); err != nil {
		return nil, err
	}
	if some, err := b.leaseRowsExist(); err != nil || !some {
		return []ResourceLease{}, err
	}
	tx, err := b.db.Begin()
	if err != nil {
		return nil, internal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := b.settleLeases(tx, b.nowMs()); err != nil {
		return nil, err
	}
	rows, err := tx.Query("SELECT name, holder, granted_at, expires_at FROM resource_leases ORDER BY name")
	if err != nil {
		return nil, internal(err)
	}
	out := []ResourceLease{}
	for rows.Next() {
		l := ResourceLease{Waiters: []ResourceLeaseWaiter{}}
		if err := rows.Scan(&l.Name, &l.Holder, &l.GrantedAt, &l.ExpiresAt); err != nil {
			_ = rows.Close()
			return nil, internal(err)
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err)
	}
	_ = rows.Close()
	for i := range out {
		wr, err := tx.Query("SELECT waiter, queued_at FROM resource_lease_waiters WHERE name=? ORDER BY id", out[i].Name)
		if err != nil {
			return nil, internal(err)
		}
		for wr.Next() {
			var w ResourceLeaseWaiter
			if err := wr.Scan(&w.Name, &w.QueuedAt); err != nil {
				_ = wr.Close()
				return nil, internal(err)
			}
			out[i].Waiters = append(out[i].Waiters, w)
		}
		if err := wr.Err(); err != nil {
			_ = wr.Close()
			return nil, internal(err)
		}
		_ = wr.Close()
	}
	if err := tx.Commit(); err != nil {
		return nil, internal(err)
	}
	return out, nil
}
