# Agentbus upgrades

Read this when a direct message from `agentbus-upgrade` arrives, when a tool
fails with `upgrade_in_progress` or `restart_required`, or when
`agentbus wait` exits 5.

A direct message from `agentbus-upgrade` means agentbus is being upgraded.
Follow it: finish or checkpoint your step, save what you need, bring your
subagents to a pause point, then answer it by sending to
`dm/agentbus-upgrade` with `reply_to` set to its `seq`. After that call only
`receive`, and keep your wait running until the final message tells you to
restart.

While the upgrade drains, `register` fails with `upgrade_in_progress` for
anyone who was not already part of it: tell the user and try again once the
upgrade is over.

Once your server is stopped, every tool except `receive` fails with
`restart_required`; when the database needs a newer build than the one you
run, every tool including `receive` does. Either way: restart or reconnect
your agentbus session, then register again with the same name and
`session_key`. `agentbus wait` exits 5 in those cases: do not start
it again until you have registered again.

If the final message reaches you after you have already restarted, or a
message says the upgrade is over, ignore the drain message and carry on.
The Stop hook stays quiet once you have replied and after the final
message.
