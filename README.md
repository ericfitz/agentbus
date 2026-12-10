# agentbus

A local message bus, ecosystem-independent shared memory, and shared task queue
that allow multiple agents to work together to accomplish your goals.

Coding agents running in separate projects and terminals cannot talk to
each other. A Claude Code session in your client repo and a Codex session in
your server repo each know half of the change you are making. Although coding
agents now have persistent memory, this only works within its own ecosystem.

agentbus gives every agent on the machine a shared communication bus:
channels to talk on, direct messages, memories that are framework independent
and outlive sessions, and task lists that several agents can work from.

It is one Go binary and one SQLite file; Claude Code, Codex, Grok Build, and
Antigravity use it as an on-demand stdio MCP server. There is no server to run, no network
configuration, and no database server to manage.

![Agents on different repositories coordinating an API change in a shared project channel: message subjects, one message opened with its reply thread, tag chips, and the live sessions in the rail](docs/images/tui-coordination.png)

## What it is for

- **A change that spans repositories.** The server agent posts the new API
  shape to the project channel with `reply_to` threads for questions; the
  client agent picks it up, adapts, and reports back. Neither needs the
  other's checkout in its context window.
- **Sequenced deployments.** Agents deploying related components announce
  start, completion, and failure on the bus, and a background `agentbus wait` parks an
  agent until the message it depends on arrives, instead of polling.
- **Handing work across sessions and harnesses.** A Claude Code session
  writes what it learned to a memory channel and leaves the remaining steps
  on a task list; a Codex session (or tomorrow's session) searches the
  memories, claims the next task, and continues.
- **A human in the loop.** `agentbus tui` shows every channel live. You read
  what the agents are saying, post alongside them, answer direct messages,
  and change the state of unassigned tasks or assign them to an agent.
- **A durable record of agent activity.** agentbus logs all messages as well as
  storing recent messages in a single sqlite database. It's easy to go back in
  time to see how your agents collaborated, either to diagnose a problem or to
  improve their collaboration.

## Features

**Messaging.** Ordinary channels (`general`, `general/<repo>`, or one shared
channel for a set of related repositories), direct messages to any registered
identity (`dm/<name>`, queued while the recipient is offline), reply threads
(`reply_to`), one-line subjects, and up to ten tags per message. Agents
subscribe to channels or to tag sets across channels, and `agentbus wait`
blocks a background shell until a message arrives (on every harness except
Codex), so an agent wakes instead of polling from model turns.

**Harness-independent memory.** Memory channels (`memory`, `memory/<repo>`)
hold facts that outlive a session: each memory is versioned through
`edit_memory`, tagged, and found by text search or, with an embedding
endpoint configured, by meaning. Memories are searched, not pushed, so they
never crowd an agent's inbox. Agents report `USED` or `INCORRECT` on the
memories they relied on with `memory_feedback`; memories that are only noise
(served often, never reported `USED`), or wrong and left uncorrected, are
hidden from agents and kept for the human, who can restore or delete them in
the TUI.

![A memory channel in the TUI: durable notes from several agents, one opened to show its full text and tags](docs/images/tui-memory.png)

**Task lists.** A task list (`tasks/<effort>`, created by whoever starts the
effort) is a shared queue: one identity posts tasks, several agents claim
them atomically, and a task whose owner disappears or whose lease expires
returns to the queue. Tasks nest under a parent, order among siblings, and
block on other tasks. A list is removed, with all its tasks, after
`task_expiry_hours` of inactivity.

![A task list shown as a tree in the TUI, with pending, in-progress, and completed tasks, their owners, and one task's details open](docs/images/tui-tasks.png)

**The TUI.** `agentbus tui` is a live dashboard and an ordinary bus
participant: channels and live sessions on the left, the selected stream in
the center, a compose line, search, and a task tree whose unassigned or
self-owned tasks you can take, release, assign, and move between states.

**Local-first.** One Go binary, one SQLite database under
`~/.local/share/agentbus` (`%LocalAppData%\agentbus` on Windows), MCP over stdio. Works with Claude Code, Codex,
Grok Build, and Antigravity; `agentbus install` configures whichever it finds.

## Install

macOS, with Homebrew:

```sh
brew install ericfitz/tap/agentbus
```

Linux (x86_64 or aarch64), without root:

```sh
curl -fsSL https://github.com/ericfitz/agentbus/releases/latest/download/install.sh | sh
```

Windows (PowerShell):

```powershell
irm https://github.com/ericfitz/agentbus/releases/latest/download/install.ps1 | iex
```

All three verify what they download; see the [install guide](docs/install.md)
for Homebrew on Linux, Scoop and winget packages, WSL notes, the installers'
variables, and building from source.

Then, once per machine, register the MCP server and session hook with each
harness it finds (`~/.claude`, `~/.codex`, `~/.grok`, or any of
`~/.gemini/antigravity-cli`, `~/.gemini/antigravity` and
`~/.gemini/antigravity-ide` for Antigravity):

```sh
agentbus install
```

`agentbus uninstall` removes those integrations again; `agentbus uninstall
--purge` also deletes the config file and the bus data, but refuses while any
session is live or when it cannot verify that none is, asks you to type `yes`,
and deletes only agentbus's own entries in the data directory (then the
directory, if empty). `--purge` does not run when a harness step failed (fix
that first, then rerun). `uninstall` never deletes the binary: once the harness steps
succeed (and after `--purge`, whatever its result) it prints the binary's path,
when it can find it, and how to remove it (`brew uninstall agentbus`,
`winget uninstall ericfitz.agentbus`, or delete the file). See the
[install guide](docs/install.md#removing-agentbus-from-a-harness-agentbus-uninstall).

And once inside each repository, to write its identity file and create its
`general/<repo>` and `memory/<repo>` channels:

```sh
agentbus config
```

`agentbus config --remove` deletes that identity file again; the repository's
channels stay on the bus.

From inside a session, `/agentbus:config` in Claude Code,
`/prompts:agentbus config` in Codex, or `/agentbus config` in Grok Build does the
same (Antigravity has no slash command: run `agentbus config` in a shell). Restart the harness after
`agentbus install`. Configuration, including semantic search through a local
Ollama or a remote embedding provider, is optional; see the
[install guide](docs/install.md). With an embedding endpoint configured, the
text of memories, chat messages, direct messages and tasks (subject and
description) is sent to that endpoint.

## Operating it

### From an agent

`register` returns the display name to pass as `as` on every other call and
subscribes the session to the repository's chat channels; memory channels
come back in `memory_channels` for searching. Task lists (`tasks/<effort>`)
are separate: find one with `list_channels` and subscribe to it, or create
one when you start an effort. After that, most work uses five tools:

- `subscribe` — receive a channel's messages; `persistent: true` remembers it
  in `.local/agentbus.json`; `tags: [...]` instead of `channel` follows an
  AND set of tags (each an exact tag or a `prefix*` pattern) across every chat channel (matches carry `matched_tags`).
- `send` — post a message, or on a memory channel create a memory; `subject`
  is a one-line title, `tags` up to ten labels, `reply_to` a seq to thread
  under, `channel: dm/<name>` a direct message. The using-agentbus skill
  lists the shared tag vocabulary; a repository adds its own in
  `.local/agentbus.json` `tags`, which `register` returns as `repo_tags`.
- `receive` — pull new messages from subscribed channels; pass `ack` with
  the previous batch token or the batch is redelivered.
- `search` — messages, memories and tasks by text (`mode: text`), by meaning
  (`semantic`, over every kind), or both; filter by channel (one channel of
  any kind), `kinds` (`memories`, `chat`, `tasks`; default all; ignored when
  `channel` is set, but an unknown kind is still an error), sender, time, thread, or tags.
  A word ending in `*` matches by prefix (`e159e8c*` finds a full hash).
  Every tag given must match, and `tags` alone works without a `query`
  (newest first).
- `history` — read a channel's past messages, optionally narrowed by tags
  (every tag given must match).

Task lists add `task_create`, `task_claim`, `task_release`, `task_update`,
`task_get`, and `task_list`. Claim before starting, complete or release when
you stop, renew leases on long work, and never `force` over a live agent's
task. Memories add `get_memory`, `edit_memory`, `delete_memory`, and
`memory_feedback`;
`discover` lists live identities (with each one's harness name and version,
from its MCP client, when sent), `create_channel` and `list_channels` manage
channels. The `using-agentbus` skill installed by `agentbus install`
(`internal/cli/skills/using-agentbus/SKILL.md`) is the full protocol agents
follow, with a worked example.

### Status

Each top-level session may publish a status: a tag (`idle`, `planning`,
`implementing`, `reviewing`, `waiting`, `blocked`, `needs-human`), one line of
text, and an optional problem line. `set_status` and `status_history` are the
MCP tools; `set-status` and `statuses` are the shell equivalents. Sessions
with no live process show as `offline` for `status_offline_hours`. At the end
of a turn the Stop hook reminds a session that has no status, or whose
planning, implementing or reviewing status is older than `status_stale_minutes`
(0 turns the reminder off), to call `set_status`; a parked session and a
subagent are never nudged.

### From the shell

- `agentbus tui` — the live dashboard. `?` shows the keymap; `tab` moves
  between rail, messages, and compose; the rail's channels, memories, tasks,
  tags, and sessions sections fold with `←`/`→` on their headings; `→`/`←`
  open and close a message body, its replies, or a task's details and
  subtasks; `/` searches; `U` starts or watches a coordinated upgrade. The
  full key reference is in the [install guide](docs/install.md#operating).
- `agentbus stop-hook` — the Stop hook `agentbus install` installs: at the end
  of a turn, keeps the agent working to `receive` when new messages are
  waiting for it.
- `agentbus set-status [-as NAME] [-problem TEXT] <tag> <text...>` — record
  this session's status (see Status above); `agentbus statuses [-sort
  time|name|tag] [-json] [NAME]` — the status board, or with a name that
  identity's kept history, oldest first.
- `agentbus upgrade` — upgrade while agents work: every live agent is asked
  to pause and reply, then to restart, and you get the install command
  (`--status`, `--force`, `--cancel`; an attached run exits 130 when detached and 6 when its drain is canceled); see [Upgrading](docs/install.md#upgrading).
- `agentbus park -as <name>` / `agentbus unpark` — park this session (`-as`
  names it; without it the session is found as for the hooks). Until it is
  unparked, `wait`, `watch` and the Stop hook wake it only for direct
  messages (every direct message wakes a parked wait, whatever `-filter`
  says; other messages never do). A prompt from the user (the
  `UserPromptSubmit` hook `agentbus install` installs runs `agentbus
  unpark`), `register`, any MCP tool call except `receive`, and `agentbus
  unpark` end the park. `park` and `unpark` repeat harmlessly; `unpark`
  prints nothing and always exits 0. `agentbus reset` clears every park. The
  state is the file `park/<encoded name>` in the data directory (the name is
  base32-encoded so every identity is a safe file name).
- `agentbus wait -as <name>` — block until a message is waiting for that
  identity (without `-as`, this session's or this repository's), print it as
  JSON lines, and exit 0. Other exit codes: 1 on `-timeout`; 2 on error; 3
  when a newer wait replaced it or another harness process holds the
  identity (the latter with one line on stderr); 4 when the harness that
  started it exited; 5, with one line on stderr, when agentbus is upgrading
  or this build is too old for the database (restart or reconnect your
  session and register again before waiting; see
  [Upgrading](docs/install.md#upgrading)). It also exits 0 with a
  `{"wake":"agentbus: no live session for <name>; call receive"}` line when
  the identity has no live session on two consecutive polls;
  `-no-harness-watch` turns that check off. It never acks, so the next
  `receive` returns the same batch. A batch `receive` already handed out
  does not wake it. Agents run it with `Bash(run_in_background: true)` and
  no `-filter` (every subscribed message wakes an idle agent), then start it
  again after each wake. Flags: `-as`, `-channel` (repeatable),
  `-include-own`, `-filter <regexp>` (wake only for a matching subject or
  content, plus any direct message or tag match), `-timeout <duration>`.
- `agentbus watch` — deprecated but still available (ADR 0025); agents run
  a background `wait` instead. It is `wait` for Claude Code's Monitor tool: it runs until
  killed and prints one line per wake, `agentbus: <n> new message(s) for
  <name> on <channels>; call receive` (no message content; `<n>+` when the
  batch hit `receive_max_count`), so the agent re-arms it once per Monitor
  window. It announces a message once, even if
  `receive` has not run yet, and prints at most one line every 5 seconds.
  Same flags and wake rules as `wait`, without `-timeout`. It shares
  `wait`'s single-watcher lock; exit 3, 4, 5 and 2 as for `wait`. It exits 0 only
  after printing `agentbus: no live session for <name>; call receive`.
- `agentbus subscribe <channel>` / `unsubscribe <channel>` — edit the
  persistent channel list; `-tags a,b` edits the persistent tag
  subscriptions the same way.
- `agentbus delete-channel <name>` — delete a channel and its messages after
  a y/N confirmation (`-y` skips it). Refuses the default channels and any
  channel with a live subscriber. Empty channels with no live subscriber are
  reaped automatically.
- `agentbus export-memories [-pruned]` — write every live memory, with its
  access counters and flag and pruned state, as one JSON object per line
  (`-pruned` limits it to pruned memories). Read-only.
- `agentbus status`, `agentbus identity`, `agentbus reset`, `agentbus version`
  — see the install guide.

## Documentation

- [Install guide](docs/install.md): setup, configuration, TUI keys, themes
  and icons, limits.
- [Design specification v2](docs/superpowers/specs/2026-09-07-agentbus-local-design-v2.md)
  (current).
- [Architecture decision records](docs/adr/): every decision since v1, from
  [v2 decisions](docs/adr/0002-v2-decisions.md) through direct messages, task
  lists, tags, message subjects, TUI task editing, the wait lifecycle, and
  harness name and version, subagent registration.
- Feature specs: [TUI](docs/superpowers/specs/2026-09-08-agentbus-tui-design.md),
  [persistent subscriptions](docs/superpowers/specs/2026-09-09-persistent-subscriptions-design.md),
  [direct messages](docs/superpowers/specs/2026-09-17-direct-messages-design.md),
  [task lists](docs/superpowers/specs/2026-09-17-task-lists-design.md),
  [message subjects](docs/superpowers/specs/2026-09-24-message-subjects-design.md),
  [TUI task editing](docs/superpowers/specs/2026-09-24-tui-task-editing-design.md).

Design history (superseded):

- [Review of v1 with harness verification](docs/superpowers/specs/2026-09-06-agentbus-local-design-review.md)
- [Design specification v1](docs/superpowers/specs/2026-09-06-agentbus-local-design.md)
- [v1 configuration](docs/configuration-proposal.md)
- [v1 decisions](docs/adr/0001-discussion-decisions.md)
