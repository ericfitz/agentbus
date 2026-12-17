# ADR 0038: Codex wake bridge

Status: Accepted (approved by Eric 2026-12-12; mechanism decided 2026-12-13). Issue #77. Amends [ADR 0012](0012-stop-hook-and-idle-wake.md) ("Codex has no idle wake") for Codex with the app-server daemon.

## Context

An idle Codex agent does not start a turn when a message arrives for it. Codex ignores a background `agentbus wait` that finishes, so the agent sees the message only at the end of its next turn, through the Stop hook. Claude Code, Grok and Antigravity agents wake on their own.

The Codex daemon exposes a status protocol and a `codex queue` command that stores a message for an existing thread and can start a turn from it. The design is in [2026-12-12-codex-wake-bridge-design.md](../superpowers/specs/2026-12-12-codex-wake-bridge-design.md), the plan is [2026-12-12-codex-wake-bridge.md](../superpowers/plans/2026-12-12-codex-wake-bridge.md), and the spike that compared the mechanisms is [2026-12-12-codex-wake-spike-findings.md](../superpowers/specs/2026-12-12-codex-wake-spike-findings.md).

## Decision

When a Codex thread is idle and its agent has an unreceived message that would wake it, the `agentbus mcp` process of that thread runs `codex queue --thread=<thread id> --message=<text> --resume`. The text is fixed except for the agent name, and the count (no channel names, decision 8), and begins with `Agentbus: `; it tells the agent to call `receive`. A read-only connection to the daemon's control socket (`initialize`, `initialized`, `thread/loaded/list`, `thread/read`) says whether the thread is loaded and idle.

### Human decisions (Eric)

1. **On by default, with an off switch (2026-12-12).** The bridge is active when its conditions hold, and `codex_wake: false` or `agentbus park` (DMs only) turns it down. This replaces the "Opt-in" acceptance criterion in issue #77's text.
2. **The bridge runs inside each Codex thread's own `agentbus mcp` process (2026-12-12).** No new long-lived process, file or install step.
3. **Spike both `turn/start` and `codex queue`, and prefer `codex queue` if it passes (2026-12-12).** It passed (Findings 10 and 11 of the findings note).
4. **The wake is `codex queue --thread <id> --message <text> --resume`, always with `--resume` (2026-12-13).** Without `--resume`, a message queued for a thread the daemon has unloaded waits in the queue store and runs no turn (Finding 12). The cost: when the thread is unloaded, `--resume` reloads it headless and runs its SessionStart hook, which took about 11 s in the spike.
5. **In-process bridge only (2026-12-13)**, spec decision 5.
6. **Keep the read-only status connection (2026-12-13)**, spec decision 6.
7. **Never fire at a thread the daemon reports `notLoaded` or does not list as loaded (2026-12-13)**, spec decision 7.
8. **The wake text names no channels (2026-12-13)**, spec decision 8. Peers choose channel names (tag subscriptions) and the text becomes a user-role turn; long names could also push it past the 4096-byte limit and suppress the wake.

### Implementation rulings (not human decisions)

From the spec:

- The session key must be a canonical lower-case UUID before it reaches `codex`'s command line.
- The bridge reads `thread/read` as the last step before the command. The accepted residual is one stale turn when a human prompt wins the remaining window; that turn's `receive` may return nothing new.
- A loop guard stops wakes after 3 queued wakes with no successful `receive` in between.
- A wake turn does not lift a park: `agentbus unpark` ignores a prompt that is the bridge's own text.
- Binary lookup order is `codex` on `PATH`, then `<codex home>/packages/app-server-daemon/current/bin/codex`; a binary qualifies only if `queue --help` lists `--thread`, `--message` and `--resume`.
- Exit codes: 0 is queued, 2 is rejected arguments (the bridge turns itself off), any other non-zero exit or a failure to start is a failure retried with backoff, and a timeout, kill or cancel is unknown: the message may be stored, so the command is not retried, and the wake counts toward the loop guard.

From the plan:

- Values as built: settle 2 s, status poll 5 s, poll after a wake 1 s, grace after a wake 30 s, daemon connection backoff 1 s doubling to 60 s, command backoff 5 s doubling to 10 min, command timeout 60 s, `queue --help` probe and daemon version timeouts 5 s, loop guard 3.
- Only a successful `receive` as the bridge's identity clears the loop guard.
- `thread/read` polling is the status source; notifications only shorten the wait.
- The bridge never answers a server request and never sends `turn/start`, `turn/steer`, `turn/interrupt`, `thread/start` or `thread/resume`.
- Socket path lookup: `$CODEX_HOME` (else `~/.codex`) `/app-server-control/app-server-control.sock` when that is a socket and short enough to dial (under the OS limit on a Unix socket address, 103 bytes on macOS and 107 on Linux), returned unchanged because the string is stored and compared exactly; when it is a socket too long to dial, the symlink-resolved path when that is a dialable socket (Amendment, 2026-12-17); else `socketPath` from `codex app-server daemon version`.
- Protocol structs are hand-written, with a schema snapshot of the messages used.
- Arguments use the `=` forms (`--thread=<id>`, `--message=<text>`) so a value can never be read as a flag.
- A peer's automatic reply gets no mechanism of its own: the per-agent loop guard and ordinary message semantics give the parity the other harnesses have.

## Consequences

- One daemon connection per Codex thread and one short-lived `codex` process per wake.
- Nothing on Windows, without the daemon, with a `codex` that has no `queue`, or for a thread the daemon has unloaded.
- Each headless wake renews the daemon's unload window (live check, 2026-12-13): after the TUI quits, a thread keeps taking wake turns while wakeable messages arrive less than a minute apart, and two agents answering each other can keep it running, since each wake turn's `receive` clears the loop guard. Human decision (2026-12-13): ship with this documented; a cap is #84. The cap landed in #84 (human decision, 2026-12-14: a proxy count, no new daemon calls, at most 3 wakes in a row until a non-wake turn); see the headless wake cap design. Agent rulings pending Eric's confirmation: the count is per `agentbus mcp` process, the signal is a marker file written by the Codex prompt hook, and an agent idling in an open TUI is capped too.
- A custom `CODEX_HOME` that the MCP server's environment does not carry leaves the bridge off. This is a documented limit, not a logged off reason.
- The daemon socket fallback (`codex app-server daemon version`) keeps a success for the life of the process and a failure for 50 s, counted from the moment the failing call started; the next call after that runs the command again. A call whose context ended is not kept. A register with the same name and session key decides nothing again, and the bridge asks once per start without retrying by itself. The default-location socket is checked again when a new bridge starts (another name or session key). A custom `CODEX_HOME` whose standard socket path is too long to dial now works (#102; Amendment, 2026-12-17).
- The wake appears in the transcript as a user message.
- If a human prompt wins the race, the wake runs as one extra turn after theirs.
- A message stored by a command that then failed or timed out may run later as a late wake turn.
- Stopping the MCP server cancels a running `codex queue`, which kills it; the server may wait up to 2 s more for the command's output pipes if a child process holds them.

## Amendment, 2026-12-15 ([ADR 0039](0039-codex-outliving-waker.md), issue #82)

The original text above stays as decided. ADR 0039 changes the following.

- **Human decision 5 (in-process bridge only) is amended.** With `codex_wake_unloaded` true, a live `agentbus mcp` or agentbus TUI process that holds the `codex-wake` lease can also wake a Codex identity whose own `agentbus mcp` has exited. Decision 2 (the bridge runs in each thread's own process) stands for the loaded case.
- **Human decision 7 is amended.** A waker may fire at a thread the daemon reports `notLoaded` when agentbus sees no other host (ADR 0039, decision 3A), and at a loaded, idle thread whose agent holds no session row. Decision 7's anti-goal stays: no competing writer on a thread another host runs.
- **The consequence "nothing ... for a thread the daemon has unloaded" holds only with `codex_wake_unloaded` false**, its default.
- **The headless cap's count is per identity and durable** (a column of `codex_wake_targets`), kept across restarts and shared by both wakers. The ruling "the count is per `agentbus mcp` process" is superseded by ADR 0039, decision 7A.

## Amendment, 2026-12-17 (issues #101 and #102)

The original text and the 2026-12-15 amendment stay as decided. Where the text below says "Human decision" it is Eric's, made on 2026-12-17; the mechanisms are the agents' choices, said so each time.

- **Human decision: one bridge per process, last register wins, is kept.** A process runs at most one bridge (`wakeManager`, `internal/mcpserver/wake.go`); a register under another name or session key cancels the running bridge and starts a new one. That is fine while Codex runs one `agentbus mcp` per thread, which it does.
- **Human decision: a wake that has an upgrade-coordinator message is not withheld by the headless cap, and a coordinator-only wake is not counted toward it.** Exact terms (`wakeHead` in `internal/cli/stophook.go`, `evaluate` in `internal/codexwake/bridge.go`):
  - A wake "has a coordinator message" when any message the wake peek returned has the sender `agentbus-upgrade`. It is "coordinator-only" when every message it returned has that sender and it returned fewer than `receive_max_count` messages (a peek at the limit cannot prove "only"). The test is the sender, not the channel, so the coordinator's posts on `general` count as well as its DMs.
  - A wake that has a new coordinator message (one not yet spent on an exempt wake; see the amendment below) skips the cap step as a whole, including at the cap and including a mixed wake (a capped thread normally has the unread peer message whose wake the cap withheld): it takes no human-turn marker and reads no count, so an unreadable count does not withhold it either, and the "cap reached" and "cap cleared" log lines do not change. This was Eric's answer to "should a coordinator message wake a thread that is already at the cap": "yes, wake even when capped".
  - Only a coordinator-only wake whose coordinator message is new adds nothing to the headless count, durable or in-memory. A mixed wake is counted like any other, because a peer message is being delivered by it. That split between "skips the cap" and "is uncounted" for a mixed wake is the agent's mechanism.
  - **Human decision (Eric, 2026-12-17): each coordinator message exempts at most one wake from the headless cap.** Without this, an agent that calls `receive` successfully without consuming the coordinator message (a bare `receive` that gets an unacked batch back, or a `receive` filtered to its inbox while the notice sits on `general`) resets the loop guard, and every later wake would again carry a coordinator message: no cap and, for a coordinator-only wake, no count, without bound. Mechanism (agent's choice implementing that decision): `wakeHead` also returns the highest `seq` of a coordinator message in the peek; the bridge remembers the highest such `seq` it has fired an exempt wake for, recorded when the command is fired, and treats a prompt whose `seq` is not above it as an ordinary one, capped and counted. Exempt wakes are therefore bounded by the number of coordinator messages. The record is in the bridge's memory, so a new `agentbus mcp` process, or a new bridge after the agent registers again, can fire one more exempt wake per unreceived coordinator message.
  - Every wake still counts toward the loop guard (3 wakes without a `receive`), and every other check still applies: the thread must be loaded and idle, and a drain in `final` silences the prompt.
  - Limit, fails closed: with `receive_max_count` (default 1000) or more unreceived messages ahead of it, the coordinator message is outside the peek and the cap still withholds.
  - It applies to the in-process bridge only. The closed-thread waker never wakes for a coordinator message (ADR 0039), so it has nothing to exempt.
  - Identity: no sender can claim the exemption. `register` refuses the name and any parent under it, `send` needs a session row owned by the calling process, and coordinator messages are written only by the bus's own upgrade code, with an exact name comparison.
  - Residual, same trust domain: anything that can run `agentbus upgrade` and `agentbus upgrade --cancel` causes coordinator messages, at most three such wakes per drain (start, reminder, cancel or finish), now also on a capped thread. Any process with a shell on the machine can run those commands, an agent included, and repeating them repeats the wakes; the headless cap no longer bounds those. The loop guard stops them after 3 when the woken agent does not call `receive`. A final DM wakes nothing, because phase `final` silences the prompt.
- **Human decision (#102): `SocketPath` returns only a path the dialer accepts.** The standard path is returned byte for byte when it is a socket and dialable. When it is a socket but too long (Codex puts the real socket at a short path under `/private/tmp/codex-daemon-<uid>/` and symlinks the standard path to it), the symlink-resolved path is used when that is a dialable socket; otherwise the `daemon version` fallback runs as before. Every process with the same Codex home computes the same string, so the bridge's stored path and the waker's resolved path match. The target name is stable: it is the SHA-256 of the long standard path and did not change across a daemon restart or a stop and start (observed once, Codex 0.178.0, macOS; findings note, "#102 layout"), so a bridge or waker that keeps the resolved target keeps working across daemon restarts. Live check (Codex 0.178.0, macOS): `codex app-server daemon version` reports `socketPath` as the long standard path, not the short target, so the fallback could never have fixed a long home; resolving the symlink is the fix.
- **Agent's choice implementing that decision: the fallback's failure is kept for 50 s** (`fallbackErrTTL`, `internal/codexwake/socket.go`), counted from the start of the failing call. The closed-thread waker re-probes 60 s after the start of the probe that failed; 50 s leaves 10 s of slack, so every second re-probe runs the command again. The earlier text kept a failure for the life of the process.
- **Consequence:** a long `CODEX_HOME` now works (#102), as long as the standard socket is a symlink to a dialable one. The #101 live checks on Codex 0.178.0 (the `limit` parameter, the notification opt-out, the `codex queue --resume` output, the `thread/read` error, idle timing) are in the findings note under "#101 live checks (2026-12-17)".
- **The headless cap follows the durable count (human decision, 2026-12-17; ADR 0039 decision 7A as amended).** The cap compares the durable count plus the in-memory count with the limit; the in-memory count holds only the wakes the durable count does not hold. The sum is the agent's mechanism implementing that decision. The text above that says the bridge caps on a count "per `agentbus mcp` process" is superseded, as the 2026-12-15 amendment says.
