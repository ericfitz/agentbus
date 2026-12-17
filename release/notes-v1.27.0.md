## Upgrade

Run `agentbus upgrade` first, not the package manager alone, then install
the new build as the command says and run `agentbus install` once to
refresh the skill and the Codex prompt (their text changed). The database
moves to schema 18, which adds one table and one lease row, and this
release raises the compatibility floor to 18 (#78). Every agent session
must restart: a 1.26.0 process still running after 1.27.0 opens the
database answers `restart_required` to every tool but `receive`, and its
`agentbus wait` exits 5. There is no downgrade to 1.26.0 without restoring a
database backup.

On macOS and Linux, once you install early (while agents are still
pausing), the new build's Stop hook and `agentbus wait` cannot open the
database yet. The first one that is refused brings the drain's deadline
forward to 5 minutes from now, so the drain ends within 5 minutes of the
first agent turn end or `agentbus wait` start under the new build.

`agentbus install` also changes Codex's Stop and UserPromptSubmit hook
lines (they now carry `-format codex`, see #100 below). Codex asks you to
trust a changed hook again and skips it until you do, so accept that prompt
the next time you start Codex. Until you run `agentbus install`, the old
lines keep working as before.

## Codex: waking a closed thread (#82), off by default

With the new machine key `codex_wake_unloaded: true` (default false) in the
config file, agentbus can start a turn in a Codex thread whose own `agentbus
mcp` has exited, about 60 s after its last client left. Whichever live
agentbus process holds the new `codex-wake` lease (another harness's
`agentbus mcp`, or the agentbus TUI) runs `codex queue --resume`. The daemon
reloads the thread, and the agent receives under the thread's stored sandbox
and approval policy, with no person present. It never runs on Windows.

- Only direct messages wake a closed thread. Channel and tag messages never
  do.
- Limits: 3 wakes without a `receive`, 3 without a typed prompt (shared with
  the wake bridge's cap from 1.26.0), 3 failed commands in a row, and 90 s
  between wakes of one thread.
- Nothing is woken while no agentbus process is alive or while the Codex
  daemon is down.
- **Security.** Any identity that can send the agent a direct message can
  start an unattended turn in its closed thread until the session binding is
  pruned (`cursor_idle_hours`, default 72). With Codex's
  `approvals_reviewer = 'auto_review'`, such a turn can run commands outside
  the workspace. Parking does not stop direct messages. Leave the key false
  unless you want this.

Checked live by hand on macOS with Codex 0.178.0: wake, reload,
SessionStart, register, `receive`, the typed-prompt cap and key off. See "Waking a
closed thread" in `docs/install.md` for the rules, the log lines and the
check.

## Fixes

- An upgrade drain no longer stalls on one busy agent after an early
  install: a Stop hook or `agentbus wait` of the new build that the floor
  guard refuses brings the deadline forward to 5 minutes from now (#78).
- An upgrade drain sends a participant that has not replied one reminder
  direct message at 75% of the time to the deadline, and a direct message
  when it finishes, as well as the post on `general`. A 1.26.0 build does
  neither, so both first appear when upgrading from 1.27.0 (#78).
- Codex and Claude Code hooks find a resumed session's name before its agent
  registers again, through the key's session binding (#98). A prompt typed
  into a resumed Codex thread was not seen as a person's prompt when another
  Codex agent shared the daemon, so the headless wake cap never reset.
- A backlog of channel messages no longer hides a direct message from the
  Stop hook and the wake bridge (#82).
- A failed upgrade-drain check no longer admits a registration. Hooks look up
  their harness before their 3-second deadline starts, and a deadline-bound
  maintenance pass skips `VACUUM` (#85).
- `agentbus park` survives an `agentbus reset` that runs at the same moment.
  A failed channel create in the agentbus TUI says "create" (#85).
- Maintenance no longer deletes a channel or task list that was just
  created. An empty channel with no live subscriber is now kept for its
  first hour; before, a maintenance pass that ran between `create_channel`
  and the first send or `task_create` removed it, and the next call
  answered "does not exist" (#97).
- A drained MCP server that cannot read the upgrade state refuses every tool
  call except `receive` with a retryable error. It used to let the call
  through (#91).
- When the bus opens but cannot be read (a busy database, the hook deadline
  spent), a session that has not passed `-as` has no identity: the
  unpark, stop and subagent hooks do nothing, `park` and `set-status` fail,
  and `wait` and `watch` exit 2 asking you to retry or pass `-as`. Before,
  they fell back to the working directory's name, which could be another
  session's (#90).
- On Codex, the Stop hook no longer blocks for the status reminder alone,
  which made Codex repeat its final answer. The reminder now comes with the
  next message wake or with your next prompt (#100). Checked against Codex
  0.178.0 on macOS.
- Antigravity's stop hook and unpark find a resumed conversation's name
  through the key's session binding, as the Codex and Claude Code hooks do
  since #98 (#99).
- The closed-thread waker logs why it does not hold the `codex-wake` lease,
  and logs a thread the Codex daemon no longer knows or reports in
  `systemError`, once per episode (#93).
