# Workflow Fixes (#109) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Make create-and-claim, completion results, send subjects, an enforced tag list, last-call times and a stalled-on-human status the default behavior of agentbus, so a lead agent stops chasing other agents.

**Architecture:** The bus (`internal/bus`) gains storage and pure rules (a `last_call` column, a task `result`, prompt-status set and clear). Everything that rejects agent input (empty subject, missing result, unknown tag) lives in the MCP tool handlers (`internal/mcpserver`), so the agentbus TUI and other bus callers are unchanged. One MCP middleware stamps `last_call` and clears the auto status on every tool call; a new Claude Code Notification hook sets that status.

**Tech Stack:** Go, `modernc.org/sqlite`, `github.com/modelcontextprotocol/go-sdk/mcp`, Bubble Tea (agentbus TUI).

**Spec:** `docs/superpowers/specs/2026-12-20-workflow-fixes-109-design.md`. Its Decisions section is human-made and frozen.

## Global Constraints

- Work lands directly on `main`. Each task commits only its own files, by path (never `git add -A`). Every commit message ends with:
  `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>` and `Claude-Session: https://claude.ai/code/session_011fnCFsLQbaEkioknwNvkEa`.
- Done gate for every task: `make verify` passes, and its output is shown, before the commit.
- The "required" checks (subject on send, result on completion) and the tag check are in the MCP tool path, never in `bus.Send` or `bus.TaskUpdate`: the agentbus TUI composer and its complete key must keep working with no subject and no result. Only the "required" checks live in MCP; field rules that hold for every caller (result is one line, allowed only on a completed task, cleared on reopen) live in the bus. Field rules that hold for every caller (result is one line, allowed only on a completed task, cleared on reopen) live in the bus.
- New config keys are exactly `tags` and `tag_enforcement` (`warn` | `reject`, default `warn`). No other option, flag or config key.
- `minCompatibleSchema` stays 18. Schema 19 only adds a column that schema 18 processes ignore, so no upgrade drain is triggered.
- No fuzzy tag matching, no file watching, no cache or ticker for `last_call`, nothing for harnesses other than Claude Code in section 6.
- Tests: a rejection gets a test only where it is the feature itself or where accepting the input would lose data; other rejections fail closed untested. Test code stays under 1.5 times the product code of each package's change.
- Agent-facing text (tool descriptions, protocol, skill) must keep passing `TestAgentFacingTextHasNoBannedPhrases`. Say "agentbus TUI", never bare "TUI", in new text. American English.
- Tests that pin agent-facing text or install output (`internal/cli/cli_test.go`, `agent_text_test.go`, `TestInstallGolden`) are updated to the new text in the task that changes it; regenerate golden files with `go test ./internal/cli -run TestInstallGolden -update-golden` and read the diff.

## Review Focus

1. A schema 18 process still running after another process migrated the file to 19: its session INSERT and heartbeat UPDATE (which name no `last_call`) must keep working, and the floor must stay 18. Pinned in Task 1.
2. A completed task that has no result (completed before this change, or from the agentbus TUI) edited through `task_update` without `status`: accepted, no result demanded. Pinned in Task 3.
3. A send whose tag differs from an allowed tag only by case (`Kind:Gotcha`): allowed, because tags are normalized before the check. Pinned in Task 6.
4. `status_history_count: 1`: writing the auto status prunes the prior revision, so the clear must write `idle` / `no status set` rather than fail or leave `needs-human` in place. Pinned in Task 7.
5. A Stop hook run with `stop_hook_active: true` (a turn already continued by a wake): the auto status must still be cleared. Pinned in Task 7.

## Builder calls (defaults chosen while planning)

- The default tag list is the 35 concrete tags in `internal/cli/skills/using-agentbus/references/tag-vocabulary.md`. A test ties the two together.
- `last_call` appears in the agentbus TUI's health pane session lines (the list fed by the same `liveSessions` query as `discover`).
- `register` stamps the new row's `last_call` itself (it carries no `as` for the middleware).
- The MCP `task_update` handler requires `result` on every call that passes `status: completed`, including one on an already completed task.
- `result` is trimmed and validated with the existing `validStatusLine` (one line, 1-200 characters).
- Clearing the auto status restores the prior revision's `problem` along with its tag and text.
- The Stop hook clears before its `stop_hook_active` return, so it opens the bus on a continuing stop too.
- Config `tags` entries must be valid as written (lowercase). `InitOptions.ConfigPath` "" means the default location, the same convention as `UninstallOptions.ConfigPath`; the `internal/cli` tests always point it at a temp file.
- `claim: true` with an open blocker fails with code `validation`.

---

### Task 1: `last_call` column, stamp on every tool call, shown in discover and the agentbus TUI

**Files:**
- Modify: `internal/bus/schema.go`, `internal/bus/migrate.go`, `internal/bus/sessions.go`, `internal/bus/admin.go`, `internal/mcpserver/server.go`, `internal/tui/health.go`, `internal/cli/skills/using-agentbus/SKILL.md`
- Test: `internal/bus/migrate_test.go`, `internal/bus/lastcall_test.go` (new), `internal/mcpserver/lastcall_test.go` (new), `internal/mcpserver/park_test.go`, `internal/tui/health_test.go`; literal-version fixes in `internal/bus/floorguard_test.go`, `internal/bus/bus_test.go`, `internal/cli/upgrade_test.go`

**Interfaces:**
- Produces: `func (b *Bus) NoteCall(as string) error`; `Session.LastCall int64` (`json:"last_call,omitempty"`); `func onToolCall(b *bus.Bus, log *slog.Logger) mcp.Middleware` (renamed from `unparkOnToolCall`; Task 7 adds to it).

- [ ] **Step 1: Write the failing tests**

`internal/bus/migrate_test.go`: add `shapeV18(t, stmts...) config.Config` beside `shapeV17` (fresh database, `ALTER TABLE sessions DROP COLUMN last_call`, stmts, `PRAGMA user_version = 18`, close) and:

```go
func TestMigrate18To19AddsLastCall(t *testing.T) {
	cfg := shapeV18(t, "INSERT INTO sessions(sender,context,owner,heartbeat,registered_at) VALUES('Old','c','o',5,5)")
	for pass := 1; pass <= 2; pass++ { // second run is a no-op
		b := reopenQuiet(t, cfg)
		// user_version == 19; meta min_compatible_schema == 18
		// SELECT last_call FROM sessions WHERE sender='Old' == 0
		// Review Focus 1: a schema 18 writer still works
		// mustExec: INSERT OR REPLACE INTO sessions(sender,context,owner,heartbeat,registered_at) VALUES('Old18','c','o',5,5)
		// mustExec: UPDATE sessions SET heartbeat=6 WHERE owner='o'
		_ = b.Close()
	}
}
```

`internal/bus/lastcall_test.go`:

```go
func TestNoteCallThirtySecondGranularity(t *testing.T) {
	// b.Now fixed at t0; Register("Sam"); NoteCall("Sam") -> Discover entry for Sam has LastCall == t0
	// Now = t0+10s; NoteCall -> LastCall still t0
	// Now = t0+31s; NoteCall -> LastCall == t0+31s
}
```

`internal/mcpserver/lastcall_test.go`:

```go
func TestToolCallsStampLastCall(t *testing.T) {
	// testPair: cs registers Sam, peer registers Kim.
	// Kim's discover: Sam's entry has last_call > 0 (register stamped it).
	// cs registers subagent {name:"impl", parent:"Sam"}, then calls list_channels as "Sam/impl":
	// Kim's discover: "Sam/impl" has last_call > 0.
	// Set Sam's last_call to 1 through a raw sqlite connection (as the tests around leaseOwner open one),
	// call receive as Sam: Kim's discover shows Sam's last_call > 1.
}
```

`internal/tui/health_test.go`:

```go
func TestHealthLinesShowLastCall(t *testing.T) {
	// Register Sam on f.ab: health body has "Sam" line without "last call".
	// f.ab.NoteCall("Sam"); f.run(f.m.statusCmd()): the Sam line contains "last call 0m".
}
```

- [ ] **Step 2: Run them and confirm they fail**

Run: `go test ./internal/bus ./internal/mcpserver ./internal/tui -run 'TestMigrate18To19AddsLastCall|TestNoteCall|TestToolCallsStampLastCall|TestHealthLinesShowLastCall'`
Expected: build failure (`NoteCall`, `LastCall`, `shapeV18` undefined).

- [ ] **Step 3: Schema 19**

`schema.go`: `schemaVersion = 19`; add `last_call INTEGER NOT NULL DEFAULT 0` to the `sessions` DDL; leave `minCompatibleSchema = 18` and say why in its comment. `migrate.go`: `18: addSessionLastCall`, written like `addSessionHarnessProcess` (check `pragma_table_info('sessions')`, then `ALTER TABLE sessions ADD COLUMN last_call INTEGER NOT NULL DEFAULT 0`). Extend the `migrations` doc comment: schema 19 is additive and keeps the floor.

- [ ] **Step 4: Fix tests that pin the current version as a literal**

Run `rg -n '\b18\b' internal/bus/floorguard_test.go internal/bus/migrate_test.go internal/bus/bus_test.go internal/cli/upgrade_test.go`. A `user_version` expectation of 18 becomes 19 (use `schemaVersion` inside package `bus`); a fixture that sets `user_version` to 18 to mean "already current" (for example `setFloorState(t, db, 18, 17)`) becomes 19; every floor (`min_compatible_schema`) value stays 18.

- [ ] **Step 5: `NoteCall` and `Session.LastCall`**

`sessions.go`: `func (b *Bus) NoteCall(as string) error` runs one statement, `UPDATE sessions SET last_call=? WHERE sender=? AND last_call < ?` with `now, as, now-30000` (`now` from `b.nowMs()`; the middleware calls it only for an `as` that `b.Owns`), and writes nothing while `b.errRestartRequired()` is non-nil. Comment it `shortcut: 30s granularity, upgrade if last seen needs to be exact`. `admin.go` `liveSessions`: select and scan `last_call` into `Session.LastCall`.

- [ ] **Step 6: Middleware and register**

`server.go`: rename `unparkOnToolCall` to `onToolCall` (and its use in `park_test.go`). For every `tools/call` whose arguments carry a non-empty `as` that `b.Owns`: call `b.WithContext(ctx).NoteCall(as)` (every tool, `receive` and subagent names included; an error goes to `b.WarnLimited` and never fails the call), then the existing unpark, still limited to tools other than `receive` and to top-level names. In the `register` handler, call `b.NoteCall(reg.Sender)` after `RegisterSession` succeeds. Update the middleware's doc comment to describe both jobs.

- [ ] **Step 7: Show it**

`health.go`: on each agent session line, when `s.LastCall > 0`, append ` · last call <bus.ShortAge(now - LastCall)>` inside the dim text. `server.go` `discover` description: `Agentbus: list live registered identities with their repository context, latest status and last_call: the unix-ms time of the identity's last agentbus tool call, accurate to about 30 seconds and absent until its first call. A live identity with an old last_call is running but not calling agentbus.` `SKILL.md` Status section (where `discover` and `others` are described): one sentence saying the same about `last_call`.

- [ ] **Step 8: Run the tests, then the gate**

Run: `go test ./internal/bus ./internal/mcpserver ./internal/tui ./internal/cli` then `make verify`. Expected: PASS, gate green.

- [ ] **Step 9: Commit**

```bash
git add internal/bus/schema.go internal/bus/migrate.go internal/bus/sessions.go internal/bus/admin.go internal/bus/migrate_test.go internal/bus/lastcall_test.go internal/bus/floorguard_test.go internal/bus/bus_test.go internal/cli/upgrade_test.go internal/mcpserver/server.go internal/mcpserver/park_test.go internal/mcpserver/lastcall_test.go internal/tui/health.go internal/tui/health_test.go internal/cli/skills/using-agentbus/SKILL.md
git commit -m "feat: last_call on sessions, stamped by every MCP tool call (#109)"
```

(Stage only the files that changed; the same applies to every commit step below.)

---

### Task 2: `task_create` with `claim`

**Files:**
- Modify: `internal/bus/tasks.go`, `internal/mcpserver/server.go`, `internal/cli/skills/using-agentbus/SKILL.md`
- Test: `internal/bus/tasks_test.go`, `internal/mcpserver/server_test.go`

**Interfaces:**
- Produces: `TaskCreateInput.Claim bool` (`json:"claim,omitempty"`, jsonschema: `true creates the task already claimed by you: owner you, status in_progress; refused when blocked_by names an open task`).

- [ ] **Step 1: Write the failing tests**

```go
func TestTaskCreateClaim(t *testing.T) {
	// TaskCreate(sam, {Channel: "tasks/w", Subject: "Do it", Claim: true, IdempotencyKey: "k"})
	// -> Status == "in_progress", Owner == sam, LeasedUntil == 0
	// same call again -> same ID; TaskList has exactly one task
}

func TestTaskCreateClaimWithOpenBlocker(t *testing.T) {
	// blocker := TaskCreate(pending)
	// TaskCreate({Claim: true, BlockedBy: [blocker.ID]}) -> *Error code "validation"; TaskList still has 1 task
	// complete blocker; the same create now succeeds with Status "in_progress"
}
```

`server_test.go`: `TestTaskCreateClaimTool`: `task_create` with `"claim": true` returns `status == "in_progress"` and `owner == "Sam"`.

- [ ] **Step 2: Run them and confirm they fail**

Run: `go test ./internal/bus ./internal/mcpserver -run 'TestTaskCreateClaim'`. Expected: build failure (`Claim` undefined).

- [ ] **Step 3: Implement in `TaskCreate`**

With `in.Claim`, build the task with `Status: "in_progress", Owner: as`. Inside the write transaction, right after `validateTaskLinks`, refuse when `openBlockers(ts, t.BlockedBy)` is non-empty: `errf("validation", false, "claim: task is blocked by %v", open)`. No lease. The receipt path is unchanged (`Claim` is part of the fingerprinted input).

- [ ] **Step 4: Text**

`task_create` description: replace `New tasks are pending and unowned.` with `New tasks are pending and unowned; claim=true creates the task owned by you and in_progress in the same step (no lease; set one with task_claim) and is refused when blocked_by names an open task. A retry with the same idempotency_key returns the first result.` `SKILL.md` Lifecycle step 2: add `For work you are starting now, task_create with claim: true creates and claims it in one call.`

- [ ] **Step 5: Run the tests, then the gate**

Run: `go test ./internal/bus ./internal/mcpserver ./internal/cli` then `make verify`. Expected: PASS.

- [ ] **Step 6: Commit**

```bash
git add internal/bus/tasks.go internal/bus/tasks_test.go internal/mcpserver/server.go internal/mcpserver/server_test.go internal/cli/skills/using-agentbus/SKILL.md
git commit -m "feat: task_create claim creates and claims in one step (#109)"
```

---

### Task 3: Completion `result`

**Files:**
- Modify: `internal/bus/tasks.go`, `internal/bus/tasks_update.go`, `internal/mcpserver/server.go`, `internal/tui/tasks.go`, `internal/cli/skills/using-agentbus/SKILL.md`, `internal/cli/skills/using-agentbus/references/task-example.md`
- Test: `internal/bus/tasks_update_test.go`, `internal/mcpserver/server_test.go`, `internal/tui/tasks_test.go`

**Interfaces:**
- Produces: `Result string` (`json:"result,omitempty"`) on `Task`, `taskDoc`, `TaskSummary` and `TaskPatch`. `TaskPatch.Result` jsonschema: `one line, 1-200 characters, saying what the task produced; required with status completed, refused on a task that is not completed`.

- [ ] **Step 1: Write the failing tests**

```go
func TestTaskResultLifecycle(t *testing.T) { // bus
	// claim, then TaskUpdate{Status: completed, Result: "  merged as 4f2c1ab  "} -> Task.Result == "merged as 4f2c1ab"
	// TaskGet and TaskList summary both carry that result
	// TaskUpdate{Result: "corrected"} on the completed task -> Result == "corrected"
	// TaskUpdate{Status: pending} -> Result == ""            (reopen clears)
	// TaskUpdate{Status: completed} with no Result -> succeeds, Result == ""   (the bus does not require it)
}

func TestTaskUpdateToolRequiresResult(t *testing.T) { // mcpserver
	// task_update {status: "completed"} -> IsError, code "validation", message "result is required when completing a task"
	// same with force: true -> same error
	// task_update {status: "completed", result: "done: merged"} -> ok, task.result == "done: merged"
	// Review Focus 2: complete a second task through bus.TaskUpdate without a result (as the agentbus TUI does),
	//   then task_update {description: "more"} on it through MCP -> ok
}

func TestTaskBlockShowsResult(t *testing.T) { // tui
	// a completed task whose only detail is a result: its summary has HasDetails, and the expanded block contains "result: merged as 4f2c1ab"
}
```

- [ ] **Step 2: Run them and confirm they fail**

Run: `go test ./internal/bus ./internal/mcpserver ./internal/tui -run 'TestTaskResult|TestTaskUpdateToolRequiresResult|TestTaskBlockShowsResult'`. Expected: build failure (`Result` undefined).

- [ ] **Step 3: Bus rules**

Carry `Result` through `taskContent`, `loadTasks` and the `TaskList` summary; `HasDetails` also true when `Result != ""`. In `applyPatch`: rule 1 (delete combined with other changes) counts `p.Result != ""`; after the status is settled, a non-empty `p.Result` on a task whose patched status is not `completed` is `validation: result is only for a completed task`, otherwise it is trimmed, checked with `validStatusLine("result", s, 1)` and stored; whenever the patched status is not `completed`, `patched.Result = ""`.

- [ ] **Step 4: MCP check and text**

`task_update` handler, before `bv.TaskUpdate`: when `in.Status` is `completed` and `strings.TrimSpace(in.Result) == ""`, return `&bus.Error{Code: "validation", Message: "result is required when completing a task"}`. Append to the `task_update` description: `status completed requires result: one line, 1-200 characters, saying what the task produced (what changed and where it landed). result is refused on a task that is not completed and is cleared when a completed task is reopened; task_list and task_get show it.` `SKILL.md` Lifecycle step 3: completing takes `status: completed` and a required `result`, with one example (`result: "merged as 4f2c1ab; make verify green"`). `task-example.md`: add `result=...` to its `status=completed` line.

- [ ] **Step 5: agentbus TUI**

`renderTaskBlock`: after the description, add a `result: <text>` line when `detail.Result != ""`. Update the comments that list what `HasDetails` covers.

- [ ] **Step 6: Run the tests, then the gate**

Existing MCP tests that complete a task through `task_update` gain a `result`. Run: `go test ./internal/bus ./internal/mcpserver ./internal/tui ./internal/cli` then `make verify`. Expected: PASS.

- [ ] **Step 7: Commit**

```bash
git add internal/bus/tasks.go internal/bus/tasks_update.go internal/bus/tasks_update_test.go internal/mcpserver/server.go internal/mcpserver/server_test.go internal/tui/tasks.go internal/tui/tasks_test.go internal/cli/skills/using-agentbus/SKILL.md internal/cli/skills/using-agentbus/references/task-example.md
git commit -m "feat: completing a task through MCP requires a result (#109)"
```

---

### Task 4: Subject required on MCP send

**Files:**
- Modify: `internal/bus/messages.go`, `internal/mcpserver/server.go`, `internal/cli/identity.go`, `internal/cli/skills/using-agentbus/SKILL.md`, `docs/adr/0010-message-subjects.md`
- Test: `internal/mcpserver/server_test.go` plus every existing MCP test that sends without a subject; `internal/cli/cli_test.go` (pinned protocol text)

**Interfaces:**
- Produces: `SendInput.Subject` tagged `json:"subject"` (no `omitempty`), so the generated tool schema lists `subject` as required.

- [ ] **Step 1: Write the failing test**

```go
func TestSendRequiresSubject(t *testing.T) {
	// on "general":
	//   send {subject: "   ", content: "x"} -> IsError; envelope code "validation", message "subject is required"
	//   send {subject: "Title", content: "x"} -> ok
	// history of "general" holds exactly one message
}
```

- [ ] **Step 2: Run it and confirm it fails**

Run: `go test ./internal/mcpserver -run TestSendRequiresSubject`. Expected: FAIL (the sends succeed).

- [ ] **Step 3: Implement**

`messages.go`: `Subject string` tagged `json:"subject" jsonschema:"required one-line summary (1-200 characters) shown as the message's title and matched by search"`. `send` handler, first thing: `strings.TrimSpace(in.Subject) == ""` returns `&bus.Error{Code: "validation", Message: "subject is required"}`. `bus.Send` is not changed.

- [ ] **Step 4: Fix the existing MCP sends**

Run `go test ./internal/...`; every failure reading `subject is required` (or a schema error naming `subject`) is an existing MCP-path `send` without a subject (about 45 call sites, all under `internal/mcpserver`). Add `"subject": "s"` to each. A test that needs a subject-less message sends it with `bus.Send` instead.

- [ ] **Step 5: Text that changes from optional to required**

- `send` description: replace the sentence starting `subject is an optional one-line summary` with `subject is required: a one-line summary (at most 200 characters) shown as the message's title and matched by search; a send without one fails.`
- `identity.go` protocol rule: `- Give every send a subject: a one-line summary of the message. The agentbus TUI shows it as the message's title, and search matches it. A send without a subject fails.`
- `SKILL.md` Subjects: `send` rejects a message without a subject (`validation: subject is required`); messages from before this rule, and ones the human sends from the agentbus TUI, may have none and are shown by their first line.
- `docs/adr/0010-message-subjects.md`: append `## Amendment 2026-12-20 (human decision, Eric)`: decision 2 is amended, the MCP send tool rejects an empty subject; the bus still stores a message without one, so the agentbus TUI composer (decision 6), task documents and coordinator messages are unchanged; see spec `2026-12-20-workflow-fixes-109-design.md` section 3 (#109).

- [ ] **Step 6: Run the tests, then the gate**

Run: `go test ./internal/...` then `make verify`. Expected: PASS.

- [ ] **Step 7: Commit**

```bash
git add <each changed internal/mcpserver file by path> internal/bus/messages.go internal/cli/identity.go internal/cli/cli_test.go internal/cli/skills/using-agentbus/SKILL.md docs/adr/0010-message-subjects.md
git commit -m "feat: the MCP send tool requires a subject (#109, amends ADR 0010)"
```

(List every changed internal/mcpserver file by path, never the directory; confirm with `git status --short` that nothing unrelated is staged. Size-budget reason for the commit message: the test churn updates existing sends that had no subject.)

---

### Task 5: `tags` and `tag_enforcement` in the user config, seeded by install

**Files:**
- Create: `internal/config/tags.go`
- Modify: `internal/config/config.go`, `internal/bus/tags.go`, `internal/cli/init.go`, `docs/install.md`, `docs/configuration-proposal.md`, `internal/cli/testdata/install_golden/*` (regenerated)
- Test: `internal/config/config_test.go`, `internal/cli/agent_text_test.go`; test setup in `internal/cli/init_test.go` and `internal/cli/main_test.go`

**Interfaces:**
- Produces:
  - `const config.MaxTagLen = 32`; `func config.ValidTag(t string) bool` (the rule moved from `bus/tags.go`; `bus.validTag` and `bus.maxTagLen` now delegate to it)
  - `func config.DefaultTags() []string` (the 35 tags, in the vocabulary file's order)
  - `Config.Tags []string` (`json:"tags"`), `Config.TagEnforcement string` (`json:"tag_enforcement"`)
  - `func config.ResolvePath(path string) (string, error)` (the `path`, else `AGENTBUS_CONFIG`, else `DefaultPath()` logic taken out of `Load`, which now calls it)
  - `func config.SeedTags(path string, write bool) (added []string, err error)`
  - `InitOptions.ConfigPath string` (the user config file; "" means the default location, resolved inside `Install`)

- [ ] **Step 1: Write the failing tests**

```go
func TestTagsDefaultAndOverride(t *testing.T) { // config
	// no file: len(c.Tags) == 35, contains "kind:gotcha" and "area:macos"; c.TagEnforcement == "warn"
	// {"tags":["x","env:prod"],"tag_enforcement":"reject"} -> exactly ["x","env:prod"], "reject"
	// {"tags":[]} -> len(c.Tags) == 0 (present replaces the default wholesale)
}

func TestSeedTags(t *testing.T) { // config
	// missing file: added == ["tags","tag_enforcement"]; the file holds exactly those two keys; Load succeeds
	// file {"log_level":"debug"} mode 0600: both keys added, log_level kept, mode still 0600
	// file {"tags":["mine"]}: added == ["tag_enforcement"]; tags still ["mine"]
	// second run: added is empty and the file's bytes are unchanged
	// write=false on a missing file: added lists both keys, no file is created
}

func TestDefaultTagsMatchVocabularyFile(t *testing.T) { // cli/agent_text_test.go
	// every backticked tag from the "- Activity" line up to (not including) the "- Repository" line, continuation lines included (area:dependency, area:gh, area:macos sit on them)
	// of references/tag-vocabulary.md, as a set, equals config.DefaultTags() as a set
}
```

- [ ] **Step 2: Run them and confirm they fail**

Run: `go test ./internal/config ./internal/cli -run 'TestTagsDefault|TestSeedTags|TestDefaultTagsMatch'`. Expected: build failure.

- [ ] **Step 3: Tag rule and default list**

`internal/config/tags.go`: `MaxTagLen`, `ValidTag` (length at most 32 and `^[a-z0-9-]+(:[a-z0-9-]+)?$`), `DefaultTags`. `bus/tags.go`: delete `tagRe`; `maxTagLen = config.MaxTagLen`; `validTag` returns `config.ValidTag(t)`.

- [ ] **Step 4: Config keys**

`Default()` sets `Tags: DefaultTags()` and `TagEnforcement: "warn"`. `validate()`: each entry must pass `ValidTag`, else `tags: %q is not a valid tag (1-32 characters of a-z, 0-9 and -, with at most one : between other characters)`; `tag_enforcement` must be `warn` or `reject`, else `tag_enforcement must be one of warn, reject, got %q`.

- [ ] **Step 5: `SeedTags`**

Take the read-modify-write body out of `SaveTUIRailWidth` into one unexported helper (read the file into `map[string]json.RawMessage`, apply an edit function that reports whether anything changed, write to a temp file in the same directory, keep the mode, rename), and have both `SaveTUIRailWidth` and `SeedTags` call it. `SeedTags` adds `tags` (`DefaultTags()`) and `tag_enforcement` (`"warn"`) only when the key is absent, returns the keys it added, writes nothing when it added none or when `write` is false, and creates a missing file (and its directory) holding only those keys. A file that is not a JSON object is an error naming the path.

State: a second run changes nothing; overlapping installs both write the same keys and the last rename wins; a failed write leaves the original file because only the temp file was touched.

- [ ] **Step 6: Install**

`init.go` `global()`: first resolve the path with `config.ResolvePath(in.ConfigPath)`, call `config.SeedTags(path, !in.DryRun)` and say one line (`added tags, tag_enforcement to <path>`, `would add ... to <path>` under dry run, or `<path> already has tags and tag_enforcement`); an error from either fails the install. It runs whether or not a harness is detected. `main.go` is not changed.

Test guard, so no `internal/cli` test can touch the real config: `initOpts` (`init_test.go`) sets `ConfigPath: filepath.Join(home, ".config", "agentbus", "config.json")` (under the test's home, which the golden test already rewrites to `~`), and `TestMain` (`main_test.go`) sets `AGENTBUS_CONFIG` to a file in a temp directory before `m.Run()` as a backstop for any test that builds its own options. Regenerate the install golden files and read the diff: every scenario gains the seed line and the config file, nothing else.

- [ ] **Step 7: Docs**

`docs/install.md` (configuration keys section, near `status_history_count`) and `docs/configuration-proposal.md` (settings table): `tags` (default: the core vocabulary; present replaces it wholesale; an invalid entry fails config load) and `tag_enforcement` (`warn` default, `reject`); `agentbus install` writes both when absent and never overwrites an existing `tags`; a process reads them once at start, so a session sees an edit after it reconnects; an agentbus older than the release that adds these keys refuses a config that has them.

- [ ] **Step 8: Run the tests, then the gate**

Run: `go test ./internal/config ./internal/bus ./internal/cli ./internal/tui` then `make verify`. Expected: PASS (a test that prints the whole default config may need its expectation extended).

- [ ] **Step 9: Commit**

```bash
git add internal/config/tags.go internal/config/config.go internal/config/config_test.go internal/bus/tags.go internal/cli/init.go internal/cli/init_test.go internal/cli/main_test.go internal/cli/agent_text_test.go internal/cli/testdata/install_golden docs/install.md docs/configuration-proposal.md
git commit -m "feat: allowed tag list and tag_enforcement in the user config (#109)"
```

---

### Task 6: Unknown tags on MCP send, `allowed_tags` from register

**Files:**
- Create: `internal/mcpserver/tags.go`
- Modify: `internal/mcpserver/server.go`, `internal/mcpserver/project.go`, `internal/bus/sessions.go`, `internal/repoconfig/repoconfig.go` (comment only), `internal/cli/identity.go`, `internal/cli/skills/using-agentbus/SKILL.md`, `internal/cli/skills/using-agentbus/references/tag-vocabulary.md`
- Test: `internal/mcpserver/tags_test.go` (new)

**Interfaces:**
- Consumes: `cfg.Tags`, `cfg.TagEnforcement` (Task 5).
- Produces:
  - `type unknownTag struct { Tag string \`json:"tag"\`; Suggest string \`json:"suggest,omitempty"\` }`
  - `func unknownTags(tags, allowed []string) []unknownTag` (a tag is known when it is in `allowed` or starts with `repo:`)
  - `func suggestTag(tag string, allowed []string) string`
  - `func (p *projectDirs) setTags(as string, tags []string)` and `func (p *projectDirs) tags(as string) []string`
  - `Registration.AllowedTags []string` (`json:"allowed_tags,omitempty"`)

- [ ] **Step 1: Write the failing tests**

```go
func TestSuggestTag(t *testing.T) {
	allowed := []string{"failed", "kind:gotcha", "env:prod"}
	// "gotcha" -> "kind:gotcha"   (a listed tag whose part after ":" equals the unknown tag)
	// "status:failed" -> "failed" (a listed bare tag equal to the unknown tag's part after ":")
	// "type:gotcha" -> ""; "zzz" -> ""
}

func TestSendUnknownTagWarns(t *testing.T) {
	// repo file tags: ["repo:tmi","team-x"]; default config (warn); register Sam and subagent Sam/impl
	// send tags ["gotcha","Kind:Howto","team-x","repo:other"] -> ok; unknown_tags == [{"tag":"gotcha","suggest":"kind:gotcha"}]
	//   (Review Focus 3: "Kind:Howto" is normalized, so it is allowed)
	// send tags ["env:prod"] -> ok; result has no unknown_tags key
	// send as "Sam/impl" with tags ["team-x"] -> no unknown_tags (the parent's repo tags apply)
}

func TestSendUnknownTagRejects(t *testing.T) {
	// cfg.TagEnforcement = "reject"; send tags ["gotcha","zzz"] -> IsError, code "validation",
	//   message contains `"gotcha"` and `"kind:gotcha"`; history of the channel is empty
}

func TestRegisterReturnsAllowedTags(t *testing.T) {
	// reg["allowed_tags"] has len(config.Default().Tags) entries; reg["repo_tags"] == ["repo:tmi","team-x"]
}
```

- [ ] **Step 2: Run them and confirm they fail**

Run: `go test ./internal/mcpserver -run 'TestSuggestTag|TestSendUnknownTag|TestRegisterReturnsAllowedTags'`. Expected: build failure.

- [ ] **Step 3: `tags.go`**

`suggestTag` returns the first entry of `allowed` matching either rule in the test, else `""`; no other matching. `unknownTags` keeps the order of `tags`.

- [ ] **Step 4: Register**

The `register` handler sets `reg.AllowedTags = cfg.Tags` and, for a top-level register, `dirs.setTags(reg.Sender, reg.RepoTags)` after `applyPersistent`. `projectDirs.tags(as)` looks up the top-level name (the part of `as` before the first `/`), so a subagent uses its parent's.

- [ ] **Step 5: Send**

After the subject check: `tags, err := bus.NormalizeTags(in.Tags)` (return the error), then `unknown := unknownTags(tags, <cfg.Tags followed by dirs.tags(in.As)>)`. With `cfg.TagEnforcement == "reject"` and any unknown tag, return a validation error for the first one: `tag "gotcha" is not an allowed tag; use "kind:gotcha"`, or without a suggestion `tag "zzz" is not an allowed tag; see allowed_tags and repo_tags in register's result`. Otherwise send, and return the `bus.SendResult` fields plus `unknown_tags` (omitted when empty). `edit_memory`, subscriptions and search filters are not checked.

- [ ] **Step 6: Text**

- `send` description: replace `Reuse the using-agentbus vocabulary and register's repo_tags before inventing a tag.` with `Use tags from register's allowed_tags and repo_tags (repo:<name> is always allowed); any other tag comes back in unknown_tags with a suggested replacement, or fails the send when the machine sets tag_enforcement to reject.`
- `register` description: add `Also returns the machine's allowed tag list (tags in the agentbus config) in allowed_tags.`; change `use repo_tags and the using-agentbus vocabulary before inventing a tag` to `use allowed_tags and repo_tags`.
- `Registration.RepoTags` and `repoconfig.File.Tags` comments: drop `send does not enforce them`; they are additions to the allowed list.
- `identity.go` protocol tag rule: its last two sentences become `Use tags from register's allowed_tags and repo_tags; send reports or rejects any other. With tags carrying the category, keep the body to the facts.`
- `SKILL.md` Vocabulary and `tag-vocabulary.md` opening paragraph: the authoritative list is `tags` in the machine's agentbus config, returned by `register` as `allowed_tags` with the repository's additions in `repo_tags`; this file explains the default list; `send` reports a tag outside both in `unknown_tags` (or rejects it under `tag_enforcement: reject`).

- [ ] **Step 7: Run the tests, then the gate**

Run: `go test ./internal/mcpserver ./internal/cli ./internal/bus ./internal/repoconfig` then `make verify`. Expected: PASS.

- [ ] **Step 8: Commit**

```bash
git add internal/mcpserver/tags.go internal/mcpserver/tags_test.go internal/mcpserver/server.go internal/mcpserver/project.go internal/bus/sessions.go internal/repoconfig/repoconfig.go internal/cli/identity.go internal/cli/cli_test.go internal/cli/skills/using-agentbus/SKILL.md internal/cli/skills/using-agentbus/references/tag-vocabulary.md
git commit -m "feat: send reports or rejects tags outside the allowed list (#109)"
```

---

### Task 7: Auto `needs-human` status: set, and clear on the next call or at turn end

**Files:**
- Modify: `internal/bus/status.go`, `internal/mcpserver/server.go`, `internal/cli/stophook.go`
- Test: `internal/bus/status_test.go`, `internal/mcpserver/status_test.go`, `internal/cli/stophook_test.go`

**Interfaces:**
- Consumes: `onToolCall` (Task 1).
- Produces:
  - `func (b *Bus) SetPromptStatus(name, notificationType string) (wrote bool, err error)`; the bus owns the one mapping from Claude Code's notification type to the status text: `permission_prompt` is `waiting on a permission prompt`, `elicitation_dialog` is `waiting on an input dialog`, and any other type writes nothing and returns `false`
  - `func (b *Bus) ClearPromptStatus(name string) (wrote bool, err error)`
  - Both act on the top-level name (the part of `name` before the first `/`).

- [ ] **Step 1: Write the failing tests**

```go
func TestPromptStatusSetAndClear(t *testing.T) { // bus
	// Sam: SetStatus("implementing", "writing tests", "slow CI")
	// SetPromptStatus("Sam", "permission_prompt") -> true; latest: needs-human / "waiting on a permission prompt"
	// SetPromptStatus("Sam", "elicitation_dialog") -> false; latest revision unchanged (a second notification writes nothing)
	// ClearPromptStatus; SetPromptStatus("Sam", "elicitation_dialog") -> true; text "waiting on an input dialog"
	// ClearPromptStatus; SetPromptStatus("Sam", "idle_prompt") -> false; latest still implementing
	// SetPromptStatus("Sam", "permission_prompt") -> true
	// ClearPromptStatus("Sam/impl") -> true; latest: implementing / "writing tests" / "slow CI"
	// ClearPromptStatus("Sam") -> false
}

func TestClearPromptStatusLeavesOtherStatuses(t *testing.T) {
	// after SetPromptStatus, SetStatus("reviewing", "PR 12", "") -> Clear returns false; latest is reviewing
	// an agent's own SetStatus("needs-human", "need a decision on the schema", "") -> Clear returns false; latest unchanged
}

func TestClearPromptStatusWithoutPrior(t *testing.T) {
	// registered, never set a status: SetPromptStatus, ClearPromptStatus -> latest: idle / "no status set"
	// Review Focus 4: cfg.StatusHistoryCount = 1, SetStatus(implementing), SetPromptStatus, Clear -> latest: idle / "no status set"
}

func TestToolCallClearsPromptStatus(t *testing.T) { // mcpserver, with an admin bus on the same config
	// Sam set_status implementing; admin.SetPromptStatus("Sam", ...); list_channels as Sam -> latest tag implementing
	// set again; receive as Sam -> cleared
	// set again; register subagent impl under Sam, list_channels as "Sam/impl" -> Sam's latest tag implementing
}

func TestStopHookClearsPromptStatus(t *testing.T) { // cli
	// registered session with status implementing; SetPromptStatus
	// StopHook with {"cwd": cwd, "stop_hook_active": true} -> prints nothing; latest tag implementing (Review Focus 5)
}
```

- [ ] **Step 2: Run them and confirm they fail**

Run: `go test ./internal/bus ./internal/mcpserver ./internal/cli -run 'PromptStatus'`. Expected: build failure.

- [ ] **Step 3: Bus functions**

Take the revision INSERT and the history prune out of `writeStatus` into `insertStatus(tx, name, tag, text, problem string) (AgentStatus, error)`; `writeStatus` and both new functions use it. Keep the type-to-text mapping in one unexported table in `status.go`. A status is the auto one when its tag is `needs-human` and its text is one of that table's two texts.

- `SetPromptStatus`: look the type up in the table and return `false, nil` for a type that is not in it. One transaction: `liveInTx(name)` (so a name with no live session is `not_registered` and nothing is written), read the newest status, return `false` when it is already the auto one, else insert `needs-human` / the mapped text / empty problem.
- `ClearPromptStatus`: read the newest status with `LatestStatus` first and return `false` without a transaction unless it is the auto one. Then one transaction: re-read the two newest revisions; if the newest is still the auto one, insert a revision with the previous revision's tag, text and problem, or `idle` / `no status set` when there is none. No session check.

State: a second set or a second clear writes nothing; a set and a clear that overlap are serialized by the write transaction and each re-reads inside it.

- [ ] **Step 4: Clear on every MCP tool call**

`onToolCall`: for an owned `as`, after `NoteCall`, call `b.WithContext(ctx).ClearPromptStatus(as)`; an error goes to `b.WarnLimited` and never fails the call. Update the doc comment.

- [ ] **Step 5: Clear at turn end**

`stopHook`: move the `stop_hook_active` return to after the identity is resolved. Order: read input, find the harness, open the bus (error handling as today), resolve `as`, return if `as == ""`, `_, _ = b.ClearPromptStatus(as)`, return if `hi.StopHookActive || hi.StopHookActiveGrok`, then `stopReason` and `emit` as today (so the status nudge sees the restored status). `StopHookAntigravity` is not changed.

- [ ] **Step 6: Run the tests, then the gate**

Run: `go test ./internal/bus ./internal/mcpserver ./internal/cli` then `make verify`. Expected: PASS.

- [ ] **Step 7: Commit**

```bash
git add internal/bus/status.go internal/bus/status_test.go internal/mcpserver/server.go internal/mcpserver/status_test.go internal/cli/stophook.go internal/cli/stophook_test.go
git commit -m "feat: auto needs-human status, cleared by the next call or the Stop hook (#109)"
```

---

### Task 8: `agentbus notify-hook` and the Claude Code Notification hook

**Files:**
- Create: `internal/cli/notifyhook.go`
- Modify: `internal/cli/hookinput.go`, `internal/cli/init.go`, `internal/cli/harnesses.go`, `main.go`, `internal/cli/skills/using-agentbus/SKILL.md`, `docs/install.md`, `internal/cli/testdata/install_golden/*` (regenerated)
- Test: `internal/cli/notifyhook_test.go` (new)

**Interfaces:**
- Consumes: `bus.SetPromptStatus(name, notificationType)` (Task 7); `hookSessionIdentity`, `hookBus`, `findHarness`, `ReadHookInput`.
- Produces: `HookInput.NotificationType string` (`json:"notification_type"`); `func NotifyHook(cfg config.Config, in io.Reader, warn io.Writer)`; `const notifyHookCommand = "agentbus notify-hook"`.

Claude Code sends the Notification hook `session_id`, `cwd`, `hook_event_name`, `message` and `notification_type` on stdin, and a matcher may list exact values separated by `|` (checked against code.claude.com/docs/en/hooks on 2026-12-20).

- [ ] **Step 1: Write the failing test**

```go
func TestNotifyHookSetsPromptStatus(t *testing.T) {
	// a registered session at cwd (as the stop-hook tests build one), status implementing
	// NotifyHook {"cwd": cwd, "notification_type": "permission_prompt"} -> latest: needs-human / "waiting on a permission prompt"
	// ClearPromptStatus; NotifyHook {"notification_type": "elicitation_dialog"} -> text "waiting on an input dialog"
	// ClearPromptStatus; NotifyHook {"notification_type": "idle_prompt"} -> latest still implementing
	// NotifyHook for a cwd nobody registered -> StatusHistory of that name is empty
}
```

- [ ] **Step 2: Run it and confirm it fails**

Run: `go test ./internal/cli -run TestNotifyHook`. Expected: build failure.

- [ ] **Step 3: `NotifyHook`**

Read the input with `ReadHookInput(in, hookInputWait)`, then follow `SubagentHook`'s shape: default `hi.Cwd` to the working directory, `findHarness`, `hookBus`, `hookSessionIdentity`; with a name, `b.SetPromptStatus(name, hi.NotificationType)`. The hook holds no type-to-text mapping: the bus decides, and a type it does not know writes nothing. It prints nothing on stdout; `not_registered` is silent (an unbound session does nothing) and any other error is one line on `warn`.

- [ ] **Step 4: Command and install**

`main.go`: `case "notify-hook":` shaped like `subagent-hook` (always exits 0), and add `notify-hook` to `usage`. `init.go`: `notifyHookCommand`. `harnesses.go`, Claude Code only: `{"Notification", notifyHookCommand, "permission_prompt|elicitation_dialog", nil}`, commented `shortcut: Claude Code only, upgrade when another harness exposes a permission-prompt hook`. Uninstall is driven by the same table and needs no change. Regenerate the install golden files and read the diff: only the scenarios that install Claude Code gain the Notification hook. That diff and the existing reinstall test (`TestInstallConfiguresDetectedHarnessesAndIsIdempotent`) are the install coverage; no new install test.

- [ ] **Step 5: Docs and skill**

`docs/install.md`: add the Notification hook to the install paragraph, the Claude Code row of the hooks table, the hand-written `settings.json` example, the list of hook commands uninstall removes, and the hook command reference (what it does, that it fires only after a prompt has waited about six seconds, that the status clears on the next agentbus call or at the end of the turn). `SKILL.md` Status section: on Claude Code, agentbus sets `needs-human` with `waiting on a permission prompt` (or `waiting on an input dialog`) by itself when you sit on a prompt nobody answers, and restores your previous status on your next agentbus call or at the end of the turn; do not set it back yourself, and read it on another agent as "stalled on its human".

- [ ] **Step 6: Run the tests, then the gate**

Run: `go test ./internal/cli .` then `make verify`. Expected: PASS.

- [ ] **Step 7: Commit**

```bash
git add internal/cli/notifyhook.go internal/cli/notifyhook_test.go internal/cli/hookinput.go internal/cli/init.go internal/cli/harnesses.go internal/cli/testdata/install_golden main.go internal/cli/skills/using-agentbus/SKILL.md docs/install.md
git commit -m "feat: Claude Code Notification hook marks an agent stalled on its human (#109)"
```
