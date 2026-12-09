# Coordinated upgrade: design

Date: 2026-12-09. Issue: #66. Builds on ADR 0035 (session-key identity, `min_compatible_schema`).

## Intent

Upgrading agentbus while agents are running should not mean hunting down and
stopping every agent by hand, or catching one mid-task. Agentbus coordinates
the upgrade itself, using its own messages: it tells every live agent an
upgrade is coming, waits until each has reached a pause point and said so,
then tells each to restart onto the new binary. Non-model clients (the TUI,
`wait`/`watch`, hooks) are handled in code.

## Human decisions (Eric, 2026-12-09)

1. **Release scope.** No release ships schema 17 alone. The next release
   ships schema 17 together with this mechanism, and it may be a breaking
   change.
2. **Meaning of breaking.** Running 1.23.x MCP servers are not expected to
   keep working after the upgrade. The upgrade must preserve all existing
   database data, so that once every MCP server is restarted on the new
   binary, all previous data is intact and agents adopt the schema 17+
   behaviors (session-key identity, workspace binding).
3. **Agentbus is the communication mechanism.** No new side channel: the
   drain notice, readiness replies and restart instruction are agentbus
   messages.
4. **Flow.** Notify every agent that agentbus is shutting down for an
   upgrade; each gets to a pause point as soon as possible and tells
   agentbus it is ready; once every agent is ready, agentbus sends each one
   a final DM telling it to restart (or otherwise unload and reload the
   agentbus MCP server).
5. **The TUI restarts automatically** on macOS and Linux.
6. **Windows TUI:** a dialog over the TUI: "Agentbus upgrade in progress,
   TUI must be upgraded now. Press any key to exit, and then upgrade
   agentbus before restarting." When the install mechanism is known, the
   dialog also gives the exact command, e.g. "Run `scoop update agentbus` to
   upgrade and then run `agentbus tui` to resume".
7. **The user installs the new binary** (approved with the flow below):
   agentbus never runs a package manager.
8. **Install timing is per OS.** macOS and Linux: the coordinator asks the
   user to install as soon as the drain starts, so the final DM's restart
   loads the new binary. Windows: the final DM tells the agent to stop and
   tell the user to install, then reconnect; the coordinator prints the
   install command once every old process has exited. An old build started
   too early simply runs, not upgraded.
9. **Deadline auto-forces.** The drain deadline is stored in the database
   and configurable (default 30 minutes); when it passes, the drain moves to
   `final` on its own. Stragglers get the final DM and their servers exit.

## Goals

- An upgrade from this release to any later one, run while agents work,
  with no lost messages, no cursor regressions and no lost identities.
- Every agent reaches a pause point of its own choosing before its server
  goes away.
- The old binary is unloaded from every process before the new one is
  installed (required on Windows; harmless elsewhere).
- The user sees, in the TUI and the CLI, who is ready and who is not, and
  can force past stragglers.

## Non-goals

- Coordinating the upgrade from 1.23.x: those binaries have no drain code.
  The release notes for this release say: stop all agents, install,
  restart (decision 2 accepts that 1.23.x servers break).
- An MCP server that replaces itself in place (exec / relay). A restart or
  in-session reconnect by the harness is acceptable.
- Running brew, scoop, winget or `install.sh` from agentbus.

## Anti-goals

- A drain that can wedge forever on one unresponsive agent.
- A drain flag left behind by a crashed command that blocks agentbus until
  someone edits the database.
- Waking every agent in a burst repeatedly (a wake storm) as waits exit.
- Any loss of data or message history during the upgrade.

## Approaches considered

1. **Message-driven drain with a database flag enforcing it in code**
   (chosen). Agents are coordinated by DMs and replies; non-model clients and
   new registrations react to a drain state in the database; a timeout plus
   `--force` bounds the wait. Fits decision 3 and gives agents a pause point.
2. **Code-only shutdown**: servers see the floor or a flag and refuse every
   call with `restart_required`. Simple and already half-built
   (`errRestartRequired`), but gives agents no pause point: rejected.
3. **Self-replacing MCP servers** (exec on Unix, a stdio relay on Windows):
   needs the MCP session to survive without a fresh `initialize`, and has no
   Windows story: rejected; a restart is acceptable.

## Design

### Phases

The drain is a small state machine stored in the database:

| Phase | Entered by | Effect |
|---|---|---|
| `none` | default; cancel; completion | normal operation |
| `draining` | `agentbus upgrade` or the TUI key | notice on `general`; a drain DM to each participant; new top-level registrations refused; tracking readiness |
| `final` | every participant ready or gone, or `--force` | final DM to each participant; old servers stop serving and exit; TUI and `wait`/`watch` act per below |

**Participants** are the live, top-level, non-TUI sessions at the moment the
drain starts (subagents follow their parent). A participant counts as done
when it replies ready, or when its session ends or its heartbeat lapses.

### Messages

- **Drain notice on `general`** (the record): agentbus is upgrading; reach a
  pause point and reply to your DM.
- **Drain DM** to `dm/<participant>` for each participant (DMs wake parked
  agents; a `general` post alone would not). It says: agentbus is
  shutting down for an upgrade; finish or checkpoint your current step,
  write anything you need to keep (handoff, memory, task updates), then
  reply to this message; after replying, make no further agentbus calls
  except `receive`.
- **Ready** is a reply to the drain DM (`reply_to` its seq, sent to the
  coordinator's DM channel). The bus records readiness from the reply; free
  text is allowed and shown to the user.
- **Final DM** (decision 8): on macOS and Linux, agentbus is restarting
  now; restart your session or reload the agentbus MCP server (in Claude
  Code, `/mcp` reconnect keeps the conversation; `--resume` also keeps your
  name and inbox); tell the user if you cannot do it yourself. On Windows,
  your agentbus server is shutting down; tell the user to install the new
  version, then reconnect or resume.
- Messages are tagged (e.g. `maintenance`, `upgrade`, `needs-human` on the
  final DM) per the using-agentbus vocabulary.

### Coordinator

- `agentbus upgrade` starts a drain (or attaches to the one in progress),
  shows a live list of participants (pending / ready / gone, with reply
  text), and prints, when the drain reaches `final`, the install command for
  the detected mechanism. `agentbus upgrade --status` prints the state once;
  `--force` moves to `final` now; `--cancel` returns to `none` and posts a
  cancellation on `general` and to each participant.
- A TUI key starts or attaches to the same drain and shows the same list.
- Deadline (decision 9): stored in the database when the drain starts,
  from a config setting defaulting to 30 minutes. When it passes, the drain
  moves to `final` by itself, whether or not a coordinator is open. The TUI
  and `--status` show the countdown; `--force` moves earlier. Agents that
  never replied get the final DM anyway.
- Install prompt (decision 8): on macOS and Linux the coordinator prints
  the install command when the drain starts; on Windows it prints it once
  every participant session row is gone and no `wait`/`watch` of the
  drained build is known to run (best effort for processes without rows,
  stated as such in the output).
- The coordinator sends as a reserved identity that agents cannot register
  (not `agentbus`: that is this repository's agent name).

### Old MCP servers in `final`

- Every tool except `receive` returns a structured restart error naming the
  phase, with an instruction to restart or reconnect.
- After the final DM has been delivered to its session (or after a short
  grace if it is not picked up), the server process exits, so the old binary
  is unloaded whatever the model does.

### Non-model clients

- **Registration** (MCP `register`, `SessionStart` hooks) during `draining`
  or `final`: a new top-level session is refused with an instruction that an
  upgrade is in progress; subagents of an existing participant are allowed
  during `draining`.
- **`wait` / `watch`**: a DM already wakes the agent. In `final`, a wait
  exits with a code that means "do not restart" (as exit 3 and 4 do today),
  so re-arming after the final DM does not loop.
- **Hooks** (`stop-hook`, `unpark`, `SessionStart`): never block or loop
  during a drain; `stop-hook` lets a session that has replied ready stop.
- **TUI, macOS and Linux**: in `final` it shows "upgrade in progress,
  waiting for the new binary", watches the installed binary path, and when a
  different build appears there it re-executes itself with the same
  arguments. The new binary's first open runs any migration.
- **TUI, Windows**: in `final` it shows decision 6's dialog, with the
  install command when the mechanism is known, and exits on any key.

### Install mechanism detection

From the resolved executable path: a Homebrew prefix (`brew upgrade
agentbus`), scoop's `apps\agentbus` (`scoop update agentbus`), winget's
packages folder (`winget upgrade ericfitz.agentbus`), `~/.local/bin` or
`AGENTBUS_INSTALL_DIR` (rerun the `install.sh` one-liner). Unknown: generic
text pointing at docs/install.md.

### Ending the drain (builder-check call)

The drain state records the build that started it, for display only; the
end condition does not compare builds. In `final`, once no participant
session row remains (their servers have exited), the phase returns to
`none` and registration is open again, whichever build registers. A new
build's processes that start during `draining` obey the drain like old
ones; they never end it. `--cancel` ends it at any phase. Upgrading with
no drain at all keeps today's path: the new build migrates on first open
and old servers that see the raised floor return `restart_required`. Any
build string counts, including `make build` dev builds; no special case
for downgrades. A crashed `agentbus upgrade` leaves the state in place;
running `agentbus upgrade` again attaches to it.

### Subagents and re-registration (builder-check calls)

- Readiness does not wait on subagent rows in code. The drain DM tells the
  agent it must coordinate its "ready" with its subagents: bring each
  subagent to a pause point and stop its agentbus use before replying
  (Eric, 2026-12-09).
- In `final`, every MCP server of the drained build stops serving and
  exits, including servers that hold only subagent rows (Codex subagents),
  on the same grace as participants.
- During `draining` and `final`, `register` is allowed when it maps to a
  participant: a same-key reuse, a `/clear` from a participant's process,
  or a `--resume` whose key is bound to a participant name. Every other
  new top-level registration is refused.

### Schema

Schema 17 is not released, so the drain state is added to schema 17's
migration rather than a new schema 18. With decision 2,
`min_compatible_schema` becomes 17 (an idempotent update, since
development databases are already stamped 17 with floor 16), and the compatibility code for
pre-upgrade (1.23.x) servers in ADR 0035 decision 7 (keyless `SessionStart`
text when the live row is keyless) and its sticky-detection follow-up in
#69 are removed. Keyless registration stays for Grok Build (ADR 0035
decision 2).

### Second runs, overlap, interruption

- `agentbus upgrade` while a drain is in progress attaches; two coordinators
  at once share one state (the transition to `draining` is a single
  conditional write).
- A participant that replies twice, or replies after `final`, changes
  nothing.
- A process killed mid-drain leaves the state; the next `agentbus upgrade`
  or `--cancel` recovers. A migration interrupted mid-way rolls back (schema
  17 already migrates in one `BEGIN IMMEDIATE` transaction).

## Left to the builder

- Storage of the drain state (meta, notices, or a small table) and of
  readiness, within schema 17.
- The reserved coordinator identity's name and how it is reserved.
- Exact message wording, within the content above.
- The `final` server-exit grace period and how delivery of the final DM is
  detected.
- Which component advances `draining` to `final` when everyone is ready (the
  coordinator command, the maintenance tick, or both), provided it does not
  depend on the coordinator command staying open.
- `wait` exit code value and the TUI key binding.
- How the TUI identifies "a different build" at the binary path (version
  output, file identity), including Homebrew's symlinked bin path.
