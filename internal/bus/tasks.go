package bus

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// TaskPrefix starts the name of every task-list channel: tasks/<name>, one
// effort (ADR 0013) or a standing list. The bare name "tasks" is no longer a
// default (ADR 0007's machine-wide list), but an existing one still works as a
// task list until it expires; create_channel still refuses to create a new one.
const TaskPrefix = "tasks/"

// IsTaskChannel reports whether channel is a task list.
func IsTaskChannel(channel string) bool {
	return channel == "tasks" || strings.HasPrefix(channel, TaskPrefix)
}

// taskLastActivitySQL is the last-activity expression for a task channel
// (ADR 0013, design doc section 1): the greatest of every message row's
// created_at (every create, update, claim, lease renewal, and release
// writes a revision), every tombstone's tombstone_at, and the channel's
// own creation time (channels.created_at), so a task channel with no
// messages yet is not stale from the moment it is created. alias names the
// channels row in the surrounding query (a table alias, or the bare table
// name); shared so listChannels (StatusReport's channel list) and the
// tick's task-expiry step apply exactly the same rule.
func taskLastActivitySQL(alias string) string {
	return "(SELECT max(x) FROM (" +
		"SELECT messages.created_at AS x FROM messages WHERE messages.channel=" + alias + ".name" +
		" UNION ALL SELECT messages.tombstone_at FROM messages WHERE messages.channel=" + alias + ".name AND messages.tombstone_at IS NOT NULL" +
		" UNION ALL SELECT " + alias + ".created_at))"
}

// Task is a task as returned to callers. The stored JSON document is the
// subset tagged in taskDoc; the rest is envelope data and derived fields.
type Task struct {
	ID           int64             `json:"id"`
	Channel      string            `json:"channel"`
	Revision     int64             `json:"revision"`
	Subject      string            `json:"subject"`
	Description  string            `json:"description,omitempty"`
	Result       string            `json:"result,omitempty"`
	Status       string            `json:"status"`
	Owner        string            `json:"owner,omitempty"`
	Parent       int64             `json:"parent,omitempty"`
	Rank         string            `json:"rank"`
	BlockedBy    []int64           `json:"blocked_by,omitempty"`
	LeasedUntil  int64             `json:"leased_until,omitempty"`
	Metadata     map[string]string `json:"metadata,omitempty"`
	Blocked      bool              `json:"blocked"`
	OpenBlockers []int64           `json:"open_blockers,omitempty"`
	UpdatedAt    int64             `json:"updated_at"`
	UpdatedBy    string            `json:"updated_by"`

	seq int64 // live revision's seq; unexported, not serialized
}

// TaskLists names an agent's standing lists: its repository's, omitted
// without a repository file, and its own.
type TaskLists struct {
	Repo  string `json:"repo,omitempty"`
	Agent string `json:"agent"`
}

// OpenTask is one task that is not completed, as OpenTasks returns it.
type OpenTask struct {
	ID           int64   `json:"id"`
	Channel      string  `json:"channel"`
	Subject      string  `json:"subject"`
	Description  string  `json:"description,omitempty"`
	Status       string  `json:"status"`
	Owner        string  `json:"owner,omitempty"`
	OpenBlockers []int64 `json:"open_blockers,omitempty"`
	UpdatedAt    int64   `json:"updated_at"`
	UpdatedBy    string  `json:"updated_by"`
}

// TaskSummary is one row of a task_list result.
type TaskSummary struct {
	ID           int64   `json:"id"`
	Subject      string  `json:"subject"`
	Status       string  `json:"status"`
	Owner        string  `json:"owner,omitempty"`
	Parent       int64   `json:"parent,omitempty"`
	Depth        int     `json:"depth"`
	OpenBlockers []int64 `json:"open_blockers,omitempty"`
	LeasedUntil  int64   `json:"leased_until,omitempty"`
	Result       string  `json:"result,omitempty"`
	HasDetails   bool    `json:"has_details,omitempty"`
}

// TaskCreateInput is task_create's input.
type TaskCreateInput struct {
	Channel        string            `json:"channel"`
	Subject        string            `json:"subject"`
	Description    string            `json:"description,omitempty"`
	Parent         int64             `json:"parent,omitempty"`
	Before         int64             `json:"before,omitempty"`
	After          int64             `json:"after,omitempty"`
	BlockedBy      []int64           `json:"blocked_by,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	IdempotencyKey string            `json:"idempotency_key,omitempty"`
	Claim          bool              `json:"claim,omitempty" jsonschema:"true creates the task already claimed by you: owner you, status in_progress; refused when blocked_by names an open task"`
}

// TaskListInput is task_list's input.
type TaskListInput struct {
	Channel string `json:"channel"`
	Status  string `json:"status,omitempty"`
	Owner   string `json:"owner,omitempty"`
}

// taskDoc is the JSON object stored as a task's memory content: the subset
// of Task that isn't envelope data (id/channel/revision/updated_at/updated_by)
// or derived (blocked/open_blockers).
type taskDoc struct {
	Subject     string            `json:"subject"`
	Description string            `json:"description,omitempty"`
	Result      string            `json:"result,omitempty"`
	Status      string            `json:"status"`
	Owner       string            `json:"owner,omitempty"`
	Parent      int64             `json:"parent,omitempty"`
	Rank        string            `json:"rank"`
	BlockedBy   []int64           `json:"blocked_by,omitempty"`
	LeasedUntil int64             `json:"leased_until,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

// taskContent returns the JSON document stored as t's memory content.
func taskContent(t Task) (string, error) {
	j, err := json.Marshal(taskDoc{
		Subject: t.Subject, Description: t.Description, Result: t.Result, Status: t.Status,
		Owner: t.Owner, Parent: t.Parent, Rank: t.Rank, BlockedBy: t.BlockedBy,
		LeasedUntil: t.LeasedUntil, Metadata: t.Metadata,
	})
	if err != nil {
		return "", err
	}
	return string(j), nil
}

// isTaskStatus reports whether s is one of the three task statuses.
func isTaskStatus(s string) bool {
	return s == "pending" || s == "in_progress" || s == "completed"
}

// validateTaskSubject enforces subject 1-256 bytes under lineRule.
func validateTaskSubject(s string) error {
	if len(s) == 0 || len(s) > 256 {
		return errf("validation", false, "subject must be 1-256 bytes")
	}
	if err := lineRule(s); err != nil {
		return errf("validation", false, "subject %v", err)
	}
	return nil
}

// dedupeIDs returns ids with duplicates removed, order preserved.
func dedupeIDs(ids []int64) []int64 {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[int64]bool, len(ids))
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// loadTasks returns every live task in channel: rows whose content is not a
// JSON object with a non-empty subject and a valid status are skipped (an
// old binary may have written a plain memory there). Derived fields
// (Blocked, OpenBlockers) are filled in, and the result is ordered
// depth-first by the tree (see taskTree). ORDER BY seq makes the scan
// deterministic, which matters for taskTree's cycle fallback.
//
// ponytail: fix-up, list, and cycle checks parse every live task in the
// channel; add an additive task_index table keyed by memory_id if lists
// grow past a few thousand tasks.
func loadTasks(q querier, channel string) ([]Task, error) {
	rows, err := q.Query("SELECT seq, memory_id, revision, sender, created_at, content FROM messages WHERE channel=? AND memory_id IS NOT NULL AND tombstone=0 ORDER BY seq", channel)
	if err != nil {
		return nil, internal(err)
	}
	defer func() { _ = rows.Close() }()
	var ts []Task
	for rows.Next() {
		var seq, id, rev, createdAt int64
		var sender, content string
		if err := rows.Scan(&seq, &id, &rev, &sender, &createdAt, &content); err != nil {
			return nil, internal(err)
		}
		var d taskDoc
		if err := json.Unmarshal([]byte(content), &d); err != nil || d.Subject == "" || !isTaskStatus(d.Status) {
			continue
		}
		ts = append(ts, Task{
			ID: id, Channel: channel, Revision: rev,
			Subject: d.Subject, Description: d.Description, Result: d.Result, Status: d.Status,
			Owner: d.Owner, Parent: d.Parent, Rank: d.Rank, BlockedBy: d.BlockedBy,
			LeasedUntil: d.LeasedUntil, Metadata: d.Metadata,
			UpdatedAt: createdAt, UpdatedBy: sender, seq: seq,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err)
	}
	fillDerived(ts)
	order, _ := taskTree(ts)
	return order, nil
}

// fillDerived computes Blocked and OpenBlockers for every task in ts, in
// place: a blocker is open while it is live (in ts) and not completed.
func fillDerived(ts []Task) {
	byID := make(map[int64]*Task, len(ts))
	for i := range ts {
		byID[ts[i].ID] = &ts[i]
	}
	for i := range ts {
		var open []int64
		for _, bid := range ts[i].BlockedBy {
			if blocker, ok := byID[bid]; ok && blocker.Status != "completed" {
				open = append(open, bid)
			}
		}
		ts[i].OpenBlockers = open
		ts[i].Blocked = len(open) > 0
	}
}

// taskByID returns the task in ts with the given id, or nil.
func taskByID(ts []Task, id int64) *Task {
	for i := range ts {
		if ts[i].ID == id {
			return &ts[i]
		}
	}
	return nil
}

// effectiveParent returns parent's effective value for tree purposes: 0
// (root) when parent is not a live task in ts. The design's Hierarchy
// section makes this reachable ("a task whose parent is missing ... is
// treated as a root task"), for example after retention drops the parent.
func effectiveParent(ts []Task, parent int64) int64 {
	if parent != 0 && taskByID(ts, parent) == nil {
		return 0
	}
	return parent
}

// taskTree groups ts by effective parent and walks it depth-first from the
// root, returning both the resulting order (each task followed by its
// children, siblings by rank then id) and each task's depth. A cycle with
// no path from a live root can't be reached by the walk (only possible from
// a corrupt write); its members are emitted last, as extra roots at depth 0.
func taskTree(ts []Task) ([]Task, map[int64]int) {
	children := map[int64][]Task{}
	for _, t := range ts {
		p := effectiveParent(ts, t.Parent)
		children[p] = append(children[p], t)
	}
	for p, sib := range children {
		sort.Slice(sib, func(i, j int) bool {
			if sib[i].Rank != sib[j].Rank {
				return sib[i].Rank < sib[j].Rank
			}
			return sib[i].ID < sib[j].ID
		})
		children[p] = sib
	}
	order := make([]Task, 0, len(ts))
	depth := make(map[int64]int, len(ts))
	visited := make(map[int64]bool, len(ts))
	var walk func(parent int64, d int)
	walk = func(parent int64, d int) {
		for _, t := range children[parent] {
			if visited[t.ID] {
				continue
			}
			visited[t.ID] = true
			depth[t.ID] = d
			order = append(order, t)
			walk(t.ID, d+1)
		}
	}
	walk(0, 0)
	for _, t := range ts {
		if !visited[t.ID] {
			order = append(order, t)
			depth[t.ID] = 0
		}
	}
	return order, depth
}

// followsToSelf reports whether walking from start via next (parent chain
// or blocked_by edges) ever reaches target, guarding against a cycle that
// doesn't involve target itself.
func followsToSelf(ts []Task, start, target int64, next func(Task) []int64) bool {
	seen := map[int64]bool{}
	stack := []int64{start}
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if id == target {
			return true
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		t := taskByID(ts, id)
		if t == nil {
			continue
		}
		stack = append(stack, next(*t)...)
	}
	return false
}

// validateTaskLinks checks t's parent and blocked_by against the live tasks
// in ts: existence, no self-reference, no cycles, and a cap on blocked_by
// length. Duplicate blocked_by ids are silently skipped rather than
// rejected or double-counted against the cap.
func validateTaskLinks(ts []Task, t Task) error {
	if t.Parent != 0 {
		if t.Parent == t.ID {
			return errf("validation", false, "task %d cannot be its own parent", t.ID)
		}
		if taskByID(ts, t.Parent) == nil {
			return errf("validation", false, "parent %d does not exist", t.Parent)
		}
		if followsToSelf(ts, t.Parent, t.ID, func(x Task) []int64 {
			if x.Parent == 0 {
				return nil
			}
			return []int64{x.Parent}
		}) {
			return errf("validation", false, "parent %d would create a cycle", t.Parent)
		}
	}
	blockers := dedupeIDs(t.BlockedBy)
	if len(blockers) > 64 {
		return errf("validation", false, "blocked_by accepts at most 64 tasks")
	}
	for _, bid := range blockers {
		if bid == t.ID {
			return errf("validation", false, "task %d cannot block itself", t.ID)
		}
		if taskByID(ts, bid) == nil {
			return errf("validation", false, "blocked_by %d does not exist", bid)
		}
		if followsToSelf(ts, bid, t.ID, func(x Task) []int64 { return x.BlockedBy }) {
			return errf("validation", false, "blocked_by %d would create a cycle", bid)
		}
	}
	return nil
}

// rankStep positions a rank relative to one or two neighbors. A genuinely
// unbounded side (append past the last sibling, or prepend before the
// first) steps by rankAfter/rankBefore instead of rankBetween, which would
// take a midpoint against the alphabet's edge and grow the key by a byte
// every few inserts (see rank.go). Inserting between two known siblings
// keeps the midpoint algorithm. The caller (placeRank) guarantees lo < hi
// when both are set, which rankBetween requires.
func rankStep(lo, hi string) string {
	switch {
	case lo != "" && hi == "":
		return rankAfter(lo)
	case lo == "" && hi != "":
		return rankBefore(hi)
	}
	return rankBetween(lo, hi)
}

// rankCollision is placeRank's report that the two neighbors it must place
// a task between share a rank (only possible from a corrupt write), so no
// rank fits strictly between them. The caller renumbers the siblings under
// parent (rerankSiblings) inside its write transaction and places again.
type rankCollision struct{ parent int64 }

func (e *rankCollision) Error() string {
	return fmt.Sprintf("sibling ranks under parent %d collide", e.parent)
}

// rerankSiblings renumbers every task sharing effective parent with
// strictly increasing ranks, keeping the current order (rank, then id).
// Only tasks whose rank actually changes get a "reranked" revision. Like
// reclaimAbandoned it is not rate-charged and bypasses checkCapacity: it
// repairs an already-corrupt list, and the net growth is one small row per
// changed task.
func (b *Bus) rerankSiblings(tx *sql.Tx, as, context string, ts []Task, parent int64) error {
	var sib []Task
	for _, t := range ts {
		if effectiveParent(ts, t.Parent) == parent {
			sib = append(sib, t)
		}
	}
	sort.Slice(sib, func(i, j int) bool {
		if sib[i].Rank != sib[j].Rank {
			return sib[i].Rank < sib[j].Rank
		}
		return sib[i].ID < sib[j].ID
	})
	rank := ""
	for _, t := range sib {
		if rank == "" {
			rank = "V"
		} else {
			rank = rankAfter(rank)
		}
		if t.Rank == rank {
			continue
		}
		t.Rank = rank
		// The revision carries the caller's name though it may not own
		// the task; equal ranks come only from corrupt writes, so this is
		// rare, and the type marks it as a fix-up.
		if _, err := b.writeTaskRevision(tx, as, context, t, "reranked"); err != nil {
			return err
		}
	}
	return nil
}

// placeRank computes the rank for self among the tasks in ts that share
// parent's effective value (self excluded from that sibling set), positioned
// by before/after (sibling task ids, mutually exclusive) or appended after
// the last sibling when neither is set. Comparing by effective parent (see
// effectiveParent) matches an orphaned sibling — one whose stored parent no
// longer exists — which the tree treats as a root.
func placeRank(ts []Task, self, parent, before, after int64) (string, error) {
	if before != 0 && after != 0 {
		return "", errf("validation", false, "before and after are mutually exclusive")
	}
	parent = effectiveParent(ts, parent)
	var sib []Task
	for _, t := range ts {
		if t.ID != self && effectiveParent(ts, t.Parent) == parent {
			sib = append(sib, t)
		}
	}
	sort.Slice(sib, func(i, j int) bool {
		if sib[i].Rank != sib[j].Rank {
			return sib[i].Rank < sib[j].Rank
		}
		return sib[i].ID < sib[j].ID
	})
	named := before
	if after != 0 {
		named = after
	}
	idx := -1
	if named != 0 {
		for i, t := range sib {
			if t.ID == named {
				idx = i
				break
			}
		}
		if idx == -1 {
			return "", errf("validation", false, "task %d is not a sibling under parent %d", named, parent)
		}
	}
	switch {
	case after != 0:
		hi := ""
		if idx+1 < len(sib) {
			hi = sib[idx+1].Rank
		}
		if hi != "" && sib[idx].Rank >= hi {
			return "", &rankCollision{parent}
		}
		return rankStep(sib[idx].Rank, hi), nil
	case before != 0:
		lo := ""
		if idx > 0 {
			lo = sib[idx-1].Rank
		}
		if lo != "" && lo >= sib[idx].Rank {
			return "", &rankCollision{parent}
		}
		return rankStep(lo, sib[idx].Rank), nil
	default:
		lo := ""
		if len(sib) > 0 {
			lo = sib[len(sib)-1].Rank
		}
		return rankStep(lo, ""), nil
	}
}

// taskChannelExists returns not_found when channel does not exist. q may be
// b.db (a preflight check) or a *sql.Tx.
func (b *Bus) taskChannelExists(q queryRower, channel string) error {
	var exists int
	err := q.QueryRow("SELECT 1 FROM channels WHERE name=?", channel).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return errf("not_found", false, "channel %q does not exist; create it first", channel)
	}
	if err != nil {
		return internal(err)
	}
	return nil
}

// receiptTaskResult unmarshals a stored receipt result back into a Task.
func receiptTaskResult(raw json.RawMessage) (Task, error) {
	var t Task
	if err := json.Unmarshal(raw, &t); err != nil {
		return Task{}, internal(err)
	}
	return t, nil
}

// TaskCreate adds a task to a task-list channel, positioning it among its
// siblings and validating its parent/blocked_by links. Pipeline mirrors
// Send (messages.go): shape checks, then the read-only receipt check (R2:
// a keyed retry must replay its stored result even if the channel it named
// has since been deleted, rather than failing not_found — the controller's
// ruling on the brief, which had the channel-existence check too early),
// then the mutable channel-existence check (mirrors Send's validateSendRefs
// placement), then preflight checks on b.db, then a write transaction that
// re-verifies ownership, idempotency, and (again) the channel, so a create
// racing DeleteChannel can't leave a row in a deleted channel, before
// computing the rank and inserting. Never charges embedSoon: task rows are
// excluded from the embedder (embed.go).
func (b *Bus) TaskCreate(as string, in TaskCreateInput) (Task, error) {
	if err := b.auth(b.db, as); err != nil {
		return Task{}, err
	}
	if !IsTaskChannel(in.Channel) {
		return Task{}, errf("validation", false, "%q is not a task list", in.Channel)
	}
	if err := validateTaskSubject(in.Subject); err != nil {
		return Task{}, err
	}

	key := in.IdempotencyKey
	in.IdempotencyKey = ""
	if key != "" {
		defer b.lockKey(as, key)()
	}
	if prev, hit, err := b.checkReceipt(b.db, as, key, in); err != nil {
		return Task{}, err
	} else if hit {
		return receiptTaskResult(prev)
	}

	if err := b.taskChannelExists(b.db, in.Channel); err != nil {
		return Task{}, err
	}

	blockedBy := dedupeIDs(in.BlockedBy)
	t := Task{Channel: in.Channel, Subject: in.Subject, Description: in.Description, Status: "pending",
		Parent: in.Parent, Rank: "V", BlockedBy: blockedBy, Metadata: in.Metadata}
	if in.Claim {
		t.Status, t.Owner = "in_progress", as
	}
	content, err := taskContent(t)
	if err != nil {
		return Task{}, internal(err)
	}
	send := SendInput{Channel: in.Channel, Subject: in.Subject, Content: content}
	if _, _, err := b.sendEnvelope(b.db, as, send, true); err != nil {
		return Task{}, err
	}

	if err := b.inspect("task_create", as, in); err != nil {
		return Task{}, err
	}
	if err := b.checkCapacity(); err != nil {
		return Task{}, err
	}

	tx, err := b.db.Begin()
	if err != nil {
		return Task{}, internal(err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := b.auth(tx, as); err != nil {
		return Task{}, err
	}
	if prev, hit, err := b.checkReceipt(tx, as, key, in); err != nil {
		return Task{}, err
	} else if hit {
		return receiptTaskResult(prev)
	}
	if err := b.taskChannelExists(tx, in.Channel); err != nil {
		return Task{}, err
	}

	ts, err := loadTasks(tx, in.Channel)
	if err != nil {
		return Task{}, err
	}
	if err := validateTaskLinks(ts, t); err != nil {
		return Task{}, err
	}
	if in.Claim {
		if open := openBlockers(ts, t.BlockedBy); len(open) > 0 {
			return Task{}, errf("validation", false, "claim: task is blocked by %v", open)
		}
	}
	rank, err := placeRank(ts, 0, in.Parent, in.Before, in.After)
	var rc *rankCollision
	if errors.As(err, &rc) {
		rctx, cerr := b.senderContext(tx, as)
		if cerr != nil {
			return Task{}, internal(cerr)
		}
		if err := b.rerankSiblings(tx, as, rctx, ts, rc.parent); err != nil {
			return Task{}, err
		}
		if ts, err = loadTasks(tx, in.Channel); err != nil {
			return Task{}, err
		}
		rank, err = placeRank(ts, 0, in.Parent, in.Before, in.After)
	}
	if err != nil {
		return Task{}, err
	}
	t.Rank = rank
	if send.Content, err = taskContent(t); err != nil {
		return Task{}, internal(err)
	}
	context, size, err := b.sendEnvelope(tx, as, send, true)
	if err != nil {
		return Task{}, err
	}
	if !b.limits.allow(as, size, b.Now()) {
		return Task{}, errf("rate_limited", true, "send_messages_per_second rate limit exceeded for %s", as)
	}
	seq, err := b.insertMessage(tx, as, context, send, "memory")
	if err != nil {
		return Task{}, internal(err)
	}
	ts, err = loadTasks(tx, in.Channel)
	if err != nil {
		return Task{}, err
	}
	created := taskByID(ts, seq)
	if created == nil {
		return Task{}, internal(fmt.Errorf("task %d missing after insert", seq))
	}
	if err := b.noticeTaskAssigned(tx, as, nil, *created); err != nil {
		return Task{}, err
	}
	if err := b.storeReceipt(tx, as, key, in, *created); err != nil {
		return Task{}, internal(err)
	}
	if err := tx.Commit(); err != nil {
		return Task{}, internal(err)
	}
	b.embedSoon()
	return *created, nil
}

// tryFixUpAbandoned calls fixUpAbandoned and reports whether the caller
// should reload: true on a clean fix-up, false when there was nothing to
// fix up or the fix-up itself failed. A read (TaskGet, TaskList) must never
// fail just because the fix-up couldn't take the write lock: the snapshot
// already loaded is still valid, and the next read, update, or tick
// reclaims. Only not_registered (a genuine problem with as, not with the
// fix-up) is propagated to the caller.
func (b *Bus) tryFixUpAbandoned(as, channel string, ids []int64) (reload bool, err error) {
	if fuErr := b.fixUpAbandoned(as, channel, ids); fuErr != nil {
		var be *Error
		if errors.As(fuErr, &be) && be.Code == "not_registered" {
			return false, fuErr
		}
		b.warnLimited("task fixup:"+channel+":"+normText(fuErr.Error()), "task fix-up failed; serving the snapshot already loaded", "channel", channel, "err", fuErr)
		return false, nil
	}
	return true, nil
}

// TaskGet returns id's live task, including derived Blocked/OpenBlockers.
// Reclaims id first if it is abandoned (design: "Abandonment and fix-up"),
// staying read-only when it isn't.
func (b *Bus) TaskGet(as string, id int64) (Task, error) {
	if err := b.auth(b.db, as); err != nil {
		return Task{}, err
	}
	_, _, channel, err := liveRevision(b.db, id)
	if err != nil {
		return Task{}, err
	}
	if !IsTaskChannel(channel) {
		return Task{}, errf("not_found", false, "memory %d is not a task", id)
	}
	ts, err := loadTasks(b.db, channel)
	if err != nil {
		return Task{}, err
	}
	t := taskByID(ts, id)
	if t == nil {
		return Task{}, errf("not_found", false, "memory %d is not a task", id)
	}
	if ab, err := b.abandoned(b.db, *t, b.nowMs()); err != nil {
		return Task{}, err
	} else if ab {
		reload, err := b.tryFixUpAbandoned(as, channel, []int64{id})
		if err != nil {
			return Task{}, err
		}
		if reload {
			if ts, err = loadTasks(b.db, channel); err != nil {
				return Task{}, err
			}
			if t = taskByID(ts, id); t == nil {
				return Task{}, errf("not_found", false, "memory %d is not a task", id)
			}
		}
	}
	return *t, nil
}

// taskSummaryBytes measures the serialized size of a TaskSummary.
func taskSummaryBytes(s TaskSummary) int {
	j, _ := json.Marshal(s)
	return len(j)
}

func openTaskBytes(t OpenTask) int {
	j, _ := json.Marshal(t)
	return len(j)
}

// taskListsSQL selects every task-list channel.
const taskListsSQL = "SELECT name FROM channels WHERE name='tasks' OR name LIKE 'tasks/%' ORDER BY name"

// channelNames is the one-column channel names query selects.
func channelNames(db querier, query string, args ...any) ([]string, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		names = append(names, n)
	}
	return names, rows.Err()
}

// OpenTasks returns the open tasks any of owners owns in any task list, plus
// every open task in list when it is not empty, ordered by channel, then
// oldest update first.
//
// shortcut: it reads every task list; add an owner index when lists number
// in the thousands.
func (b *Bus) OpenTasks(list string, owners ...string) ([]OpenTask, error) {
	lists, err := channelNames(b.db, taskListsSQL)
	if err != nil {
		return nil, internal(err)
	}
	var out []OpenTask
	for _, ch := range lists {
		ts, err := loadTasks(b.db, ch)
		if err != nil {
			return nil, err
		}
		for _, t := range ts {
			if t.Status != "completed" && (t.Owner != "" && slices.Contains(owners, t.Owner) || ch == list) {
				out = append(out, OpenTask{ID: t.ID, Channel: t.Channel, Subject: t.Subject, Description: t.Description,
					Status: t.Status, Owner: t.Owner, OpenBlockers: t.OpenBlockers, UpdatedAt: t.UpdatedAt, UpdatedBy: t.UpdatedBy})
			}
		}
	}
	slices.SortStableFunc(out, func(x, y OpenTask) int {
		return cmp.Or(cmp.Compare(x.Channel, y.Channel), cmp.Compare(x.UpdatedAt, y.UpdatedAt))
	})
	return out, nil
}

// FillTasks sets reg's task list names, its open tasks (without
// descriptions, trimmed to the result budget) and the human's name. A
// subagent gets none of them. repoIdentity is "" without a repository file.
func (b *Bus) FillTasks(reg *Registration, repoIdentity string) error {
	own := agentTaskList(reg.Sender)
	if own == "" {
		return nil
	}
	reg.TaskLists = &TaskLists{Agent: own}
	if repoIdentity != "" {
		reg.TaskLists.Repo = TaskPrefix + "repo-" + repoIdentity
	}
	reg.Human = b.cfg.TUIName
	ts, err := b.OpenTasks(own, reg.Sender)
	if err != nil {
		return err
	}
	for i := range ts {
		ts[i].Description = ""
	}
	reg.MyTasks = trimToBytes(ts, openTaskBytes, min(b.cfg.ResultDefaultKiB*1024, trimHardCeilingBytes))
	reg.MyTasksOmitted = len(ts) - len(reg.MyTasks)
	return nil
}

// TaskList returns channel's live tasks in depth-first tree order, filtered
// by status/owner when set; filtering keeps the order (design: "Order").
// Reclaims every abandoned task in the channel first, staying read-only
// when none is abandoned.
func (b *Bus) TaskList(as string, in TaskListInput) ([]TaskSummary, error) {
	if err := b.auth(b.db, as); err != nil {
		return nil, err
	}
	if !IsTaskChannel(in.Channel) {
		return nil, errf("validation", false, "%q is not a task list", in.Channel)
	}
	if err := b.taskChannelExists(b.db, in.Channel); err != nil {
		return nil, err
	}
	if in.Status != "" && !isTaskStatus(in.Status) {
		return nil, errf("validation", false, "status must be pending, in_progress, or completed")
	}
	ts, err := loadTasks(b.db, in.Channel)
	if err != nil {
		return nil, err
	}
	now := b.nowMs()
	ab, err := b.abandonedSet(b.db, ts, now)
	if err != nil {
		return nil, err
	}
	if len(ab) > 0 {
		reload, err := b.tryFixUpAbandoned(as, in.Channel, nil)
		if err != nil {
			return nil, err
		}
		if reload {
			if ts, err = loadTasks(b.db, in.Channel); err != nil {
				return nil, err
			}
		}
	}
	_, depth := taskTree(ts)
	sums := make([]TaskSummary, 0, len(ts))
	for _, t := range ts {
		if in.Status != "" && t.Status != in.Status {
			continue
		}
		if in.Owner != "" && t.Owner != in.Owner {
			continue
		}
		sums = append(sums, TaskSummary{
			ID: t.ID, Subject: t.Subject, Status: t.Status, Owner: t.Owner,
			Parent: t.Parent, Depth: depth[t.ID], OpenBlockers: t.OpenBlockers,
			LeasedUntil: t.LeasedUntil, Result: t.Result,
			HasDetails: t.Description != "" || t.Result != "" || len(t.Metadata) > 0 || len(t.BlockedBy) > 0,
		})
	}
	return trimToBytes(sums, taskSummaryBytes, min(b.cfg.ResultDefaultKiB*1024, trimHardCeilingBytes)), nil
}
