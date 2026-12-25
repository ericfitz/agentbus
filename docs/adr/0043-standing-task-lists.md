# ADR 0043: Standing task lists per repository and per agent

Status: Accepted 2026-12-25. Issue #119. Design:
`docs/superpowers/specs/2026-12-24-standing-task-lists-design.md`. Amends ADR 0013.

## Context

ADR 0013 made task lists per effort, "not per repository or per agent", and deletes a list with all
its tasks after a period without activity. An agent's follow-ups and the steps waiting on the human
outlive an effort. They have been kept in an untracked `HANDOFF.md`, which other agents and the
agentbus TUI cannot see.

## Human decisions (Eric, 2026-12-24)

1. A repository has a standing task list and each agent has its own. This amends ADR 0013 decision 1;
   effort lists stay as they are.
2. GitHub issues stay the backlog where a repository uses them. Its task list holds only what does
   not belong in an issue.
3. A flag on the channel marks a list standing. Expiry never deletes a standing list or its open
   tasks. This amends ADR 0013 decision 4.
4. An agent is told of open tasks in its own list or assigned to it in any list, without subscribing. ADR 0013 decision 3
   stands: `register` subscribes no task list.
5. The agentbus TUI shows every open task the human owns, across lists.
6. `HANDOFF.md` is kept for the state of the checkout.
7. The lists are named `tasks/repo-<repository identity>` and `tasks/agent-<agent>`, because most agents
   are named after their repository.

## Agent's calls

- A task that becomes an agent's is told by direct messages from the reserved name `agentbus-tasks`, as leases do, rather
  than by new matching in `receive` and `wait`.
- Completed tasks in a standing list are deleted after `task_expiry_hours`.
- A rename does not move an agent's list, because a list belongs to its name.

## Consequences

- The compatibility floor rises to schema 21, because an older process would expire a standing list.
  All sessions restart together.
- An assignment wakes a parked agent. Edits, completions and tasks taken away send nothing.
