# Refuse Lookalike Agent and Channel Names Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Register and channel creation refuse a new name whose lookalike key equals an existing name's (#116).

**Architecture:** One key function in internal/bus/sessions.go shares its per-rune fold with the #115 reserved-name `skeleton`. One helper per kind (agents, channels) queries existing names inside the inserting transaction and compares keys in Go.

**Tech Stack:** Go, modernc.org/sqlite, golang.org/x/text/unicode/norm; generated `confusableASCII` table (internal/bus/confusables_table.go).

**Spec:** docs/superpowers/specs/2026-12-21-lookalike-names-design.md

## Global Constraints

- Error text, exact: `name %q looks like existing %q`, code `validation` (via `errf("validation", false, ...)`).
- Existing agent name = any `sender` in `sessions` or in `subscriptions`. A name that exists under that exact spelling always passes.
- Not checked: `restore` (sessions.go ~891), `ensureDefaults`, `ensureOrdinaryChannel`, `RenameChannel`.
- No schema change. Done gate: `make verify`.

## Review Focus

1. Re-registering an existing name, including one that already collides with another existing name (pre-existing pair): must pass. Task 2 test.
2. Subagent display name `Sam/impl` vs existing `Sam/lmpl`: refused (key of the full display name). Task 2 test.
3. Non-Latin name with no collision (`Александрович`): accepted. Task 2 test.
4. `ensureDefaults` on a database already holding `Generaⅼ`-like channels must not stop the bus opening. Task 3 test.
5. Channel names differing only in punctuation (`tasks/foo-bar` vs `tasks/foo.bar`): both allowed. Task 3 test.

---

### Task 1: lookalikeKey with a shared fold

**Files:**
- Modify: `internal/bus/sessions.go` (next to `skeleton`)
- Test: `internal/bus/lookalike_test.go` (create)

**Interfaces:**
- Produces: `func lookalikeKey(s string) string`; `skeleton` gains a parameter: `func skeleton(s string, keepPunct bool) []skelToken` (callers in `skeletonIs` pass false).

- [ ] **Step 1: Write the failing test** `TestLookalikeKey`: equal keys for (`tmi`, `tm\u0456`), (`Sam`, `sam`), (`agent1`, `agentl`), (`b0t`, `bot`), (`a\u200bb`, `ab`), (`a\u00adb`, `ab`), (`x\u2010y`, `x-y`); different keys for (`foo-bar`, `foo.bar`), (`foo-bar`, `foobar`), (`Борис`, `Бодис`) (same-length Cyrillic, one letter apart: non-Latin runes are not wildcards).
- [ ] **Step 2: Run** `go test ./internal/bus -run TestLookalikeKey -count=1`; expected FAIL (undefined: lookalikeKey).
- [ ] **Step 3: Implement.** Add `keepPunct` to `skeleton`: its drop test becomes `ignorable || !keepPunct && !letter && !digit`, where `ignorable` also covers `unicode.Cf` (U+200B, U+00AD, U+FEFF are not in Other_Default_Ignorable_Code_Point; today they vanish only as non-letters). `lookalikeKey` joins the runes of every token of `skeleton(s, true)`. Lowercasing stays the single `strings.ToLower` already in `skeleton`. `skeletonIs` passes false; its behavior is unchanged.
- [ ] **Step 4: Run** `go test ./internal/bus -run 'TestLookalikeKey|TestCoordinatorNameReserved|TestSendRefusesLeaseNoticeTypes' -count=1`; expected PASS.
- [ ] **Step 5: Commit** `feat: lookalikeKey shares the reserved-name fold (#116)`.

### Task 2: Register refuses a lookalike of an existing agent name

**Files:**
- Modify: `internal/bus/sessions.go` (keyless insert ~608, keyed insert ~752)
- Test: `internal/bus/lookalike_test.go`

**Interfaces:**
- Consumes: `lookalikeKey`.
- Produces: `func refuseLookalikeName(q execQuerier, name string) error`.

- [ ] **Step 1: Write the failing tests** `TestRegisterRefusesLookalikeName`:
  - keyless: `Register("tmi",...)` then a second process (`openOther(t, b)`, sessions_restore_test.go) `Register("tm\u0456",...)` → validation error containing `looks like existing "tmi"`. (A same-process second top-level name is refused earlier by `registerRefusal`.)
  - keyed: same via `RegisterSession(RegisterOptions{Name: "Sam", SessionKey: "K1", ...})` then `{Name: "sam", SessionKey: "K2"}` → refused.
  - offline: insert only a `subscriptions` row for `Pat` (no session) → `Register("P\u0430t")` refused.
  - subagent: `Sam/impl` exists → `{Name: "lmpl", Parent: "Sam"}` refused.
  - re-register: seed only subscription rows (`Kim` on `dm/Kim`, `kim` on `dm/kim`; no sessions rows, since register deletes lapsed sessions first); `Register("Kim")` passes.
  - non-Latin: `Register("Александрович")` passes.
- [ ] **Step 2: Run** `go test ./internal/bus -run TestRegisterRefusesLookalikeName -count=1`; expected FAIL.
- [ ] **Step 3: Implement** `refuseLookalikeName`: scan `SELECT sender FROM sessions UNION SELECT sender FROM subscriptions` once; return nil if `name` itself appears, else the error for the first sender whose `lookalikeKey` equals the new name's. Call it immediately before each of the two `INSERT INTO sessions` statements (inside the same tx), not in `restore`.
- [ ] **Step 4: Run** `go test ./internal/bus -count=1`; expected PASS.
- [ ] **Step 5: Commit** `feat: register refuses a name that looks like an existing one (#116)`.

### Task 3: Channel creation refuses a lookalike of an existing channel

**Files:**
- Modify: `internal/bus/channels.go` (`CreateChannel`, `EnsureChannel`, `ensureDefaults`)
- Modify: `release/notes-v1.28.0.md` (one Changes bullet: existing colliding names keep working; a rename to a case or lookalike variant of the same name, `tmi` to `Tmi`, is refused)
- Test: `internal/bus/lookalike_test.go`

**Interfaces:**
- Consumes: `lookalikeKey`.
- Produces: `func refuseLookalikeChannel(q execQuerier, name string) error`; unexported `func (b *Bus) insertChannelIfMissing(q execQuerier, name, kind string) error` (the current `INSERT OR IGNORE`).

- [ ] **Step 1: Write the failing tests** `TestChannelRefusesLookalike` (register `as` first: `CreateChannel` calls `auth`): `CreateChannel` of `gener\u0430l` (Cyrillic а) refused with `looks like existing "general"`; `EnsureChannel("General","")` refused; `tasks/foo-bar` and `tasks/foo.bar` both created; a pre-existing pair (seed a `General` row next to `general`) then `EnsureChannel("General","")` passes; delete the `general` row, seed `Generaⅼ`, reopen the bus (`openSynced` on the same cfg) and it succeeds with `general` recreated (ensureDefaults unchecked).
- [ ] **Step 2: Run** `go test ./internal/bus -run TestChannelRefusesLookalike -count=1`; expected FAIL.
- [ ] **Step 3: Implement.** `refuseLookalikeChannel` mirrors `refuseLookalikeName` over `SELECT name FROM channels`. `CreateChannel` calls it in its no-row branch before the insert. `EnsureChannel` opens a tx, calls it, then `insertChannelIfMissing`, commits. `ensureDefaults` calls `insertChannelIfMissing(b.db, ...)` directly (it skips `errRestartRequired` and validation for the fixed default names, which is fine).
- [ ] **Step 4: Run** `make verify`; expected `verify: OK`.
- [ ] **Step 5: Commit** `feat: channel creation refuses a name that looks like an existing one (#116)`.
