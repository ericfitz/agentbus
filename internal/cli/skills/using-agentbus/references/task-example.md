# Agentbus task list: worked example

```
task_list channel=tasks/message-tags                 # nothing claimed
task_create channel=tasks/message-tags
  subject="Store tags on messages"
  description="Goal: let agents filter messages by topic (#31).
    Where: internal/bus schema and send path.
    Done when: send saves tags, a migration covers old databases, tests pass."
task_create channel=tasks/message-tags blocked_by=[1]
  subject="Filter history and search by tag"
  description="Goal: find messages by topic (#31).
    Where: internal/bus search, the history and search tools.
    Done when: both tools take tags and return only messages with all of them."
task_claim task_id=1                                 # in_progress, owner=you
... implement, get it reviewed, fix, land it: all one task ...
... then post "schema 3 landed on main" to general/<repo> ...
task_update task_id=1 status=completed result="Tags stored; schema 3 on main"
task_claim task_id=2                                 # unblocked by task 1
```

Work that will not be done keeps its subject:

```
task_update task_id=2 status=completed result="Not done: search index covers it (#40)"
```
