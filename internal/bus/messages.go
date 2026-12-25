package bus

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"
)

type SendInput struct {
	Channel        string            `json:"channel"`
	Subject        string            `json:"subject" jsonschema:"required one-line summary (1-200 characters) shown as the message's title and matched by search"`
	Content        string            `json:"content"`
	Type           string            `json:"type,omitempty"`
	ReplyTo        *int64            `json:"reply_to,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	Tags           []string          `json:"tags,omitempty"`
	IdempotencyKey string            `json:"idempotency_key,omitempty"`
}

type SendResult struct {
	Seq      int64  `json:"seq"`
	MemoryID *int64 `json:"memory_id,omitempty"`
}

type Message struct {
	Seq       int64  `json:"seq"`
	Channel   string `json:"channel"`
	Sender    string `json:"sender"`
	Context   string `json:"context"`
	CreatedAt int64  `json:"created_at"`
	Type      string `json:"type,omitempty"`
	// Subject is the message's one-line title; empty when it has none.
	Subject  string            `json:"subject,omitempty"`
	Content  string            `json:"content"`
	ReplyTo  *int64            `json:"reply_to,omitempty"`
	Metadata map[string]string `json:"metadata,omitempty"`
	MemoryID *int64            `json:"memory_id,omitempty"`
	Revision *int64            `json:"revision,omitempty"`
	// Tags is the message's lowercase tag set, sorted; empty when the
	// message carries none.
	Tags []string `json:"tags,omitempty"`
	// MatchedTags is set on a message delivered through a tag subscription:
	// the tags of the sets it satisfied. Absent on channel deliveries.
	MatchedTags []string `json:"matched_tags,omitempty"`
}

// messageCols lists the message columns qualified by alias, plus the
// message's tags as one space-separated string. message_tags rows are keyed
// (seq, tag), so the ordered subquery walks the primary key and the string
// comes back sorted; scanMessages splits it on spaces.
func messageCols(alias string) string {
	cols := strings.Split("seq, channel, sender, context, created_at, type, subject, content, reply_to, metadata, memory_id, revision", ", ")
	for i, c := range cols {
		cols[i] = alias + "." + c
	}
	return strings.Join(cols, ", ") + ", (SELECT group_concat(tag, ' ') FROM (SELECT tag FROM message_tags WHERE seq=" + alias + ".seq ORDER BY tag))"
}

// decodeJSONFields unmarshals the metadata JSON column (NULL as nil) into
// m, shared by every row scan of a messages row.
func decodeJSONFields(m Message, meta *string) (Message, error) {
	if meta != nil {
		if err := json.Unmarshal([]byte(*meta), &m.Metadata); err != nil {
			return m, err
		}
	}
	return m, nil
}

func scanMessages(rows *sql.Rows) ([]Message, error) {
	out := []Message{}
	err := scanMessageRows(rows, nil, func(m Message) { out = append(out, m) })
	return out, err
}

// scanMessageRows scans rows whose columns are messageCols followed by one
// extra column, scanned into extra when it is non-nil, and calls add with
// each decoded message. textSearch uses it to read bm25 alongside the row;
// the caller reads extra inside add.
func scanMessageRows(rows *sql.Rows, extra any, add func(Message)) error {
	for rows.Next() {
		var m Message
		var meta, tags *string
		dest := []any{&m.Seq, &m.Channel, &m.Sender, &m.Context, &m.CreatedAt, &m.Type, &m.Subject, &m.Content, &m.ReplyTo, &meta, &m.MemoryID, &m.Revision, &tags}
		if extra != nil {
			dest = append(dest, extra)
		}
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		m, err := decodeJSONFields(m, meta)
		if err != nil {
			return err
		}
		if tags != nil {
			m.Tags = strings.Fields(*tags)
		}
		add(m)
	}
	return rows.Err()
}

// envelopeBytes measures the serialized size of a Message. Message holds only
// strings, ints, and pointers/maps/slices of those, so json.Marshal cannot fail.
func envelopeBytes(m Message) int {
	j, _ := json.Marshal(m)
	return len(j)
}

// validateSendShape checks in without touching mutable state: the required
// fields, and that a DM is not addressed to the sender's own inbox (receive
// and wait skip your own messages, so it would never be delivered). The
// owner match is exact: "Sam/impl" may message dm/Sam and the reverse. It
// runs before the idempotency receipt lookup (R2) so a keyed
// retry is judged by its own payload, not by a downstream lookup that can
// fail for reasons unrelated to whether this exact payload was already
// accepted (e.g. its channel or reply_to target being evicted since).
func validateSendShape(as string, in SendInput) error {
	if in.Channel == "" || in.Content == "" {
		return errf("validation", false, "channel and content are required")
	}
	if owner, ok := dmOwner(in.Channel); ok && owner == as {
		return errf("validation", false, "cannot send a direct message to yourself; %s is your own inbox", in.Channel)
	}
	return refuseReservedType(in.Type)
}

// refuseReservedType refuses the message types only the bus writes. Every
// path that takes a caller's type (send, edit_memory) calls it.
func refuseReservedType(typ string) error {
	if skeletonIs(typ, LeaseGrantedType, LeaseLostType, TaskAssignedType) {
		return errf("validation", false, "type %q is reserved for agentbus", typ)
	}
	return nil
}

// maxSubjectRunes bounds a message subject (ADR 0010).
const maxSubjectRunes = 200

// normalizeSubject trims s; an empty result means no subject. A character
// lineRule refuses or more than maxSubjectRunes characters is a validation error naming the
// field, like the tag checks. Task subjects never come through here: task
// documents keep their own rule (validateTaskSubject).
func normalizeSubject(s string) (string, error) {
	s = strings.TrimSpace(s)
	if err := lineRule(s); err != nil {
		return "", errf("validation", false, "subject %v", err)
	}
	if utf8.RuneCountInString(s) > maxSubjectRunes {
		return "", errf("validation", false, "subject must be at most %d characters", maxSubjectRunes)
	}
	return s, nil
}

// validateSendRefs checks the mutable state a send depends on: the channel
// must exist (its kind decides memory vs ordinary), and reply_to, if set,
// must name a real message; a pruned or deleted memory counts as missing
// (#56, #63, ADR 0033 item 21), so the same not_found reveals nothing. Kept separate from
// validateSendShape so it runs only after the idempotency receipt lookup
// (R2).
func (b *Bus) validateSendRefs(q queryRower, in SendInput) (kind string, err error) {
	switch err := q.QueryRow("SELECT kind FROM channels WHERE name=?", in.Channel).Scan(&kind); {
	case errors.Is(err, sql.ErrNoRows):
		if owner, ok := dmOwner(in.Channel); ok {
			return "", errf("not_found", false, "%q has never registered; direct messages reach only known identities (see discover)", owner)
		}
		return "", errf("not_found", false, "channel %q does not exist; create it first", in.Channel)
	case err != nil:
		return "", internal(err)
	}
	if in.ReplyTo != nil {
		var n int
		// A memory's seq is a valid target only while the memory has a live,
		// unpruned revision (#63): pruned and deleted memories both answer
		// not_found, so a reply cannot tell them apart. Task rows also carry
		// a memory_id but are outside that rule (a deleted task stays a
		// valid target, as before #63), as is every ordinary message.
		const live = "EXISTS (SELECT 1 FROM messages lv WHERE lv.memory_id=messages.memory_id AND lv.tombstone=0"
		if err := q.QueryRow("SELECT count(*) FROM messages WHERE seq=? AND (memory_id IS NULL OR channel='tasks' OR channel LIKE 'tasks/%' OR "+live+notPruned("lv")+"))", *in.ReplyTo).Scan(&n); err != nil {
			return "", internal(err)
		}
		if n == 0 {
			return "", errf("not_found", false, "reply_to %d does not exist", *in.ReplyTo)
		}
	}
	return kind, nil
}

// upperBoundSeqDigits is one more than int64's 19-digit maximum, for margin.
// upperBoundCreatedAtDigits is a Unix millisecond timestamp's width until
// the year 2286.
const (
	upperBoundSeqDigits       = 20
	upperBoundCreatedAtDigits = 13
)

// envelopeUpperBound measures the worst-case wire size of a message before
// it is written. seq and created_at are assigned by SQLite/the clock at
// insert time, so real values aren't known yet; they are sized to their
// maximum digit width instead. memory_id and revision are omitempty pointer
// fields that are only ever set on a memory-channel write (memoryKind),
// so they're sized the same way, but only then. Sender, context, channel,
// type, subject, content, metadata, and tags are all real values already
// known at call time, so no padding is needed for them (R4).
func envelopeUpperBound(sender, context string, in SendInput, memoryKind bool) int {
	m := Message{
		Channel:  in.Channel,
		Sender:   sender,
		Context:  context,
		Type:     in.Type,
		Subject:  in.Subject,
		Content:  in.Content,
		ReplyTo:  in.ReplyTo,
		Metadata: in.Metadata,
		Tags:     in.Tags,
	}
	size := envelopeBytes(m)
	// Seq and CreatedAt are always-present int fields; the zero value above
	// already contributes one digit ("0") each, so add the rest of their
	// worst-case width.
	size += (upperBoundSeqDigits - 1) + (upperBoundCreatedAtDigits - 1)
	if memoryKind {
		// memory_id and revision are absent (omitempty) above, so account for
		// the full `"memory_id":<digits>` and `"revision":<digits>` text
		// (field name, quotes, colon, leading comma) plus worst-case width.
		size += len(`,"memory_id":`) + upperBoundSeqDigits
		size += len(`,"revision":`) + upperBoundSeqDigits
	}
	return size
}

// insertMessage writes one row inside tx and returns its seq. For memory channels
// it sets memory_id = seq and revision = 1.
func (b *Bus) insertMessage(tx *sql.Tx, as, context string, in SendInput, kind string) (int64, error) {
	var meta any
	if in.Metadata != nil {
		j, err := json.Marshal(in.Metadata)
		if err != nil {
			return 0, err
		}
		meta = string(j)
	}
	res, err := tx.Exec("INSERT INTO messages(channel,sender,context,created_at,type,subject,content,reply_to,metadata) VALUES(?,?,?,?,?,?,?,?,?)",
		in.Channel, as, context, b.nowMs(), in.Type, in.Subject, in.Content, in.ReplyTo, meta)
	if err != nil {
		return 0, err
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if kind == "memory" {
		if _, err := tx.Exec("UPDATE messages SET memory_id=seq, revision=1 WHERE seq=?", seq); err != nil {
			return 0, err
		}
		// A task list is memory-kind too (prefixKinds), but a task row
		// never gets a memory_access row: the task-channel expiry rule
		// governs it instead (ADR 0013). TaskCreate is insertMessage's only
		// caller with a task channel; Send refuses one before this runs.
		if !IsTaskChannel(in.Channel) {
			now := b.nowMs()
			if _, err := tx.Exec(memoryAccessUpsertSQL, seq, now, now); err != nil {
				return 0, err
			}
		}
	}
	if err := insertTags(tx, seq, in.Tags); err != nil {
		return 0, err
	}
	return seq, nil
}

// senderContext reads a session's registered context, owner-qualified (R3)
// so it always reflects this process's own registration, never a
// replacement's after a name takeover. It runs against either b.db or a
// *sql.Tx (queryRower); every write path reads it on the write transaction,
// after that transaction's own auth(tx, as) check.
func (b *Bus) senderContext(q queryRower, as string) (string, error) {
	var c string
	if err := q.QueryRow("SELECT context FROM sessions WHERE sender=? AND owner=?", as, b.owner).Scan(&c); err != nil {
		return "", err
	}
	return c, nil
}

// sendEnvelope resolves the sender's owner-qualified context on q and
// validates in's worst-case envelope size against max_message_kib (R4),
// returning the context and size for the caller to reuse (inserting the
// row, charging the rate limit). Called twice per write: once on b.db as a
// preflight, before the inspect hook and checkCapacity run, so an oversized
// input can never trigger either (C1); and again on the write tx as the
// authoritative check, since context could change between the two.
func (b *Bus) sendEnvelope(q queryRower, as string, in SendInput, memoryKind bool) (context string, size int, err error) {
	context, err = b.senderContext(q, as)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", 0, errf("not_registered", false, "%q is not registered in this process; call register", as)
		}
		return "", 0, internal(err)
	}
	size = envelopeUpperBound(as, context, in, memoryKind)
	if size > b.cfg.MaxMessageKiB*1024 {
		return "", 0, errf("validation", false, "envelope exceeds max_message_kib (%d KiB)", b.cfg.MaxMessageKiB)
	}
	return context, size, nil
}

// marshalLen returns the serialized size of v. Used to compute an exact
// reserve for a result's non-record fields (C2) so a byte ceiling covers
// the whole serialized result, not just an approximate guess. Every caller
// passes a value built entirely of strings, ints, bools, and slices of
// those, so json.Marshal cannot fail.
func marshalLen(v any) int {
	j, _ := json.Marshal(v)
	return len(j)
}

// receiptResult unmarshals a stored receipt result back into a SendResult.
func receiptResult(raw json.RawMessage) (SendResult, error) {
	var res SendResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return SendResult{}, internal(err)
	}
	return res, nil
}

func (b *Bus) Send(as string, in SendInput) (SendResult, error) {
	if err := b.auth(b.db, as); err != nil {
		return SendResult{}, err
	}
	if err := validateSendShape(as, in); err != nil {
		return SendResult{}, err
	}
	if IsTaskChannel(in.Channel) {
		return SendResult{}, errf("validation", false, "%s is a task list; use task_create, task_update, task_claim, task_release", in.Channel)
	}
	// Normalize before the receipt lookup so a keyed retry with the same
	// subject or tags in another form fingerprints identically.
	var err error
	if in.Subject, err = normalizeSubject(in.Subject); err != nil {
		return SendResult{}, err
	}
	if in.Tags, err = NormalizeTags(in.Tags); err != nil {
		return SendResult{}, err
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
	// keyed retry must replay its stored result even if the channel or
	// reply_to it named has since been evicted, rather than failing not_found.
	if prev, hit, err := b.checkReceipt(b.db, as, key, in); err != nil {
		return SendResult{}, err
	} else if hit {
		return receiptResult(prev)
	}

	kind, err := b.validateSendRefs(b.db, in)
	if err != nil {
		return SendResult{}, err
	}

	// Preflight envelope-size gate (C1): must run before inspect and
	// checkCapacity so an oversized input can never trigger the hook or
	// inline eviction. Re-checked authoritatively on the write tx below,
	// since context could change between here and there.
	if _, _, err := b.sendEnvelope(b.db, as, in, kind == "memory"); err != nil {
		return SendResult{}, err
	}

	if err := b.inspect("send", as, in); err != nil {
		return SendResult{}, err
	}
	if err := b.checkCapacity(); err != nil {
		return SendResult{}, err
	}

	tx, err := b.db.Begin()
	if err != nil {
		return SendResult{}, internal(err)
	}
	defer func() { _ = tx.Rollback() }()

	// Re-verify ownership on the transaction that is about to write (R3): a
	// process stalled past the 30s heartbeat window may have lost this name
	// to a newer registration between the preflight check above and here.
	if err := b.auth(tx, as); err != nil {
		return SendResult{}, err
	}

	// Re-check inside the transaction: closes the race where two sends with the
	// same key both passed the read-only check above concurrently.
	if prev, hit, err := b.checkReceipt(tx, as, key, in); err != nil {
		return SendResult{}, err
	} else if hit {
		return receiptResult(prev)
	}

	// Re-run the channel and reply_to lookups on the write transaction (ADR
	// 0006): a channel deleted or a reply_to evicted while the hook ran must
	// fail not_found rather than be written into. Mirrors TaskCreate.
	if kind, err = b.validateSendRefs(tx, in); err != nil {
		return SendResult{}, err
	}

	// Authoritative envelope-size gate (R4/C1): same check as the preflight
	// above, re-read on the write transaction.
	context, size, err := b.sendEnvelope(tx, as, in, kind == "memory")
	if err != nil {
		return SendResult{}, err
	}

	// Charge the rate limit only for a send that has cleared the hook and
	// capacity checks and is about to be accepted; a receipt replay never
	// reaches this line, so replays are free. Charged with the same size
	// used for the gate above (R4), not a partial one that omits
	// channel/sender/context/type.
	if !b.limits.allow(as, size, b.Now()) {
		return SendResult{}, errf("rate_limited", true, "send_messages_per_second rate limit exceeded for %s", as)
	}

	seq, err := b.insertMessage(tx, as, context, in, kind)
	if err != nil {
		return SendResult{}, internal(err)
	}
	if err := b.noteDrainReply(tx, as, in, seq); err != nil {
		return SendResult{}, err
	}
	res := SendResult{Seq: seq}
	if kind == "memory" {
		res.MemoryID = &seq
	}
	if err := b.storeReceipt(tx, as, key, in, res); err != nil {
		return SendResult{}, internal(err)
	}
	if err := tx.Commit(); err != nil {
		return SendResult{}, internal(err)
	}
	b.embedSoon()
	return res, nil
}

// History is the agent read of a channel: pruned memories are excluded.
func (b *Bus) History(as, channel string, before, after *int64, count int, tags ...string) ([]Message, error) {
	return b.history(as, channel, before, after, count, false, tags)
}

// HistoryAll is History including pruned memories; the human TUI only.
func (b *Bus) HistoryAll(as, channel string, before, after *int64, count int, tags ...string) ([]Message, error) {
	return b.history(as, channel, before, after, count, true, tags)
}

func (b *Bus) history(as, channel string, before, after *int64, count int, includePruned bool, tags []string) ([]Message, error) {
	if err := b.auth(b.db, as); err != nil {
		return nil, err
	}
	if !b.dmReadable(as, channel) {
		// No %q here (unlike the "does not exist" errors elsewhere in this
		// file): naming the channel back would tell the caller a DM inbox it
		// cannot read exists, distinguishing it from one that never
		// registered. The message must be identical for both.
		return nil, errf("not_found", false, "channel does not exist")
	}
	if count <= 0 {
		count = b.cfg.ReceiveDefaultCount
	}
	if count > b.cfg.ReceiveMaxCount {
		count = b.cfg.ReceiveMaxCount
	}
	tags, err := NormalizeTagPatterns(tags)
	if err != nil {
		return nil, err
	}
	q := "SELECT " + messageCols("messages") + " FROM messages WHERE channel=? AND tombstone=0"
	if !includePruned {
		q += notPruned("messages")
	}
	args := []any{channel}
	if f, a := tagsFilter("messages", tags); f != "" {
		q += f
		args = append(args, a...)
	}
	if before != nil {
		q += " AND seq<?"
		args = append(args, *before)
	}
	if after != nil {
		q += " AND seq>?"
		args = append(args, *after)
	}
	order := "ASC"
	if before != nil && after == nil {
		order = "DESC"
	}
	q += " ORDER BY seq " + order + " LIMIT ?"
	args = append(args, count)
	rows, err := b.db.Query(q, args...)
	if err != nil {
		return nil, internal(err)
	}
	defer func() { _ = rows.Close() }()
	msgs, err := scanMessages(rows)
	if err != nil {
		return nil, internal(err)
	}
	// Trim while still in fetch order, so the rows kept are those nearest the
	// caller's cursor (before/after), not an arbitrary end of the page.
	msgs = trimBytes(msgs, b.cfg.ResultDefaultKiB*1024)
	if order == "DESC" {
		for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
			msgs[i], msgs[j] = msgs[j], msgs[i]
		}
	}
	return msgs, nil
}

// trimFramingBytes is a generous, fixed allowance for one record's own
// array punctuation (comma, whitespace) in the enclosing JSON array.
// trimHardCeilingBytes is the absolute cap on any trimmed result,
// regardless of what limit a caller (or misconfiguration) asks for.
//
// Earlier this package also folded a blind, fixed per-result allowance into
// trimToBytes itself for the enclosing result object's other fields (batch,
// instruction, gaps, notice, next, ...). That is not generous enough: those
// fields are variable length (e.g. one gap or expired-channel entry per
// evicted/idle subscription), so a fixed guess can still under-reserve and
// let a serialized result exceed the hard ceiling (C2). Every caller with
// such fields now computes its own exact reserve — the real serialized size
// of a placeholder result with Messages/Hits cleared — and subtracts it
// from limit before calling trimToBytes (see receiveOnce, Search; History
// returns a bare slice with no sibling fields, so its reserve is zero).
const (
	trimFramingBytes     = 32
	trimHardCeilingBytes = 4 << 20
)

// trimToBytes keeps whole items up to limit bytes as measured by size plus
// the per-record framing allowance, clamped to the 4 MiB hard ceiling.
// Shared by trimBytes (messages) and search's SearchHit paging. limit must
// already have any reserve for the caller's other result fields subtracted
// (see the package comment above).
//
// The first item is always kept even if it alone exceeds the limit: a legal
// max_message_kib record above result_default_kib must still be
// deliverable, or a receiver could never make progress past it. This is
// deliberate, not a bug.
func trimToBytes[T any](items []T, size func(T) int, limit int) []T {
	limit = min(limit, trimHardCeilingBytes)
	total := 0
	for i, it := range items {
		total += size(it) + trimFramingBytes
		if total > limit && i > 0 {
			return items[:i]
		}
	}
	return items
}

// trimBytes keeps whole records up to limit bytes, always at least one.
// History returns a bare []Message with no sibling result fields, so no
// reserve is needed here (C2).
func trimBytes(msgs []Message, limit int) []Message {
	return trimToBytes(msgs, envelopeBytes, limit)
}
