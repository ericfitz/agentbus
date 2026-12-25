package bus

import (
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/procs"
)

// schemaV1 is the messages DDL as shipped through v1.3.0, with the bytes
// column that schema version 2 drops. Kept here verbatim so the migration
// is tested against a real v1 file, not a simulated one.
const schemaV1Messages = `
CREATE TABLE messages (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  channel TEXT NOT NULL,
  sender TEXT NOT NULL,
  context TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  type TEXT NOT NULL DEFAULT '',
  content TEXT NOT NULL,
  reply_to INTEGER,
  metadata TEXT,
  refs TEXT,
  memory_id INTEGER,
  revision INTEGER,
  tombstone INTEGER NOT NULL DEFAULT 0,
  tombstone_at INTEGER,
  bytes INTEGER NOT NULL
);`

// schemaV5FTS is messages_fts and its two triggers as shipped through
// v1.7.0 (content only). Schema version 6 rebuilds them over subject and
// content, so a test shaping an older file replaces the current ones with
// these first.
const schemaV5FTS = `
DROP TRIGGER IF EXISTS messages_ai;
DROP TRIGGER IF EXISTS messages_ad;
DROP TABLE IF EXISTS messages_fts;
CREATE VIRTUAL TABLE messages_fts USING fts5(content, content='messages', content_rowid='seq');
CREATE TRIGGER messages_ai AFTER INSERT ON messages BEGIN
  INSERT INTO messages_fts(rowid, content) VALUES (new.seq, new.content);
END;
CREATE TRIGGER messages_ad AFTER DELETE ON messages BEGIN
  INSERT INTO messages_fts(messages_fts, rowid, content) VALUES ('delete', old.seq, old.content);
END;`

// TestMigrateV1DropsMessagesBytes (ADR 0006 item 4): opening a schema
// version 1 database rebuilds messages without bytes in one transaction,
// keeps every row and FTS entry, carries the AUTOINCREMENT counter over,
// and runs the whole chain to the current schema version in that one
// transaction (not just to user_version 2). Row 1's embedding is dropped by
// the chain because foldRefs changes its content.
func TestMigrateV1DropsMessagesBytes(t *testing.T) {
	// Row 1 carries refs (a path with a space, a URL with non-ASCII and a
	// query string) so the v11 fold is proven through the messages_v2 and
	// addSubject rebuilds (ADR 0019).
	const v1Refs = `[{"kind":"unix_path","value":"/Users/sam/release notes.md"},{"kind":"url","value":"https://example.com/café?q=ü&r=1"}]`
	const wantRow1 = "remember me\n\nRefs:\n- /Users/sam/release notes.md\n- https://example.com/café?q=ü&r=1"
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	dsn, err := SQLiteDSN(cfg.DataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	// A v1 file: v1 messages table, then the rest of the shared DDL (which
	// skips messages because it already exists), stamped 1.
	for _, s := range []string{schemaV1Messages, schema, schemaV5FTS, "PRAGMA user_version = 1",
		"INSERT INTO channels(name,kind,created_seq) VALUES('memory','memory',0)",
		"INSERT INTO messages(channel,sender,context,created_at,type,content,memory_id,revision,bytes,refs) VALUES('memory','sam','r',1,'','remember me',1,1,42,'" + v1Refs + "')",
		"INSERT INTO messages(channel,sender,context,created_at,type,content,bytes) VALUES('general','sam','r',2,'','hello world',42)",
		"INSERT INTO messages(channel,sender,context,created_at,type,content,bytes) VALUES('general','sam','r',3,'','doomed',42)",
		"INSERT INTO embeddings(seq,model,vector) VALUES(1,'m',x'00')", // dropped by the fold (row 1 has refs)
		"INSERT INTO embeddings(seq,model,vector) VALUES(2,'m',x'00')", // kept: row 2 has no refs
		"DELETE FROM messages WHERE seq=3", // counter (3) now exceeds max(seq) (2)
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("Open v1 database: %v", err)
	}
	defer func() { _ = b.Close() }()

	var uv int
	if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil {
		t.Fatal(err)
	}
	if uv != schemaVersion {
		t.Fatalf("user_version = %d, want %d", uv, schemaVersion)
	}
	var cols string
	if err := b.db.QueryRow("SELECT group_concat(name, ',') FROM pragma_table_info('messages')").Scan(&cols); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(cols, "bytes") {
		t.Fatalf("bytes column survived: %s", cols)
	}
	if !strings.Contains(cols, "subject") {
		t.Fatalf("subject column missing after the full chain: %s", cols)
	}
	if strings.Contains(cols, "refs") {
		t.Fatalf("refs column survived the full chain: %s", cols)
	}
	var content string
	if err := b.db.QueryRow("SELECT content FROM messages WHERE seq=1").Scan(&content); err != nil || content != wantRow1 {
		t.Fatalf("row 1 after rebuild: %q, %v; want %q", content, err, wantRow1)
	}
	if _, err := b.db.Exec("INSERT INTO messages_fts(messages_fts) VALUES('integrity-check')"); err != nil {
		t.Fatalf("fts integrity-check after the full chain: %v", err)
	}
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM embeddings").Scan(&n); err != nil || n != 1 {
		t.Fatalf("embeddings after rebuild: %d, %v (want 1: the fold drops row 1's, the rebuilds must not cascade to row 2's)", n, err)
	}
	if err := b.db.QueryRow("SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'remember'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("fts after rebuild: %d, %v", n, err)
	}
	for _, obj := range []string{"messages_ai", "messages_ad", "messages_channel_seq", "messages_memory"} {
		if err := b.db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name=?", obj).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s not recreated after rebuild", obj)
		}
	}
	// seq stays monotonic: the next message must get 4, not 3.
	sam := reg(t, b, "sam")
	r, err := b.Send(sam, SendInput{Channel: "general", Content: "after"})
	if err != nil {
		t.Fatal(err)
	}
	if r.Seq != 4 {
		t.Fatalf("seq after migration = %d, want 4 (AUTOINCREMENT counter not carried over)", r.Seq)
	}
	if _, err := b.Search(sam, SearchInput{Query: "remember", Mode: "text"}); err != nil {
		t.Fatalf("search after rebuild: %v", err)
	}
}

// TestMigrateV2AddsMessageTags: a schema version 2 file opens, gains
// message_tags through the shared DDL, and is stamped 3.
func TestMigrateV2AddsMessageTags(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec("PRAGMA user_version = 2"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec("DROP TABLE message_tags"); err != nil {
		t.Fatal(err)
	}
	_ = b.Close()
	b, err = Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("Open v2 database: %v", err)
	}
	defer func() { _ = b.Close() }()
	var uv, n int
	if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv < 3 {
		t.Fatalf("user_version = %d, %v", uv, err)
	}
	if err := b.db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name='message_tags'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("message_tags missing: %d %v", n, err)
	}
}

// TestMigrateV3AddsTagSubscriptions: a schema version 3 file opens, gains
// tag_subscriptions through the shared DDL, and is stamped 4.
func TestMigrateV3AddsTagSubscriptions(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec("PRAGMA user_version = 3"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec("DROP TABLE tag_subscriptions"); err != nil {
		t.Fatal(err)
	}
	_ = b.Close()
	b, err = Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("Open v3 database: %v", err)
	}
	defer func() { _ = b.Close() }()
	var uv, n int
	if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv < 4 {
		t.Fatalf("user_version = %d, %v", uv, err)
	}
	if err := b.db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name='tag_subscriptions'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("tag_subscriptions missing: %d %v", n, err)
	}
}

// TestMigrateV2ToLatest (#13, ADR 0010): a database shaped like 1.6.0 --
// user_version 2, missing message_tags, tag_subscriptions, and
// tag_subscription_tags -- opens, walks every migration step up to
// schemaVersion, passes the FK check each step already runs, and tag
// subscribe/send/receive works afterward.
func TestMigrateV2ToLatest(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		"DROP TABLE tag_subscription_tags", // FK'd to tag_subscriptions: drop first
		"DROP TABLE tag_subscriptions",
		"DROP TABLE message_tags",
		"PRAGMA user_version = 2",
	} {
		if _, err := b.db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	b, err = Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("Open v2 database: %v", err)
	}
	defer func() { _ = b.Close() }()
	var uv int
	if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != schemaVersion {
		t.Fatalf("user_version = %d, want %d, %v", uv, schemaVersion, err)
	}
	for _, tbl := range []string{"message_tags", "tag_subscriptions", "tag_subscription_tags"} {
		var n int
		if err := b.db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name=?", tbl).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s missing after migration: %d %v", tbl, n, err)
		}
	}
	sam, kim := reg(t, b, "Sam"), reg(t, b, "Kim")
	if _, err := b.CreateChannel(sam, "dev", "ordinary"); err != nil {
		t.Fatal(err)
	}
	if err := b.SubscribeTags(kim, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Send(sam, SendInput{Channel: "dev", Content: "hi", Tags: []string{"a"}}); err != nil {
		t.Fatal(err)
	}
	r, err := b.Receive(kim, ReceiveInput{})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Messages) != 1 || r.Messages[0].Content != "hi" {
		t.Fatalf("tag subscribe/send/receive after migration: %+v %v", r, err)
	}
	if _, err := b.Send(sam, SendInput{Channel: "dev", Subject: "Zebra alert", Content: "after the chain"}); err != nil {
		t.Fatal(err)
	}
	if s, err := b.Search(sam, SearchInput{Query: "zebra", Mode: "text"}); err != nil || len(s.Hits) != 1 || s.Hits[0].Subject != "Zebra alert" {
		t.Fatalf("subject after the v2 chain: %+v %v", s, err)
	}
}

// TestMigrateV4SplitsTagSets (#13): a v4 database's tag_subscriptions row
// backfills into tag_subscription_tags (one row per tag), message_tags_tag
// is dropped, and message_tags_tag_seq replaces it.
func TestMigrateV4SplitsTagSets(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	// Shape a v4 database: no tag_subscription_tags, the old tag-only
	// index, and one AND set already subscribed.
	for _, s := range []string{
		"DROP TABLE tag_subscription_tags",
		"DROP INDEX IF EXISTS message_tags_tag_seq",
		"CREATE INDEX message_tags_tag ON message_tags(tag)",
		"INSERT INTO tag_subscriptions(sender, tags_key, created_seq) VALUES('Kim','a,b',7)",
		"PRAGMA user_version = 4",
	} {
		if _, err := b.db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	b, err = Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("Open v4 database: %v", err)
	}
	defer func() { _ = b.Close() }()
	var uv int
	if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != schemaVersion {
		t.Fatalf("user_version = %d, want %d, %v", uv, schemaVersion, err)
	}
	rows, err := b.db.Query("SELECT sender, tags_key, tag FROM tag_subscription_tags ORDER BY tag")
	if err != nil {
		t.Fatal(err)
	}
	var got [][3]string
	for rows.Next() {
		var sender, key, tag string
		if err := rows.Scan(&sender, &key, &tag); err != nil {
			t.Fatal(err)
		}
		got = append(got, [3]string{sender, key, tag})
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	want := [][3]string{{"Kim", "a,b", "a"}, {"Kim", "a,b", "b"}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("tag_subscription_tags after migration: %v, want %v", got, want)
	}
	lrows, err := b.db.Query("SELECT tag, lo, hi FROM tag_subscription_tags")
	if err != nil {
		t.Fatal(err)
	}
	for lrows.Next() {
		var tag, lo, hi string
		if err := lrows.Scan(&tag, &lo, &hi); err != nil {
			t.Fatal(err)
		}
		if lo != tag || hi != tag {
			t.Fatalf("migrated row %q has lo=%q hi=%q, want both = tag", tag, lo, hi)
		}
	}
	if err := lrows.Close(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name='message_tags_tag'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("message_tags_tag must be dropped: %d %v", n, err)
	}
	if err := b.db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name='message_tags_tag_seq'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("message_tags_tag_seq missing: %d %v", n, err)
	}
}

// TestMigrateV5AddsSubject (ADR 0010): a v5 file gains messages.subject,
// task rows are backfilled from their JSON document (a non-JSON row on a
// task channel is skipped, not fatal), messages_fts is rebuilt over subject
// and content so it still finds old content and now finds subjects, and
// user_version is 6.
func TestMigrateV5AddsSubject(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	// Shape a v5 database: content-only FTS and triggers, no subject
	// column, one task row, one malformed task-channel row, one chat row.
	for _, s := range []string{
		schemaV5FTS,
		"ALTER TABLE messages DROP COLUMN subject",
		"INSERT INTO channels(name,kind,created_seq) VALUES('tasks/repo','memory',0)",
		`INSERT INTO messages(channel,sender,context,created_at,type,content,memory_id,revision) VALUES('tasks/repo','sam','r',1,'','{"subject":"Ship v6","status":"pending","rank":"V"}',1,1)`,
		"INSERT INTO messages(channel,sender,context,created_at,type,content,memory_id,revision) VALUES('tasks/repo','sam','r',2,'','not json',2,1)",
		"INSERT INTO messages(channel,sender,context,created_at,type,content) VALUES('general','sam','r',3,'','hello world')",
		"PRAGMA user_version = 5",
	} {
		if _, err := b.db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	b, err = Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("Open v5 database: %v", err)
	}
	defer func() { _ = b.Close() }()
	var uv int
	if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != schemaVersion {
		t.Fatalf("user_version = %d, want %d, %v", uv, schemaVersion, err)
	}
	var subjects []string
	rows, err := b.db.Query("SELECT subject FROM messages ORDER BY seq")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		subjects = append(subjects, s)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if strings.Join(subjects, "|") != "Ship v6||" {
		t.Fatalf("backfilled subjects %q, want task row only", subjects)
	}
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'hello'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("fts lost old content after rebuild: %d %v", n, err)
	}
	if err := b.db.QueryRow("SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'subject:ship'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("fts must index the backfilled subject: %d %v", n, err)
	}
	if err := b.db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name IN ('messages_ai','messages_ad','messages_fts')").Scan(&n); err != nil || n != 3 {
		t.Fatalf("fts objects after migration: %d %v", n, err)
	}
	// The recreated insert trigger carries both columns: a new row with a
	// subject is found by a word that appears only there. Task 2 wires
	// SendInput.Subject; here the row is written directly.
	if _, err := b.db.Exec("INSERT INTO messages(channel,sender,context,created_at,type,subject,content) VALUES('general','sam','r',4,'','Zebra alert','nothing here')"); err != nil {
		t.Fatal(err)
	}
	if err := b.db.QueryRow("SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'zebra'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("insert trigger must index subject: %d %v", n, err)
	}
}

// TestMigrateV6AddsMemoryAccessAndDropsTaskSubscriptions (ADR 0013): a v6
// file gains memory_access, backfilled at the migration time for every live
// memory but not for task rows, and loses every subscription to a task list
// (bare "tasks" and "tasks/..."), for every sender, while other
// subscriptions survive.
func TestMigrateV6AddsMemoryAccessAndDropsTaskSubscriptions(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	// Shape a v6 database: no memory_access, two live memories (one on a
	// task list, which must not get a row), a tombstoned memory (must not
	// get a row either), and subscriptions to a task list and a chat
	// channel, from two different senders.
	for _, s := range []string{
		"DROP TABLE memory_access",
		"INSERT INTO channels(name,kind,created_seq) VALUES('tasks/repo','memory',0)",
		"INSERT INTO channels(name,kind,created_seq) VALUES('dev','ordinary',0)",
		"INSERT INTO messages(channel,sender,context,created_at,type,content,memory_id,revision) VALUES('memory','sam','r',1,'','remember me',1,1)",
		"INSERT INTO messages(channel,sender,context,created_at,type,content,memory_id,revision,tombstone,tombstone_at) VALUES('memory','sam','r',2,'','gone',2,1,1,2)",
		`INSERT INTO messages(channel,sender,context,created_at,type,content,memory_id,revision) VALUES('tasks/repo','sam','r',3,'','{"subject":"x","status":"pending","rank":"V"}',3,1)`,
		"INSERT INTO subscriptions(sender,channel,cursor_seq,last_activity) VALUES('sam','tasks/repo',0,0)",
		"INSERT INTO subscriptions(sender,channel,cursor_seq,last_activity) VALUES('sam','tasks',0,0)",
		"INSERT INTO subscriptions(sender,channel,cursor_seq,last_activity) VALUES('kim','tasks/repo',0,0)",
		"INSERT INTO subscriptions(sender,channel,cursor_seq,last_activity) VALUES('sam','dev',0,0)",
		"PRAGMA user_version = 6",
	} {
		if _, err := b.db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	before := time.Now().UnixMilli()
	b, err = Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("Open v6 database: %v", err)
	}
	defer func() { _ = b.Close() }()
	after := time.Now().UnixMilli()
	var uv int
	if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != schemaVersion {
		t.Fatalf("user_version = %d, want %d, %v", uv, schemaVersion, err)
	}
	rows, err := b.db.Query("SELECT memory_id, accessed_at FROM memory_access ORDER BY memory_id")
	if err != nil {
		t.Fatal(err)
	}
	type row struct{ id, at int64 }
	var got []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.at); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].id != 1 {
		t.Fatalf("memory_access after migration: %+v, want one row for memory 1 only (not the tombstone, not the task)", got)
	}
	if got[0].at < before || got[0].at > after {
		t.Fatalf("accessed_at = %d, want between %d and %d (migration time)", got[0].at, before, after)
	}
	var gf int64
	if err := b.db.QueryRow("SELECT grace_from FROM memory_access").Scan(&gf); err != nil || gf < before || gf > after {
		t.Fatalf("grace_from = %d, %v, want between %d and %d (migration time)", gf, err, before, after)
	}
	var subs []string
	rows, err = b.db.Query("SELECT sender || ' ' || channel FROM subscriptions ORDER BY 1")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		subs = append(subs, s)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if strings.Join(subs, "|") != "sam dev" {
		t.Fatalf("subscriptions after migration: %v, want only sam's dev subscription (every task-list subscription dropped)", subs)
	}
}

// schemaV6Channels is the channels DDL as shipped through v1.9.0, without
// the created_at column schema version 7 adds (ADR 0013). Kept here
// verbatim so the migration is tested against a real pre-column table, not
// a simulated one (the shared schema string already carries the column, so
// every other migration test in this file, which bootstraps from it,
// starts with created_at already present and never exercises this step's
// ALTER TABLE path).
const schemaV6Channels = `
CREATE TABLE channels (
  name TEXT PRIMARY KEY,
  kind TEXT NOT NULL CHECK (kind IN ('ordinary','memory')),
  created_seq INTEGER NOT NULL,
  evicted_before_seq INTEGER NOT NULL DEFAULT 0
);`

// TestMigrateV6AddsChannelsCreatedAt (ADR 0013): a v6 file's channels table,
// which has no created_at column, gains one, backfilled to the migration
// time for every existing channel (there is no earlier per-channel
// timestamp to recover), so no task channel looks stale from the moment
// the upgrade lands.
func TestMigrateV6AddsChannelsCreatedAt(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	dsn, err := SQLiteDSN(cfg.DataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{schema, "DROP TABLE channels", schemaV6Channels, "PRAGMA user_version = 6",
		"INSERT INTO channels(name,kind,created_seq) VALUES('tasks/repo','memory',0)",
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	before := time.Now().UnixMilli()
	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("Open v6 database: %v", err)
	}
	defer func() { _ = b.Close() }()
	after := time.Now().UnixMilli()

	var uv int
	if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != schemaVersion {
		t.Fatalf("user_version = %d, want %d, %v", uv, schemaVersion, err)
	}
	var createdAt int64
	if err := b.db.QueryRow("SELECT created_at FROM channels WHERE name='tasks/repo'").Scan(&createdAt); err != nil {
		t.Fatal(err)
	}
	if createdAt < before || createdAt > after {
		t.Fatalf("created_at = %d, want between %d and %d (migration time)", createdAt, before, after)
	}
}

// schemaV7Sessions is the sessions DDL as shipped through v1.11.0, without
// the harness columns schema version 8 adds (ADR 0015), so the migration's
// ALTER TABLE path runs against a real pre-column table.
const schemaV7Sessions = `
CREATE TABLE sessions (
  sender TEXT PRIMARY KEY,
  context TEXT NOT NULL,
  owner TEXT NOT NULL,
  heartbeat INTEGER NOT NULL,
  registered_at INTEGER NOT NULL
);`

// TestMigrateV7AddsSessionHarness (ADR 0015): a v7 file's sessions table
// gains harness and harness_version, existing rows read as unknown (”), and
// a later register records the harness.
func TestMigrateV7AddsSessionHarness(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	dsn, err := SQLiteDSN(cfg.DataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	for _, s := range []string{schema, "DROP INDEX sessions_heartbeat", "DROP TABLE sessions", schemaV7Sessions, "PRAGMA user_version = 7",
		"INSERT INTO sessions(sender,context,owner,heartbeat,registered_at) VALUES('Old','repo','x'," + strconv.FormatInt(now, 10) + "," + strconv.FormatInt(now, 10) + ")",
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("Open v7 database: %v", err)
	}
	defer func() { _ = b.Close() }()

	var uv int
	if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != schemaVersion {
		t.Fatalf("user_version = %d, want %d, %v", uv, schemaVersion, err)
	}
	var h, hv string
	if err := b.db.QueryRow("SELECT harness, harness_version FROM sessions WHERE sender='Old'").Scan(&h, &hv); err != nil {
		t.Fatal(err)
	}
	if h != "" || hv != "" {
		t.Fatalf("existing row harness = %q %q, want empty", h, hv)
	}
	if _, err := b.RegisterWithClient("New", "", "repo", true, false, "claude-code", "2.1.0"); err != nil {
		t.Fatal(err)
	}
	if err := b.db.QueryRow("SELECT harness, harness_version FROM sessions WHERE sender='New'").Scan(&h, &hv); err != nil || h != "claude-code" || hv != "2.1.0" {
		t.Fatalf("new row harness = %q %q, %v", h, hv, err)
	}
}

// schemaV8Sessions is the sessions table as schema v8 created it, before
// ADR 0017 added the harness process columns.
const schemaV8Sessions = `
CREATE TABLE sessions (
  sender TEXT PRIMARY KEY,
  context TEXT NOT NULL,
  owner TEXT NOT NULL,
  heartbeat INTEGER NOT NULL,
  registered_at INTEGER NOT NULL,
  harness TEXT NOT NULL DEFAULT '',
  harness_version TEXT NOT NULL DEFAULT ''
);`

// TestMigrateV8AddsSessionHarnessProcess (ADR 0017): a v8 file's sessions
// table gains harness_pid and harness_start, existing rows read as 0
// (unknown), and a later register records the harness process.
func TestMigrateV8AddsSessionHarnessProcess(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	dsn, err := SQLiteDSN(cfg.DataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	now := strconv.FormatInt(time.Now().UnixMilli(), 10)
	for _, s := range []string{schema, "DROP INDEX sessions_heartbeat", "DROP TABLE sessions", schemaV8Sessions, "PRAGMA user_version = 8",
		"INSERT INTO sessions(sender,context,owner,heartbeat,registered_at) VALUES('Old','repo','x'," + now + "," + now + ")",
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("Open v8 database: %v", err)
	}
	defer func() { _ = b.Close() }()

	var uv int
	if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != schemaVersion {
		t.Fatalf("user_version = %d, want %d, %v", uv, schemaVersion, err)
	}
	var pid, start int64
	if err := b.db.QueryRow("SELECT harness_pid, harness_start FROM sessions WHERE sender='Old'").Scan(&pid, &start); err != nil || pid != 0 || start != 0 {
		t.Fatalf("existing row harness process = %d %d, %v; want 0 0", pid, start, err)
	}
	b.SetHarness(procs.Ref{Pid: 42, Start: 7})
	if _, err := b.Register("New", "", "repo", true); err != nil {
		t.Fatal(err)
	}
	if err := b.db.QueryRow("SELECT harness_pid, harness_start FROM sessions WHERE sender='New'").Scan(&pid, &start); err != nil || pid != 42 || start != 7 {
		t.Fatalf("new row harness process = %d %d, %v", pid, start, err)
	}
}

// schemaV9TagSubscriptionTags is tag_subscription_tags as schema v5 through
// v9 created it, before #20 added the pattern range columns.
const schemaV9TagSubscriptionTags = `
CREATE TABLE tag_subscription_tags (
  sender TEXT NOT NULL,
  tags_key TEXT NOT NULL,
  tag TEXT NOT NULL,
  PRIMARY KEY (sender, tags_key, tag),
  FOREIGN KEY (sender, tags_key) REFERENCES tag_subscriptions(sender, tags_key) ON DELETE CASCADE
);`

// shapeV9 writes a v9 database with one subscribed AND set (Kim: a,b) and
// returns the config that opens it.
func shapeV9(t *testing.T) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	dsn, err := SQLiteDSN(cfg.DataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{schema, "DROP TABLE tag_subscription_tags", schemaV9TagSubscriptionTags, "PRAGMA user_version = 9",
		"INSERT INTO tag_subscriptions(sender, tags_key, created_seq) VALUES('Kim','a,b',0)",
		"INSERT INTO tag_subscription_tags(sender, tags_key, tag) VALUES('Kim','a,b','a'),('Kim','a,b','b')",
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// tagRanges reads (tag, lo, hi) for sender, ordered by tag.
func tagRanges(t *testing.T, db *sql.DB, sender string) [][3]string {
	t.Helper()
	rows, err := db.Query("SELECT tag, lo, hi FROM tag_subscription_tags WHERE sender=? ORDER BY tag", sender)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out [][3]string
	for rows.Next() {
		var r [3]string
		if err := rows.Scan(&r[0], &r[1], &r[2]); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

// TestMigrateV9AddsTagRanges (#20): a v9 file's tag_subscription_tags
// gains lo and hi with every existing row backfilled as an exact tag; a
// second open (user_version already 10) runs nothing, so a range written
// in between (here by hand; Task 5's SubscribeTags does it for real) is
// not reset to lo=hi=tag by a repeated backfill.
func TestMigrateV9AddsTagRanges(t *testing.T) {
	cfg := shapeV9(t)
	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("Open v9 database: %v", err)
	}
	var uv int
	if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != schemaVersion {
		t.Fatalf("user_version = %d, want %d, %v", uv, schemaVersion, err)
	}
	if got := tagRanges(t, b.sqldb, "Kim"); len(got) != 2 || got[0] != [3]string{"a", "a", "a"} || got[1] != [3]string{"b", "b", "b"} {
		t.Fatalf("backfill: %v", got)
	}
	if _, err := b.db.Exec("UPDATE tag_subscription_tags SET lo='env:', hi='env:~' WHERE sender='Kim' AND tag='a'"); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	b, err = Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("reopen v10 database: %v", err)
	}
	defer func() { _ = b.Close() }()
	if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != schemaVersion {
		t.Fatalf("user_version after reopen = %d, %v", uv, err)
	}
	if got := tagRanges(t, b.sqldb, "Kim"); len(got) != 2 || got[0] != [3]string{"a", "env:", "env:~"} || got[1] != [3]string{"b", "b", "b"} {
		t.Fatalf("a second open must not re-run the backfill: %v", got)
	}
}

// TestMigrateV9FailureLeavesV9AndRetries (#20): the migration is one
// transaction (every pending step shares it, #76), so a failure after the
// step's writes leaves the file at v9 without the columns, and the next open
// runs the step again and succeeds.
func TestMigrateV9FailureLeavesV9AndRetries(t *testing.T) {
	cfg := shapeV9(t)
	orig := migrations[9]
	migrations[9] = func(tx *sql.Tx) error {
		if err := orig(tx); err != nil {
			return err
		}
		return errors.New("injected failure after the step's writes")
	}
	t.Cleanup(func() { migrations[9] = orig })
	if _, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil))); err == nil {
		t.Fatal("Open must fail when the migration step fails")
	}
	dsn, err := SQLiteDSN(cfg.DataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	var uv, has int
	if err := db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != 9 {
		t.Fatalf("user_version after a failed step = %d, want 9, %v", uv, err)
	}
	if err := db.QueryRow("SELECT count(*) FROM pragma_table_info('tag_subscription_tags') WHERE name IN ('lo','hi')").Scan(&has); err != nil || has != 0 {
		t.Fatalf("columns after a failed step = %d, want 0, %v", has, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	migrations[9] = orig
	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("Open after the failed step: %v", err)
	}
	defer func() { _ = b.Close() }()
	if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != schemaVersion {
		t.Fatalf("user_version = %d, want %d, %v", uv, schemaVersion, err)
	}
	if got := tagRanges(t, b.sqldb, "Kim"); len(got) != 2 || got[0] != [3]string{"a", "a", "a"} {
		t.Fatalf("backfill on retry: %v", got)
	}
}

// TestRefsBlock (ADR 0019): the text foldRefs appends for one stored refs
// value. Values are verbatim; a control character puts the value in
// strconv.Quote form; an empty or null array folds nothing; anything that
// is not an array of {kind, value} with values is appended raw.
func TestRefsBlock(t *testing.T) {
	cases := []struct{ name, raw, want string }{
		{"url", `[{"kind":"url","value":"https://a/b"}]`, "\n\nRefs:\n- https://a/b"},
		{"two refs", `[{"kind":"unix_path","value":"/a b/c"},{"kind":"url","value":"https://d"}]`, "\n\nRefs:\n- /a b/c\n- https://d"},
		{"newline", `[{"kind":"unix_path","value":"a\nb"}]`, "\n\nRefs:\n- \"a\\nb\""},
		{"tab", `[{"kind":"unix_path","value":"a\tb"}]`, "\n\nRefs:\n- \"a\\tb\""},
		{"windows path", `[{"kind":"windows_path","value":"C:\\x\\y"}]`, "\n\nRefs:\n- C:\\x\\y"},
		{"percent encoded", `[{"kind":"url","value":"https://a/My%20Docs"}]`, "\n\nRefs:\n- https://a/My%20Docs"},
		{"empty", `[]`, ""},
		{"null", `null`, ""},
		{"malformed", `not json`, "\n\nRefs: not json"},
		{"malformed with tab", "not\tjson", "\n\nRefs: \"not\\tjson\""},
		{"missing value", `[{"kind":"url"}]`, "\n\nRefs: [{\"kind\":\"url\"}]"},
		{"object", `{"kind":"url","value":"x"}`, "\n\nRefs: {\"kind\":\"url\",\"value\":\"x\"}"},
		{"wrong element type", `[1]`, "\n\nRefs: [1]"},
	}
	for _, c := range cases {
		if got := refsBlock(c.raw); got != c.want {
			t.Errorf("%s: refsBlock(%q) = %q, want %q", c.name, c.raw, got, c.want)
		}
	}
}

// newV10RefsFile creates a schema version 10 database (the current DDL
// plus the messages.refs column that version 11 folds away, ADR 0019),
// runs stmts against it, and returns the config that opens it. No channel
// rows are created: the fold and search do not need them, and Open's
// ensureDefaults adds general and memory afterwards.
func newV10RefsFile(t *testing.T, stmts ...string) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	dsn, err := SQLiteDSN(cfg.DataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	all := append([]string{schema, "ALTER TABLE messages ADD COLUMN refs TEXT", "PRAGMA user_version = 10"}, stmts...)
	for _, s := range all {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// v10RefsRows shapes every case the fold must handle: seq 1 a URL, 2 a
// path with spaces, 3 a Windows path, 4 a value with a newline, 5 two
// refs, 6 an empty array, 7 malformed JSON, 8 a chat message, 9 a
// tombstoned first revision, 10 its live second revision, 11 a memory
// without refs, 12 an entry without a value; embeddings on 1 (folded),
// 6 and 11 (untouched); embed_failures on 1 (folded) and 11 (untouched). Statements are raw strings, so the backslashes
// reach SQLite as written and JSON decodes them.
var v10RefsRows = []string{
	`INSERT INTO messages(channel,sender,context,created_at,type,content,memory_id,revision,refs) VALUES('memory','sam','r',1,'','issue link',1,1,'[{"kind":"url","value":"https://github.com/ericfitz/agentbus/issues/874"}]')`,
	`INSERT INTO messages(channel,sender,context,created_at,type,content,memory_id,revision,refs) VALUES('memory','sam','r',2,'','path with spaces',2,1,'[{"kind":"unix_path","value":"/Users/sam/release notes.md"}]')`,
	`INSERT INTO messages(channel,sender,context,created_at,type,content,memory_id,revision,refs) VALUES('memory','sam','r',3,'','windows path',3,1,'[{"kind":"windows_path","value":"C:\\Users\\sam\\view.go"}]')`,
	`INSERT INTO messages(channel,sender,context,created_at,type,content,memory_id,revision,refs) VALUES('memory','sam','r',4,'','control chars',4,1,'[{"kind":"unix_path","value":"a\nb"}]')`,
	`INSERT INTO messages(channel,sender,context,created_at,type,content,memory_id,revision,refs) VALUES('memory','sam','r',5,'','two refs',5,1,'[{"kind":"url","value":"https://example.com/a"},{"kind":"unix_path","value":"/tmp/b"}]')`,
	`INSERT INTO messages(channel,sender,context,created_at,type,content,memory_id,revision,refs) VALUES('memory','sam','r',6,'','empty refs',6,1,'[]')`,
	`INSERT INTO messages(channel,sender,context,created_at,type,content,memory_id,revision,refs) VALUES('memory','sam','r',7,'','malformed',7,1,'not json')`,
	`INSERT INTO messages(channel,sender,context,created_at,type,content,refs) VALUES('general','sam','r',8,'','chat with ref','[{"kind":"url","value":"https://example.com/chat"}]')`,
	`INSERT INTO messages(channel,sender,context,created_at,type,content,memory_id,revision,tombstone,tombstone_at,refs) VALUES('memory','sam','r',9,'','old revision',9,1,1,9,'[{"kind":"url","value":"https://example.com/rev1"}]')`,
	`INSERT INTO messages(channel,sender,context,created_at,type,content,memory_id,revision,refs) VALUES('memory','sam','r',10,'','new revision',9,2,'[{"kind":"url","value":"https://example.com/rev2"}]')`,
	`INSERT INTO messages(channel,sender,context,created_at,type,content,memory_id,revision) VALUES('memory','sam','r',11,'','no refs',11,1)`,
	`INSERT INTO messages(channel,sender,context,created_at,type,content,memory_id,revision,refs) VALUES('memory','sam','r',12,'','missing value',12,1,'[{"kind":"url"}]')`,
	"INSERT INTO embeddings(seq,model,vector) VALUES(1,'m',x'00')",
	"INSERT INTO embeddings(seq,model,vector) VALUES(6,'m',x'00')",
	"INSERT INTO embeddings(seq,model,vector) VALUES(11,'m',x'00')",
	"INSERT INTO embed_failures(seq,model,error,failed_at) VALUES(1,'m','too long',1)",
	"INSERT INTO embed_failures(seq,model,error,failed_at) VALUES(11,'m','too long',1)",
}

// foldedSeq1 is seq 1's content after the fold, asserted by several tests.
const foldedSeq1 = "issue link\n\nRefs:\n- https://github.com/ericfitz/agentbus/issues/874"

// TestMigrateV10FoldsRefs (ADR 0019): opening a v10 file folds every live
// row's refs into its content exactly as the spec shows, leaves tombstoned
// rows and empty arrays alone, keeps messages_fts consistent (integrity
// check and search by each ref), drops the embeddings of folded rows only,
// drops the column, and stamps the current version.
func TestMigrateV10FoldsRefs(t *testing.T) {
	cfg := newV10RefsFile(t, v10RefsRows...)
	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("Open v10 database: %v", err)
	}
	defer func() { _ = b.Close() }()

	var uv int
	if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != schemaVersion {
		t.Fatalf("user_version = %d, want %d, %v", uv, schemaVersion, err)
	}
	var cols string
	if err := b.db.QueryRow("SELECT group_concat(name, ',') FROM pragma_table_info('messages')").Scan(&cols); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(cols, "refs") {
		t.Fatalf("refs column survived: %s", cols)
	}
	want := map[int64]string{
		1:  foldedSeq1,
		2:  "path with spaces\n\nRefs:\n- /Users/sam/release notes.md",
		3:  "windows path\n\nRefs:\n- C:\\Users\\sam\\view.go",
		4:  "control chars\n\nRefs:\n- \"a\\nb\"",
		5:  "two refs\n\nRefs:\n- https://example.com/a\n- /tmp/b",
		6:  "empty refs",
		7:  "malformed\n\nRefs: not json",
		8:  "chat with ref\n\nRefs:\n- https://example.com/chat",
		9:  "old revision",
		10: "new revision\n\nRefs:\n- https://example.com/rev2",
		11: "no refs",
		12: "missing value\n\nRefs: [{\"kind\":\"url\"}]",
	}
	rows, err := b.db.Query("SELECT seq, content FROM messages ORDER BY seq")
	if err != nil {
		t.Fatal(err)
	}
	got := map[int64]string{}
	for rows.Next() {
		var seq int64
		var content string
		if err := rows.Scan(&seq, &content); err != nil {
			t.Fatal(err)
		}
		got[seq] = content
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("%d rows after migration, want %d", len(got), len(want))
	}
	for seq, w := range want {
		if got[seq] != w {
			t.Errorf("seq %d content = %q, want %q", seq, got[seq], w)
		}
	}
	// The index was maintained by hand around each UPDATE; the external
	// content check must agree with the table.
	if _, err := b.db.Exec("INSERT INTO messages_fts(messages_fts) VALUES('integrity-check')"); err != nil {
		t.Fatalf("messages_fts integrity-check: %v", err)
	}
	sam := reg(t, b, "sam")
	for q, seq := range map[string]int64{
		"issues/874":       1,
		"release notes.md": 2,
		"view.go":          3,
		"/tmp/b":           5,
		"example.com/chat": 8,
		"example.com/rev2": 10,
		"nb":               4,  // token of the quoted newline "a\nb"
		"json":             7,  // Refs: not json
		"kind":             12, // raw array
		"issue link":       1,  // the old entry was replaced, not duplicated
	} {
		r, err := b.Search(sam, SearchInput{Query: q, Mode: "text"})
		if err != nil || len(r.Hits) != 1 || r.Hits[0].Seq != seq {
			t.Fatalf("search %q after the fold: %+v %v, want only seq %d", q, r.Hits, err, seq)
		}
	}
	var embedded string
	if err := b.db.QueryRow("SELECT coalesce(group_concat(seq, ','), '') FROM (SELECT seq FROM embeddings ORDER BY seq)").Scan(&embedded); err != nil {
		t.Fatal(err)
	}
	if embedded != "6,11" {
		t.Fatalf("embeddings after the fold: %q, want 6,11 (folded rows re-embed; untouched rows keep theirs)", embedded)
	}
	var failed string
	if err := b.db.QueryRow("SELECT coalesce(group_concat(seq, ','), '') FROM (SELECT seq FROM embed_failures ORDER BY seq)").Scan(&failed); err != nil {
		t.Fatal(err)
	}
	if failed != "11" {
		t.Fatalf("embed_failures after the fold: %q, want 11 (a folded row's rejection concerned its old content)", failed)
	}
}

// TestMigrateV8FileWithoutEmbedFailuresFoldsRefs (ADR 0019): a file last
// written by a binary through v1.12.0 (schema 8) has the refs column but no
// embed_failures table, which only the schema DDL creates and which runs
// after migrate. The fold must not touch that table when it is absent, and
// the DDL creates it afterwards.
func TestMigrateV8FileWithoutEmbedFailuresFoldsRefs(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	dsn, err := SQLiteDSN(cfg.DataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{schema,
		"DROP INDEX sessions_heartbeat", "DROP TABLE sessions", schemaV8Sessions,
		"DROP TABLE embed_failures",
		"ALTER TABLE messages ADD COLUMN refs TEXT",
		"PRAGMA user_version = 8",
		`INSERT INTO messages(channel,sender,context,created_at,type,content,memory_id,revision,refs) VALUES('memory','sam','r',1,'','issue link',1,1,'[{"kind":"url","value":"https://github.com/ericfitz/agentbus/issues/874"}]')`,
		"INSERT INTO embeddings(seq,model,vector) VALUES(1,'m',x'00')",
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("Open v8 file with live refs and no embed_failures: %v", err)
	}
	defer func() { _ = b.Close() }()
	var uv int
	if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != schemaVersion {
		t.Fatalf("user_version = %d, want %d, %v", uv, schemaVersion, err)
	}
	var content string
	if err := b.db.QueryRow("SELECT content FROM messages WHERE seq=1").Scan(&content); err != nil || content != foldedSeq1 {
		t.Fatalf("content = %q, want %q, %v", content, foldedSeq1, err)
	}
	var embedded, failures int
	if err := b.db.QueryRow("SELECT (SELECT count(*) FROM embeddings), (SELECT count(*) FROM sqlite_master WHERE type='table' AND name='embed_failures')").Scan(&embedded, &failures); err != nil {
		t.Fatal(err)
	}
	if embedded != 0 || failures != 1 {
		t.Fatalf("embeddings = %d (want 0, folded row re-embeds), embed_failures tables = %d (want 1, created by the DDL)", embedded, failures)
	}
}

// TestMigrateV10DropsRefsWhenNothingToFold (ADR 0019): a v10 file whose
// refs are all on tombstoned rows or empty arrays folds nothing, but the
// column is still dropped and the version stamped.
func TestMigrateV10DropsRefsWhenNothingToFold(t *testing.T) {
	cfg := newV10RefsFile(t,
		`INSERT INTO messages(channel,sender,context,created_at,type,content,memory_id,revision,tombstone,tombstone_at,refs) VALUES('memory','sam','r',1,'','gone',1,1,1,1,'[{"kind":"url","value":"https://example.com/gone"}]')`,
		`INSERT INTO messages(channel,sender,context,created_at,type,content,memory_id,revision,refs) VALUES('memory','sam','r',2,'','kept',2,1,'[]')`,
	)
	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("Open v10 database: %v", err)
	}
	defer func() { _ = b.Close() }()
	var uv int
	if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != schemaVersion {
		t.Fatalf("user_version = %d, want %d, %v", uv, schemaVersion, err)
	}
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM pragma_table_info('messages') WHERE name='refs'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("refs column must be dropped even with nothing to fold: %d %v", n, err)
	}
	var contents string
	if err := b.db.QueryRow("SELECT group_concat(content, '|') FROM (SELECT content FROM messages ORDER BY seq)").Scan(&contents); err != nil || contents != "gone|kept" {
		t.Fatalf("contents = %q, %v; want unchanged", contents, err)
	}
}

// TestMigrateV10FoldRefsReopenRunsNothing (ADR 0019): a second open of
// the folded file starts at the stored user_version, so the step does not
// run again and no row is folded twice.
func TestMigrateV10FoldRefsReopenRunsNothing(t *testing.T) {
	cfg := newV10RefsFile(t, v10RefsRows...)
	for i := 0; i < 2; i++ {
		b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
		var uv int
		var content string
		if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil {
			t.Fatal(err)
		}
		if err := b.db.QueryRow("SELECT content FROM messages WHERE seq=1").Scan(&content); err != nil {
			t.Fatal(err)
		}
		if err := b.Close(); err != nil {
			t.Fatal(err)
		}
		if uv != schemaVersion || content != foldedSeq1 {
			t.Fatalf("open %d: user_version %d, content %q", i, uv, content)
		}
	}
}

// TestMigrateV10FoldRefsFailureLeavesPreviousVersion (ADR 0019): a step
// that fails after its writes rolls every one of them back (one
// transaction), so the file stays at version 10 with its refs, content
// and embeddings intact, and the next open runs the step again and
// succeeds.
func TestMigrateV10FoldRefsFailureLeavesPreviousVersion(t *testing.T) {
	cfg := newV10RefsFile(t, v10RefsRows...)
	orig := migrations[10]
	migrations[10] = func(tx *sql.Tx) error {
		if err := orig(tx); err != nil {
			return err
		}
		return errors.New("injected after the fold")
	}
	t.Cleanup(func() { migrations[10] = orig })
	if _, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil))); err == nil || !strings.Contains(err.Error(), "injected after the fold") {
		t.Fatalf("Open must fail with the injected error, got %v", err)
	}

	dsn, err := SQLiteDSN(cfg.DataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	var uv, embedded int
	var content, refs string
	if err := db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT content, refs FROM messages WHERE seq=1").Scan(&content, &refs); err != nil {
		t.Fatalf("refs column must survive the failed step: %v", err)
	}
	if err := db.QueryRow("SELECT count(*) FROM embeddings").Scan(&embedded); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if uv != 10 || content != "issue link" || refs != `[{"kind":"url","value":"https://github.com/ericfitz/agentbus/issues/874"}]` || embedded != 3 {
		t.Fatalf("after the failed step: user_version %d, content %q, refs %q, %d embeddings; want 10, unfolded, intact, 3", uv, content, refs, embedded)
	}

	migrations[10] = orig
	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("Open after the failed step must succeed: %v", err)
	}
	defer func() { _ = b.Close() }()
	if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != schemaVersion {
		t.Fatalf("user_version = %d, want %d, %v", uv, schemaVersion, err)
	}
	if err := b.db.QueryRow("SELECT content FROM messages WHERE seq=1").Scan(&content); err != nil || content != foldedSeq1 {
		t.Fatalf("content after the retried step = %q, %v", content, err)
	}
}

// TestMigrate12To13 (#43): a version-12 database gains statuses, and a
// second Open changes nothing.
func TestMigrate12To13(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"DROP TABLE statuses", "PRAGMA user_version = 12"} {
		if _, err := b.db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		b, err = Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("Open %d: %v", i, err)
		}
		var uv, n int
		if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != schemaVersion {
			t.Fatalf("user_version = %d, %v", uv, err)
		}
		if err := b.db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name='statuses'").Scan(&n); err != nil || n != 1 {
			t.Fatalf("statuses missing: %d %v", n, err)
		}
		if _, err := b.db.Exec("INSERT INTO statuses(identity,revision,tag,text,set_at) VALUES('a',1,'idle','x',1)"); i == 0 && err != nil {
			t.Fatal(err)
		}
		if err := b.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// TestMigrate12To13Leftovers (#43, failed-run leftovers): a version-12
// database that already has the statuses table (a run that created it but
// died before bumping user_version) migrates to 13 and keeps its row.
func TestMigrate12To13Leftovers(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		"INSERT INTO statuses(identity,revision,tag,text,set_at) VALUES('a',1,'idle','x',1)",
		"PRAGMA user_version = 12",
	} {
		if _, err := b.db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	b, err = Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("Open with leftover statuses table: %v", err)
	}
	defer func() { _ = b.Close() }()
	var uv, n int
	if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != schemaVersion {
		t.Fatalf("user_version = %d, %v", uv, err)
	}
	if err := b.db.QueryRow("SELECT count(*) FROM statuses").Scan(&n); err != nil || n != 1 {
		t.Fatalf("leftover row lost: %d %v", n, err)
	}
}

// v13FTS recreates the version-13 full-text index (frozen DDL, raw content
// via 'rebuild') on a bus whose tasks/w list holds one task.
func v13FTS(t *testing.T, cfg config.Config) {
	t.Helper()
	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	sam := reg(t, b, "Sam")
	if _, err := b.CreateChannel(sam, "tasks/w", "memory"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.TaskCreate(sam, TaskCreateInput{Channel: "tasks/w", Subject: "Fix rotation", Description: "log the retry"}); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		"DROP TRIGGER messages_ai", "DROP TRIGGER messages_ad", "DROP TABLE messages_fts",
		messagesFTSDDLv6,
		"INSERT INTO messages_fts(messages_fts) VALUES('rebuild')",
		"PRAGMA user_version = 13",
	} {
		if _, err := b.db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'status'").Scan(&n); err != nil || n == 0 {
		t.Fatalf("v13 fixture must match status: %d %v", n, err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
}

func checkV14FTS(t *testing.T, cfg config.Config, opens int) {
	t.Helper()
	for i := 0; i < opens; i++ {
		b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("Open %d: %v", i, err)
		}
		var uv int
		if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != schemaVersion {
			t.Fatalf("user_version = %d, %v", uv, err)
		}
		for q, want := range map[string]int{"status": 0, "pending": 0, "retry": 1, "rotation": 1} {
			var n int
			if err := b.db.QueryRow("SELECT count(*) FROM messages_fts WHERE messages_fts MATCH ?", q).Scan(&n); err != nil || n != want {
				t.Fatalf("Open %d: %q matches %d, %v, want %d", i, q, n, err, want)
			}
		}
		if err := b.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// TestMigrate13To14 (#52): a version-13 database indexed task JSON; the
// step reindexes tasks by subject and description, and a second Open
// changes nothing.
func TestMigrate13To14(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	v13FTS(t, cfg)
	checkV14FTS(t, cfg, 2)
}

// TestMigrate13To14Leftovers (#52, failed-run leftovers): a version-13 file
// whose FTS table is already the new form (a run that rebuilt it but died
// before stamping) migrates cleanly to the same result.
func TestMigrate13To14Leftovers(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	v13FTS(t, cfg)
	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	// Open migrated; put the file back to version 13 with the new-form index.
	if _, err := b.db.Exec("PRAGMA user_version = 13"); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	checkV14FTS(t, cfg, 2)
}

// memoryAccessDDLv14 is memory_access as shipped through schema 14: two
// columns, before #53 adds the serve, use, flag and prune columns.
const memoryAccessDDLv14 = `CREATE TABLE memory_access (memory_id INTEGER PRIMARY KEY, accessed_at INTEGER NOT NULL)`

// memAccessRows reads every memory_access row, every column as text so NULL is
// distinguishable and two reads compare byte for byte.
func memAccessRows(t *testing.T, b *Bus) []string {
	t.Helper()
	rows, err := b.db.Query(`SELECT memory_id || '|' || accessed_at || '|' || served_count || '|' || used_count || '|' ||
	  ifnull(used_at,'NULL') || '|' || grace_from || '|' || grace_served_base || '|' || ifnull(incorrect_at,'NULL') || '|' ||
	  ifnull(incorrect_by,'NULL') || '|' || incorrect_served_base || '|' || ifnull(pruned_at,'NULL') || '|' ||
	  ifnull(pruned_reason,'NULL') FROM memory_access ORDER BY memory_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func memAccessCols(t *testing.T, b *Bus) int {
	t.Helper()
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM pragma_table_info('memory_access')").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// shapeV14 opens a fresh database, applies stmts, stamps it 14 and closes.
func shapeV14(t *testing.T, stmts ...string) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range append(stmts, "PRAGMA user_version = 14") {
		if _, err := b.db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func reopenQuiet(t *testing.T, cfg config.Config) *Bus {
	t.Helper()
	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return b
}

// TestMigrate14To15 (#53): a version-14 memory_access gains the ten hygiene
// columns; existing rows keep accessed_at, start with zero counters and no
// flag, and get the migration time as grace_from.
func TestMigrate14To15(t *testing.T) {
	cfg := shapeV14(t, "DROP TABLE memory_access", memoryAccessDDLv14,
		"INSERT INTO memory_access(memory_id, accessed_at) VALUES(1,111)",
		"INSERT INTO memory_access(memory_id, accessed_at) VALUES(2,222)")
	before := time.Now().UnixMilli()
	b := reopenQuiet(t, cfg)
	defer func() { _ = b.Close() }()
	after := time.Now().UnixMilli()
	var uv int
	if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != schemaVersion {
		t.Fatalf("user_version = %d, %v, want %d", uv, err, schemaVersion)
	}
	if n := memAccessCols(t, b); n != 12 {
		t.Fatalf("memory_access has %d columns, want 12", n)
	}
	rows, err := b.db.Query("SELECT memory_id, accessed_at, served_count, used_count, grace_served_base, incorrect_served_base, grace_from FROM memory_access ORDER BY memory_id")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	want := map[int64]int64{1: 111, 2: 222}
	seen := 0
	for rows.Next() {
		var id, at, served, used, gsb, isb, gf int64
		if err := rows.Scan(&id, &at, &served, &used, &gsb, &isb, &gf); err != nil {
			t.Fatal(err)
		}
		seen++
		if at != want[id] || served != 0 || used != 0 || gsb != 0 || isb != 0 {
			t.Fatalf("row %d: accessed_at=%d served=%d used=%d gsb=%d isb=%d", id, at, served, used, gsb, isb)
		}
		if gf < before || gf > after {
			t.Fatalf("row %d: grace_from=%d, want between %d and %d", id, gf, before, after)
		}
	}
	if seen != 2 {
		t.Fatalf("saw %d rows, want 2", seen)
	}
	var nulls int
	if err := b.db.QueryRow(`SELECT count(*) FROM memory_access WHERE used_at IS NULL AND incorrect_at IS NULL
	  AND incorrect_by IS NULL AND pruned_at IS NULL AND pruned_reason IS NULL`).Scan(&nulls); err != nil || nulls != 2 {
		t.Fatalf("rows with all nullable columns NULL = %d, %v, want 2", nulls, err)
	}
}

// TestMigrate14To15SecondOpenIsNoop (#53, second run): reopening a migrated
// file changes no column of any row.
func TestMigrate14To15SecondOpenIsNoop(t *testing.T) {
	cfg := shapeV14(t, "DROP TABLE memory_access", memoryAccessDDLv14,
		"INSERT INTO memory_access(memory_id, accessed_at) VALUES(1,111)",
		"INSERT INTO memory_access(memory_id, accessed_at) VALUES(2,222)")
	b := reopenQuiet(t, cfg)
	first := memAccessRows(t, b)
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Millisecond)
	b = reopenQuiet(t, cfg)
	defer func() { _ = b.Close() }()
	if second := memAccessRows(t, b); strings.Join(first, "\n") != strings.Join(second, "\n") {
		t.Fatalf("second open changed rows:\n%v\nvs\n%v", first, second)
	}
	if len(first) != 2 {
		t.Fatalf("rows = %v, want 2", first)
	}
}

// TestMigrate14To15Leftovers (#53, failed-run leftovers): a file that already
// has all twelve columns but is stamped 14 (a run that added them and died
// before stamping) migrates cleanly. A row whose grace_from was set keeps it;
// a zero row gets the migration time and a grace_served_base of its served
// count.
func TestMigrate14To15Leftovers(t *testing.T) {
	cfg := shapeV14(t,
		"INSERT INTO memory_access(memory_id, accessed_at, grace_from, served_count) VALUES(1,10,777,9)",
		"INSERT INTO memory_access(memory_id, accessed_at, grace_from, served_count) VALUES(2,20,0,4)")
	before := time.Now().UnixMilli()
	b := reopenQuiet(t, cfg)
	defer func() { _ = b.Close() }()
	after := time.Now().UnixMilli()
	var gf1, gsb1, gf2, gsb2 int64
	if err := b.db.QueryRow("SELECT grace_from, grace_served_base FROM memory_access WHERE memory_id=1").Scan(&gf1, &gsb1); err != nil {
		t.Fatal(err)
	}
	if err := b.db.QueryRow("SELECT grace_from, grace_served_base FROM memory_access WHERE memory_id=2").Scan(&gf2, &gsb2); err != nil {
		t.Fatal(err)
	}
	if gf1 != 777 || gsb1 != 0 {
		t.Fatalf("row 1: grace_from=%d grace_served_base=%d, want 777 and 0", gf1, gsb1)
	}
	if gf2 < before || gf2 > after || gsb2 != 4 {
		t.Fatalf("row 2: grace_from=%d (want %d..%d) grace_served_base=%d (want 4)", gf2, before, after, gsb2)
	}
}

// TestMigrate14To15WithoutTable (#53): a file with no memory_access at all
// (a test shaping an odd version) opens; the schema DDL creates the table.
func TestMigrate14To15WithoutTable(t *testing.T) {
	cfg := shapeV14(t, "DROP TABLE memory_access")
	b := reopenQuiet(t, cfg)
	defer func() { _ = b.Close() }()
	if n := memAccessCols(t, b); n != 12 {
		t.Fatalf("memory_access has %d columns, want 12", n)
	}
}

// shapeV15 opens a fresh database, applies stmts, stamps it 15 and closes.
func shapeV15(t *testing.T, stmts ...string) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range append(stmts, "PRAGMA user_version = 15") {
		if _, err := b.db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// leasesDDLv15 is the leases table as schema 15 created it.
const leasesDDLv15 = `CREATE TABLE leases (
  name TEXT PRIMARY KEY,
  owner TEXT NOT NULL,
  expires_at INTEGER NOT NULL
)`

// TestMigrate15To16AddsLeaseColumns: a version-15 leases table gains the five
// holder columns; the existing row keeps its owner and expiry, and the new
// columns take their empty defaults. A second open changes nothing.
func TestMigrate15To16AddsLeaseColumns(t *testing.T) {
	cfg := shapeV15(t, "DROP TABLE leases", leasesDDLv15,
		"INSERT INTO leases(name, owner, expires_at) VALUES('maintenance','old',777)")
	for pass := 1; pass <= 2; pass++ {
		b := reopenQuiet(t, cfg)
		var uv int
		if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != schemaVersion {
			t.Fatalf("pass %d: user_version = %d, %v, want %d", pass, uv, err, schemaVersion)
		}
		var n int
		if err := b.db.QueryRow("SELECT count(*) FROM pragma_table_info('leases')").Scan(&n); err != nil || n != 8 {
			t.Fatalf("pass %d: leases has %d columns, %v, want 8", pass, n, err)
		}
		var owner, ver, kind, ho string
		var exp, pid, tick int64
		if err := b.db.QueryRow("SELECT owner, expires_at, holder_version, holder_kind, holder_pid, holder_owner, last_tick_at FROM leases WHERE name='maintenance'").
			Scan(&owner, &exp, &ver, &kind, &pid, &ho, &tick); err != nil {
			t.Fatal(err)
		}
		if owner != "old" || exp != 777 || ver != "" || kind != "" || pid != 0 || ho != "" || tick != 0 {
			t.Fatalf("pass %d: row = %q %d %q %q %d %q %d", pass, owner, exp, ver, kind, pid, ho, tick)
		}
		if err := b.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// taskRowStmts inserts channel tasks/w, one live task revision and a
// tombstoned earlier revision of it, for the migration tests below. subject
// says whether the messages table has the subject column (a version-10 file
// does; the version-5 file gets it backfilled).
func taskRowStmts(subject bool) []string {
	const doc = `{"subject":"Fix rotation","description":"log the retry","status":"pending","rank":"V"}`
	cols, vals := "", ""
	if subject {
		cols, vals = ",subject", ",'Fix rotation'"
	}
	return []string{
		"INSERT INTO channels(name,kind,created_seq) VALUES('tasks/w','memory',0)",
		`INSERT INTO messages(channel,sender,context,created_at,type,content,memory_id,revision,tombstone` + cols + `) VALUES('tasks/w','sam','r',1,'','` + doc + `',1,1,1` + vals + `)`,
		`INSERT INTO messages(channel,sender,context,created_at,type,content,memory_id,revision` + cols + `) VALUES('tasks/w','sam','r',2,'','` + doc + `',1,2` + vals + `)`,
	}
}

// checkMigratedTaskRows opens cfg and checks that the migrated file indexes
// the task row by subject and description only, keeps the index consistent
// and still lists the task. first also proves that purging the tombstoned
// revision (the delete trigger recomputes its index entry) keeps the index
// intact.
func checkMigratedTaskRows(t *testing.T, cfg config.Config, first bool) {
	t.Helper()
	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = b.Close() }()
	var uv int
	if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != schemaVersion {
		t.Fatalf("user_version = %d, %v, want %d", uv, err, schemaVersion)
	}
	for word, want := range map[string]int{"pending": 0, "rotation": 1, "retry": 1} {
		var n int
		if err := b.db.QueryRow(`SELECT count(*) FROM messages_fts f JOIN messages m ON m.seq=f.rowid
			WHERE messages_fts MATCH ? AND m.tombstone=0`, word).Scan(&n); err != nil || n != want {
			t.Fatalf("MATCH %q = %d, %v, want %d", word, n, err, want)
		}
	}
	integrity := func(when string) {
		t.Helper()
		if _, err := b.db.Exec("INSERT INTO messages_fts(messages_fts) VALUES('integrity-check')"); err != nil {
			t.Fatalf("integrity-check %s: %v", when, err)
		}
	}
	integrity("after open")
	if first {
		if _, err := b.db.Exec("DELETE FROM messages WHERE tombstone=1"); err != nil {
			t.Fatalf("purge tombstoned rows: %v", err)
		}
		integrity("after purge")
	}
	sam := reg(t, b, "Sam")
	list, err := b.TaskList(sam, TaskListInput{Channel: "tasks/w"})
	if err != nil || len(list) != 1 || list[0].Subject != "Fix rotation" {
		t.Fatalf("TaskList = %+v, %v, want the one task", list, err)
	}
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM memory_access WHERE memory_id=?", list[0].ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("memory_access rows for the task = %d, %v, want 0", n, err)
	}
}

// TestMigrateV5ToLatestKeepsTaskRows (#55): a version-5 file holding a task
// and a tombstoned earlier revision of it reaches the current schema with a
// task-aware index, on the first open and on a second one.
func TestMigrateV5ToLatestKeepsTaskRows(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	stmts := append([]string{schemaV5FTS, "ALTER TABLE messages DROP COLUMN subject"}, taskRowStmts(false)...)
	for _, s := range append(stmts, "PRAGMA user_version = 5") {
		if _, err := b.db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	checkMigratedTaskRows(t, cfg, true)
	checkMigratedTaskRows(t, cfg, false)
}

// TestMigrateV10ToLatestKeepsTaskRows (#55): the same for a version-10 file
// whose full-text index is in its version-10 (raw content) form.
func TestMigrateV10ToLatestKeepsTaskRows(t *testing.T) {
	stmts := append([]string{
		"DROP TRIGGER messages_ai", "DROP TRIGGER messages_ad", "DROP TABLE messages_fts", messagesFTSDDLv6,
	}, taskRowStmts(true)...)
	cfg := newV10RefsFile(t, stmts...)
	checkMigratedTaskRows(t, cfg, true)
	checkMigratedTaskRows(t, cfg, false)
}

// shapeV16 opens a fresh database, drops everything schema 17 added, applies
// stmts, stamps it 16 and closes.
func shapeV16(t *testing.T, stmts ...string) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	pre := []string{
		"DROP INDEX sessions_live_session_key",
		"ALTER TABLE sessions DROP COLUMN session_key",
		"ALTER TABLE sessions DROP COLUMN binding_epoch",
		"DROP TABLE session_bindings",
		"DROP TABLE hook_handoffs",
		"DROP TABLE upgrade_drain",
		"DROP TABLE upgrade_participants",
		"DELETE FROM meta WHERE key='min_compatible_schema'",
	}
	for _, s := range append(append(pre, stmts...), "PRAGMA user_version = 16") {
		if _, err := b.db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// rawDB opens the database file directly, bypassing Open (so no migration
// runs); it stands in for another process.
func rawDB(t *testing.T, cfg config.Config) *sql.DB {
	t.Helper()
	dsn, err := SQLiteDSN(cfg.DataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func affected(t *testing.T, db *sql.DB, query string, args ...any) int64 {
	t.Helper()
	r, err := db.Exec(query, args...)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	n, err := r.RowsAffected()
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// The statements a schema 16 process runs against sessions, copied verbatim
// from sessions.go at commit 3fe21d1 (Register's INSERT, restore, Heartbeat).
// They omit the schema 17 columns, as a running old process's do.
const (
	v16InsertSQL    = "INSERT INTO sessions(sender,context,owner,heartbeat,registered_at,harness,harness_version,harness_pid,harness_start) VALUES(?,?,?,?,?,?,?,?,?)"
	v16RestoreSQL   = "INSERT INTO sessions(sender,context,owner,heartbeat,registered_at,harness,harness_version,harness_pid,harness_start) SELECT ?,?,?,?,?,?,?,?,? WHERE coalesce((SELECT value FROM meta WHERE key='reset_generation'),0)=? ON CONFLICT(sender) DO NOTHING"
	v16HeartbeatSQL = "UPDATE sessions SET heartbeat=? WHERE owner=?"
)

func hasObject(t *testing.T, db *sql.DB, kind, name string) bool {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM sqlite_master WHERE type=? AND name=?", kind, name).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

func sessionKeyColumns(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM pragma_table_info('sessions') WHERE name='session_key'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestMigrate16To17KeepsRunningV16Sessions: the migration is additive. A row
// a still-running schema 16 process holds survives with empty defaults and
// reset_generation is untouched, and that process's own statements (insert,
// heartbeat, restore after a lapse) keep working against the new schema.
// A second open changes nothing.
func TestMigrate16To17KeepsRunningV16Sessions(t *testing.T) {
	cfg := shapeV16(t, "INSERT INTO meta(key,value) VALUES('reset_generation',3) ON CONFLICT(key) DO UPDATE SET value=3")
	old := rawDB(t, cfg)
	mustExec(t, old, v16InsertSQL, "Old", "ctx", "oldowner", 1000, 1000, "claude", "1", 42, 43)
	for pass := 1; pass <= 2; pass++ {
		b := reopenQuiet(t, cfg)
		var uv, gen, minc int
		if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != schemaVersion {
			t.Fatalf("pass %d: user_version = %d, %v, want %d", pass, uv, err, schemaVersion)
		}
		if sessionKeyColumns(t, b.sqldb) != 1 {
			t.Fatalf("pass %d: want exactly one session_key column", pass)
		}
		if n := countRows(t, b, "SELECT count(*) FROM pragma_table_info('sessions') WHERE name='binding_epoch'"); n != 1 {
			t.Fatalf("pass %d: binding_epoch columns = %d", pass, n)
		}
		for _, o := range [][2]string{{"table", "session_bindings"}, {"table", "hook_handoffs"}, {"index", "sessions_live_session_key"},
			{"index", "session_bindings_updated_at"}, {"index", "hook_handoffs_harness"}, {"index", "hook_handoffs_expires_at"}} {
			if !hasObject(t, b.sqldb, o[0], o[1]) {
				t.Fatalf("pass %d: missing %s %s", pass, o[0], o[1])
			}
		}
		if err := b.db.QueryRow("SELECT value FROM meta WHERE key='min_compatible_schema'").Scan(&minc); err != nil || minc != minCompatibleSchema {
			t.Fatalf("pass %d: min_compatible_schema = %d, %v, want %d", pass, minc, err, minCompatibleSchema)
		}
		if err := b.db.QueryRow("SELECT value FROM meta WHERE key='reset_generation'").Scan(&gen); err != nil || gen != 3 {
			t.Fatalf("pass %d: reset_generation = %d, %v, want 3", pass, gen, err)
		}
		var key string
		var epoch int
		if err := b.db.QueryRow("SELECT session_key, binding_epoch FROM sessions WHERE sender='Old'").Scan(&key, &epoch); err != nil || key != "" || epoch != 0 {
			t.Fatalf("pass %d: old row = %q %d, %v", pass, key, epoch, err)
		}
		if err := b.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if n := affected(t, old, v16HeartbeatSQL, 2000, "oldowner"); n != 1 {
		t.Fatalf("v16 heartbeat affected %d rows, want 1", n)
	}
	mustExec(t, old, "DELETE FROM sessions WHERE sender='Old'")
	if n := affected(t, old, v16RestoreSQL, "Old", "ctx", "oldowner", 3000, 1000, "claude", "1", 42, 43, 3); n != 1 {
		t.Fatalf("v16 restore affected %d rows, want 1", n)
	}
	mustExec(t, old, "INSERT INTO sessions(sender,context,owner,heartbeat,registered_at,session_key) VALUES('Keyed','c','o',1,1,'K')")
	if n := affected(t, old, v16InsertSQL, "Other", "ctx", "oldowner", 1, 1, "", "", 0, 0); n != 1 {
		t.Fatalf("second keyless insert affected %d rows, want 1", n)
	}
}

// TestMigrate16To17TwoOpeners (#69): two processes opening one schema 16
// file together both succeed and the step applies once. The overlap is
// forced with migrateHook: the first opener to take the write lock is held
// there until the other has entered the migration (it read user_version 16
// and is about to wait for the lock), then released.
func TestMigrate16To17TwoOpeners(t *testing.T) {
	cfg := shapeV16(t)
	var mu sync.Mutex
	var firstLocked, entered int
	secondEntered := make(chan struct{})
	holdFirst := make(chan struct{})
	migrateHook = func(stage string) {
		mu.Lock()
		switch stage {
		case "enter":
			entered++
			if entered == 2 {
				close(secondEntered)
			}
			mu.Unlock()
		case "locked":
			firstLocked++
			first := firstLocked == 1
			mu.Unlock()
			if first {
				<-holdFirst
			}
		default:
			mu.Unlock()
		}
	}
	t.Cleanup(func() { migrateHook = func(string) {} })
	var wg sync.WaitGroup
	buses := make([]*Bus, 2)
	errs := make([]error, 2)
	for i := range buses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buses[i], errs[i] = Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
		}()
	}
	select {
	case <-secondEntered:
	case <-time.After(30 * time.Second):
		close(holdFirst)
		t.Fatal("second opener never entered the migration")
	}
	close(holdFirst)
	wg.Wait()
	for i := range buses {
		if errs[i] != nil {
			t.Fatalf("opener %d: %v", i, errs[i])
		}
		t.Cleanup(func() { _ = buses[i].Close() })
	}
	mu.Lock()
	n := entered
	mu.Unlock()
	if n != 2 {
		t.Fatalf("entered = %d, want 2", n)
	}
	var uv int
	if err := buses[0].db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != schemaVersion {
		t.Fatalf("user_version = %d, %v, want %d", uv, err, schemaVersion)
	}
	if n := sessionKeyColumns(t, buses[0].sqldb); n != 1 {
		t.Fatalf("session_key columns = %d, want 1", n)
	}
}

// checkDrainSchema asserts the schema 17 end state the three starts share.
func checkDrainSchema(t *testing.T, label string, b *Bus, wantPhase string) {
	t.Helper()
	var uv, floor int
	if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != schemaVersion {
		t.Fatalf("%s: user_version = %d, %v, want %d", label, uv, err, schemaVersion)
	}
	if err := b.db.QueryRow("SELECT value FROM meta WHERE key='min_compatible_schema'").Scan(&floor); err != nil || floor != minCompatibleSchema {
		t.Fatalf("%s: floor = %d, %v, want %d", label, floor, err, minCompatibleSchema)
	}
	var rows int
	var phase string
	if err := b.db.QueryRow("SELECT count(*), coalesce(max(phase),'') FROM upgrade_drain").Scan(&rows, &phase); err != nil || rows != 1 || phase != wantPhase {
		t.Fatalf("%s: upgrade_drain rows=%d phase=%q, %v", label, rows, phase, err)
	}
	if !hasObject(t, b.sqldb, "table", "upgrade_participants") {
		t.Fatalf("%s: upgrade_participants missing", label)
	}
}

// TestSchema17FromThreeStarts: a fresh directory, a schema 16 file and a
// schema 17 file lacking the drain tables (floor 16) all end at the same
// state, and a second open changes nothing.
func TestSchema17FromThreeStarts(t *testing.T) {
	fresh := config.Default()
	fresh.DataDirectory = t.TempDir()
	fresh.Path = filepath.Join(fresh.DataDirectory, "config.json")

	v16 := shapeV16(t)
	old := rawDB(t, v16)
	mustExec(t, old, v16InsertSQL, "Old", "ctx", "oldowner", 1000, 1000, "claude", "1", 42, 43)
	mustExec(t, old, "INSERT INTO channels(name,kind,created_seq) VALUES('dev','ordinary',0)")
	mustExec(t, old, "INSERT INTO messages(channel,sender,context,created_at,type,content) VALUES('dev','Old','r',1,'','kept')")

	dev := config.Default()
	dev.DataDirectory = t.TempDir()
	dev.Path = filepath.Join(dev.DataDirectory, "config.json")
	b0 := reopenQuiet(t, dev)
	mustExec(t, b0.sqldb, "DROP TABLE upgrade_drain")
	mustExec(t, b0.sqldb, "DROP TABLE upgrade_participants")
	mustExec(t, b0.sqldb, "UPDATE meta SET value=16 WHERE key='min_compatible_schema'")
	if err := b0.Close(); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		cfg  config.Config
	}{{"fresh", fresh}, {"v16", v16}, {"dev17", dev}} {
		var deadline int64
		for pass := 1; pass <= 2; pass++ {
			b := reopenQuiet(t, tc.cfg)
			wantPhase := "none"
			if pass == 2 {
				wantPhase = "draining"
			}
			checkDrainSchema(t, tc.name, b, wantPhase)
			if tc.name == "v16" {
				if n := countRows(t, b, "SELECT count(*) FROM sessions WHERE sender='Old'"); n != 1 {
					t.Fatalf("pass %d: session row lost", pass)
				}
				if n := countRows(t, b, "SELECT count(*) FROM messages WHERE content='kept'"); n != 1 {
					t.Fatalf("pass %d: message lost", pass)
				}
			}
			if pass == 1 {
				// A live pending participant and a far-future deadline: Open's advance finds nothing due, so the draining phase must survive the reopen.
				deadline = time.Now().Add(time.Hour).UnixMilli()
				mustExec(t, b.sqldb, "UPDATE upgrade_drain SET phase='draining', drain_id=1, started_at=5, deadline_at=?, started_build='b'", deadline)
				mustExec(t, b.sqldb, "INSERT INTO sessions(sender,context,owner,heartbeat,registered_at) VALUES('Sam','c','o',?,1)", time.Now().UnixMilli())
				mustExec(t, b.sqldb, "INSERT INTO upgrade_participants(sender,drain_dm_seq,ready_text) VALUES('Sam',7,'ok')")
			} else {
				var phase, build, text string
				var id, started, gotDeadline, dm int64
				if err := b.db.QueryRow("SELECT phase, drain_id, started_at, deadline_at, started_build FROM upgrade_drain").Scan(&phase, &id, &started, &gotDeadline, &build); err != nil ||
					phase != "draining" || id != 1 || started != 5 || gotDeadline != deadline || build != "b" {
					t.Fatalf("%s: drain row changed: %q %d %d %d %q, %v", tc.name, phase, id, started, gotDeadline, build, err)
				}
				if err := b.db.QueryRow("SELECT drain_dm_seq, ready_text FROM upgrade_participants WHERE sender='Sam'").Scan(&dm, &text); err != nil || dm != 7 || text != "ok" {
					t.Fatalf("%s: participant changed: %d %q, %v", tc.name, dm, text, err)
				}
			}
			if err := b.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// TestMigrate16To17FailureRollsBack: a failure after the step's writes
// leaves the file at 16 with nothing added; the next open succeeds.
func TestMigrate16To17FailureRollsBack(t *testing.T) {
	cfg := shapeV16(t)
	orig := migrations[16]
	migrations[16] = func(tx *sql.Tx) error {
		if err := orig(tx); err != nil {
			return err
		}
		return errors.New("injected failure after the step's writes")
	}
	restored := false
	restore := func() {
		if !restored {
			migrations[16] = orig
			restored = true
		}
	}
	t.Cleanup(restore)
	if _, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil))); err == nil {
		t.Fatal("Open must fail when the migration step fails")
	}
	db := rawDB(t, cfg)
	var uv int
	if err := db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != 16 {
		t.Fatalf("user_version after a failed step = %d, %v, want 16", uv, err)
	}
	if sessionKeyColumns(t, db) != 0 || hasObject(t, db, "table", "session_bindings") || hasObject(t, db, "table", "hook_handoffs") ||
		hasObject(t, db, "table", "upgrade_drain") || hasObject(t, db, "table", "upgrade_participants") {
		t.Fatal("a failed step left schema 17 objects behind")
	}
	restore()
	b := reopenQuiet(t, cfg)
	defer func() { _ = b.Close() }()
	if err := b.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != schemaVersion {
		t.Fatalf("user_version after retry = %d, %v, want %d", uv, err, schemaVersion)
	}
}

// TestSessionKeyUniqueIndex: one top-level row per non-empty session_key;
// subagent rows and keyless rows are exempt.
func TestSessionKeyUniqueIndex(t *testing.T) {
	b := newTestBus(t)
	ins := "INSERT INTO sessions(sender,context,owner,heartbeat,registered_at,session_key) VALUES(?,'c','o',1,1,?)"
	mustExec(t, b.sqldb, ins, "A", "K")
	if _, err := b.db.Exec(ins, "B", "K"); err == nil {
		t.Fatal("a second top-level row with the same session_key must fail")
	}
	mustExec(t, b.sqldb, ins, "A/child", "K")
	mustExec(t, b.sqldb, ins, "C", "")
	mustExec(t, b.sqldb, ins, "D", "")
}

// TestMigrateIsAtomicAcrossSteps (#76, ADR 0037 human decision 13): every
// pending step runs in one transaction, so a failure in a later step rolls
// back the earlier ones too. Not parallel: it replaces migrations[15] and
// migrations[16].
func TestMigrateIsAtomicAcrossSteps(t *testing.T) {
	cfg := drainingAtFloor17(t)
	db := rawDB(t, cfg)
	setFloorState(t, db, 15, minCompatibleSchema)
	orig15, orig16 := migrations[15], migrations[16]
	t.Cleanup(func() { migrations[15], migrations[16] = orig15, orig16 })
	migrations[15] = func(tx *sql.Tx) error {
		_, err := tx.Exec("CREATE TABLE half_done (x INTEGER)")
		return err
	}
	migrations[16] = func(*sql.Tx) error { return errors.New("injected failure in the second step") }
	err := openClose(t, cfg)
	if err == nil || !strings.Contains(err.Error(), "migrate schema version 16 to 17") {
		t.Fatalf("Open = %v, want a failure naming schema version 16 to 17", err)
	}
	if uv, _ := userVersionAndFloor(t, db); uv != 15 {
		t.Fatalf("user_version = %d, want 15 (all steps rolled back)", uv)
	}
	var has int
	if err := db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name='half_done'").Scan(&has); err != nil || has != 0 {
		t.Fatalf("half_done exists after a failed migration: %d, %v", has, err)
	}
	migrations[16] = func(*sql.Tx) error { return nil }
	if err := openClose(t, cfg); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name='half_done'").Scan(&has); err != nil || has != 1 {
		t.Fatalf("half_done after a successful migration: %d, %v", has, err)
	}
	if uv, _ := userVersionAndFloor(t, db); uv != schemaVersion {
		t.Fatalf("user_version = %d, want %d", uv, schemaVersion)
	}
}

// shapeV18 opens a fresh database, drops the sessions.last_call column schema
// 19 added, applies stmts, stamps it 18 and closes (the floor stays as built).
func shapeV18(t *testing.T, stmts ...string) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range append(append([]string{"ALTER TABLE sessions DROP COLUMN last_call"}, stmts...), "PRAGMA user_version = 18") {
		if _, err := b.db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// TestMigrate18To19AddsLastCall: the column arrives with 0, a second open is a
// no-op, and a schema 18 process's session INSERT and heartbeat UPDATE (which
// name no last_call) still work on the migrated file.
func TestMigrate18To19AddsLastCall(t *testing.T) {
	cfg := shapeV18(t, "INSERT INTO sessions(sender,context,owner,heartbeat,registered_at) VALUES('Old','c','o',5,5)")
	for pass := 1; pass <= 2; pass++ {
		b := reopenQuiet(t, cfg)
		uv, floor := userVersionAndFloor(t, b.sqldb)
		if uv != schemaVersion || floor != minCompatibleSchema {
			t.Fatalf("pass %d: user_version=%d floor=%d, want schemaVersion and %d", pass, uv, floor, minCompatibleSchema)
		}
		if n := countRows(t, b, "SELECT count(*) FROM sessions WHERE sender='Old' AND last_call=0"); n != 1 {
			t.Fatalf("pass %d: Old row lacks last_call=0", pass)
		}
		mustExec(t, b.sqldb, "INSERT OR REPLACE INTO sessions(sender,context,owner,heartbeat,registered_at) VALUES('Old18','c','o',5,5)")
		mustExec(t, b.sqldb, "UPDATE sessions SET heartbeat=6 WHERE owner='o'")
		_ = b.Close()
	}
}

// shapeV19 opens a fresh database, drops the lease tables schema 20 added,
// applies stmts, stamps it 19 and closes (the floor stays as built).
func shapeV19(t *testing.T, stmts ...string) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range append(append([]string{"DROP TABLE resource_lease_waiters", "DROP TABLE resource_leases"}, stmts...), "PRAGMA user_version = 19") {
		if _, err := b.db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// TestMigrate19To20AddsLeaseTables: the tables arrive, a second open is a
// no-op that keeps rows.
func TestMigrate19To20AddsLeaseTables(t *testing.T) {
	cfg := shapeV19(t)
	for pass := 1; pass <= 2; pass++ {
		b := reopenQuiet(t, cfg)
		uv, floor := userVersionAndFloor(t, b.sqldb)
		if uv != schemaVersion || floor != minCompatibleSchema {
			t.Fatalf("pass %d: user_version=%d floor=%d, want schemaVersion and %d", pass, uv, floor, minCompatibleSchema)
		}
		if n := countRows(t, b, "SELECT count(*) FROM sqlite_master WHERE name IN ('resource_leases','resource_lease_waiters')"); n != 2 {
			t.Fatalf("pass %d: %d lease tables, want 2", pass, n)
		}
		if pass == 1 {
			mustExec(t, b.sqldb, "INSERT INTO resource_leases(name,holder,granted_at,expires_at) VALUES('r/db','Sam',1,2)")
			mustExec(t, b.sqldb, "INSERT INTO resource_lease_waiters(name,waiter,queued_at,ttl_ms) VALUES('r/db','Kim',1,900000)")
		} else if countRows(t, b, "SELECT count(*) FROM resource_leases") != 1 || countRows(t, b, "SELECT count(*) FROM resource_lease_waiters") != 1 {
			t.Fatalf("pass %d: rows lost", pass)
		}
		_ = b.Close()
	}
}

// shapeV17 opens a fresh database, drops everything schema 18 added, applies
// stmts, stamps it 17 with floor 17 and closes (the 17-to-18 step raises the floor).
func shapeV17(t *testing.T, stmts ...string) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	b, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	pre := []string{"DROP TABLE codex_wake_targets", "DELETE FROM leases WHERE name='codex-wake'"}
	for _, s := range append(append(pre, stmts...), "PRAGMA user_version = 17", "UPDATE meta SET value=17 WHERE key='min_compatible_schema'") {
		if _, err := b.db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

var codexWakeColumns = []string{"sender", "thread_id", "socket_path", "harness_pid", "harness_start", "human_seen_at", "headless_wakes", "last_wake_at", "wakes_unanswered", "failed_wakes", "off"}

// checkSchema18 asserts the schema 18 end state: version, floor, the table's
// exact columns and both lease rows (one each).
func checkSchema18(t *testing.T, label string, db *sql.DB) {
	t.Helper()
	var uv, floor int
	if err := db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != schemaVersion {
		t.Fatalf("%s: user_version = %d, %v, want %d", label, uv, err, schemaVersion)
	}
	if err := db.QueryRow("SELECT value FROM meta WHERE key='min_compatible_schema'").Scan(&floor); err != nil || floor != minCompatibleSchema {
		t.Fatalf("%s: floor = %d, %v, want %d", label, floor, err, minCompatibleSchema)
	}
	rows, err := db.Query("SELECT name FROM pragma_table_info('codex_wake_targets') ORDER BY cid")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var cols []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		cols = append(cols, n)
	}
	if strings.Join(cols, ",") != strings.Join(codexWakeColumns, ",") {
		t.Fatalf("%s: columns = %v, want %v", label, cols, codexWakeColumns)
	}
	for _, name := range []string{"maintenance", "codex-wake"} {
		var n int
		if err := db.QueryRow("SELECT count(*) FROM leases WHERE name=?", name).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s: lease rows %q = %d, %v, want 1", label, name, n, err)
		}
	}
}

func TestSchema18Fresh(t *testing.T) {
	b := newTestBus(t)
	checkSchema18(t, "fresh", b.sqldb)
}

// snapshotSchema18 is the whole schema text plus the lease rows, for
// comparing two passes.
func snapshotSchema18(t *testing.T, db *sql.DB) string {
	t.Helper()
	var sb strings.Builder
	for _, q := range []string{"SELECT type||'|'||name||'|'||coalesce(sql,'') FROM sqlite_master ORDER BY name", "SELECT name||'|'||owner||'|'||expires_at FROM leases ORDER BY name"} {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			sb.WriteString(s + "\n")
		}
		_ = rows.Close()
	}
	return sb.String()
}

// The 17-to-18 step itself writes the floor (the schema DDL upsert would raise
// it right after migrate, so a step that only stamped the version would pass
// every Open-level test). Run the step alone on a floor 17 database.
func TestStep17RaisesFloor(t *testing.T) {
	db := rawDB(t, shapeV17(t))
	if _, floor := userVersionAndFloor(t, db); floor != 17 {
		t.Fatalf("fixture floor = %d, want 17", floor)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := migrations[17](tx); err != nil {
		t.Fatal(err)
	}
	var floor int
	if err := tx.QueryRow("SELECT value FROM meta WHERE key='min_compatible_schema'").Scan(&floor); err != nil || floor != minCompatibleSchema {
		t.Fatalf("floor after the step = %d, %v, want %d", floor, err, minCompatibleSchema)
	}
}

// TestMigrate17To18: the step is additive and idempotent. The old rows are
// untouched, and a second pass changes neither the schema, the lease rows nor
// a target row written after the first pass.
func TestMigrate17To18(t *testing.T) {
	cfg := shapeV17(t,
		"INSERT INTO sessions(sender,context,owner,heartbeat,registered_at,session_key) VALUES('Old','c','o',5,5,'K1')",
		"INSERT INTO session_bindings(session_key,sender,owner,binding_epoch,updated_at) VALUES('K1','Old','o',1,7)",
		"UPDATE leases SET owner='holder', expires_at=99999, holder_version='1.0', holder_kind='release', holder_pid=5, holder_owner='holder', last_tick_at=3 WHERE name='maintenance'")
	var snap1 string
	for pass := 1; pass <= 2; pass++ {
		b := reopenQuiet(t, cfg)
		label := "pass " + strconv.Itoa(pass)
		checkSchema18(t, label, b.sqldb)
		if n := countRows(t, b, "SELECT count(*) FROM sessions WHERE sender='Old' AND session_key='K1' AND heartbeat=5"); n != 1 {
			t.Fatalf("%s: session row changed", label)
		}
		if n := countRows(t, b, "SELECT count(*) FROM session_bindings WHERE session_key='K1' AND sender='Old' AND updated_at=7"); n != 1 {
			t.Fatalf("%s: binding changed", label)
		}
		if n := countRows(t, b, "SELECT count(*) FROM leases WHERE name='maintenance' AND owner='holder' AND expires_at=99999 AND holder_pid=5"); n != 1 {
			t.Fatalf("%s: maintenance lease changed", label)
		}
		if pass == 1 {
			mustExec(t, b.sqldb, "INSERT INTO codex_wake_targets(sender,thread_id,socket_path) VALUES('Cx','t1','/s')")
			snap1 = snapshotSchema18(t, b.sqldb)
		} else {
			if n := countRows(t, b, "SELECT count(*) FROM codex_wake_targets WHERE sender='Cx' AND thread_id='t1'"); n != 1 {
				t.Fatalf("%s: target row lost", label)
			}
			if snap2 := snapshotSchema18(t, b.sqldb); snap2 != snap1 {
				t.Fatalf("second pass changed the schema or leases:\n%s\n---\n%s", snap1, snap2)
			}
		}
		if err := b.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// TestMigrate17To18TwoOpeners: two processes opening one schema 17 file
// together both succeed and end with one codex-wake lease row. The overlap is
// forced as in TestMigrate16To17TwoOpeners.
func TestMigrate17To18TwoOpeners(t *testing.T) {
	cfg := shapeV17(t)
	var mu sync.Mutex
	var firstLocked, entered int
	secondEntered := make(chan struct{})
	holdFirst := make(chan struct{})
	migrateHook = func(stage string) {
		mu.Lock()
		switch stage {
		case "enter":
			entered++
			if entered == 2 {
				close(secondEntered)
			}
			mu.Unlock()
		case "locked":
			firstLocked++
			first := firstLocked == 1
			mu.Unlock()
			if first {
				<-holdFirst
			}
		default:
			mu.Unlock()
		}
	}
	t.Cleanup(func() { migrateHook = func(string) {} })
	var wg sync.WaitGroup
	buses := make([]*Bus, 2)
	errs := make([]error, 2)
	for i := range buses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buses[i], errs[i] = Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
		}()
	}
	select {
	case <-secondEntered:
	case <-time.After(30 * time.Second):
		close(holdFirst)
		t.Fatal("second opener never entered the migration")
	}
	close(holdFirst)
	wg.Wait()
	for i := range buses {
		if errs[i] != nil {
			t.Fatalf("opener %d: %v", i, errs[i])
		}
		t.Cleanup(func() { _ = buses[i].Close() })
	}
	checkSchema18(t, "two openers", buses[0].sqldb)
}

// TestSchema18Leftovers: a failed run's leftovers do not stop an open.
func TestSchema18Leftovers(t *testing.T) {
	t.Run("version 18 without the table or lease row", func(t *testing.T) {
		// A crash between the migration commit and the schema DDL.
		cfg := shapeV17(t)
		mustExec(t, rawDB(t, cfg), "PRAGMA user_version = 18")
		b := reopenQuiet(t, cfg)
		defer func() { _ = b.Close() }()
		checkSchema18(t, "leftover a", b.sqldb)
	})
	t.Run("version 17 with the table already present", func(t *testing.T) {
		cfg := shapeV17(t)
		b := reopenQuiet(t, cfg) // creates the table again
		mustExec(t, b.sqldb, "INSERT INTO codex_wake_targets(sender,thread_id,socket_path,headless_wakes) VALUES('Cx','t1','/s',2)")
		mustExec(t, b.sqldb, "PRAGMA user_version = 17")
		if err := b.Close(); err != nil {
			t.Fatal(err)
		}
		b = reopenQuiet(t, cfg)
		defer func() { _ = b.Close() }()
		checkSchema18(t, "leftover b", b.sqldb)
		if n := countRows(t, b, "SELECT count(*) FROM codex_wake_targets WHERE sender='Cx' AND headless_wakes=2"); n != 1 {
			t.Fatal("existing target row lost")
		}
	})
}

func TestResetClearsCodexWakeTargets(t *testing.T) {
	b := newTestBus(t)
	mustExec(t, b.sqldb, "INSERT INTO codex_wake_targets(sender,thread_id,socket_path) VALUES('Cx','t1','/s')")
	if err := b.Reset(); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, b, "SELECT count(*) FROM codex_wake_targets"); n != 0 {
		t.Fatalf("targets after Reset = %d, want 0", n)
	}
	if n := countRows(t, b, "SELECT count(*) FROM leases WHERE name='codex-wake'"); n != 1 {
		t.Fatalf("codex-wake lease row = %d, want 1 (cleared, not deleted)", n)
	}
}

// TestMigrate20To21: channels gains standing=0 and the floor rises to 21; a
// second open changes nothing.
func TestMigrate20To21(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	b := reopenQuiet(t, cfg)
	for _, s := range []string{
		"ALTER TABLE channels DROP COLUMN standing",
		"INSERT INTO channels(name,kind,created_seq) VALUES('tasks/work','memory',0)",
		"UPDATE meta SET value=18 WHERE key='min_compatible_schema'",
		"PRAGMA user_version = 20",
	} {
		mustExec(t, b.sqldb, s)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	var snap1 string
	for pass := 1; pass <= 2; pass++ {
		b := reopenQuiet(t, cfg)
		if uv, floor := userVersionAndFloor(t, b.sqldb); uv != 21 || floor != 21 {
			t.Fatalf("pass %d: user_version=%d floor=%d, want 21 and 21", pass, uv, floor)
		}
		if n := countRows(t, b, "SELECT count(*) FROM channels WHERE name='tasks/work' AND standing=0"); n != 1 {
			t.Fatalf("pass %d: tasks/work lacks standing=0", pass)
		}
		if pass == 1 {
			snap1 = snapshotSchema18(t, b.sqldb)
		} else if snap2 := snapshotSchema18(t, b.sqldb); snap2 != snap1 {
			t.Fatalf("second pass changed the schema or leases:\n%s\n---\n%s", snap1, snap2)
		}
		_ = b.Close()
	}
}
