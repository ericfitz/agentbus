package bus

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

type EditInput struct {
	ID int64 `json:"id"`
	// Subject is nil to keep the current revision's subject; a pointer to
	// "" clears it (the same shape as TaskPatch.Subject).
	Subject  *string           `json:"subject,omitempty" jsonschema:"one-line summary shown as the memory's title; omit to keep the current one, pass an empty string to clear it"`
	Content  string            `json:"content"`
	Type     string            `json:"type,omitempty"`
	Metadata map[string]string `json:"metadata,omitempty"`
	// Tags is nil to keep the current revision's tags; an empty list clears
	// them.
	Tags           []string `json:"tags,omitempty"`
	IdempotencyKey string   `json:"idempotency_key,omitempty"`
}

type EditResult struct {
	Seq      int64 `json:"seq"`
	MemoryID int64 `json:"memory_id"`
	Revision int64 `json:"revision"`
	Replaced int64 `json:"replaced"`
}

func (b *Bus) GetMemory(as string, id int64) (Message, error) {
	if err := b.auth(b.db, as); err != nil {
		return Message{}, err
	}
	rows, err := b.db.Query("SELECT "+messageCols("messages")+" FROM messages WHERE memory_id=? AND tombstone=0"+notPruned("messages")+" ORDER BY revision DESC LIMIT 1", id)
	if err != nil {
		return Message{}, internal(err)
	}
	defer func() { _ = rows.Close() }()
	msgs, err := scanMessages(rows)
	if err != nil {
		return Message{}, internal(err)
	}
	if len(msgs) == 0 {
		return Message{}, errf("not_found", false, "memory %d has no live revision", id)
	}
	return msgs[0], nil
}

// MemoryRevisions returns every revision of memory id, oldest first,
// including tombstoned ones, so a reader can browse a memory's history.
// Old revisions are only kept for tombstone_min_hours; after that the list
// shrinks to whatever the tick has not purged yet.
func (b *Bus) MemoryRevisions(as string, id int64) ([]Message, error) {
	if err := b.auth(b.db, as); err != nil {
		return nil, err
	}
	rows, err := b.db.Query("SELECT "+messageCols("messages")+" FROM messages WHERE memory_id=? ORDER BY revision ASC", id)
	if err != nil {
		return nil, internal(err)
	}
	defer func() { _ = rows.Close() }()
	msgs, err := scanMessages(rows)
	if err != nil {
		return nil, internal(err)
	}
	if len(msgs) == 0 {
		return nil, errf("not_found", false, "memory %d does not exist", id)
	}
	return msgs, nil
}

// liveRevision reads a memory's current live revision (seq, revision, channel).
// It runs against either b.db or a *sql.Tx so callers can read outside a
// transaction first and repeat the read inside one before committing writes.
// It treats a pruned memory as absent, like a deleted one.
func liveRevision(q queryRower, id int64) (seq, revision int64, channel string, err error) {
	return liveRevisionWhere(q, id, notPruned("messages"))
}

// liveRevisionAny is liveRevision including pruned memories, for the
// human-facing paths that act on them.
func liveRevisionAny(q queryRower, id int64) (seq, revision int64, channel string, err error) {
	return liveRevisionWhere(q, id, "")
}

func liveRevisionWhere(q queryRower, id int64, extra string) (seq, revision int64, channel string, err error) {
	err = q.QueryRow("SELECT seq, revision, channel FROM messages WHERE memory_id=? AND tombstone=0"+extra, id).Scan(&seq, &revision, &channel)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, "", errf("not_found", false, "memory %d has no live revision", id)
	}
	if err != nil {
		return 0, 0, "", internal(err)
	}
	return seq, revision, channel, nil
}

// editSubject resolves the subject the next revision stores: the edit's own
// when set, else the live revision's (seq), so an edit that omits it keeps
// it. Runs on b.db for the preflight and again on the write tx against the
// committed live revision, like the tags.
func editSubject(q queryRower, in EditInput, seq int64) (string, error) {
	if in.Subject != nil {
		return *in.Subject, nil
	}
	var s string
	if err := q.QueryRow("SELECT subject FROM messages WHERE seq=?", seq).Scan(&s); err != nil {
		return "", internal(err)
	}
	return s, nil
}

// EditMemory tombstones a memory's current revision and inserts the next one
// in a single transaction. Ordering: auth and payload-shape validation (no
// mutable-state reads) come first, then the idempotency receipt lookup, and
// only then the mutable live-revision lookup that learns the memory's
// channel (R2) — a keyed retry must replay its stored result even if the
// memory has since been deleted, rather than failing not_found. The hook and
// capacity check run before any transaction is opened so a later task's
// external hook and eviction do not run under the writer lock; the receipt
// check, ownership check, and live-revision lookup are then repeated inside
// the transaction against the committed state before charging the rate
// limit and writing.
func (b *Bus) EditMemory(as string, in EditInput) (EditResult, error) {
	if err := b.auth(b.db, as); err != nil {
		return EditResult{}, err
	}
	if in.Content == "" {
		return EditResult{}, errf("validation", false, "content is required")
	}
	if in.Subject != nil {
		s, err := normalizeSubject(*in.Subject)
		if err != nil {
			return EditResult{}, err
		}
		in.Subject = &s
	}
	if in.Tags != nil {
		var err error
		if in.Tags, err = NormalizeTags(in.Tags); err != nil {
			return EditResult{}, err
		}
		if in.Tags == nil {
			in.Tags = []string{} // stays non-nil: "clear", not "keep"
		}
	}

	key := in.IdempotencyKey
	in.IdempotencyKey = ""

	// Serialize concurrent calls sharing this (sender, key) so two racing
	// retries can't both miss the receipt check below and both run the
	// inspection hook before either commits (I3). Released on every return
	// path through commit.
	if key != "" {
		defer b.lockKey(as, key)()
	}

	// Cheap read-only replay check before any mutable-state lookup (R2): a
	// keyed retry must replay its stored result even if the memory it named
	// has since been deleted, rather than failing not_found.
	if prev, hit, err := b.checkReceipt(b.db, as, key, in); err != nil {
		return EditResult{}, err
	} else if hit {
		var r EditResult
		if err := json.Unmarshal(prev, &r); err != nil {
			return EditResult{}, internal(err)
		}
		return r, nil
	}

	// Mutable-state lookup, now safely after the receipt check: learn the
	// channel from the memory's current live revision. Repeated inside the
	// transaction below so the tombstone/insert pair is computed against the
	// committed state.
	liveSeq, _, channel, err := liveRevision(b.db, in.ID)
	if err != nil {
		return EditResult{}, err
	}
	if IsTaskChannel(channel) {
		return EditResult{}, errf("validation", false, "%s is a task list; use task_create, task_update, task_claim, task_release", channel)
	}
	tags := in.Tags
	if tags == nil {
		if tags, err = tagsOf(b.db, liveSeq); err != nil {
			return EditResult{}, internal(err)
		}
	}
	subject, err := editSubject(b.db, in, liveSeq)
	if err != nil {
		return EditResult{}, err
	}
	if err := refuseReservedType(in.Type); err != nil {
		return EditResult{}, err
	}
	send := SendInput{Channel: channel, Subject: subject, Content: in.Content, Type: in.Type, Metadata: in.Metadata, Tags: tags}

	// Preflight envelope-size gate (C1): must run before inspect and
	// checkCapacity so an oversized input can never trigger the hook or
	// inline eviction. Re-checked authoritatively on the write tx below,
	// since context could change between here and there.
	if _, _, err := b.sendEnvelope(b.db, as, send, true); err != nil {
		return EditResult{}, err
	}

	if err := b.inspect("edit_memory", as, in); err != nil {
		return EditResult{}, err
	}
	if err := b.checkCapacity(); err != nil {
		return EditResult{}, err
	}

	tx, err := b.db.Begin()
	if err != nil {
		return EditResult{}, internal(err)
	}
	defer func() { _ = tx.Rollback() }()

	// Re-verify ownership on the transaction that is about to write (R3): a
	// process stalled past the 30s heartbeat window may have lost this name
	// to a newer registration between the preflight check above and here.
	if err := b.auth(tx, as); err != nil {
		return EditResult{}, err
	}

	// Re-check inside the transaction: closes the race where two edits with
	// the same key both passed the read-only check above concurrently.
	if prev, hit, err := b.checkReceipt(tx, as, key, in); err != nil {
		return EditResult{}, err
	} else if hit {
		var r EditResult
		if err := json.Unmarshal(prev, &r); err != nil {
			return EditResult{}, internal(err)
		}
		return r, nil
	}

	// Re-read the live revision against committed state: it may have moved
	// (or been deleted) between the read-only lookup above and this point.
	curSeq, curRev, _, err := liveRevision(tx, in.ID)
	if err != nil {
		return EditResult{}, err
	}
	// Re-resolve "keep" tags against the committed live revision: it may
	// have moved between the read-only lookup above and this point.
	tags = in.Tags
	if tags == nil {
		if tags, err = tagsOf(tx, curSeq); err != nil {
			return EditResult{}, internal(err)
		}
	}
	send.Tags = tags
	// Re-resolve "keep" subject against the committed live revision, like
	// the tags above.
	if send.Subject, err = editSubject(tx, in, curSeq); err != nil {
		return EditResult{}, err
	}

	// Authoritative envelope-size gate (R4/C1): same check as the preflight
	// above, re-read on the write transaction.
	context, size, err := b.sendEnvelope(tx, as, send, true)
	if err != nil {
		return EditResult{}, err
	}

	// Charge the rate limit only for an edit that has cleared the hook and
	// capacity checks and is about to be accepted; a receipt replay never
	// reaches this line, so replays are free. Charged with the same size
	// used for the gate above (R4).
	if !b.limits.allow(as, size, b.Now()) {
		return EditResult{}, errf("rate_limited", true, "send_messages_per_second rate limit exceeded for %s", as)
	}

	if _, err := tx.Exec("UPDATE messages SET tombstone=1, tombstone_at=? WHERE seq=?", b.nowMs(), curSeq); err != nil {
		return EditResult{}, internal(err)
	}
	// The old revision's embedding vector is now stale; remove it rather
	// than waiting for the FK cascade, which only fires at purge, up to 72h
	// later (R6a). embeddings holds live revisions only; a failure record
	// for the tombstoned revision goes with it (#55).
	for _, q := range []string{"DELETE FROM embeddings WHERE seq=?", "DELETE FROM embed_failures WHERE seq=?"} {
		if _, err := tx.Exec(q, curSeq); err != nil {
			return EditResult{}, internal(err)
		}
	}
	seq, err := b.insertMessage(tx, as, context, send, "ordinary")
	if err != nil {
		return EditResult{}, internal(err)
	}
	if _, err := tx.Exec("UPDATE messages SET memory_id=?, revision=? WHERE seq=?", in.ID, curRev+1, seq); err != nil {
		return EditResult{}, internal(err)
	}
	// EditMemory already refused a task channel above (IsTaskChannel), so
	// this is always a genuine memory (ADR 0013).
	now := b.nowMs()
	if _, err := tx.Exec(memoryAccessUpsertSQL, in.ID, now, now); err != nil {
		return EditResult{}, internal(err)
	}
	res := EditResult{Seq: seq, MemoryID: in.ID, Revision: curRev + 1, Replaced: curSeq}
	if err := b.storeReceipt(tx, as, key, in, res); err != nil {
		return EditResult{}, internal(err)
	}
	if err := tx.Commit(); err != nil {
		return EditResult{}, internal(err)
	}
	b.embedSoon()
	return res, nil
}

// DeleteMemory tombstones a memory's live revision without inserting a new
// one. Ordering mirrors EditMemory: the receipt check and hook run before any
// transaction is opened, then ownership, the receipt check, and the
// live-revision lookup are repeated inside the transaction against
// committed state before charging the rate limit and writing. Delete never
// inserts, so it never calls checkCapacity.
func (b *Bus) DeleteMemory(as string, id int64, key string) error {
	if err := b.auth(b.db, as); err != nil {
		return err
	}
	payload := map[string]any{"delete": id}

	// Serialize concurrent calls sharing this (sender, key) so two racing
	// retries can't both miss the receipt check below and both run the
	// inspection hook before either commits (I3). Released on every return
	// path through commit.
	if key != "" {
		defer b.lockKey(as, key)()
	}

	// Cheap read-only replay check before paying for the hook work below. A
	// stored (empty) result means this delete already committed.
	if _, hit, err := b.checkReceipt(b.db, as, key, payload); err != nil {
		return err
	} else if hit {
		return nil
	}

	// Mutable-state lookup, now safely after the receipt check (R2): learn
	// the channel from the memory's current live revision, so a task-list
	// delete_memory is refused before the hook runs for a request that will
	// always be refused. Repeated inside the transaction below against
	// committed state.
	_, _, channel, err := liveRevision(b.db, id)
	if err != nil {
		return err
	}
	if IsTaskChannel(channel) {
		return errf("validation", false, "%s is a task list; use task_create, task_update, task_claim, task_release", channel)
	}

	if err := b.inspect("delete_memory", as, payload); err != nil {
		return err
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

	// Re-check inside the transaction: closes the race where two deletes with
	// the same key both passed the read-only check above concurrently.
	if _, hit, err := b.checkReceipt(tx, as, key, payload); err != nil {
		return err
	} else if hit {
		return nil
	}

	// Re-read the live revision against committed state: it may have moved
	// (or already been deleted) between the read-only check above and here.
	seq, _, channel, err := liveRevision(tx, id)
	if err != nil {
		return err
	}
	if IsTaskChannel(channel) {
		return errf("validation", false, "%s is a task list; use task_create, task_update, task_claim, task_release", channel)
	}

	// Charge the rate limit only for a delete that has cleared the hook check
	// and is about to be accepted; a receipt replay never reaches this line,
	// so replays are free. Delete inserts nothing, so it charges one
	// operation and zero bytes.
	if !b.limits.allow(as, 0, b.Now()) {
		return errf("rate_limited", true, "send_messages_per_second rate limit exceeded for %s", as)
	}

	// DeleteMemory already refused a task channel above, so id never names
	// a task here; tombstoneMemoryRow drops its memory_access row along with
	// it (ADR 0013).
	ok, err := b.tombstoneMemoryRow(tx, id, seq)
	if err != nil {
		return internal(err)
	}
	if !ok {
		return errf("not_found", false, "memory %d has no live revision", id)
	}
	if err := b.storeReceipt(tx, as, key, payload, nil); err != nil {
		return internal(err)
	}
	return internal(tx.Commit())
}

// tombstoneMemoryRow is DeleteMemory's write, factored out so the tick's
// memory-expiry step (ADR 0013) can run the same write with no caller
// identity to check; task_update's delete and the standing-list cleanup
// (#119) use it for task rows too. It tombstones seq (a memory's or task's
// presumed-live revision),
// drops its now-stale embedding rather than waiting for the FK cascade
// (which only fires at purge, up to 72h later, R6a), and removes the
// memory's memory_access row. The "AND tombstone=0" guard and the
// RowsAffected check mean a memory edited or already deleted out from under
// a stale (memoryID, seq) pair between the caller's read and this write is
// left alone rather than wrongly finished off; ok reports whether seq was
// actually tombstoned here.
func (b *Bus) tombstoneMemoryRow(tx *sql.Tx, memoryID, seq int64) (ok bool, err error) {
	r, err := tx.Exec("UPDATE messages SET tombstone=1, tombstone_at=? WHERE seq=? AND tombstone=0", b.nowMs(), seq)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 0 {
		return false, nil
	}
	// A tombstoned row keeps neither its vector nor its failure record (#55).
	for _, q := range []string{"DELETE FROM embeddings WHERE seq=?", "DELETE FROM embed_failures WHERE seq=?"} {
		if _, err := tx.Exec(q, seq); err != nil {
			return false, err
		}
	}
	if _, err := tx.Exec("DELETE FROM memory_access WHERE memory_id=?", memoryID); err != nil {
		return false, err
	}
	return true, nil
}

// TouchMemoryAccess records a serve for every id already carrying a live
// memory_access row (ADR 0013, #53): it sets accessed_at to now and adds 1
// to served_count, once per distinct id per call. get_memory and a search
// hit call it once, batched, after their results are known. It only
// updates, never inserts: a memory with no row (every task, by construction:
// insertMessage skips one for a task channel) stays without one, since
// giving a task row a memory_access row would let memory expiry delete it.
// A pruned row is skipped. Called from the mcpserver tool handlers only, so
// the TUI and CLI, which call Search and GetMemory directly on the bus,
// never touch it; history and receive never call it either.
func (b *Bus) TouchMemoryAccess(ids []int64) error {
	if err := b.errRestartRequired(); err != nil {
		return err
	}
	seen := make(map[int64]bool, len(ids))
	args := make([]any, 0, len(ids)+1)
	args = append(args, b.nowMs())
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			args = append(args, id)
		}
	}
	if len(args) == 1 {
		return nil
	}
	_, err := b.db.Exec("UPDATE memory_access SET accessed_at=?, served_count=served_count+1 WHERE pruned_at IS NULL AND memory_id IN (?"+strings.Repeat(",?", len(args)-2)+")", args...)
	return internal(err)
}
