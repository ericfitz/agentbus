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
- Socket path lookup: `$CODEX_HOME` (else `~/.codex`) `/app-server-control/app-server-control.sock` when that is a socket, else `socketPath` from `codex app-server daemon version`.
- Protocol structs are hand-written, with a schema snapshot of the messages used.
- Arguments use the `=` forms (`--thread=<id>`, `--message=<text>`) so a value can never be read as a flag.
- A peer's automatic reply gets no mechanism of its own: the per-agent loop guard and ordinary message semantics give the parity the other harnesses have.

## Consequences

- One daemon connection per Codex thread and one short-lived `codex` process per wake.
- Nothing on Windows, without the daemon, with a `codex` that has no `queue`, or for a thread the daemon has unloaded.
- Each headless wake renews the daemon's unload window (live check, 2026-12-13): after the TUI quits, a thread keeps taking wake turns while wakeable messages arrive less than a minute apart, and two agents answering each other can keep it running, since each wake turn's `receive` clears the loop guard. Human decision (2026-12-13): ship with this documented; a cap is #84. The cap landed in #84 (human decision, 2026-12-14: a proxy count, no new daemon calls, at most 3 wakes in a row until a non-wake turn); see the headless wake cap design. Agent rulings pending Eric's confirmation: the count is per `agentbus mcp` process, the signal is a marker file written by the Codex prompt hook, and an agent idling in an open TUI is capped too.
- A custom `CODEX_HOME` that the MCP server's environment does not carry leaves the bridge off. This is a documented limit, not a logged off reason.
- The daemon socket fallback (`codex app-server daemon version`) runs at most once per process and a failure is kept: a later register with the same name and session key does not retry it. The default-location socket is checked again when a new bridge starts (another name or session key); a register with the same name and session key decides nothing again.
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
