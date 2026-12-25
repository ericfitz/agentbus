# Standing task lists and task notices (#119)

Status: approved by Eric, 2026-12-25. ADR 0043. Use case: one person, one machine, a few agents per
repo.

## Why

An agent's remaining work lives in `HANDOFF.md`: one untracked file per repository. Other agents and
the agentbus TUI cannot see it, two agents in one repository overwrite each other's, and Eric has to
open every repository to learn what is waiting on him. Task lists fit this work, but ADR 0013 made
them per effort and deletes a list, open tasks included, after 14 days without activity. The `skills`
repository's branch `feat/66-issue-tracker-setting` also lets a repository use an agentbus task list
as its issue tracker, and the same expiry would delete that backlog.

## Decisions (human-made, Eric, 2026-12-24)

1. Each repository has a standing task list, and each agent has its own. Not one shared list split
   by `owner`.
2. Where a repository uses GitHub issues, they stay the backlog. Its list holds what does not belong
   in an issue: steps on one machine, private matters, things waiting on the human, and near-term
   next steps, linking an issue when there is one. A repository without GitHub issues uses its list
   as the full backlog.
3. A list is standing because of a flag on the channel, not because of its name.
4. The agentbus TUI gets one view of every open task the human owns, in any list.
5. An agent is told of open tasks in its own list and open tasks assigned to it in any list, without
   subscribing. An assignment wakes a parked agent.
6. `HANDOFF.md` stays for the state of the checkout.

## Approaches

**How a list is marked standing:** a flag (chosen); a name pattern (an effort list could match it by
accident and never expire, and a tracker list with another name would still be deleted); the
repository's `.local/agentbus.json` (ruled out: maintenance runs once per machine and does not know
where the repositories are).

**How an agent is told of a change:**
- **A direct message from the bus (chosen).** The task write also puts a notice in the agent's inbox,
  as leases do. `receive`, `agentbus wait`, the Stop hook and the Codex wake already handle a direct
  message, parked agents included.
- Match task revisions inside `receive` and `wait`, like a tag subscription. It needs a new cursor
  and new matching in both paths for the same result.

## Design (Claude's calls, open to veto)

### Standing lists

- `channels` gains `standing INTEGER NOT NULL DEFAULT 0` (schema 21, additive).
- The compatibility floor rises to 21. A schema 20 process does not know the flag, and its
  maintenance tick would delete a standing list. Every agent session restarts with this upgrade.
- `create_channel` takes `standing: true`, valid only for `tasks/...`. On an existing task list it
  sets the flag. Nothing clears the flag; deleting the list is the way out.
- Task expiry skips standing lists. `deleteChannel` checks the flag again inside its own transaction
  when expiry calls it, because setting the flag writes no message and so is not activity.
- The empty-channel reaper skips standing lists: one the cleanup emptied and the reaper removed
  could be recreated without the flag and later expire with open tasks. Writers create a list with
  `create_channel standing: true` before their first task.
- `list_channels` reports the flag.
- A maintenance step deletes completed tasks in standing lists once `task_expiry_hours` have passed
  since their last revision; 0 disables it, as for expiry. A task with a subtask is kept until the
  subtask is gone, the rule `task_update` delete already has.

### Names

- Repository: `tasks/repo-<identity>`, with `identity` from `.local/agentbus.json`.
- Agent: `tasks/agent-<agent>`. Subagents have no list.
- The prefixes are Eric's choice (2026-12-24): most agents are named after their repository, so the
  two lists need names that say which is which.
- Lists are created on first use by whoever writes the first task, so a one-off agent leaves none.
- A list belongs to its name. `register rename=true` does not move it: the next session under the old
  name would otherwise find its list gone. A renamed agent moves its own tasks if it wants them.
- The list of an agent that never returns stays visible in the agentbus TUI until deleted there.

### register

Returns, for a top-level agent:
- `task_lists`: `{repo, agent}`, the two list names, whether or not the lists exist yet. `repo` is
  omitted without a repository file.
- `my_tasks`: open tasks (`pending` or `in_progress`) in the agent's list plus those it owns in any
  list, without descriptions, each with its channel, trimmed to the result budget like `others`;
  `my_tasks_omitted` counts the trimmed ones (added 2026-12-25).
- `human`: the configured `tui_name`. Assigning to a name that never registered is already refused.

### Task notices

- A task is an agent's when it is open and the agent owns it or its standing list holds it. When a
  write by someone else makes a task an agent's that was not before (assigned, added to its list, or
  reopened), the same transaction sends it a direct message from the reserved name `agentbus-tasks`,
  type `task_assigned`.
- Amended 2026-12-25: a notice goes only to the task's holder, its owner or, while nobody owns it,
  the agent whose standing list holds it. Before, a task created and claimed in another agent's list
  told that agent it was theirs. Releasing such a task tells the list's agent. `my_tasks` is unchanged.
- Nothing else sends a notice: not an edit, a completion, a deletion, a task taken away, or the bus's
  own writes. An agent sees those when it next reads the task. A task in progress can be taken only
  with `force: true`, and the old owner's next update is then refused.
- The subject is `Task <id> is yours: <task subject>`. The body names the list and who did it, and says
  to call `task_get`; it does not carry the description.
- A notice goes only to an inbox that exists, and never to the human's `tui_name`, whose view is `w`.
- `agentbus-tasks` and `task_assigned` are reserved the way `agentbus-lease` and its types are, and a
  notice never reopens a closed Codex thread (`codex_wake_unloaded`), like a lease notice.

### agentbus TUI

- `w` opens an overlay of the open tasks the TUI identity or `tui_name` owns, grouped by list, oldest first.
- ↑↓ moves, → shows the description (where the command or approval line is), `space` marks the task
  completed (asks first), `enter` goes to it in its list, `esc` closes.
- It uses the same bus query as `my_tasks`.
- `shortcut:` a task the human sets to in progress loses its owner after the agentbus TUI closes, as
  for any owner, and leaves this view; upgrade if Eric starts using that state.

### Guidance and session skills

- The using-agentbus skill, the SessionStart protocol text and `docs/install.md` describe the two
  lists, decision 2, assigning to `human` what only the human can do, and what a notice means.
- `session:handoff` and `session:go` belong to the `skills` repository. After this ships, its agent is
  asked for these changes:
  - `session:handoff` writes NEXT items and WAITING ON USER items as tasks, creating the list with
    `standing: true`. An item waiting on the human is owned by `human`, with the exact command or
    `Approve:` line in its description. It updates a task that already covers an item.
  - It releases tasks it did not finish with `status: pending` and `owner: <self>` in one
    `task_update`. Otherwise the bus clears the owner once the session is gone, and the task drops out
    of `my_tasks`.
  - `HANDOFF.md` keeps STATE, DEPLOYED, IN FLIGHT and DEFAULTS I CHOSE.
  - `session:go` reads `my_tasks` and the repository list.
  - The issue tracker setting names `tasks/repo-<identity>` when the tracker is agentbus, so a repository
    has one list, and the list is created with `standing: true`.
  - Without agentbus, or when assigning to `human` is refused, the affected items stay in `HANDOFF.md` as today.

## Second run, overlap, failed run

- The migration follows the existing steps: one transaction, version re-read under the write lock.
- Creating a standing list twice, or from two agents at once, ends in the same state.
- A task write and its notices commit together or not at all. A retry with the same
  `idempotency_key` sends no second notice.

## Tests

- Expiry keeps a standing list with open tasks, also when the flag is set after expiry selected it, and still deletes an ordinary one (data loss).
- Cleanup removes old completed tasks only, and keeps one with a subtask.
- Notices: assigned, added to an agent's list, reopened; none to the writer; none for an edit.
- `register` returns the two lists and `my_tasks`.
- The migration from schema 20 keeps existing lists non-standing.

## Non-goals

- Syncing tasks with GitHub issues.
- Converting existing effort lists, or moving existing `HANDOFF.md` content.
- Telling an agent that a task blocking its own was completed.
- Changing ADR 0013 for effort lists.
