package bus

import (
	"database/sql"
	"errors"
	"path/filepath"
	"time"

	"github.com/ericfitz/agentbus/internal/procs"
)

// ValidSessionKey reports whether k is a well-formed session key: 1-128
// bytes of [A-Za-z0-9_-]. Keys reach model instructions, so nothing else
// is ever accepted.
func ValidSessionKey(k string) bool {
	if len(k) == 0 || len(k) > 128 {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

// HookHandoff is what a SessionStart hook leaves for the register that
// follows it in the same conversation.
type HookHandoff struct {
	SessionKey, AuthorizedRoot, RelCwd, SuggestedName, Source string
	Harness                                                   procs.Ref
	// CreatedAt is set by PutHookHandoff; it names the row for
	// RegisterOptions.ConsumeHandoff.
	CreatedAt int64
}

// hookHandoffTTL is how long an unconsumed handoff stays visible.
const hookHandoffTTL = 24 * time.Hour

// PutHookHandoff stores h, replacing any row for the same session key and
// restarting its TTL. On overwrite created_at is max(now, old+1), so two
// rows for one key never share a created_at. It needs no registration.
func (b *Bus) PutHookHandoff(h HookHandoff) error {
	if !ValidSessionKey(h.SessionKey) {
		return errf("validation", false, "invalid session key")
	}
	if err := NameRule(h.SuggestedName); err != nil {
		return errf("validation", false, "suggested name %v", err)
	}
	if !filepath.IsAbs(h.AuthorizedRoot) {
		return errf("validation", false, "authorized root must be an absolute path")
	}
	if h.RelCwd != "" && !filepath.IsLocal(h.RelCwd) {
		return errf("validation", false, "relative cwd must be a local path")
	}
	switch h.Source {
	case "", "startup", "resume", "clear", "compact":
	default:
		return errf("validation", false, "unknown source")
	}
	now := b.nowMs()
	_, err := b.db.Exec(`INSERT INTO hook_handoffs(session_key,harness_pid,harness_start,authorized_root,rel_cwd,suggested_name,source,created_at,expires_at)
VALUES(?,?,?,?,?,?,?,?,?)
ON CONFLICT(session_key) DO UPDATE SET
  harness_pid=excluded.harness_pid, harness_start=excluded.harness_start,
  authorized_root=excluded.authorized_root, rel_cwd=excluded.rel_cwd,
  suggested_name=excluded.suggested_name, source=excluded.source,
  created_at=max(excluded.created_at, hook_handoffs.created_at+1),
  expires_at=excluded.expires_at`,
		h.SessionKey, h.Harness.Pid, h.Harness.Start, h.AuthorizedRoot, h.RelCwd, h.SuggestedName, h.Source,
		now, now+hookHandoffTTL.Milliseconds())
	return internal(err)
}

// HookHandoffFor returns the unexpired handoff for sessionKey. Read-only.
func (b *Bus) HookHandoffFor(sessionKey string) (HookHandoff, bool, error) {
	var h HookHandoff
	err := b.db.QueryRow(`SELECT session_key,harness_pid,harness_start,authorized_root,rel_cwd,suggested_name,source,created_at
FROM hook_handoffs WHERE session_key=? AND expires_at >= ?`, sessionKey, b.nowMs()).
		Scan(&h.SessionKey, &h.Harness.Pid, &h.Harness.Start, &h.AuthorizedRoot, &h.RelCwd, &h.SuggestedName, &h.Source, &h.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return HookHandoff{}, false, nil
	}
	if err != nil {
		return HookHandoff{}, false, internal(err)
	}
	return h, true, nil
}

// IdentityForSessionKey is the sender of the live top-level session row
// holding sessionKey, or "" if none.
func (b *Bus) IdentityForSessionKey(sessionKey string) (string, error) {
	if sessionKey == "" {
		return "", nil
	}
	cutoff, err := b.liveCutoff(b.db)
	if err != nil {
		return "", err
	}
	var name string
	err = b.db.QueryRow("SELECT sender FROM sessions WHERE session_key=? AND instr(sender,'/')=0 AND heartbeat >= ?", sessionKey, cutoff).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", internal(err)
	}
	return name, nil
}

// SuggestedNameForSessionKey is the name a conversation should register
// under: its live row's sender; else the name in session_bindings when no
// live session row holds that name; else "".
func (b *Bus) SuggestedNameForSessionKey(sessionKey string) (string, error) {
	name, err := b.IdentityForSessionKey(sessionKey)
	if err != nil || name != "" || sessionKey == "" {
		return name, err
	}
	cutoff, err := b.liveCutoff(b.db)
	if err != nil {
		return "", err
	}
	err = b.db.QueryRow(`SELECT sender FROM session_bindings WHERE session_key=?
AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.sender=session_bindings.sender AND s.heartbeat >= ?)`, sessionKey, cutoff).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", internal(err)
	}
	return name, nil
}

// IdentityForHarnessKeyless is the row IdentityForHarness would pick for h,
// returned only when that row carries no session key.
func (b *Bus) IdentityForHarnessKeyless(h procs.Ref) (string, error) {
	if h.Pid <= 0 {
		return "", nil
	}
	cutoff, err := b.liveCutoff(b.db)
	if err != nil {
		return "", err
	}
	var name, key string
	err = b.db.QueryRow("SELECT sender, session_key FROM sessions WHERE harness_pid=? AND harness_start=? AND instr(sender,'/')=0 AND heartbeat >= ? ORDER BY registered_at DESC, sender LIMIT 1",
		h.Pid, h.Start, cutoff).Scan(&name, &key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", internal(err)
	}
	if key != "" {
		return "", nil
	}
	return name, nil
}
