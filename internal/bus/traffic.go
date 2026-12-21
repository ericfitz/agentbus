package bus

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"time"
)

// TrafficRow is one channel's or identity's chat in the retention window.
type TrafficRow struct {
	Name      string // channel, "dm/*", or top-level identity
	Today     int    // since local midnight
	Yesterday int    // the local day before
	Window    int    // the whole window, today included
	Tags      []TagCount
}

// TagCount is how many of a row's window messages carry Tag.
type TagCount struct {
	Tag   string
	Count int
}

// LeaseWait is one identity's queued lease grants in the window.
type LeaseWait struct {
	Identity  string // grantee, folded to its parent
	Grants    int
	LongestMs int64
}

// Traffic is the chat volume and lease-wait summary of the retention window.
type Traffic struct {
	Channels   []TrafficRow // by Today, then Window (highest first), then Name
	Identities []TrafficRow // same order
	LeaseWaits []LeaseWait  // by LongestMs (highest first), then Identity
}

// Traffic is an admin read like StatusReport: no as, in-process only. It
// opens no transaction because every Begin is immediate (a write lock). Chat
// means memory_id IS NULL, the retention cleanup's filter. All DM inboxes
// merge into "dm/*"; a subagent counts under its parent; reserved senders
// are left out of the identity table. A lease grant counts only from
// LeaseSenderName with type LeaseGrantedType.
func (b *Bus) Traffic() (Traffic, error) {
	now := b.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	yesterday := today.AddDate(0, 0, -1)
	start := now.Add(-time.Duration(b.cfg.MessageRetentionHours) * time.Hour).UnixMilli()

	chans, ids := map[string]*TrafficRow{}, map[string]*TrafficRow{}
	chanTags, idTags := map[string]map[string]int{}, map[string]map[string]int{}
	row := func(m map[string]*TrafficRow, tags map[string]map[string]int, name string) *TrafficRow {
		r := m[name]
		if r == nil {
			r = &TrafficRow{Name: name, Tags: []TagCount{}}
			m[name], tags[name] = r, map[string]int{}
		}
		return r
	}

	rows, err := b.db.Query(`SELECT channel, sender, COALESCE(SUM(created_at >= ?),0), COALESCE(SUM(created_at >= ? AND created_at < ?),0), COUNT(*)
		FROM messages WHERE memory_id IS NULL AND created_at >= ? GROUP BY channel, sender`,
		today.UnixMilli(), yesterday.UnixMilli(), today.UnixMilli(), start)
	if err != nil {
		return Traffic{}, internal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var ch, sender string
		var td, yd, win int
		if err := rows.Scan(&ch, &sender, &td, &yd, &win); err != nil {
			return Traffic{}, internal(err)
		}
		r := row(chans, chanTags, chanKey(ch))
		r.Today, r.Yesterday, r.Window = r.Today+td, r.Yesterday+yd, r.Window+win
		if !reservedName(sender) {
			r = row(ids, idTags, foldIdentity(sender))
			r.Today, r.Yesterday, r.Window = r.Today+td, r.Yesterday+yd, r.Window+win
		}
	}
	if err := rows.Err(); err != nil {
		return Traffic{}, internal(err)
	}

	trows, err := b.db.Query(`SELECT m.channel, m.sender, t.tag, COUNT(*) FROM messages m JOIN message_tags t ON t.seq = m.seq
		WHERE m.memory_id IS NULL AND m.created_at >= ? GROUP BY m.channel, m.sender, t.tag`, start)
	if err != nil {
		return Traffic{}, internal(err)
	}
	defer func() { _ = trows.Close() }()
	for trows.Next() {
		var ch, sender, tag string
		var n int
		if err := trows.Scan(&ch, &sender, &tag, &n); err != nil {
			return Traffic{}, internal(err)
		}
		row(chans, chanTags, chanKey(ch))
		chanTags[chanKey(ch)][tag] += n
		if !reservedName(sender) {
			row(ids, idTags, foldIdentity(sender))
			idTags[foldIdentity(sender)][tag] += n
		}
	}
	if err := trows.Err(); err != nil {
		return Traffic{}, internal(err)
	}

	grows, err := b.db.Query(`SELECT channel, metadata FROM messages WHERE sender = ? AND type = ? AND memory_id IS NULL AND created_at >= ?`,
		LeaseSenderName, LeaseGrantedType, start)
	if err != nil {
		return Traffic{}, internal(err)
	}
	defer func() { _ = grows.Close() }()
	waits := map[string]*LeaseWait{}
	for grows.Next() {
		var ch string
		var md *string
		if err := grows.Scan(&ch, &md); err != nil {
			return Traffic{}, internal(err)
		}
		owner, ok := dmOwner(ch)
		if !ok || md == nil {
			continue
		}
		var meta map[string]string
		if json.Unmarshal([]byte(*md), &meta) != nil {
			continue
		}
		ms, err := strconv.ParseInt(meta["wait_ms"], 10, 64)
		if err != nil {
			continue
		}
		id := foldIdentity(owner)
		w := waits[id]
		if w == nil {
			w = &LeaseWait{Identity: id}
			waits[id] = w
		}
		w.Grants++
		w.LongestMs = max(w.LongestMs, ms)
	}
	if err := grows.Err(); err != nil {
		return Traffic{}, internal(err)
	}

	tr := Traffic{Channels: finishRows(chans, chanTags), Identities: finishRows(ids, idTags)}
	for _, w := range waits {
		tr.LeaseWaits = append(tr.LeaseWaits, *w)
	}
	sort.Slice(tr.LeaseWaits, func(i, j int) bool {
		a, c := tr.LeaseWaits[i], tr.LeaseWaits[j]
		if a.LongestMs != c.LongestMs {
			return a.LongestMs > c.LongestMs
		}
		return a.Identity < c.Identity
	})
	return tr, nil
}

func chanKey(channel string) string {
	if strings.HasPrefix(channel, DMPrefix) {
		return "dm/*"
	}
	return channel
}

func foldIdentity(name string) string {
	head, _, _ := strings.Cut(name, "/")
	return head
}

// finishRows attaches each row's top three tags and sorts the rows.
func finishRows(m map[string]*TrafficRow, tags map[string]map[string]int) []TrafficRow {
	var out []TrafficRow
	for name, r := range m {
		for tag, n := range tags[name] {
			r.Tags = append(r.Tags, TagCount{tag, n})
		}
		sort.Slice(r.Tags, func(i, j int) bool {
			if r.Tags[i].Count != r.Tags[j].Count {
				return r.Tags[i].Count > r.Tags[j].Count
			}
			return r.Tags[i].Tag < r.Tags[j].Tag
		})
		r.Tags = r.Tags[:min(3, len(r.Tags))]
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool {
		a, c := out[i], out[j]
		if a.Today != c.Today {
			return a.Today > c.Today
		}
		if a.Window != c.Window {
			return a.Window > c.Window
		}
		return a.Name < c.Name
	})
	return out
}
