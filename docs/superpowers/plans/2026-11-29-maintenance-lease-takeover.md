# Maintenance Lease Takeover Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** The newest agentbus build (TUI before MCP at equal version) holds the maintenance lease, releases it on clean exit, and the TUI status bar becomes a one-line health summary with maintenance details on the health page.

**Architecture:** A version comparator in a new `internal/buildver` package ranks builds. The `leases` row (schema 16) records the holder's version, kind, pid, owner token and last tick; `takeLease` preempts an outranked holder and `Close` releases. The TUI and MCP server tell the bus their kind and version; the TUI renders problems from `StatusReport`.

**Tech Stack:** Go, modernc.org/sqlite, bubbletea/lipgloss.

**Spec:** `docs/superpowers/specs/2026-11-28-maintenance-lease-takeover-design.md`

**Correction to the spec (fact, not design):** the TUI already ticks: `internal/tui/client.go:48` calls `mcpserver.StartBackgroundLoops`, the same loop the MCP server uses. No loop moves; the TUI only needs to declare its kind and to skip the tick loop when it cannot embed.

## Global Constraints

- Rank: version first, then kind `tui` > `mcp`. Equal rank never preempts.
- Version forms: `X.Y.Z`; `X.Y.Z-N-gSHA` with optional `-dirty` (above `X.Y.Z`, below the next release, higher N wins, `-dirty` ignored); unstamped `dev` and anything unparseable rank below every stamped version and never outrank one.
- `mcpserver.Version` default changes from `"1.17.0"` to `"dev"`.
- Lease expiry stays `now + 2 * cleanup_interval_seconds`.
- Holder recorded fields rank as unstamped when `holder_version` is empty or `holder_owner != owner`.
- TUI does not tick when `embedding_endpoint` is set and the resolved key is empty; MCP servers always tick.
- Status bar hint order in normal mode is fixed: `h health · ? help · / search · q quit`.
- Problem names: `embedding`, `backlog`, `maintenance`, `notice`, `status`, `receive`. No `storage` problem.
- `backlog` fires when backlog > 0 and it has not decreased for 5 minutes; `maintenance` fires when the lease has expired or `last_tick_at` is older than 3 cleanup intervals, suppressed for one cleanup interval after TUI start or after a wake (status-refresh gap > 2 intervals).
- American English; `make verify` is the done gate.

## Review Focus

1. Old schema-15 binary re-taking an expired lease after a 1.23 holder crashed: a 1.23 process must take it back at its next tick (Task 2 test `TestLeaseOldBinaryRetakeIsOutranked`).
2. Two equal-rank processes ticking alternately for many ticks: owner never changes (Task 2 test `TestLeaseEqualRankNeverFlaps`).
3. `Close` on a process that lost the lease must not clear the new holder (Task 2 test `TestCloseByNonHolderKeepsLease`).
4. Garbage version strings in the lease row (hand-edited, future formats like `2.0.0-rc1`) never outrank a real release (Task 1 test cases).
5. Status bar on a 40-column terminal with several problems: still one row, hints truncated last (Task 5 test `TestStatusBarNarrowStaysOneRow`).

---

### Task 1: Build version ranking and stamped dev builds

**Files:**
- Create: `internal/buildver/buildver.go`, `internal/buildver/buildver_test.go`
- Modify: `internal/mcpserver/server.go:29` (default `"dev"`), `Makefile` (build target)

**Interfaces:**
- Produces: `func buildver.Compare(a, b string) int` returning -1/0/+1 by rank (unstamped/unparseable equal to each other and lowest). `func buildver.Stamped(v string) bool`.

- [ ] **Step 1: Write table test `TestCompare`** with pairs (a, b, want): `("1.22.0","1.21.9",1)`, `("1.22.0-3-gabc","1.22.0",1)`, `("1.22.0-3-gabc","1.23.0",-1)`, `("1.22.0-10-gabc","1.22.0-9-gdef",1)`, `("1.22.0-3-gabc-dirty","1.22.0-3-gabc",0)`, `("dev","1.0.0",-1)`, `("","dev",0)`, `("2.0.0-rc1","1.0.0",-1)`, `("garbage","0.0.1",-1)`, `("v1.22.0","1.22.0",0)` (leading `v` accepted). `TestStamped`: true for `1.22.0`, `1.22.0-3-gabc`; false for `dev`, `""`, `2.0.0-rc1`.
- [ ] **Step 2:** `go test ./internal/buildver/` fails (package missing).
- [ ] **Step 3: Implement** with a strict regexp `^v?(\d+)\.(\d+)\.(\d+)(?:-(\d+)-g[0-9a-f]+)?(?:-dirty)?$`; no match means unstamped.
- [ ] **Step 4:** tests pass.
- [ ] **Step 5: Makefile:** `build` adds `-ldflags "-X github.com/ericfitz/agentbus/internal/mcpserver.Version=$$(git describe --tags --dirty 2>/dev/null | sed 's/^v//')"`; if `git describe` fails the stamp is empty, and `Version` must then stay `dev` (guard in `init()` of mcpserver: empty becomes `dev`). Change the default to `"dev"`. Grep tests for `1.17.0` and fix any that assert it. Verify: `make build && ./agentbus version` prints `1.22.0-N-g...`.
- [ ] **Step 6: Commit** `feat(build): rank build versions; make build stamps git describe`.

### Task 2: Ranked lease: schema 16, take, release

**Files:**
- Modify: `internal/bus/schema.go` (version 16, `leases` columns), `internal/bus/migrate.go` (step 15 → 16 `addLeaseHolder`), `internal/bus/maintenance.go` (`takeLease`, `Tick` writes `last_tick_at`), `internal/bus/bus.go` (`Close` releases; identity fields), `internal/bus/admin.go:171` (`ResetAll` clears new columns)
- Test: `internal/bus/lease_rank_test.go`, migration test in `internal/bus/migrate_test.go`

**Interfaces:**
- Consumes: `buildver.Compare`.
- Produces:
  - `type LeaseKind string`; consts `LeaseKindMCP = "mcp"`, `LeaseKindTUI = "tui"`.
  - `func (b *Bus) SetLeaseIdentity(kind LeaseKind, version string)`; default after `Open` is `(LeaseKindMCP, "")`. An unknown kind panics (programmer error, reject by default).
  - `func (b *Bus) EmbeddingKeyMissing() bool`: endpoint set and resolved key empty.
  - Columns: `holder_version TEXT`, `holder_kind TEXT`, `holder_pid INTEGER`, `holder_owner TEXT`, `last_tick_at INTEGER`, all `NOT NULL DEFAULT ''`/`0`.

- [ ] **Step 1: Write failing tests** (two `*Bus` on one data dir, controllable `Now`, existing helpers in `maintenance_test.go:702`):
  - `TestLeaseNewerVersionPreempts`: A (mcp, 1.22.0) takes; B (mcp, 1.23.0) `takeLease` true; A's next `takeLease` false.
  - `TestLeaseTUIPreemptsEqualMCP`: A (mcp, 1.23.0), B (tui, 1.23.0) → B wins.
  - `TestLeaseOlderNeverPreempts`: A (tui, 1.23.0) holds; B (mcp, 1.22.0) loses; C (tui, 1.22.5) loses; A keeps renewing.
  - `TestLeaseEqualRankNeverFlaps`: alternate 20 takes between two (mcp, 1.23.0); owner stays the first.
  - `TestLeaseOldBinaryRetakeIsOutranked`: A (mcp, 1.23.0) takes; raw SQL mimics schema 15 take after expiry (`UPDATE leases SET owner='old', expires_at=<future>`); B (mcp, 1.23.0) `takeLease` true.
  - `TestLeaseUnstampedNeverOutranksStamped`: holder (mcp, 1.22.0); challenger (tui, "dev") loses.
  - `TestLeaseRowRecordsHolder`: after take, row has version, kind, `os.Getpid()`, holder_owner == owner; after `Tick`, `last_tick_at` > 0.
  - `TestCloseReleasesLease`, `TestCloseByNonHolderKeepsLease`.
  - `TestMigrate15To16AddsLeaseColumns` (follow the existing per-step migration test pattern), `TestResetAllClearsLeaseHolder`.
- [ ] **Step 2:** `go test ./internal/bus/ -run 'Lease|Migrate15To16|ResetAllClearsLease'` fails.
- [ ] **Step 3: Implement.** `takeLease`: read `owner, expires_at, holder_version, holder_kind, holder_owner`; decide in Go (expired, own, or `outranks(mine, holder)` where holder ranks `("", "")` if `holder_version==""` or `holder_owner != owner`, kind compared `tui`>`mcp`>anything else); then `UPDATE leases SET owner=?, expires_at=?, holder_version=?, holder_kind=?, holder_pid=?, holder_owner=? WHERE name='maintenance' AND owner=<owner read>`; one row affected means held. `Tick` sets `last_tick_at=now` at the end `WHERE owner=me`. `Close`: before closing the db, `UPDATE leases SET owner='', expires_at=0, holder_version='', holder_kind='', holder_pid=0, holder_owner='' WHERE name='maintenance' AND owner=?` (keep `last_tick_at`). Record the lease columns in ADR 0034 (Task 4).
- [ ] **Step 4:** tests pass; `make test` passes.
- [ ] **Step 5: Commit** `feat(bus): rank the maintenance lease by version and kind; release on close (schema 16)`.

### Task 3: Report maintenance in StatusReport and `agentbus status`

**Files:**
- Modify: `internal/bus/admin.go` (Status gets `Maintenance`), `internal/cli/status.go`
- Test: `internal/bus/admin_test.go`, `internal/cli/status_test.go` (or the existing status test file)

**Interfaces:**
- Produces:
  ```go
  type Maintenance struct {
      HolderKind    string `json:"holder_kind,omitempty"`
      HolderVersion string `json:"holder_version,omitempty"`
      HolderPID     int64  `json:"holder_pid,omitempty"`
      ExpiresAt     int64  `json:"expires_at"`
      LastTickAt    int64  `json:"last_tick_at"`
      Self          bool   `json:"self"`
      IntervalSeconds int  `json:"interval_seconds"`
  }
  ```
  as `Status.Maintenance`. Holder fields are empty when the recorded holder ranks unstamped by the holder_owner rule (reported as kind `unknown`).
- [ ] **Step 1: Tests:** `TestStatusReportMaintenance` (holder fields, Self true for the holder, false for another bus); `TestStatusCLIPrintsMaintenance` expecting a line `maintenance: mcp 1.23.0 pid <n>, last tick HH:MM:SS, lease until HH:MM:SS`, and `maintenance: none (lease expired)` when expired.
- [ ] **Step 2:** fail. **Step 3:** implement. **Step 4:** pass.
- [ ] **Step 5: Commit** `feat(status): report the maintenance holder`.

### Task 4: Declare process identity; TUI tick eligibility and SIGHUP; ADR

**Files:**
- Modify: `internal/mcpserver/server.go` (`SetLeaseIdentity(bus.LeaseKindMCP, Version)` after Open; `StartBackgroundLoops` gains `tick bool`), `internal/tui/client.go` (`SetLeaseIdentity(bus.LeaseKindTUI, mcpserver.Version)`; `tick := !b.EmbeddingKeyMissing()`; store `c.ticking`), `internal/tui/tui.go` (SIGHUP → `p.Quit()` so `c.close()` runs)
- Create: `docs/adr/0034-maintenance-lease-rank.md` (human decision by Eric 2026-11-28/29: Approach A, TUI priority, TUI-without-key does not tick; my calls: holder_owner rule, SIGHUP, unstamped lowest)
- Test: `internal/mcpserver/server_test.go`, `internal/tui/client_test.go` (or nearest)

**Interfaces:**
- Consumes: Task 2 `SetLeaseIdentity`, `EmbeddingKeyMissing`.
- Produces: `func StartBackgroundLoops(ctx, b, cfg, log, heartbeatEvery time.Duration, tick bool) *sync.WaitGroup`; `client.ticking bool` for the health page.
- [ ] **Step 1: Tests:** `TestBackgroundLoopsNoTickDoesNotTakeLease` (tick=false, lease stays free after several intervals of a short test config); `TestTUIClientWithoutKeyDoesNotTick` (endpoint set, env unset, no key file → `ticking == false`); `TestTUIClientWithoutEndpointTicks`. SIGHUP: extract `func watchHangup(quit func()) (stop func())` in tui.go and test that sending SIGHUP to self calls quit (unix build tag; Windows stub no-op).
- [ ] **Step 2:** fail. **Step 3:** implement; update the two existing `StartBackgroundLoops` test call sites to pass `true`. **Step 4:** pass.
- [ ] **Step 5: Commit** `feat: processes declare lease rank; TUI without an embedding key does not tick` (ADR in the same commit).

### Task 5: TUI status bar summary and health page maintenance section

**Files:**
- Create: `internal/tui/problems.go`, `internal/tui/problems_test.go`
- Modify: `internal/tui/view.go:1038-1060` (`renderStatusBar`), `internal/tui/health.go` (maintenance section, ▲ markers), `internal/tui/model.go` (track backlog history, start time, last refresh time)

**Interfaces:**
- Consumes: `Status.Maintenance` (Task 3), `client.ticking` (Task 4).
- Produces: `func (m Model) problems(now time.Time) []problem` where `type problem struct{ name, detail string }`, names exactly the Global Constraints list, in that order.

- [ ] **Step 1: Tests** (use the model test helpers and an injected clock):
  - `TestProblemsNone` → empty; status bar contains `● ok`.
  - `TestProblemsEmbeddingFailing` (EmbeddingError set) → `embedding`; bar `▲ embedding failing · h for health`.
  - `TestProblemsBacklogDraining` (backlog 10 → 5 within 5 min) → none; `TestProblemsBacklogStuck` (backlog 10 unchanged for 5 min+) → `backlog`.
  - `TestProblemsMaintenanceExpired` → `maintenance`; `TestProblemsMaintenanceGraceAfterStart` (expired, TUI started < 1 interval ago) → none; `TestProblemsMaintenanceGraceAfterWake` (refresh gap > 2 intervals) → none for one interval.
  - `TestProblemsSeveral` → bar `▲ 2 problems: embedding, notice · h for health`.
  - `TestStatusBarHintOrderFixed`: normal-mode bar contains `h health`, `? help`, `/ search`, `q quit` in that order regardless of problems.
  - `TestStatusBarNarrowStaysOneRow` (width 40, three problems): one row.
  - `TestHealthShowsMaintenance`: lines include holder kind, version, pid, `this TUI` when Self, and `not ticking: embedding key missing` when `ticking == false`; an active problem's line carries `▲`.
- [ ] **Step 2:** fail. **Step 3:** implement; remove db/embed/backlog figures from the bar (they stay on the health page). Update existing view golden tests the change breaks (inspect each diff; only status bar rows may change). **Step 4:** `make test` passes.
- [ ] **Step 5: Commit** `feat(tui): status bar shows a health summary; health page shows the maintenance holder`.

### Task 6: Docs and done gate

**Files:** `docs/` pages describing the status bar, health page, lease or `agentbus status` output (find with `rg -n 'backlog|status bar|maintenance lease' docs README.md`); `release/` notes are not touched.

- [ ] **Step 1:** update those docs to match; check every claim against the code.
- [ ] **Step 2:** `make verify` passes; show the output.
- [ ] **Step 3: Commit** `docs: maintenance lease rank and TUI health summary`.
