package bus

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// prefixKinds maps each channel-name prefix to the kind it implies: a
// project channel is <default>/<repo>, named after the machine-wide default
// it scopes (ADR 0007). dm/ is not here; inboxes are register's, not
// CreateChannel's.
var prefixKinds = map[string]string{"general/": "ordinary", "memory/": "memory", TaskPrefix: "memory"}

// PrefixKind returns the kind a prefixed channel name implies and true, or
// "" and false for an unprefixed name.
func PrefixKind(name string) (string, bool) {
	for p, k := range prefixKinds {
		if strings.HasPrefix(name, p) {
			return k, true
		}
	}
	return "", false
}

// ChannelNameRule is the channel name rule shared by CreateChannel, the CLI's
// persistent subscribe list, and repoconfig: a name is valid if it passes
// NameRule directly, or if it has a general/, memory/, or tasks/ prefix and
// the remainder passes NameRule. It does not decide reserved names (dm,
// tasks) or channel kind; callers apply those separately.
func ChannelNameRule(name string) error {
	for p := range prefixKinds {
		if rest, ok := strings.CutPrefix(name, p); ok {
			return NameRule(rest)
		}
	}
	return NameRule(name)
}

// resolveKind applies the kind rules shared by CreateChannel and
// EnsureChannel: a prefixed name implies its kind (an empty kind takes it, a
// different one is refused); "dm" and "tasks" are reserved; otherwise kind
// must be ordinary or memory.
func resolveKind(name, kind string) (string, error) {
	if name == "tasks" {
		return "", errf("validation", false, "channel name %q is reserved for task lists", name)
	}
	if implied, ok := PrefixKind(name); ok {
		if kind == "" {
			return implied, nil
		}
		if kind != implied {
			return "", errf("validation", false, "channels named %s.../ must have kind %s", name[:strings.Index(name, "/")], implied)
		}
		return kind, nil
	}
	if name == "dm" {
		return "", errf("validation", false, "channel name %q is reserved for direct messages", name)
	}
	if kind != "ordinary" && kind != "memory" {
		return "", errf("validation", false, "kind must be ordinary or memory")
	}
	return kind, nil
}

// validateChannelName wraps ChannelNameRule in the bus's validation-error
// shape, like validateName wraps NameRule for identities.
func validateChannelName(name string) error {
	if err := ChannelNameRule(name); err != nil {
		return errf("validation", false, "name %v", err)
	}
	return nil
}

type Channel struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Messages  int64  `json:"messages"`
	LatestSeq int64  `json:"latest_seq"`
	// LastActivity is set for a task channel only (ADR 0013): the greatest
	// of every message row's created_at, every tombstone's tombstone_at,
	// and the channel's own creation time. See taskLastActivitySQL.
	LastActivity int64 `json:"last_activity,omitempty"`
	// Standing is set for a task list that never expires (#119).
	Standing bool `json:"standing,omitempty"`
}

// DefaultChannels exist on every bus so agents have somewhere to talk and
// remember before anyone creates a channel: "general" (ordinary) and
// "memory" (memory). Decisions of 2026-09-09 (ADR 0002); the machine-wide
// task list "tasks" that ADR 0007 added here is gone (ADR 0013): task lists
// are created as needed (tasks/<effort>, or a standing list), not a default.
var DefaultChannels = []Channel{{Name: "general", Kind: "ordinary"}, {Name: "memory", Kind: "memory"}}

// ensureDefaults creates any missing default channel. A same-named channel
// of another kind is left alone (INSERT OR IGNORE), so a user's earlier
// choice wins over the default.
func (b *Bus) ensureDefaults() error {
	for _, c := range DefaultChannels {
		if err := b.insertChannelIfMissing(b.db, c.Name, c.Kind); err != nil {
			return err
		}
	}
	return nil
}

// ChannelKind returns the kind of an existing channel, or "" if there is
// no such channel.
func (b *Bus) ChannelKind(name string) (string, error) {
	var kind string
	switch err := b.db.QueryRow("SELECT kind FROM channels WHERE name=?", name).Scan(&kind); {
	case errors.Is(err, sql.ErrNoRows):
		return "", nil
	case err != nil:
		return "", internal(err)
	}
	return kind, nil
}

// EnsureChannel creates the channel if it is missing, without a registration
// (it is the CLI's, for `agentbus config`). A same-named channel of another
// kind is left alone, like ensureDefaults.
func (b *Bus) EnsureChannel(name, kind string) error {
	if err := b.errRestartRequired(); err != nil {
		return err
	}
	if err := validateChannelName(name); err != nil {
		return err
	}
	var err error
	if kind, err = resolveKind(name, kind); err != nil {
		return err
	}
	tx, err := b.db.Begin()
	if err != nil {
		return internal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := b.refuseLookalikeChannel(tx, name); err != nil {
		return err
	}
	if err := b.insertChannelIfMissing(tx, name, kind); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return internal(err)
	}
	return nil
}

// insertChannelIfMissing creates the channel if it is missing; an existing row
// is left alone.
func (b *Bus) insertChannelIfMissing(q execQuerier, name, kind string) error {
	if _, err := q.Exec("INSERT OR IGNORE INTO channels(name,kind,created_seq,evicted_before_seq,created_at) VALUES(?,?,(SELECT coalesce(max(seq),0) FROM messages),0,?)", name, kind, b.nowMs()); err != nil {
		return internal(err)
	}
	return nil
}

// refuseLookalikeChannel refuses a new channel name that looks like an
// existing one (#116); the exact name existing is allowed.
func (b *Bus) refuseLookalikeChannel(q execQuerier, name string) error {
	clash, err := lookalikeOf(q, name, "SELECT name FROM channels")
	if err != nil || clash == "" {
		return err
	}
	return b.lookalikeRefusal("name", name, clash)
}

func (b *Bus) CreateChannel(as, name, kind string) (Channel, error) {
	return b.createChannel(as, name, kind, false)
}

// CreateStandingList creates a task list that never expires, or makes an
// existing one standing (#119). Nothing clears the flag; deleting the list is
// the way out. kind may be empty; any other than memory is refused.
func (b *Bus) CreateStandingList(as, name, kind string) (Channel, error) {
	if !strings.HasPrefix(name, TaskPrefix) {
		return Channel{}, errf("validation", false, "only a task list (%s<name>) can be standing", TaskPrefix)
	}
	return b.createChannel(as, name, kind, true)
}

func (b *Bus) createChannel(as, name, kind string, standing bool) (Channel, error) {
	if err := b.auth(b.db, as); err != nil {
		return Channel{}, err
	}
	if err := validateChannelName(name); err != nil {
		return Channel{}, err
	}
	kind, err := resolveKind(name, kind)
	if err != nil {
		return Channel{}, err
	}
	tx, err := b.db.Begin()
	if err != nil {
		return Channel{}, internal(err)
	}
	defer func() { _ = tx.Rollback() }()
	// Re-verify ownership on the transaction that is about to write (R3).
	if err := b.auth(tx, as); err != nil {
		return Channel{}, err
	}
	var existing string
	var wasStanding bool
	err = tx.QueryRow("SELECT kind, standing FROM channels WHERE name=?", name).Scan(&existing, &wasStanding)
	switch {
	case err == nil && existing != kind:
		return Channel{}, errf("conflict", false, "channel %q exists with kind %s", name, existing)
	case err == nil:
	case errors.Is(err, sql.ErrNoRows):
		if err := b.refuseLookalikeChannel(tx, name); err != nil {
			return Channel{}, err
		}
		if err := b.insertChannelIfMissing(tx, name, kind); err != nil {
			return Channel{}, err
		}
	default:
		return Channel{}, internal(err)
	}
	if standing {
		if _, err := tx.Exec("UPDATE channels SET standing=1 WHERE name=?", name); err != nil {
			return Channel{}, internal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return Channel{}, internal(err)
	}
	return Channel{Name: name, Kind: kind, Standing: standing || wasStanding}, nil
}

// channelBytes measures the serialized size of a Channel; it holds only
// strings and ints, so json.Marshal cannot fail.
func channelBytes(c Channel) int {
	j, _ := json.Marshal(c)
	return len(j)
}

func (b *Bus) ListChannels(as string) ([]Channel, error) {
	if err := b.auth(b.db, as); err != nil {
		return nil, err
	}
	chans, err := b.listChannels(b.db, true)
	if err != nil {
		return nil, err
	}
	// DM inboxes are not ordinary channels: they never appear here (or in
	// discover/create_channel), only in StatusReport for the TUI. listChannels
	// is also StatusReport's source (which keeps pruned memories in its
	// counts), so the DM filter happens here, not inside the shared query.
	chans = slices.DeleteFunc(chans, func(c Channel) bool { _, dm := dmOwner(c.Name); return dm })
	// listChannels is also StatusReport's source (the local, human-facing
	// status command, not an MCP tool result), so trimming happens here,
	// not inside the shared query. hidePruned is true only on this agent path.
	return trimToBytes(chans, channelBytes, min(b.cfg.ResultDefaultKiB*1024, trimHardCeilingBytes)), nil
}

// isDefaultChannel reports whether name is one of DefaultChannels.
func isDefaultChannel(name string) bool {
	for _, c := range DefaultChannels {
		if c.Name == name {
			return true
		}
	}
	return false
}

// DeleteChannel permanently removes a channel and every message in it. It
// needs no registration (it is an admin operation, like Reset). It refuses
// default channels and channels with an active subscriber: a subscription
// whose sender has a live heartbeat, other than except (the caller's own
// session, for the TUI which subscribes to every channel). Stale sessions'
// subscriptions are dropped with the channel. Confirmation is the caller's
// job; the returned Channel reports what was destroyed.
func (b *Bus) DeleteChannel(name, except string) (Channel, error) {
	if err := b.errRestartRequired(); err != nil {
		return Channel{}, err
	}
	c, _, err := b.deleteChannel(name, except, 0)
	return c, err
}

// deleteChannel is DeleteChannel's own body. expiryCutoff is nonzero only
// for the tick's task-expiry step (ADR 0013): it skips the live-subscriber
// check (a running TUI subscribes to every channel and would otherwise keep
// every task channel alive forever) and, inside this same transaction,
// re-checks the standing flag and the channel's last activity
// (taskLastActivitySQL) against expiryCutoff — closing the TOCTOU gap between
// taskExpiry's selection query and this call, where a task write or
// CreateStandingList could commit in between. deleted reports
// whether the channel was actually removed; false with a nil error means
// expiry found it no longer stale. DeleteChannel itself always passes 0, so
// its public behavior (deleted always true on a nil error) is unchanged.
func (b *Bus) deleteChannel(name, except string, expiryCutoff int64) (Channel, bool, error) {
	if _, ok := dmOwner(name); ok {
		return Channel{}, false, errf("validation", false, "can't delete direct-message channel %q", name)
	}
	if isDefaultChannel(name) {
		return Channel{}, false, errf("validation", false, "can't delete default channel %q", name)
	}
	tx, err := b.db.Begin()
	if err != nil {
		return Channel{}, false, internal(err)
	}
	defer func() { _ = tx.Rollback() }()
	c := Channel{Name: name}
	var lastActivity int64
	var standing bool
	err = tx.QueryRow(`SELECT kind, standing,
	  (SELECT count(*) FROM messages m WHERE m.channel=c.name AND m.tombstone=0),
	  (SELECT coalesce(max(seq),0) FROM messages m WHERE m.channel=c.name),
	  `+taskLastActivitySQL("c")+`
	  FROM channels c WHERE name=?`, name).Scan(&c.Kind, &standing, &c.Messages, &c.LatestSeq, &lastActivity)
	if errors.Is(err, sql.ErrNoRows) {
		return Channel{}, false, errf("not_found", false, "channel %q does not exist", name)
	}
	if err != nil {
		return Channel{}, false, internal(err)
	}
	if expiryCutoff != 0 {
		if standing || lastActivity >= expiryCutoff {
			return Channel{}, false, nil
		}
	} else {
		cutoff, err := b.liveCutoff(tx)
		if err != nil {
			return Channel{}, false, err
		}
		rows, err := tx.Query("SELECT s.sender FROM subscriptions s JOIN sessions x ON x.sender=s.sender WHERE s.channel=? AND x.heartbeat>=? AND s.sender<>? ORDER BY s.sender",
			name, cutoff, except)
		if err != nil {
			return Channel{}, false, internal(err)
		}
		var live []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				_ = rows.Close()
				return Channel{}, false, internal(err)
			}
			live = append(live, s)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return Channel{}, false, internal(err)
		}
		_ = rows.Close()
		if len(live) > 0 {
			return Channel{}, false, errf("conflict", false, "can't delete channel %q: it has active subscribers (%s)", name, strings.Join(live, ", "))
		}
	}
	// The messages_ad trigger keeps messages_fts in sync; embeddings cascade.
	for _, q := range []string{
		"DELETE FROM memory_access WHERE memory_id IN (SELECT memory_id FROM messages WHERE channel=? AND memory_id IS NOT NULL)",
		"DELETE FROM messages WHERE channel=?", "DELETE FROM subscriptions WHERE channel=?", "DELETE FROM channels WHERE name=?"} {
		if _, err := tx.Exec(q, name); err != nil {
			return Channel{}, false, internal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return Channel{}, false, internal(err)
	}
	return c, true, nil
}

// emptyChannelGrace is how long an empty, unsubscribed channel is spared
// after its creation. It is long enough that an agent which creates a
// channel or a task list and first uses it later (or a slow host's round
// trips) keeps it, so a channel created and never used is not listed
// forever. A channel that retention emptied is never reaped (see
// reapEmptyChannels), so its subscribers keep it. Not configurable.
const emptyChannelGrace = 7 * 24 * time.Hour

// reapEmptyChannels is the tick's step: drop non-default, non-standing
// channels holding no messages (tombstones included) and no subscription
// from a live session, that retention never removed a message from
// (evicted_before_seq = 0), and created more than emptyChannelGrace ago (a new channel has had no
// chance to be used yet; create_channel does not subscribe its creator),
// along with every subscription to a channel that no longer exists (the
// stale sessions' rows on the channels just dropped). A subscription
// without its channel makes the subscriber's every receive fail on the
// eviction-boundary lookup once the session resumes. Nothing is lost, so
// no confirmation is involved.
func (b *Bus) reapEmptyChannels() error {
	names := make([]any, 0, len(DefaultChannels)+1)
	for _, c := range DefaultChannels {
		names = append(names, c.Name)
	}
	tx, err := b.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	cutoff, err := b.liveCutoff(tx)
	if err != nil {
		return err
	}
	// RETURNING names exactly the rows this delete removed, so the log
	// cannot name a channel that survived.
	rows, err := tx.Query(`DELETE FROM channels WHERE name NOT IN (`+strings.Repeat("?,", len(names)-1)+`?)
	  AND name NOT LIKE 'dm/%'
	  -- a reaped list could be recreated without the flag and then expire
	  AND standing=0
	  AND created_at < ?
	  -- shortcut: a channel emptied only by sender deletes whose tombstones were then purged, or by memory expiry, still has evicted_before_seq 0 and counts as never used; upgrade to a per-channel used marker if that is ever reported.
	  AND evicted_before_seq = 0
	  AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.channel=channels.name)
	  AND NOT EXISTS (SELECT 1 FROM subscriptions s JOIN sessions x ON x.sender=s.sender WHERE s.channel=channels.name AND x.heartbeat>=?)
	  RETURNING name`,
		append(names, b.nowMs()-emptyChannelGrace.Milliseconds(), cutoff)...)
	if err != nil {
		return err
	}
	var reaped []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			_ = rows.Close()
			return err
		}
		reaped = append(reaped, n)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	// The tags/ pseudo row (tag subscriptions) has no channel behind it on purpose.
	if _, err := tx.Exec(`DELETE FROM subscriptions WHERE channel NOT IN (SELECT name FROM channels) AND channel<>?`, tagSource); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if len(reaped) > 0 {
		slices.Sort(reaped)
		b.log.Info("empty channels reaped", "count", len(reaped), "channels", fmt.Sprintf("%q", reaped))
	}
	return nil
}

// RenameChannel moves channel from to to, carrying its messages and
// subscriptions, in one transaction. It is the CLI's, for `agentbus config`
// migrating a pre-ADR-0007 project channel (<repo>, <repo>-memory) to its
// prefixed name. from must exist, to must not, to's implied kind must match
// from's kind, and from and to must agree on whether they are task channels
// — tasks/ and memory/ both imply kind "memory", so the kind check alone
// would let a rename cross that line (a task list becoming an ordinary
// memory channel, or vice versa). Cursors keep their seqs, so subscribers
// resume where they were.
func (b *Bus) RenameChannel(from, to string) error {
	if err := b.errRestartRequired(); err != nil {
		return err
	}
	if err := validateChannelName(to); err != nil {
		return err
	}
	if IsTaskChannel(from) != IsTaskChannel(to) {
		return errf("validation", false, "can't rename between a task channel and a non-task channel (%q to %q)", from, to)
	}
	tx, err := b.db.Begin()
	if err != nil {
		return internal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var kind string
	if err := tx.QueryRow("SELECT kind FROM channels WHERE name=?", from).Scan(&kind); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errf("not_found", false, "channel %q does not exist", from)
		}
		return internal(err)
	}
	if _, err := resolveKind(to, kind); err != nil {
		return err
	}
	var n int
	if err := tx.QueryRow("SELECT count(*) FROM channels WHERE name=?", to).Scan(&n); err != nil {
		return internal(err)
	}
	if n > 0 {
		return errf("conflict", false, "channel %q already exists", to)
	}
	for _, q := range []string{"UPDATE channels SET name=? WHERE name=?", "UPDATE messages SET channel=? WHERE channel=?", "UPDATE subscriptions SET channel=? WHERE channel=?"} {
		if _, err := tx.Exec(q, to, from); err != nil {
			return internal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return internal(err)
	}
	return nil
}
