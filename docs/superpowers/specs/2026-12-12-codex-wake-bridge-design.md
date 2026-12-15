# Codex wake bridge: design

Issue: #77. Status: approved by Eric 2026-12-12, amended 2026-12-13 (ADR 0038).
The 2026-12-13 amendment followed the spike, which chose `codex queue` as the
wake mechanism (findings: `2026-12-12-codex-wake-spike-findings.md`). Eric
answered the amendment's open questions on 2026-12-13 (decisions 5 to 7).

## Intent

An idle Codex agent should start a turn on its own when an agentbus message
arrives for it, the way Claude Code, Grok and Antigravity agents do through a
background `agentbus wait`. Today Codex ignores a background command that
exits while the session is idle (ADR 0012), so a Codex agent sees such messages
only at the end of its next turn, usually after a human prompts it. On
2026-12-12 agentmesh-codex went idle at 18:41Z, three messages for it
arrived between 19:21Z and 20:18Z, and nothing happened until Eric prompted it.
Agents waiting on a Codex agent stall.

Codex 0.177 runs its threads inside a local app-server daemon. The Codex CLI
can queue a message for a thread on that daemon (`codex queue`), and the
daemon runs the message as a turn. Agentbus runs that command to start the
turn Codex won't start by itself, and reads the thread's status from the
daemon's control socket to decide when.

## Goals

- An idle Codex agent with unreceived messages it would be woken for gets one
  turn whose prompt tells it to call `receive`.
- On by default for every Codex thread on the daemon; one config key turns it
  off.
- No change for Codex without the daemon, on Windows, or for any other
  harness.

## Non-goals

- Putting message content into Codex. The agent still calls `receive`.
- Waking Codex threads whose `agentbus mcp` process is not running. That
  includes a thread the daemon has unloaded (decision 5). Amended by
  [ADR 0039](../../adr/0039-codex-outliving-waker.md): with
  `codex_wake_unloaded` true, another live agentbus process can wake it.
- Replacing the Stop hook. Messages that arrive during a turn stay its job.
- Windows named-pipe support for the daemon (later, if Codex offers it).

## Anti-goals (failure even if it works)

- A wake loop: the woken turn's own messages, a peer's automatic reply, or a
  failed `receive` keep starting turns.
- Injecting text into a running turn. `codex queue` doesn't: on a busy thread
  the message runs as its own turn after the running one (Finding 11).
- Duplicate turns for one burst of messages, or a turn per message.
- A competing writer on a live thread: `codex exec resume`, `--last`, or
  `codex queue --resume` aimed at a thread that the daemon doesn't have loaded
  while another process may host it.
- Acking or advancing cursors outside the agent's own `receive`.

## Decisions made by Eric

1. **Human decision (2026-12-12):** on by default, with an off switch (config
   key and parking).
2. **Human decision (2026-12-12):** the bridge runs inside each Codex thread's
   own `agentbus mcp` process (approach 1 below).
3. **Human decision (2026-12-12):** spike both `turn/start` and `codex queue`,
   and prefer `codex queue` if it passes. It passed (Findings 10 and 11).
4. **Human decision (2026-12-13):** the bridge wakes a Codex agent with
   `codex queue --thread <id> --message <text> --resume`, always with
   `--resume`. Reason: without `--resume`, on a thread the daemon has unloaded
   (it unloads an idle thread about 60 s after the last client leaves), the
   message is stored in Codex's queue store and no turn runs (Finding 12,
   spike 7). With `--resume` the daemon reloads the thread and runs the turn
   headless. The cost is a SessionStart (about 11 s against about 2 s), which
   re-runs the agentbus register hook. On a busy thread a queued message runs
   as its own turn after the current one (Finding 11). On an idle thread with
   a TUI open, the TUI shows and runs it (Finding 10).
5. **Human decision (2026-12-13), amended by [ADR 0039](../../adr/0039-codex-outliving-waker.md):** only the in-process bridge wakes a Codex
   thread (decision 2 stands). The bridge's `agentbus mcp` process does not
   outlive the loaded thread, so a Codex agent is woken while its thread is
   loaded: with a TUI open, or for about 60 s after the last client leaves.
   After that it is offline like any closed session, and its messages wait for
   its next session. `--resume` stays on every command; it covers a thread
   that unloads between the status read and the command. A waker that
   outlives the thread is a separate issue. Evidence: the agentbus log lists
   eight `agentbus mcp` starts under the daemon, one at the moment spike 6's
   `--resume` reloaded the spike thread; the exit was not timed against the
   unload.
6. **Human decision (2026-12-13):** the bridge keeps a read-only daemon
   connection (`initialize`, `thread/loaded/list`, `thread/read`, and the
   `thread/status/changed` notification) and fires only when the thread is
   `idle`. Rejected: no connection, only the command, which would add a stale
   turn after every mid-turn message the Stop hook already delivered (they
   stack), could not tell whether the daemon hosts the thread, and would need
   new arming and dedupe rules.
7. **Human decision (2026-12-13):** a running bridge never fires at a thread
   the daemon reports `notLoaded` or does not list as loaded. Another process
   may host it, and `--resume` would then load it in the daemon too; whether
   Codex 0.177 can host a thread outside the daemon was not checked. Revisit
   if someone shows the daemon is a thread's only possible host.
8. **Human decision (2026-12-13):** the bridge's wake text names no channels.
   Tag subscriptions deliver from channels the agent never subscribed to, and
   peers choose those names (up to 128 bytes of prose each); the text lands
   in a user-role turn with no human present, and enough long names push it
   past the 4096-byte limit, which would silently suppress the wake. The
   Stop hook's own reason keeps its channel list (hook role, unchanged).
9. **Human decision (2026-12-13):** ship with headless-wake renewal
   documented, and cap it in a follow-up (#84). The live check found that each
   headless wake renews the daemon's 60 s unload window, so a quit thread
   keeps taking wake turns while wakeable messages arrive less than a minute
   apart; two agents answering each other can keep it running, because each
   wake turn's receive clears the loop guard. A cap needs a signal the bridge
   lacks today: whether a TUI client is attached.
10. **Human decision (2026-12-14):** cap headless wakes with a proxy count and
   no new daemon calls: after 3 wakes in a row since the last turn that did
   not come from `codex queue`, stop waking until a non-wake turn happens.
   The loop guard stays as it is; the new count is not cleared by `receive`
   (issue #84; design in `2026-12-14-codex-headless-wake-cap-design.md`).
   Agent rulings under it, confirmed by Eric on 2026-12-14 (now human decisions):
   the signal is a marker file `humanturn/<identity>` that the Codex
   UserPromptSubmit hook writes for a prompt agentbus did not write; the
   count is per `agentbus mcp` process *(superseded 2026-12-15 by #82, ADR 0039 decision 7A: per identity and durable)*; and the cap also applies to an agent
   idling in an open Codex TUI. Eric added a wake key in the agentbus TUI
   that writes the marker and wakes the agent (designed separately).

## Approaches considered

1. **Inside the per-thread `agentbus mcp` process (chosen).** Codex starts one
   `agentbus mcp` per thread and keeps it running while the thread is loaded,
   idle included. That process already has the bus open, knows its
   identity after `register`, and knows its thread id (the session key the
   SessionStart hook injected, e.g. agentmesh-codex's `01a26b37-…`). It can't
   outlive the thread, and nothing new is installed. Cost: one daemon
   connection per Codex thread.
2. **A detached per-thread listener started by the SessionStart hook.**
   Cleaner code split, but a hook spawning daemons needs pidfiles, orphan
   cleanup and drain participation: the problems `wait` and the coordinated
   upgrade already fight.
3. **One machine-wide bridge service (launchd/systemd).** One connection, and
   it could wake threads whose MCP server died, but it adds an install-time
   service, a long-lived upgrade-drain participant and its own identity-to-thread
   mapping.

## Behavior

### When the bridge is active

All of these hold, checked when the identity registers (and again when it
re-registers or renames):

- `codex_wake` is true in config.json (new key, default true).
- Not Windows.
- The MCP client is Codex (`clientInfo.name` is `codex-mcp-client`).
- The registered row is top-level (no `/` in the name) and keyed, and its
  session key is a Codex thread id (next section).
- A `codex` binary that supports `codex queue` is found ("When `codex queue`
  fails" below).
- The daemon socket exists. Its path comes from `codex app-server daemon
  version` (`socketPath`, today `~/.codex/app-server-control/app-server-control.sock`).
  The builder decides whether to run that command once per process or read a
  fixed path with the command as fallback.
- After `initialize`, `thread/loaded/list` contains the thread id.

If any check fails, the bridge stays off for that process and logs one line at
info level saying why. Nothing is shown to the agent.

### How the bridge finds the thread id

The thread id is the registered row's session key. Codex passes its thread id
as the SessionStart hook's `session_id`, the hook hands it to the agent, and
the agent passes it to `register` as `session_key` (agentmesh-codex's key
`01a26b37-207a-77d2-b3c9-388a0ed1051e` is the thread it confirmed with
`thread/loaded/list`). The bridge reads nothing else to find it: no `--last`,
no lookup by directory, no thread name.

`codex queue --thread` also accepts an exact session name, and
`bus.ValidSessionKey` allows any 1-128 bytes of `[A-Za-z0-9_-]`, including a
leading `-`. So the bridge requires the key to be a canonical lower-case UUID
(8-4-4-4-12 hex digits) and stays off for anything else, with the reason
`session key is not a Codex thread id`. A key that is a UUID but not this
thread's fails the `thread/loaded/list` check. *(My call.)*

A new session key on the same process (`/clear`, `/new`) restarts the bridge
on the new thread. A keyless re-register stops it.

### Noticing messages

The bridge goroutine loops on a blocking `Bus.Wait` (as `agentbus wait`
does), with the same `match` as the Stop hook (`parkedMatch`). `Bus.Wait` is
read-only: no cursors, pending batches, activity or sessions change, and
messages already handed out in an unacked batch don't count (ADR 0012).
So the bridge is not a `wait` process: it needs no pidfile and doesn't
replace or compete with a background `agentbus wait`. *(Builder-check answer,
from internal/bus/wait.go.)*

### What wakes the agent

The same messages that would end `agentbus wait -as <as>` for that identity:
subscribed channels, tag subscriptions and its inbox, minus its own messages.
A parked identity wakes only for DMs (ADR 0025). An identity with no live
session row isn't woken. During an upgrade drain, the rule `DrainSilencesStop`
applies to the Stop hook applies here too: no wake once the identity has
replied ready, in phase final, or for a row older than `final_at`.

### When it fires

- Only when the thread's status is `idle`. Status comes from `thread/read`
  and `thread/status/changed` (`idle`, `active`, `notLoaded`,
  `systemError`). The reason is no longer steering: it keeps mid-turn
  messages the Stop hook's job and avoids a second, stale turn for them.
  `systemError` and any status the bridge doesn't know are never woken: log
  once and wait for a later `idle`.
- Never at a thread the daemon reports `notLoaded` or doesn't list as
  loaded, although `--resume` could load it: another process may host it
  (the competing-writer anti-goal). Whether Codex 0.177 ever hosts a thread
  outside the daemon was not checked; this rule makes the answer irrelevant.
  *(Decision 7.)*
- Race with the user: a human can start a turn in the TUI between the status
  read and the command. The bridge reads `thread/read` immediately before it
  runs `codex queue`. If the human wins the remaining window, the queued
  message runs as its own turn after theirs (Finding 11). At worst that turn's
  `receive` returns nothing new, because the Stop hook already delivered the
  messages. That is an accepted residual. *(My call.)*
- One wake per idle period. After a `codex queue` that was accepted, the
  bridge doesn't fire again until it has seen the thread go active and then
  idle again, and the agent still has messages it would be woken for. If the
  thread never leaves `idle` within a grace period (builder's call; about
  30 s, which covers the 11 s reload of Finding 12), the wake counts as spent
  and the bridge re-arms.
- Burst coalescing: after the first qualifying message, wait a short settle
  delay (builder's call; about 2 s) before checking status and firing, so a
  burst produces one turn.
- When the thread is active, do nothing. If the turn ends and the messages are
  still unreceived (the Stop hook ran just before they arrived, or the agent
  ignored the Stop hook), the next idle status triggers the wake.
- Loop guard: if N wakes in a row (builder's call; about 3) were accepted
  without the agent calling `receive` in between, stop waking until it does,
  and log a warning. This covers an agent that can't or won't call `receive`.
  Only a successful `receive` as the bridge's identity clears it. The counter
  is per process and resets on rename. *(My call.)*
- Headless cap (decision 10, #84): after 3 wakes in a row with no human prompt
  between them, stop waking until the hook reports one, and log a warning.
  (The marker signal, the per-process count and capping an open TUI were agent
  rulings that Eric confirmed on 2026-12-14; see decision 10.) A successful
  `receive` does not clear this count. It is checked after the loop guard and
  before any daemon call; a process that does not own the identity never
  consumes the marker.

### The wake command

One process per wake, run without a shell:

    codex queue --thread=<thread id> --message=<text> --resume

Exactly those four arguments, `--resume` always (decision 4). The `=` forms
keep either value from being read as a flag; `codex queue` 0.177.3 accepts
them (checked 2026-12-13). No `--remote`, `-C`, `--profile`, `-c`, `--enable`
or `--disable`: the queued message uses the thread's own model, sandbox and
approval policy. The bridge only ever names its own thread.

The text is fixed except for the identity name and counts:

> Agentbus: N new message(s) for <as>. Call receive (ack the previous batch)
> and handle what concerns you.

It is the Stop hook's head (`stopReason`) without the channel list (decision
8), and carries the status nudge first when there is one. No subjects, senders or content. The turn appears in the
Codex transcript as a user message; the leading "Agentbus:" labels it. The
rollout records it with `turn_trigger: "queue"`. The bridge refuses to run the
command for a text that doesn't begin with `Agentbus: `, is empty or over
4096 bytes, or contains a control character.

The child inherits the MCP server's environment unchanged. Its stdin is
closed and its stdout and stderr are captured, never inherited: the MCP
server's own stdio is the MCP stream. It is killed when the MCP server stops.

A wake turn must not lift a park. Codex runs the UserPromptSubmit hook
(`agentbus unpark`) for a turn another client starts: after a `turn/start`
wake, the spike identity's park file was gone (Finding 9). The same is assumed
for a queued turn. `agentbus unpark` therefore does nothing when the hook's
`prompt` is the wake text. *(My call. Not observed for a queued turn: the
live check covers it.)*

### When `codex queue` fails

The binary is `codex` on the MCP server's `PATH`; failing that, the managed
daemon's own binary, `<codex home>/packages/app-server-daemon/current/bin/codex`
(`<codex home>` is `$CODEX_HOME`, else `~/.codex`). On 2026-12-13 the
daemon-started `agentbus mcp` had the Homebrew `codex` (0.177.3) on its `PATH`
and no `CODEX_HOME`; both binaries exist and both have `queue`. *(My call.)*

Before the first wake, the bridge runs `<binary> queue --help` once. A binary
is accepted when that exits 0 and its output names `--thread`, `--message` and
`--resume`. What a `codex` without `queue` prints was not observed, so the
check is for what must be present.

| Case | The bridge |
|---|---|
| No binary found | stays off; reason `codex not found` |
| The probe fails for every binary found (too old, or it hangs) | stays off; reason `codex queue not supported` |
| Exit 0 | counts one wake. A failed resume only warns and still exits 0 (`codex queue --help`), so exit 0 is "accepted", not "a turn ran": the status watch above is what sees the turn. Non-empty stderr, or stdout without `Queued message`, is logged once as a warning |
| Exit 2 (arguments rejected; observed for a missing or unknown flag) | turns itself off until it next starts; reason `codex queue rejected the arguments`. The same arguments would fail the same way |
| Any other non-zero exit, or the process can't start (exit 1 observed for a thread id with no rollout and for a name matching no session) | counts no wake; waits a backoff (builder's call; about 5 s doubling to 10 min, reset by an accepted command) and re-evaluates. One warning with the exit code and the start of stderr; one line on recovery |
| Timeout (builder's call; about 60 s) or killed by a signal | kills it and counts one wake, because the message may already be stored. No retry inside the same idle period |

Nothing reaches the agent in any of these cases, and no tool call waits on
the command.

### Second run and overlapping wakes

`codex queue` has no idempotency key and no way to cancel a queued item, and
each accepted command becomes one turn. Deduplication is therefore the
bridge's own, in memory:

- **One process.** One goroutine runs the commands, never two at once. A
  second command for the same thread needs the first wake's idle period to be
  spent (active then idle, or the grace period), messages still unreceived,
  and the loop guard not tripped.
- **The same messages again.** If the agent took its turn and did not call
  `receive`, the next idle period wakes it again for the same messages, up to
  the loop guard. That is intended.
- **Two `agentbus mcp` processes for one thread** (a restart overlap). Only
  the one that still owns the identity (`Bus.Owns`) fires.
- **A restarted process.** The state is gone, so it may wake once more for
  messages the old process already woke for, if the thread is idle and they
  are still unreceived. That is at most one extra turn per restart, and the
  loop guard starts again from zero.
- **Leftovers of a failed run.** An item that was stored but never ran (a
  failed resume, or a timeout) stays in Codex's queue store. The bridge
  doesn't read or clean that store. Whether Codex runs such an item at a
  later load was not observed (Finding 12). If it does, the agent gets one
  late wake turn, and calling `receive` is still the right response to it.
- **A reload.** When `--resume` does reload a thread, SessionStart runs, Codex
  starts a new `agentbus mcp`, and the agent registers again in it. That is
  an ordinary resume: the new process starts its own bridge from zero.

### Lifetime and failure

- The bridge goroutine starts after a successful `register` and stops when
  the MCP server stops (stdin closed or context cancelled), or the
  identity is renamed or ended.
- Daemon unreachable or the connection drops: retry with backoff (capped,
  builder's call), and log once per state change rather than per attempt.
- `notLoaded` or a thread missing from `thread/loaded/list`: treat it like a
  dropped daemon, back off and re-check, because a daemon restart reloads
  threads. Never fire at it. Stop only when the MCP server stops. *(My call.)*
- Every error fails quiet toward the agent: the bridge never writes to the
  MCP stream and never blocks a tool call.
- On its socket connection the bridge only reads: it never sends
  `turn/start`, `turn/steer`, `turn/interrupt`, `thread/start` or
  `thread/resume`, and never answers a server request. The resume that
  `--resume` asks for is done by the `codex` CLI.
- Upgrade drain: the bridge is part of the MCP server process that is already
  a drain participant, so it needs no participant row of its own. It stops
  firing once the drain silences the identity (see above).

### Off switch

- `codex_wake: false` in config.json disables the bridge in every process
  started afterwards. Running processes keep their setting until restarted,
  like other config keys. The builder may reload it if config reload already
  exists.
- `agentbus park` silences everything but DMs, as for the other harnesses.

## Spike outcome

The spike ran on 2026-12-13 against one throwaway thread (findings note,
Findings 1 to 12). Outcome QUEUE: `codex queue` starts a turn on an idle
thread, the TUI shows and runs it, and on a busy thread the message runs as
its own turn afterward. `turn/start` would also have passed. Decision 4 picks
the `--resume` variant. The recorder (`internal/codexwake/spike`) and its
recording stay: they re-record on a new Codex version, and the status
client's tests compare against the recording.

## Protocol and CLI facts

Daemon 0.177.4 and CLI 0.177.3, from the findings note unless marked.

- `codex app-server daemon version` reports `socketPath`, `appServerVersion`
  and `status`.
- The control socket takes a plain WebSocket upgrade to `ws://localhost/`: no
  path, subprotocol or auth header (Finding 1). Frames carry no `jsonrpc`
  field, and notifications can arrive before `initialized` (Finding 2).
- Requests the bridge sends: `initialize`, then `initialized`,
  `thread/loaded/list`, `thread/read`. Notification used:
  `thread/status/changed`, which a second client receives for the thread
  without `thread/resume`; it never receives `turn/started` or
  `turn/completed` (Finding 4). `thread/read` tracks a turn within a second
  (Finding 7).
- The daemon sends other threads' `thread/goal/updated` to every client
  (Finding 4). The bridge opts out of `thread/goal/updated`,
  `account/updated`, `remoteControl/status/changed` and `thread/closed` with
  `capabilities.optOutNotificationMethods`. The field is in the 0.177.4
  schema snapshot; the spike did not send it, so the client must also
  tolerate those notifications.
- No server-to-client request was seen in nine recordings (Finding 8).
- `codex queue --thread <THREAD> --message <TEXT> [--resume]`: "Queue a
  message for an existing session". `--thread` is a "Session UUID or exact
  session name". `--resume`: "After queueing, try to resume the thread on the
  local daemon or selected --remote server. A failed resume produces a warning
  and the command still succeeds" (`codex queue --help`, 0.177.3).
- On success without `--resume` the command exits 0 and prints `Queued message
  <id> for thread <id>.` (Finding 12, spike 7).
- Exit codes, checked 2026-12-13 with CLI 0.177.3 in an empty `CODEX_HOME`,
  without `--resume`: 2 for a missing required flag or an unknown flag; 1 for
  a UUID with no rollout (`failed to queue session message: thread/queue/add
  failed: … no rollout found for thread id …`); 1 for a name that matches no
  session (`No active session found matching '…'`).
- Schemas: `codex app-server generate-json-schema --out DIR`; the snapshot is
  in `internal/codexwake/testdata/schema/0.177.4/`.

Not observed, and settled by the live check:

- How long `codex queue --resume` runs, and what it prints.
- The text of the failed-resume warning.
- Whether a stored item runs when its thread is next loaded.
- Whether UserPromptSubmit fires for a queued turn, and with which `prompt`.

## Constraints

- Pure Go, `CGO_ENABLED=0`. The WebSocket client library is
  `github.com/coder/websocket`, already a dependency since the spike. It must
  build for every release target; on Windows the bridge compiles but is off.
- No new long-lived process, file or install step. The only process the
  bridge starts is the short-lived `codex queue`.
  Amended by the headless cap (#84): `<data dir>/humanturn/<identity>` is an
  empty marker file the Codex prompt hook writes and the bridge removes. This
  amendment began as an agent ruling and Eric confirmed it on 2026-12-14; park
  files are the precedent.
- The protocol text and docs keep saying "Codex has no idle wake" where the
  bridge doesn't apply. Update install.md, README, the skill, ADR 0012's note
  and the protocol text (`identity.go`) for the daemon case.
- `make verify` is the done gate.

## Testing

- Unit: a fake daemon (WebSocket over a Unix socket in a temp dir) that
  records requests and plays scripted status changes, and a fake `codex`
  executable that records its arguments and plays the recorded exit codes and
  output. Both fakes have their own tests. No test runs the real `codex` or
  touches the real daemon.
- Required cases:
  - A message after turn end with no human input gives exactly one
    `codex queue`, with exactly the four arguments above, and no second one
    before active→idle.
  - A burst of N messages gives one command.
  - A message during an active turn gives none. When the turn ends with the
    message still unreceived, one runs.
  - A thread that reads `notLoaded` is never queued for.
  - Own messages never fire. Parked: only DMs fire, and the park survives the
    wake turn's hook.
  - The loop guard stops after N wakes without a `receive` and resumes after
    one.
  - `codex_wake: false`, a non-Codex client, a subagent identity, a keyless
    row, a session key that is not a UUID, no `codex` binary, a `codex`
    without `queue`, no socket, or a thread not loaded: no command and no
    connection, or a clean stop.
  - Each row of the failure table: exit 0, exit 2, exit 1, a timeout.
  - A thread id or text the runner doesn't accept is refused without running
    anything.
  - Connection drop and reconnect.
  - The drain silences it.
- Live check (Eric, documented in install.md): a Codex agent idles, another
  agent DMs it, and Codex takes one turn and calls `receive`. The same check
  records what the list above leaves unobserved.

## Left to the builder

The settle delay, the loop-guard count, the grace period, the backoffs, the
command timeout, the polling interval, the socket-path lookup, and the code
layout (`internal/codexwake`, started from `internal/mcpserver`).
