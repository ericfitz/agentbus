package bus

import "strconv"

const schemaVersion = 21

// minCompatibleSchema is the lowest schema version whose binaries may keep
// using the database. The drain tables raised it to 17: a schema 16 process
// knows nothing of a drain and must be restarted (ADR 0037). Schema 18 (the
// codex_wake_targets table and the codex-wake lease row, ADR 0039) raised it
// to 18 (#78): a schema 17 build has no drain cap on a floor-guard refusal, so
// it is restarted with the upgrade. Schema 19 (sessions.last_call, #109) only
// adds a column that schema 18 processes ignore, so the floor stays 18.
// Schema 20 (resource lease tables, #107) only adds tables that schema 18 and
// 19 processes ignore, so the floor stays 18. Schema 21 (channels.standing,
// #119) raised it to 21: a schema 20 process does not know the flag and its
// maintenance tick would expire a standing task list.
const minCompatibleSchema = 21

// upgradeDDL holds the coordinated-upgrade drain state: one row for the drain
// itself and one row per participant. Shared by schema.go and the 16 -> 17
// migration; every statement is idempotent.
const upgradeDDL = `
CREATE TABLE IF NOT EXISTS upgrade_drain (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  drain_id INTEGER NOT NULL DEFAULT 0,
  phase TEXT NOT NULL DEFAULT 'none' CHECK (phase IN ('none','draining','final')),
  started_at INTEGER NOT NULL DEFAULT 0,
  deadline_at INTEGER NOT NULL DEFAULT 0,
  final_at INTEGER NOT NULL DEFAULT 0,
  ended_at INTEGER NOT NULL DEFAULT 0,
  started_build TEXT NOT NULL DEFAULT ''
);
INSERT OR IGNORE INTO upgrade_drain(id) VALUES (1);
CREATE TABLE IF NOT EXISTS upgrade_participants (
  sender TEXT PRIMARY KEY,
  drain_dm_seq INTEGER NOT NULL,
  final_dm_seq INTEGER NOT NULL DEFAULT 0,
  ready_at INTEGER NOT NULL DEFAULT 0,
  ready_seq INTEGER NOT NULL DEFAULT 0,
  ready_text TEXT NOT NULL DEFAULT ''
);
`

// sessionKeyDDL is shared by schema.go (fresh databases) and the 16 -> 17
// migration: the partial unique index over sessions.session_key (at most one
// top-level row per non-empty key), session_bindings and hook_handoffs.
// Every statement is idempotent.
const sessionKeyDDL = `
CREATE UNIQUE INDEX IF NOT EXISTS sessions_live_session_key
  ON sessions(session_key)
  WHERE session_key <> '' AND instr(sender, '/') = 0;
CREATE TABLE IF NOT EXISTS session_bindings (
  session_key TEXT PRIMARY KEY,
  sender TEXT NOT NULL,
  owner TEXT NOT NULL,
  binding_epoch INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS session_bindings_updated_at ON session_bindings(updated_at);
CREATE TABLE IF NOT EXISTS hook_handoffs (
  session_key TEXT PRIMARY KEY,
  harness_pid INTEGER NOT NULL,
  harness_start INTEGER NOT NULL,
  authorized_root TEXT NOT NULL,
  rel_cwd TEXT NOT NULL DEFAULT '',
  suggested_name TEXT NOT NULL,
  source TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS hook_handoffs_harness ON hook_handoffs(harness_pid, harness_start);
CREATE INDEX IF NOT EXISTS hook_handoffs_expires_at ON hook_handoffs(expires_at);
`

// tagSubscriptionTagsDDL is shared by schema.go (fresh databases) and
// migrate.go's splitTagSets step (v4 -> v5, #13): one row per tag of each
// AND set, so matching drives from these few rows into message_tags(tag,
// seq) instead of scanning messages. ON DELETE CASCADE means every existing
// DELETE FROM tag_subscriptions (receive.go, sessions.go, UnsubscribeTags)
// cleans this table up without code changes. lo and hi (v10, #20) hold the
// pattern's byte range (tagRange): lo = hi for an exact tag, [p, p~] for a
// prefix p*. They carry a default so addTagRanges can ALTER them onto an
// older file; a v4 file migrating straight through gets them from this DDL
// in splitTagSets, which is why addTagRanges checks before adding.
const tagSubscriptionTagsDDL = `
CREATE TABLE IF NOT EXISTS tag_subscription_tags (
  sender TEXT NOT NULL,
  tags_key TEXT NOT NULL,
  tag TEXT NOT NULL,
  lo TEXT NOT NULL DEFAULT '',
  hi TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (sender, tags_key, tag),
  FOREIGN KEY (sender, tags_key) REFERENCES tag_subscriptions(sender, tags_key) ON DELETE CASCADE
);
`

// messagesFTSDDLv6 is the frozen v6..v13 form of the full-text index (ADR
// 0010): external-content on messages over subject and raw content, kept in
// step by two triggers. migrate.go's addSubject step (v5 -> v6) uses it so
// that historical step keeps its meaning; reindexTaskText (v13 -> v14)
// replaces it. No update trigger: a message row is never rewritten after
// insert (an edit inserts a new revision row).
const messagesFTSDDLv6 = `
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(subject, content, content='messages', content_rowid='seq');
CREATE TRIGGER IF NOT EXISTS messages_ai AFTER INSERT ON messages BEGIN
  INSERT INTO messages_fts(rowid, subject, content) VALUES (new.seq, new.subject, new.content);
END;
CREATE TRIGGER IF NOT EXISTS messages_ad AFTER DELETE ON messages BEGIN
  INSERT INTO messages_fts(messages_fts, rowid, subject, content) VALUES ('delete', old.seq, old.subject, old.content);
END;
`

// ftsContentExpr is the SQL expression for the text indexed as a message's
// FTS content column, with alias naming the row ("new", "old" or a table
// alias). A task-channel row (the IsTaskChannel predicate) holds task JSON
// in content; indexing it raw would make every task match words like
// "status" or "pending", so only the description is indexed (subject has its
// own column). json_valid guards json_extract, which raises on malformed
// text; invalid JSON or a missing description indexes as the empty string.
// Every other row indexes its content. Both triggers and reindexTaskText use
// this one expression, so the delete trigger passes exactly what was
// inserted (external-content FTS5 requires that).
func ftsContentExpr(alias string) string {
	return "CASE WHEN (" + alias + ".channel = 'tasks' OR " + alias + ".channel LIKE 'tasks/%') THEN " +
		"CASE WHEN json_valid(" + alias + ".content) THEN COALESCE(json_extract(" + alias + ".content, '$.description'), '') ELSE '' END " +
		"ELSE " + alias + ".content END"
}

// messagesFTSDDL is shared by schema.go (fresh databases) and migrate.go's
// reindexTaskText step (v13 -> v14, #52): the full-text index over subject
// and ftsContentExpr, external-content on messages (the table is read only
// by rowid join, never for column values), kept in step by two triggers.
// FTS5 'rebuild' reads raw content, so it must never repopulate this table
// except over an empty messages table; reindexTaskText inserts explicitly.
var messagesFTSDDL = `
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(subject, content, content='messages', content_rowid='seq');
CREATE TRIGGER IF NOT EXISTS messages_ai AFTER INSERT ON messages BEGIN
  INSERT INTO messages_fts(rowid, subject, content) VALUES (new.seq, new.subject, ` + ftsContentExpr("new") + `);
END;
CREATE TRIGGER IF NOT EXISTS messages_ad AFTER DELETE ON messages BEGIN
  INSERT INTO messages_fts(messages_fts, rowid, subject, content) VALUES ('delete', old.seq, old.subject, ` + ftsContentExpr("old") + `);
END;
`

// memoryAccessDDL is shared by schema.go (fresh databases) and migrate.go's
// addMemoryAccess step (v6 -> v7, ADR 0013): one row per live memory,
// updated on create, edit, get, and search hit, apart from messages so
// revisions need not carry it. Task rows never get one; the task-channel
// expiry rule governs them instead. Schema 15 (#53) adds the serve and use
// counters, the INCORRECT flag and the soft-prune marker; addMemoryHygiene
// adds them to an older file.
const memoryAccessDDL = `
CREATE TABLE IF NOT EXISTS memory_access (
  memory_id INTEGER PRIMARY KEY,
  accessed_at INTEGER NOT NULL,
  served_count INTEGER NOT NULL DEFAULT 0,
  used_count INTEGER NOT NULL DEFAULT 0,
  used_at INTEGER,
  grace_from INTEGER NOT NULL DEFAULT 0,
  grace_served_base INTEGER NOT NULL DEFAULT 0,
  incorrect_at INTEGER,
  incorrect_by TEXT,
  incorrect_served_base INTEGER NOT NULL DEFAULT 0,
  pruned_at INTEGER,
  pruned_reason TEXT
);
`

var schema = `
CREATE TABLE IF NOT EXISTS channels (
  name TEXT PRIMARY KEY,
  kind TEXT NOT NULL CHECK (kind IN ('ordinary','memory')),
  created_seq INTEGER NOT NULL,
  evicted_before_seq INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL DEFAULT 0,
  standing INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS sessions (
  sender TEXT PRIMARY KEY,
  context TEXT NOT NULL,
  owner TEXT NOT NULL,
  heartbeat INTEGER NOT NULL,
  registered_at INTEGER NOT NULL,
  harness TEXT NOT NULL DEFAULT '',
  harness_version TEXT NOT NULL DEFAULT '',
  harness_pid INTEGER NOT NULL DEFAULT 0,
  harness_start INTEGER NOT NULL DEFAULT 0,
  session_key TEXT NOT NULL DEFAULT '',
  binding_epoch INTEGER NOT NULL DEFAULT 0,
  last_call INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS sessions_heartbeat ON sessions(heartbeat);
CREATE TABLE IF NOT EXISTS subscriptions (
  sender TEXT NOT NULL,
  channel TEXT NOT NULL,
  cursor_seq INTEGER NOT NULL,
  last_activity INTEGER NOT NULL,
  pending_token TEXT NOT NULL DEFAULT '',
  pending_end_seq INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (sender, channel)
);
CREATE TABLE IF NOT EXISTS messages (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  channel TEXT NOT NULL,
  sender TEXT NOT NULL,
  context TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  type TEXT NOT NULL DEFAULT '',
  content TEXT NOT NULL,
  reply_to INTEGER,
  metadata TEXT,
  memory_id INTEGER,
  revision INTEGER,
  tombstone INTEGER NOT NULL DEFAULT 0,
  tombstone_at INTEGER,
  subject TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS messages_channel_seq ON messages(channel, seq);
CREATE INDEX IF NOT EXISTS messages_memory ON messages(memory_id, tombstone);
CREATE INDEX IF NOT EXISTS messages_tombstone_at ON messages(tombstone_at);
CREATE INDEX IF NOT EXISTS messages_created_at ON messages(created_at);
` + messagesFTSDDL + `
CREATE TABLE IF NOT EXISTS embeddings (
  seq INTEGER PRIMARY KEY REFERENCES messages(seq) ON DELETE CASCADE,
  model TEXT NOT NULL,
  vector BLOB NOT NULL
);
CREATE TABLE IF NOT EXISTS embed_failures (
  seq INTEGER NOT NULL REFERENCES messages(seq) ON DELETE CASCADE,
  model TEXT NOT NULL,
  error TEXT NOT NULL,
  failed_at INTEGER NOT NULL,
  PRIMARY KEY (seq, model)
);
CREATE TABLE IF NOT EXISTS message_tags (
  seq INTEGER NOT NULL REFERENCES messages(seq) ON DELETE CASCADE,
  tag TEXT NOT NULL,
  PRIMARY KEY (seq, tag)
);
CREATE INDEX IF NOT EXISTS message_tags_tag_seq ON message_tags(tag, seq);
CREATE TABLE IF NOT EXISTS tag_subscriptions (
  sender TEXT NOT NULL,
  tags_key TEXT NOT NULL,
  created_seq INTEGER NOT NULL,
  PRIMARY KEY (sender, tags_key)
);
` + tagSubscriptionTagsDDL + `
CREATE TABLE IF NOT EXISTS receipts (
  sender TEXT NOT NULL,
  key TEXT NOT NULL,
  fingerprint TEXT NOT NULL,
  result TEXT NOT NULL,
  expires_at INTEGER NOT NULL,
  PRIMARY KEY (sender, key)
);
CREATE INDEX IF NOT EXISTS receipts_expires ON receipts(expires_at);
CREATE TABLE IF NOT EXISTS leases (
  name TEXT PRIMARY KEY,
  owner TEXT NOT NULL,
  expires_at INTEGER NOT NULL,
  holder_version TEXT NOT NULL DEFAULT '',
  holder_kind TEXT NOT NULL DEFAULT '',
  holder_pid INTEGER NOT NULL DEFAULT 0,
  holder_owner TEXT NOT NULL DEFAULT '',
  last_tick_at INTEGER NOT NULL DEFAULT 0
);
INSERT OR IGNORE INTO leases(name, owner, expires_at) VALUES ('maintenance', '', 0);
` + codexWakeDDL + resourceLeaseDDL + `
CREATE TABLE IF NOT EXISTS meta (
  key TEXT PRIMARY KEY,
  value INTEGER NOT NULL
);
INSERT INTO meta(key,value) VALUES('min_compatible_schema',` + strconv.Itoa(minCompatibleSchema) + `) ON CONFLICT(key) DO UPDATE SET value=max(value,excluded.value);
CREATE TABLE IF NOT EXISTS notices (
  kind TEXT PRIMARY KEY,
  message TEXT NOT NULL,
  set_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS statuses (
  identity TEXT NOT NULL,
  revision INTEGER NOT NULL,
  tag      TEXT NOT NULL CHECK (tag IN ('idle','planning','implementing','reviewing','waiting','blocked','needs-human')),
  text     TEXT NOT NULL,
  problem  TEXT NOT NULL DEFAULT '',
  set_at   INTEGER NOT NULL,
  PRIMARY KEY (identity, revision)
);
` + memoryAccessDDL + `
` + sessionKeyDDL + upgradeDDL + `
`

// resourceLeaseDDL holds the schema 20 additions: the agent-facing resource
// lease and its queue (#107, ADR 0041). Times are Unix ms. Shared by schema
// and the 19 -> 20 migration; every statement is idempotent.
const resourceLeaseDDL = `
CREATE TABLE IF NOT EXISTS resource_leases (
  name TEXT PRIMARY KEY,
  holder TEXT NOT NULL,
  granted_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS resource_lease_waiters (
  id INTEGER PRIMARY KEY,
  name TEXT NOT NULL,
  waiter TEXT NOT NULL,
  queued_at INTEGER NOT NULL,
  ttl_ms INTEGER NOT NULL,
  UNIQUE (name, waiter)
);
`

// codexWakeDDL holds the schema 18 additions: one row per Codex identity for
// the outliving waker (ADR 0039) and the second lease row it competes for.
// Shared by schema and the 17 -> 18 migration; every statement is idempotent.
// Times are Unix ms.
const codexWakeDDL = `
CREATE TABLE IF NOT EXISTS codex_wake_targets (
  sender TEXT PRIMARY KEY,
  thread_id TEXT NOT NULL,
  socket_path TEXT NOT NULL,
  harness_pid INTEGER NOT NULL DEFAULT 0,
  harness_start INTEGER NOT NULL DEFAULT 0,
  human_seen_at INTEGER NOT NULL DEFAULT 0,
  headless_wakes INTEGER NOT NULL DEFAULT 0,
  last_wake_at INTEGER NOT NULL DEFAULT 0,
  wakes_unanswered INTEGER NOT NULL DEFAULT 0,
  failed_wakes INTEGER NOT NULL DEFAULT 0,
  off INTEGER NOT NULL DEFAULT 0 CHECK (off IN (0,1))
);
INSERT OR IGNORE INTO leases(name, owner, expires_at) VALUES ('codex-wake', '', 0);
`
