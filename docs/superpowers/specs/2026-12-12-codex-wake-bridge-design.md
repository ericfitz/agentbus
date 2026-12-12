# Codex wake bridge: design

Issue: #77. Status: draft for Eric's approval. Date: 2026-12-12.

## Intent

An idle Codex agent should start a turn on its own when an agentbus message
arrives for it, the way Claude Code, Grok and Antigravity agents do through a
background `agentbus wait`. Today Codex ignores a background command that
exits while the session is idle (ADR 0012), so a Codex agent sees such messages
only at the end of its next turn, usually after a human prompts it. On
2026-12-12 agentmesh-codex went idle at 18:41Z, three messages for it
arrived between 19:21Z and 20:18Z, and nothing happened until Eric prompted it.
Agents waiting on a Codex agent stall.

Codex 0.177.3 runs its threads inside a local app-server daemon that exposes a
JSON-RPC protocol on a Unix control socket, including `turn/start`. Agentbus
can use it to start the turn that Codex won't start by itself.

## Goals

- An idle Codex agent with unreceived messages it would be woken for gets one
  turn whose prompt tells it to call `receive`.
- On by default for every Codex thread on the daemon; one config key turns it
  off.
- No change for Codex without the daemon, on Windows, or for any other
  harness.

## Non-goals

- Putting message content into Codex. The agent still calls `receive`.
- Waking Codex threads whose `agentbus mcp` process is not running.
- Replacing the Stop hook. Messages that arrive during a turn stay its job.
- Windows named-pipe support for the daemon (later, if Codex offers it).

## Anti-goals (failure even if it works)

- A wake loop: the woken turn's own messages, a peer's automatic reply, or a
  failed `receive` keep starting turns.
- Injecting text into a running turn (`turn/start` on an active thread steers
  that turn instead of starting a new one).
- Duplicate turns for one burst of messages, or a turn per message.
- A competing writer on a live thread (`codex exec resume`, `--last`).
- Acking or advancing cursors outside the agent's own `receive`.

## Decisions made by Eric (2026-12-12)

1. **Human decision:** on by default, with an off switch (config key and
   parking).
2. **Human decision:** the bridge runs inside each Codex thread's own
   `agentbus mcp` process (approach 1 below).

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
- The MCP client is Codex (`clientInfo.name` is `codex-mcp-client`).
- The registered row is top-level (no `/` in the name) and keyed: its session
  key is a valid Codex thread id.
- The daemon socket exists. Its path comes from `codex app-server daemon
  version` (`socketPath`, today `~/.codex/app-server-control/app-server-control.sock`).
  The builder decides whether to run that command once per process or read a
  fixed path with the command as fallback.
- After `initialize`, `thread/loaded/list` contains the thread id.

If any check fails, the bridge stays off for that process and logs one line at
info level saying why. Nothing is shown to the agent.

Session key and thread id: Codex passes its thread id as the hook's
`session_id`, which becomes the session key (agentmesh-codex's key
`01a26b37-207a-77d2-b3c9-388a0ed1051e` is the thread it confirmed with
`thread/loaded/list`). The bridge doesn't validate the format beyond
`bus.ValidSessionKey`. Being in `thread/loaded/list` is the real check.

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
  `systemError`). `systemError` is never woken: log it once and wait for a
  later `idle`.
- Race with the user: a human can start a turn in the TUI between the idle
  check and `turn/start`. The protocol has no expected-idle guard
  (`TurnStartParams` has no such field, and the response carries only
  `turn`). The bridge therefore calls `thread/read` immediately before
  `turn/start` and fires only if the thread is still `idle`. The remaining
  window of milliseconds is an accepted residual. If the returned `turn` shows
  that an existing turn was steered (the same turn id as the one active
  before), log a warning. *(My call.)*
- One wake per idle period. After a `turn/start`, the bridge doesn't fire
  again until it has seen the thread go active and then idle again, and the
  agent still has messages it would be woken for.
- Burst coalescing: after the first qualifying message, wait a short settle
  delay (builder's call; about 2 s) before checking status and firing, so a
  burst produces one turn.
- When the thread is active, do nothing. If the turn ends and the messages are
  still unreceived (the Stop hook ran just before they arrived, or the agent
  ignored the Stop hook), the next idle status triggers the wake.
- Loop guard: if `turn/start` has fired N times in a row (builder's call;
  about 3) without the agent calling `receive` in between, stop waking until it
  does, and log a warning. This covers an agent that can't or won't call
  `receive`. The counter is per process and resets on rename. *(My call.)*

### The turn

`turn/start` with `threadId` and one text input, fixed except for the
identity name and counts:

> Agentbus: N new message(s) for <as> on <channels>. Call receive (ack the
> previous batch) and handle what concerns you.

The turn appears in the Codex transcript as a user message. The
leading "Agentbus:" labels it. This matches the Stop hook's head (`stopReason`), including the status nudge
when there is one. No subjects, senders or content. `turnTrigger` is set to an
agentbus value if the protocol accepts one (builder checks). No other
parameters: the thread keeps its own model, sandbox and approval policy.

### Lifetime and failure

- The bridge goroutine starts after a successful `register` and stops when
  the MCP server stops (stdin closed or context cancelled), or the
  identity is renamed or ended.
- Daemon unreachable or the connection drops: retry with backoff (capped,
  builder's call), and log once per state change rather than per attempt.
- `notLoaded` or a thread missing from `thread/loaded/list`: treat it like a
  dropped daemon, back off and re-check, because a daemon restart reloads
  threads. Stop only when the MCP server stops. *(My call; it replaces "stop
  the bridge" and resolves the conflict with reconnect.)*
- Every error fails quiet toward the agent: the bridge never writes to the
  MCP stream and never blocks a tool call.
- Upgrade drain: the bridge is part of the MCP server process that is already
  a drain participant, so it needs no participant row of its own. It stops
  firing once the drain silences the identity (see above).

### Off switch

- `codex_wake: false` in config.json disables the bridge in every process
  started afterwards. Running processes keep their setting until restarted,
  like other config keys. The builder may reload it if config reload already
  exists.
- `agentbus park` silences everything but DMs, as for the other harnesses.

## Spike first (go/no-go)

Before the plan's other tasks, a throwaway spike against the real daemon
settles what the tests' fake daemon must imitate:

- The WebSocket upgrade over the Unix socket: URL, path, Host, any
  subprotocol or auth.
- The `initialize` params the daemon requires: `clientInfo` and
  capabilities.
- That an interactive `codex` TUI thread appears in `thread/loaded/list`.
  agentmesh-codex saw its own TUI thread there on 2026-12-12.
- Whether a second client gets `thread/status/changed` for that thread.
- That a `turn/start` from a second client on an idle TUI thread starts a turn
  the TUI shows and runs.

Record the handshake and the frames in testdata. Do the spike on a throwaway
Codex thread that Eric opens for it, never on another agent's live thread.
If the TUI doesn't run or show a turn started by a second client, stop and
report to Eric before building the rest. *(My call.)*

## Protocol facts (Codex 0.177.3, verified 2026-12-12)

- `codex app-server daemon version` reports `socketPath`, `appServerVersion`
  and `status`.
- The control socket expects WebSocket framing over the Unix socket. Raw
  newline-delimited JSON times out (reported by agentmesh-codex).
- Requests used: `initialize`, then `initialized`, `thread/loaded/list`,
  `thread/read`, `turn/start` (requires `threadId` and `input`). Notification
  used: `thread/status/changed`.
- `turn/start` on an active thread steers the running turn ("turnTrigger …
  ignored when this request steers an already-active turn"). That's why the
  idle check is mandatory.
- Whether a second client receives `thread/status/changed` for a thread it
  didn't start, without `thread/resume`, is unverified. The builder confirms
  it with a spike first. If it doesn't, poll `thread/read` while messages are
  pending (about every 5 s) instead of subscribing, and don't call
  `thread/resume`.
- Schemas: `codex app-server generate-json-schema --out DIR`. Generated code
  or hand-written structs is the builder's call; check a schema snapshot into
  testdata either way.

## Constraints

- Pure Go, `CGO_ENABLED=0`. The WebSocket client library is the builder's
  call (for example `github.com/coder/websocket`). It must build for every
  release target; on Windows the bridge compiles but is off.
- No new long-lived process, file or install step.
- The protocol text and docs keep saying "Codex has no idle wake" where the
  bridge doesn't apply. Update install.md, README, the skill, ADR 0012's note
  and the protocol text (`identity.go`) for the daemon case.
- `make verify` is the done gate.

## Testing

- Unit: a fake daemon (WebSocket over a Unix socket in a temp dir) that
  records requests and plays scripted status changes.
- Required cases:
  - A message after turn end with no human input gives exactly one
    `turn/start`, and no second one before active→idle.
  - A burst of N messages gives one `turn/start`.
  - A message during an active turn gives no `turn/start`. When the turn ends
    with the message still unreceived, one fires.
  - Own messages never fire. Parked: only DMs fire.
  - The loop guard stops after N wakes without a `receive` and resumes after
    one.
  - `codex_wake: false`, a non-Codex client, a subagent identity, a keyless
    row, no socket, or a thread not loaded: no connection attempt, or a clean
    stop.
  - Connection drop and reconnect.
  - The drain silences it.
- Live check (Eric, documented in install.md): a Codex agent idles, another
  agent DMs it, and Codex takes one turn and calls `receive`.

## Left to the builder

The settle delay, the loop-guard count, backoff, the polling interval if
needed, the socket-path lookup, the WebSocket library, and the code layout
(probably `internal/codexwake`, started from `internal/mcpserver`).
