# Standing Task Lists Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Task lists that never expire for each repository and agent, a direct message when a task becomes an agent's, and one agentbus TUI view of what waits on the human.

**Architecture:** A `standing` column on `channels` exempts a list from expiry. `TaskCreate` and `TaskUpdate` write a bus-sent direct message in their own transaction, as leases do. One query, `Bus.OpenTasks`, serves `register`'s `my_tasks` and the TUI overlay.

**Tech Stack:** Go, SQLite (`modernc.org/sqlite`), MCP go-sdk, bubbletea.

**Spec:** `docs/superpowers/specs/2026-12-24-standing-task-lists-design.md`

## Global Constraints

- Schema 21; `minCompatibleSchema` 21.
- List names: `tasks/repo-<identity>` and `tasks/agent-<agent>`. Subagents (a name with `/`) have no list.
- Reserved sender `agentbus-tasks`; reserved type `task_assigned`. Notice subject `Task <id> is yours: <task subject>`.
- "Open" means status is not `completed`.
- Completed tasks in standing lists go after `task_expiry_hours`; 0 disables that.
- American English. Say "agentbus TUI", never a bare "TUI", in docs and user-facing text.
- No tests for test helpers. Test a rejection only when accepting the input would lose data or open a hole.
- Work on `main`; commit per task; never push. `make verify` must pass before each commit.
- Commit messages reference `#119` and end with the attribution lines the dispatcher gives.

## Review Focus

- A list made standing after expiry picked it: it survives with its tasks (Task 1).
- A completed parent with a completed subtask, both old: both go, over successive ticks, never the parent first (Task 1).
- A long task subject: the notice subject stays within `maxSubjectRunes` (200) instead of failing the task write (Task 2).
- A list with a corrupt or foreign row: `OpenTasks` skips the row and still returns the rest (Task 3; `loadTasks` already skips it).
- A task completed by someone else while the overlay is open: `space` then `y` shows the bus's refusal or the refreshed list, and nothing hangs (Task 4).

---

### Task 1: The standing flag

**Files:**
- Modify: `internal/bus/schema.go`, `migrate.go`, `channels.go`, `maintenance.go`, `memories.go`, `tasks_update.go`, `internal/mcpserver/server.go`
- Test: `internal/bus/standing_test.go` (new), `migrate_test.go`, `internal/mcpserver/server_test.go`

**Interfaces:**
- Produces: `func (b *Bus) CreateStandingList(as, name string) (Channel, error)`; `Channel.Standing bool` with JSON `standing,omitempty`; column `channels.standing`.
- Consumes: `tombstoneMemoryRow` (`internal/bus/memories.go`).

- [ ] **Step 1: Write failing bus tests** in `standing_test.go`, in the style of `TestTaskExpiryDeletesStaleChannelWithItsTasks`:
  - `TestStandingListSurvivesExpiry`: a standing list and an ordinary list, one open task each; clock past `TaskExpiryHours`, one `Tick`. The standing list and its task remain; the ordinary list is gone.
  - `TestExpiryRechecksStandingInsideDelete`: make a stale ordinary list, then `CreateStandingList` on it, then call `expireStaleChannels` with its name and the cutoff. The list and its task remain.
  - `TestStandingListDropsOldCompletedTasks`: an old completed task goes; an open one, a recently completed one and an old completed one with an open subtask stay. An old completed parent with an old completed subtask are both gone after two ticks.
- [ ] **Step 2: Write a failing migration test** `TestMigrate20To21`, following `TestMigrate17To18`: an existing `tasks/work` row has `standing=0` after the migration, the stored floor is 21, and a second open changes nothing.
- [ ] **Step 3: Run them.** `go test ./internal/bus -run 'Standing|ExpiryRechecks|Migrate20To21'` fails to compile.
- [ ] **Step 4: Implement the schema.** `standing INTEGER NOT NULL DEFAULT 0` in the `channels` DDL; migration step `20: addStanding`, which adds the column when missing (as `addSessionLastCall` does) and calls `raiseFloor`. Bump both constants and extend their comments with the reason: a schema 20 process would expire a standing list. Existing tests pin the version or floor in `migrate_test.go` (near lines 1959, 2162, 2203, 2252, 2323), `floorguard_test.go` and `bus_test.go:530`. Judge each one: `setFloorState(..., 18)` lines are starting states, not expectations.
- [ ] **Step 5: Implement the behavior.**
  - `CreateChannel` and `CreateStandingList` share one private function. On an existing task list, `CreateStandingList` sets the flag; any other channel returns `validation`. Nothing clears the flag.
  - `listChannels` fills `Standing`.
  - `taskExpiry` selects only `standing=0`. `deleteChannel` also reads `standing` and returns not deleted when `expiryCutoff != 0` and it is set.
  - A tick step `"standing task cleanup"`, after `"task expiry"`, runs one transaction per standing list and tombstones completed tasks that have no live subtask and whose `UpdatedAt` is before the cutoff. It and both copies in `TaskUpdate`'s delete path call `tombstoneMemoryRow`; update that function's comment, and `DeleteMemory`'s, which say it never names a task.
  - `reapEmptyChannels` does not change.
- [ ] **Step 6: Expose it over MCP.** `channelIn` gains `Standing bool` (`json:"standing,omitempty"`). The handler calls `CreateStandingList` when it is set. The `create_channel` description says what it does and to call it before the first task. That description and `SKILL.md` line 54 wrongly say an unused channel is deleted after an hour: it is seven days (`emptyChannelGrace`). Fix the description here. Add one server test that creates a standing list and sees `standing: true` in `list_channels`.
- [ ] **Step 7: Run `make verify`**, expect `verify: OK`, and commit `feat: standing task lists never expire (#119)`.

### Task 2: Tell an agent when a task becomes its own

**Files:**
- Create: `internal/bus/task_notices.go`, `internal/bus/task_notices_test.go`
- Modify: `internal/bus/tasks.go` (`TaskCreate`), `tasks_update.go` (`TaskUpdate`), `sessions.go` (`reservedName`), `messages.go` (`refuseReservedType`), `wait.go` (`UnreceivedPeerDMs`), `internal/mcpserver/sendrules.go`

**Interfaces:**
- Consumes: `channels.standing`.
- Produces: `const TaskSenderName = "agentbus-tasks"`, `const TaskAssignedType = "task_assigned"`; `const agentListPrefix = "tasks/agent-"`; `func agentTaskList(name string) string`, `""` for a subagent name; `func (b *Bus) noticeTaskAssigned(tx *sql.Tx, as string, before *Task, after Task) error` (`before` is nil on create).

- [ ] **Step 1: Write failing tests**, reading `dm/<name>` through `Receive`. In each, count the notices and check sender, type and subject:
  - Sam assigns Kim an unowned task in an ordinary list: Kim gets one; Sam gets none.
  - Sam creates a task in Kim's standing list: Kim gets one. The same in a non-standing `tasks/agent-Kim`: none.
  - Sam reopens a completed task in Kim's standing list with `status: pending`: Kim gets one. (In an ordinary list that patch clears the owner, so nobody is told; `applyPatch` does not change.)
  - Kim creates or claims in her own list: none. Sam edits the description of Kim's pending task: none. Sam completes a task in Kim's list: none.
  - A task assigned to `cfg.TUIName`: none, and the write succeeds.
  - A keyed retry of an assignment: still one notice.
  - A 200-rune task subject: the assignment succeeds and the notice subject is at most 200 runes.
  - Registering `agentbus-tasks` and sending type `task_assigned` are refused.
- [ ] **Step 2: Run them**, expect a compile failure.
- [ ] **Step 3: Implement.** The rule: X is concerned when `after` is open and X is its owner or the agent of its standing agent list. Notify X unless X is `as`, is `b.cfg.TUIName`, has no `dm/X` channel, or was already concerned by `before`. One notice per X. Write it with `insertMessage` as `leaseNotice` does, but never create the inbox. Truncate the task subject to fit 200 runes. The body names the list and the writer, says to call `task_get` with the id, and says no reply is needed. Metadata: `task`, `list`. Call it in both functions just before the receipt is stored, and nowhere else: not for deletes, reclaims, reranks or cleanup.
- [ ] **Step 4: Add the reserved name and type** next to the lease ones in every file listed above. A closed Codex thread is not reopened by a notice, because `UnreceivedPeerDMs` excludes the sender.
- [ ] **Step 5: Run `make verify`** and commit `feat: a direct message tells an agent a task is now its own (#119)`.

### Task 3: register returns the lists and open tasks

**Files:**
- Modify: `internal/bus/tasks.go`, `internal/bus/sessions.go` (`Registration`), `internal/mcpserver/server.go`
- Test: `internal/bus/tasks_test.go`, `internal/mcpserver/server_test.go`

**Interfaces:**
- Consumes: `agentTaskList`.
- Produces:
  - `type OpenTask struct { ID int64; Channel, Subject, Description, Status, Owner string; OpenBlockers []int64; UpdatedAt int64 }`, JSON names as in `Task`, `description`, `owner` and `open_blockers` omitted when empty.
  - `func (b *Bus) OpenTasks(owner, list string) ([]OpenTask, error)`: open tasks owned by `owner` in any list, plus all open tasks in `list` when it is not empty; ordered by channel, then `UpdatedAt` ascending; not trimmed. It loads each task list with `loadTasks`. `shortcut:` it reads every list; upgrade to an owner index when lists number in the thousands.
  - `func (b *Bus) FillTasks(reg *Registration, repoIdentity string) error`: sets the three fields below for a top-level agent and nothing for a subagent. It blanks each description, then trims `MyTasks` with the budget `ListChannels` uses.
  - `Registration.TaskLists *TaskLists` (`task_lists`, with `repo,omitempty` and `agent`), `Registration.MyTasks []OpenTask` (`my_tasks,omitempty`), `Registration.Human string` (`human,omitempty`).

- [ ] **Step 1: Write a failing bus test** `TestOpenTasks`: across three lists it returns the pending and in-progress tasks owned by Sam, an unowned task in Sam's list, and nothing completed or owned by Kim elsewhere, in the stated order.
- [ ] **Step 2: Write a failing server test**: `register` in a directory whose `.local/agentbus.json` has identity `proj` returns `task_lists` `{repo: tasks/repo-proj, agent: tasks/agent-<as>}`, `human` equal to `cfg.TUIName`, and the assigned task in `my_tasks`. Without the file, `repo` is absent. A subagent register returns none of the three fields.
- [ ] **Step 3: Run them**, expect failure.
- [ ] **Step 4: Implement.** `applyPersistent` calls `FillTasks` with the repository file's `Identity`, or `""` without a file. An error is logged with `WarnLimited` and leaves `my_tasks` out; it does not fail `register`. The `register` description names the three fields in one sentence.
- [ ] **Step 5: Run `make verify`** and commit `feat: register returns an agent's task lists and open tasks (#119)`.

### Task 4: The agentbus TUI waiting view

**Files:**
- Create: `internal/tui/waiting.go`, `internal/tui/waiting_test.go`
- Modify: `internal/tui/model.go`, `msgs.go`, `view.go`, `help.go`

**Interfaces:**
- Consumes: `Bus.OpenTasks(m.c.as, "")`, `jumpTo`, `runTaskWrite`.
- Produces: `modeWaiting`, opened by `w` in normal mode.

- [ ] **Step 1: Write failing tests** in the style of `metrics_test.go`:
  - An agent assigns the human a task in each of two lists; `w` shows both under their list names, oldest first within a list.
  - `→` shows the selected task's description; `←` hides it.
  - `space` then `y` completes the task on the bus and it leaves the view; `space` then any other key changes nothing.
  - `enter` closes the overlay and puts the cursor on the task in its list.
  - With nothing owned, the overlay says `nothing is waiting on you`.
  - A task the agent deletes while the overlay is open: `space`, `y` shows a toast, and the next status tick drops the row.
- [ ] **Step 2: Run them**, expect failure.
- [ ] **Step 3: Implement** after `metrics.go`: load on open, on each status tick while open, and when a `taskWriteMsg` arrives in `modeWaiting`; descriptions come with `OpenTasks`; keep the cursor on the same task id across a refresh. The confirmation is a line in the overlay (`mark task <id> completed? y/n`), not a new mode. `esc` and `w` close; `?` opens help. Add `w` to `helpLines`: `waiting on you: open tasks you own in every list`.
- [ ] **Step 4: Run `make verify`** and commit `feat: agentbus TUI lists every open task waiting on you (#119)`.

### Task 5: Guidance and docs

**Files:**
- Modify: `internal/cli/skills/using-agentbus/SKILL.md`, `internal/cli/identity.go` (protocol text), `internal/cli/init.go` (the message near line 764), `docs/install.md`, `docs/adr/0013-per-effort-task-channels-and-expiry.md`, `README.md` if it lists agentbus TUI keys or task-list expiry, and the install golden files the skill text feeds, if any

- [ ] **Step 1: Skill.** In "Task lists", replace "not per repository or machine" (also in "Channel scope") with the three kinds: an effort list as today, the repository's standing list and the agent's standing list. State:
  - `register` returns both names in `task_lists`; create a list with `create_channel` and `standing: true` before its first task.
  - The repository list holds work that belongs to the repository; the agent list holds follow-ups the agent itself owes; prefer the repository list when both fit.
  - Where the repository uses GitHub issues, they stay the backlog, and the list holds only machine-local steps, private matters, items waiting on the human and near-term next steps, linking the issue.
  - Assign to `human` (create, then `task_update` with `owner`) what only the human can do, with the exact command in the description.
  - Before a session ends, release unfinished tasks with `status: pending` and `owner: <self>` in one `task_update`, or the bus clears the owner.
  - A message from `agentbus-tasks` means the task is now yours; read it with `task_get`; no reply.
  - Completed tasks in a standing list are deleted after `task_expiry_hours`.
  
  Also fix "more than an hour old" to seven days, and the "Lifecycle" item 5 to match.
- [ ] **Step 2: Protocol text.** In the SessionStart text, add at most four lines: the two standing lists, `my_tasks`, assigning to `human`, and what a message from `agentbus-tasks` means. Correct the lines that say lists exist only per effort.
- [ ] **Step 3: docs.** `docs/install.md`: `task_expiry_hours`, the task list section, the agentbus TUI keys, `agentbus-tasks` where the reserved names and the inboxes exempt from send rules are listed (near lines 578 and 631), and "task lists are per effort now" (near line 388, and the same message in `init.go`). ADR 0013: one line under Status, "Amended by ADR 0043 (standing lists)".
- [ ] **Step 4: Check every claim against the code**, regenerate golden files with the repository's own mechanism, run `make verify`, and commit `docs: teach agents the standing task lists (#119)`.
