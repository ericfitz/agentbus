# Reap Only Never-Used Channels Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** The maintenance tick reaps an empty, unsubscribed channel only when retention never removed a message from it, after a 7-day grace (#103).

**Architecture:** One extra condition (`evicted_before_seq = 0`) on the reaper's `DELETE` in `reapEmptyChannels`, and `emptyChannelGrace` raised to 7 days. No schema change.

**Tech Stack:** Go, SQLite (`modernc.org/sqlite`).

**Spec:** `docs/superpowers/specs/2026-12-17-empty-channel-reaper-design.md`

## Global Constraints

- Human decision (Eric, 2026-12-17): reap only never-used channels (#103 option B). Agent's calls: the `evicted_before_seq = 0` test (B1), the 7-day grace, the shortcut below.
- `emptyChannelGrace = 7 * 24 * time.Hour`, a constant, not configuration.
- Shortcut comment, verbatim in substance, next to the condition: `shortcut: a channel emptied only by sender deletes whose tombstones were then purged, or by memory expiry, still has evicted_before_seq 0 and counts as never used; upgrade to a per-channel used marker if that is ever reported.`
- Unchanged: defaults and `dm/` never reaped; a channel with any message (tombstones included) or a live subscriber is kept; the stale-subscription cleanup; task-list 30-day expiry.
- Done gate: `make verify`.

## Review Focus

1. A memory channel whose memories all expired: reaped after the grace (documented shortcut), and `register` re-creates a prefixed one. No test beyond the shortcut comment.
2. A channel emptied by retention while its subscriber is offline: kept, and the offline agent's subscription row stays (pinned by the Task 1 test).
3. Existing #97 tests that use `emptyChannelGrace` multiples keep passing with the larger constant (clock fakes, not sleeps).

---

### Task 1: keep retention-emptied channels; 7-day grace

**Files:**
- Modify: `internal/bus/channels.go` (`emptyChannelGrace`, its doc comment, `reapEmptyChannels` query and doc comment)
- Test: `internal/bus/reap_grace_test.go` (add one test)
- Docs: `docs/adr/0013-*.md` (new amendment), `release/notes-v1.27.0.md` (the #97 bullet near line 90). install.md does not describe the reaper; leave it.

**Interfaces:** none new.

- [ ] **Step 1: Write the failing test** `TestTickKeepsChannelEmptiedByRetention` in `internal/bus/reap_grace_test.go`: create channel `quiet` (ordinary) as Sam, subscribe Sam and send one message; move the bus clock past `message_retention_hours` and past `emptyChannelGrace` with the file's `setClockMs` (that also puts Sam's session behind the live cutoff), run `b.Tick`; assert the `quiet` row and Sam's subscription row to `quiet` still exist. (Retention raising `evicted_before_seq` is already pinned in `maintenance_test.go`.)
- [ ] **Step 2: Run it and see it fail**: `go test ./internal/bus -run TestTickKeepsChannelEmptiedByRetention -count=1` → FAIL (channel reaped).
- [ ] **Step 3: Implement**: add `AND evicted_before_seq = 0` to the `DELETE` in `reapEmptyChannels` with the shortcut comment; set `emptyChannelGrace` to 7 days and update both doc comments (purpose: a channel created and never used is not listed forever; one emptied by retention keeps its subscribers).
- [ ] **Step 4: Run**: `go test ./internal/bus -count=1` → PASS (the #97 tests included).
- [ ] **Step 5: Docs**: ADR 0013 amendment "(2026-12-17): only never-used channels are reaped (#103)" — human decision B labeled "Human decision (Eric, 2026-12-17)"; agent's calls (B1, 7 days, shortcut) labeled as such; state that the 2026-12-16 amendment's one-hour grace is superseded. Update the release-notes bullet to the new rule.
- [ ] **Step 6: `make verify`** → `verify: OK`.
- [ ] **Step 7: Commit** the four files (channels.go, reap_grace_test.go, the ADR, the notes) by path: `fix: reap only never-used empty channels, after 7 days (#103)`.
