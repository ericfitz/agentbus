# Agentbus task list: worked example

```
task_list channel=tasks/<effort>                     # nothing claimed
task_create channel=tasks/<effort> subject="Add message tags"
task_create ... subject="Schema migration" parent=1
task_create ... subject="Send/receive tags" parent=1 blocked_by=[2]
task_claim task_id=2                                 # in_progress, owner=you
... work, then post "schema 3 landed on main" to general/<repo> ...
task_update task_id=2 status=completed result="schema 3 on main"  # 3 is now unblocked
task_claim task_id=3
```
