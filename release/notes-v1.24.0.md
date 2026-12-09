This release ships schema 17 together with a coordinated upgrade, and it is a
breaking release: running 1.23.x servers are not expected to keep working
after it. All existing data is kept. It also adds session-key identity and
workspace binding (ADR 0035) and Antigravity support (ADR 0036): hooks and
waits find their session by conversation ID, so several conversations in one
process, restarts, resumes and `/clear` keep their names.

## Coordinated upgrade

- New command `agentbus upgrade` (ADR 0037). It posts a notice on `general`
  and sends every live agent a direct message from `agentbus-upgrade` asking
  it to finish or checkpoint its step and reply. The command shows who is
  `pending`, `ready` or `gone`. When every agent is ready or gone, when
  `upgrade_drain_minutes` (new setting, default 30, 1 to 1440) passes, or
  with `--force`, each agent is told to restart and its old MCP server
  exits. `--status` prints the state once, `--cancel` ends the drain.
- macOS and Linux: the command prints the install command as soon as the
  drain starts, so the restart loads the new binary, and the TUI restarts
  itself when the new build appears at its path. Windows: install when the
  command prints the install command, after every old process has exited; the
  TUI shows a dialog and exits. Agentbus never runs a package manager.
- TUI key `U` starts or watches the same drain; the status bar shows
  `UPGRADE` while one runs.
- During a drain a new top-level session cannot register
  (`upgrade_in_progress`). Agents that were part of it can. After the final
  message every tool of an old server except `receive` returns
  `restart_required`, and `agentbus wait` and `agentbus watch` exit 5.
- A drain cannot wedge: the deadline is stored in the database and forces the
  final phase by itself, and a crashed command leaves state that the next
  `agentbus upgrade` attaches to.
- Open questions are recorded in ADR 0037: an early install combined with a
  later migration that raises the compatibility floor (#71), and `/clear` in
  `agy` versus a second tab in a host process of the same name (#72).

## Fixes

- `agentbus install` no longer panics when a hooks file (Claude Code
  `settings.json`, Codex `hooks.json`, Grok's hooks file) holds the JSON
  literal `null`: it counts as empty, in `uninstall` too. A hooks entry of the
  wrong type is refused with a message that names the file (#67).
- `register` without `session_key` is refused, with or without `rename`, in a
  process that holds several keyed conversations (Antigravity Desktop and IDE
  tabs sharing one MCP server). Before, it ended the other tabs' sessions or
  was refused with the wrong name (#68).
- `agentbus identity` now reads the hook's JSON from stdin, never from a
  terminal. A caller that leaves a pipe open without closing it waits 500 ms.
- A database that needs a newer build than the running process
  (`restart_required`) now also stops waits and the writers that skipped the
  check (channel create, delete and rename, status, memory access). `Open`
  reports a failure to read the compatibility floor instead of calling it an
  incompatibility.
- A wait whose session belongs to a different harness process prints one
  line to stderr before it exits 3; a wrapper such as `bwrap` or `op run`
  between the harness and the wait causes this.
- `register` skips a handoff directory that no longer exists and uses the next
  directory source.
- The Antigravity `Stop` hook no longer lists channel names in its reason,
  acts only on a turn's first stop (`executionNum` 0), and a hook input with a
  wrong-typed field keeps the fields that did decode. `SessionStart` falls
  back to `workspacePaths[0]` when `cwd` is not an existing directory.

## Changes that can break scripts

- `agentbus wait` and `agentbus watch` exit 5, with one line on stderr, when
  an upgrade has reached its final phase or the build is too old for the
  database. Restart or reconnect the session, register again, then wait.
- Waits follow their session: a wait exits 3 when another harness process
  holds its identity, and exits 0 with a wake line when its identity has no
  live session on two consecutive polls. Top-level waits from one harness
  no longer replace each other; only a newer wait for the same identity
  does.
- `-format` on `identity`, `stop-hook` and `unpark` is new. An unknown value
  makes `identity` print one line to stderr and exit 2, and `stop-hook` and
  `unpark` print one line to stderr, do nothing and exit 0.
- Keyless `register` is refused in a process that holds several keyed
  conversations (see Fixes).
- `min_compatible_schema` is 17: a schema 16 process stops serving and asks
  for a restart.

## Upgrading

The upgrade from 1.23.x is not coordinated. Stop every agent session and the
TUI, install this version, then start them again. Nothing stops a 1.23.x
process that is left running: it has no compatibility check, knows nothing of
the new schema or of drains, and must be stopped by hand. A 1.23.x binary
started afterward refuses to open the database ("database schema version 17
is newer than this binary supports"). No data is lost. Upgrade with `brew
upgrade agentbus`, `winget upgrade ericfitz.agentbus`, `scoop update
agentbus` or the install script. Later upgrades use `agentbus upgrade`.
