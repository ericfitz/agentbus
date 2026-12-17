# Codex wake bridge: spike findings (#77, Task 1)

Run 2026-12-13 against one throwaway TUI thread. The daemon (`appServerVersion`) was 0.177.4 and the CLI 0.177.3, so the recording and schema are named for the daemon: `internal/codexwake/testdata/spike-0.177.4.jsonl` (cited as `spike:N`, where N is the line) and `testdata/schema/0.177.4/`. The read-only recordings `abw-1b`, `abw-park` and `abw-q1` to `abw-q6` were made with the same recorder, redacted, and are not in the repository. This note quotes them by file and by `ms` (milliseconds since the recorder connected). Turn triggers and turn timings come from the thread's own rollout file, which is not in the repository either.

**Outcome: QUEUE.** `codex queue` passes both with and without `--resume` (Findings 10 and 11). Per the plan, Task 1 stops here. Tasks 2 to 8 do not start; the spec is amended and they are re-planned.

## Findings

**Finding 1: WebSocket upgrade.** A plain HTTP upgrade to `ws://localhost/` over the daemon's Unix socket succeeds with status 101: no path, subprotocol or auth header is needed. The response also carries `X-Codex-Websocket-Max-Unfragmented-Message-Bytes: 16777216` (spike:1). The default `-url` worked on the first try.

**Finding 2: initialize.** `initialize` with only `clientInfo` `{"name":"agentbus-spike","version":"0"}` is accepted (spike:2-3). No frame in either direction carries a `jsonrpc` field. Before the client sends `initialized`, the daemon has already pushed `remoteControl/status/changed` (spike:4); `account/updated` follows (spike:10). Clients must tolerate notifications that arrive before `initialized`.

**Finding 3: the TUI thread is loaded.** The thread appears in `thread/loaded/list` (spike:7), and `thread/read` returns it as `idle` with `originator: "codex-tui"` and `canAcceptDirectInput: true` (spike:9).

**Finding 4: notifications to a second client.**
- Without `thread/resume`, the second client gets `thread/status/changed` for the target thread and never `turn/started` or `turn/completed`. That holds for turns Eric typed (`abw-q3`: idle at ms 45120 after the sleep turn, active at ms 102062 for the second one) and for the turn the spike started (spike:15 active, spike:18 idle).
- `abw-1b` connected mid-turn and records only the closing `idle` (ms 18259).
- The daemon does send other threads' events to every client. Across all nine recordings, the frames naming another thread are 63 `thread/goal/updated`, and nothing else. Task 3's `optOutNotificationMethods` should list every recorded notification except the three named in the plan: `thread/goal/updated`, `account/updated`, `remoteControl/status/changed` and `thread/closed`.

**Finding 5: `turn/start` runs in the TUI.** After `turn/start` from the second client on the idle thread (spike:13), Eric reported that the TUI showed the message and answered "ok".

**Finding 6: `turnTrigger: "agentbus"` is accepted.** The result is `inProgress` (spike:14), and the rollout records the turn with `turn_trigger: "agentbus"`.

**Finding 7: `thread/read` tracks the turn.**
- The `turn/start` result came back 6 ms after the request (spike:13-14), and `thread/status/changed` to `active` 1 ms after that (spike:15).
- The first poll after `turn/start` (1 s later) reads `active` (spike:16-17).
- `idle` arrives as a notification 1.87 s after `turn/start` (spike:18), and the next read agrees (spike:20). Once the turn is done, `readState.firstUnread` names it (spike:20).

**Finding 8: no server-to-client requests.** No received frame in any of the nine recordings has both `id` and `method`.

**Finding 9: park.** The throwaway thread's agentbus identity was parked before a fired turn (`abw-park`: active ms 2010, idle ms 3615). Afterward its park file was gone, because the woken turn's hook calls unparked it. A wake therefore clears park as a side effect.

**Finding 10: `codex queue` on the idle TUI thread.** Both variants started a turn, and Eric saw the TUI show the message and answer "ok" each time. The rollout records the turns with `turn_trigger: "queue"`.
- Without `--resume` (spike 1, `abw-q1`): active at ms 1823, idle at ms 3298.
- With `--resume` (spike 2, `abw-q2`): active at ms 92, idle at ms 2531.
- The offsets are measured from the recorder's connect, not from the command, so the delay from command to turn was not measured; it was under 2 s in both runs. The commands' exit codes and output were not recorded.

**Finding 11: `codex queue` on a busy thread.** Eric started a 45-second `sleep` turn and then queued a message during it. In both variants the queued message ran as its own turn right after the running one finished. It was neither steered into that turn nor lost (Eric, with a screenshot).
- Without `--resume` (spike 3, `abw-q3`): the next `active` came 8 ms after the sleep turn's `idle` (ms 45120 to 45128).
- With `--resume` (spike 4, `abw-q4`): 9 ms (ms 44578 to 44587).
- The rollout agrees: each queued turn started 7 ms after the previous turn's `task_complete`. Exit codes and output were not recorded.

**Finding 12: `codex queue` with the TUI closed.** Every command exited 0. Spikes 5 and 6 each ran as their own `queue` turn with no TUI open; spike 7, without `--resume` on an unloaded thread, ran no turn.
- **Without `--resume` (spike 5):** the turn ran at once, because the daemon still had the thread loaded after `/exit`. The `abw-q5` recorder connected 0.9 s after that turn completed (first frame emitted at 05:51:33.98Z; the rollout has the turn completing at 05:51:33.11Z), so it saw no status change. The daemon then unloaded the idle thread about 60 s later (`abw-q5`: `notLoaded` and `thread/closed`).
- **With `--resume` (spike 6):** the daemon reloaded the thread and ran the turn headless (`abw-q6`: idle at the end). It took 11 s against about 2 s for the others, because the reload ran SessionStart: the turn received the agentbus register instruction and re-registered before answering.
- **On reopen:** Eric reopened the thread with `codex resume` (TUI 0.177.3). It showed spikes 5 and 6 as two turns, each answered "ok". Nothing ran only on reopen; the rollout ends at spike 6's completion.
- **Without `--resume` on a `notLoaded` thread (spike 7, 2026-12-13, daemon 0.177.4):** a recorder first confirmed the thread was `notLoaded` and absent from `thread/loaded/list`. Then `codex queue` exited 0 and printed `Queued message <id> for thread <id>.`, but no turn ran: in 90 s the recorder (connected 3 s before the command) saw no frame for the thread, and the rollout gained no lines. The message stays pending in `~/.codex/queue_1.sqlite` (`queued_items`). Whether it runs when the thread is next loaded was not observed.

## Decision

**QUEUE.** Both variants meet all three criteria: they start a turn on the idle thread, the TUI shows and runs it (Finding 10), and on a busy thread the message runs as its own turn afterward (Finding 11).
- With `--resume`, the turn also runs once the daemon has unloaded the thread, at the cost of a SessionStart.
- Without `--resume`, the message waits in the queue store while the thread is unloaded and no turn runs (Finding 12, spike 7). A wake must reach an agent whose thread the daemon has unloaded, so the bridge uses `codex queue --resume`.

`turn/start` would also have passed (Findings 1, 2, 3, 5 and 7 hold; Finding 8 found nothing blocking), but QUEUE is preferred and wins.

## Live check (2026-12-13)

Dev build 1.24.0-47-g2f3293c on macOS, Codex CLI 0.177.3, app-server daemon
0.177.4, one spike thread. The steps are those in docs/install.md, "Codex idle
wake". Times are UTC, from the agentbus log's `codex wake` lines, the thread's
rollout and the bus's receipt cursors.

The four things the spec listed as not observed:

- **How long `codex queue --resume` runs, and what it prints.** Six wakes, all
  exit 0 with `Queued message ` on stdout (`confirmed=true`), in 62 to 202 ms;
  the first was the slowest. The wake prompt appeared in the rollout about
  125 to 150 ms after the command returned, and each turn ended 5 to 6.5 s later.
- **The failed-resume warning.** Not printed: no wake wrote to stderr.
- **A stored item when its thread is next loaded.** Not observed. Once the
  thread unloaded, the bridge had exited with it (below), so nothing was queued
  to store.
- **UserPromptSubmit for a queued turn.** Not distinguished: Codex's rollout
  does not record hooks. Either way the park survived (step 3), which is what
  the skip in UnparkHook is for.

The steps:

1. Idle wake: a DM to the idle TUI started one turn, 2.0 s after the send (the
   settle plus the command), with the decision 8 text and no channel names.
   The agent received; no second turn.
2. A DM during a 30 s shell command: no extra turn. The agent's own receive at
   the end of its task took the DM, so the Stop hook had nothing to deliver.
3. Parked: two channel messages started nothing; a DM started one turn, and the
   park file was still there afterwards.
4. TUI closed:
   - A DM within seconds of quitting ran a headless turn (73 ms), which
     `codex resume` showed afterwards.
   - The bridge's `agentbus mcp` exits when the daemon unloads the thread:
     about 60 s after the last turn ended (79 s once, counted from a turn that
     ended before the quit). A DM after that ran nothing and waited, unread,
     for the next session (decision 5).
   - Each headless wake renews that 60 s. Three DMs, each 40 to 45 s after the
     previous wake turn ended, each ran a turn (62 to 68 ms); the bridge exited
     60 s after the last one. A quit thread keeps taking wake turns for as long
     as wakeable messages keep arriving less than a minute apart.
   - `codex resume` alone starts no bridge: the agent has to take a turn and
     register before the bridge runs.
5. `codex_wake: false` (machine config): register logged `codex wake off`,
   reason `codex_wake is false`, and an idle DM started nothing.

Other agents on the machine logged `codex wake off`, reason `client is not
Codex`: Claude Code, Antigravity, and a Python MCP shim that sends clientInfo
name `codex`.

## Headless wake cap (#84)

Not live-checked yet. The steps to run are in docs/install.md, "Codex idle
wake", under "Checking the cap by hand"; record the results here once run.

## #82 live checks (2026-12-15)

Run by the agent through tmux, not by Eric (his choice, 2026-12-15), on a throwaway thread
(`01a2782d-...`) in a scratch directory. Codex CLI and daemon 0.177.4, agentbus 1.26.0. The
recorder is `internal/codexwake/spike`. Times are UTC.

**Check 1, a second host (decision 3).**
- With a `codex --no-daemon` TUI open and idle on the thread, the daemon did not list it
  (`thread/loaded/list` empty). So `notLoaded` does not prove a thread is unhosted (confirmed).
- `codex queue --thread=<id> --message="reply ok2" --resume` exited **0**, printed `Queued
  message ...` and `Warning: message was queued, but could not resume thread <id>: thread/resume
  failed: thread <id> already has an active writer (code -32600)`. The daemon refuses to become a
  second host. The queued message then ran once, as its own turn, **in the open TUI** (it reads the
  queue store). Nothing ran in the daemon.
- After a typed `reply ok3` and a quit, the rollout had three turns (ok, ok2, ok3): none lost,
  duplicated or interleaved.
- With `codex exec resume <id> "run sleep 30, then reply ok4"` running, the same `queue --resume`
  got the same refusal (exit 0). When the exec turn finished, the exec host **started the queued
  turn (`turn_trigger: queue`) and aborted it on exit** (`turn_aborted`): the item left the queue
  store and never ran, so that wake was lost.
- Step 7: the live session row's `harness_pid` was the `--no-daemon` TUI's pid (87570) for that
  host, and the daemon's pid (44152) for a daemon-attached TUI and for a headless reload. No
  `hook_handoffs` row remained once the agent had registered. Option 3A's host check holds.

**Check 2, a stored item at the next load.** After the aborted turn, the thread's next host shows
"Conversation interrupted", and **queued items stop running**: two `queue --resume` calls loaded
the thread into the daemon (`idle`), exited 0 and printed no warning, but neither item ran in
about 1 minute (`queued_items` kept both). A typed prompt in a `codex resume` TUI then ran, and the
two stored items followed it as two turns, in order. With no interrupted turn, `queue --resume` on
an unloaded thread reloaded it and ran the turn headless in 9 s (05:37:48 to 05:37:57), and the
agent re-registered with the daemon's pid.

**Check 3, a headless turn that needs approval.** This machine's config has `approval_policy =
'on-request'`, `sandbox_mode = 'workspace-write'` and `approvals_reviewer = 'auto_review'`. A
queued, headless request to `touch "$HOME/<probe>"` (outside the workspace) was escalated, **approved
by Codex's guardian reviewer** (a `guardian_review` subagent thread, 3 s), and ran: the file was
created with no human present. The turn completed in 19 s. A thread without `auto_review` was not
tried.

**Check 4, a non-Codex host.** From a Claude Code session's shell: `codex` is
`/opt/homebrew/bin/codex`, `CODEX_HOME` is unset, and `codex app-server daemon version` reports
`socketPath` `~/.codex/app-server-control/app-server-control.sock`, the same path a Codex-started
`agentbus mcp` resolves. The agentbus TUI's shell was not checked separately (same login
environment).

**What this changes for #82.**
- Firing at a hosted `notLoaded` thread is refused by the daemon and the item runs at the real
  host: one extra turn, as #77 accepts. 3A's host check stays (Eric's decision) but is not the only
  protection.
- `codex queue` exits 0 for a refused resume and for a load whose queue is paused, so exit codes
  cannot show that a wake did not run. Only `wakes_unanswered` (rule 7) bounds those: three
  silent wakes, then none until a `receive`.
- A wake can be lost when an `exec` host exits, and wakes pile up in the queue store behind an
  interrupted turn, then all run after the next human prompt.
- Security: with `auto_review`, an unattended wake can run commands outside the sandbox.

## #94 live check of the built waker (2026-12-16)

Run by the agent through tmux, on a throwaway thread (`01a27f5f-...`, identity `wake94-scratch`)
in a scratch directory. Build 1.26.0-30-g3854c48 installed as a shadow in `~/.local/bin` (ahead
of Homebrew on the shell's and the Codex daemon's PATH), real home and database (migrated to
schema 18). Codex CLI and daemon 0.178.0. The lease holder was the agentbus TUI of the same
build. Times are UTC.

- **Step 1-2.** With `codex_wake_unloaded: true`, a typed prompt registered the agent and the
  bridge wrote one `codex_wake_targets` row (thread id, daemon socket, daemon pid). After the quit,
  `codex-wake` was held by the TUI. No other identity got a row.
- **Step 3.** A `general` message started nothing. A direct message: `codex unloaded wake
  queued` 5 s later (exit 0, 87 ms, `confirmed`, `loaded: false`); the daemon reloaded the thread
  as a `queue` turn, SessionStart ran, a new-build `agentbus mcp` started under the daemon
  (`harness_pid` 40501), the agent registered with the thread id as its session key, called
  `receive` and replied. `wakes_unanswered` stayed 0.
- **Step 4.** Wakes 2 and 3 ran the same way, each after the thread had unloaded (session row
  lapsed, about 85 s after the turn). Right after wake 3 the waker logged `stopped; waiting for a
  person to prompt the thread`; a fourth direct message started nothing (`headless_wakes` 3).
  **Failed:** after a prompt typed in `codex resume` and a quit, a direct message started no
  wake. The UserPromptSubmit hook wrote no human-turn marker: its session row had lapsed, and the
  hook's harness is the daemon, which another keyed Codex agent also holds, so
  `hookSessionIdentity` resolved no name (#98). Reproduced a second time.
- **Step 5.** Key back to false and the TUI restarted: no `codex-wake` holder, no waker log
  lines, and a direct message started nothing (the headless count was still 3, so the key's
  effect is shown by the missing lease and log lines, not by the missing wake).
- An `agentbus mcp` started while the key was true keeps waking with it until it exits: the
  throwaway thread's own `agentbus mcp` took the lease when the TUI quit, after the key was
  already false in the file.
- **Step 4 re-run with the #98 fix (2026-12-17, build 1.26.0-33-ga3544dd, same setup).**
  agentmesh-codex was still live and keyed on the same daemon. A temporary shim logged the
  UserPromptSubmit hook: it runs under the daemon (parent pid 40501) with `session_id` equal to
  the thread id. A prompt typed in `codex resume` wrote the marker for `wake94-scratch`; the
  waker took it within seconds (`headless_wakes` 3 to 0, `human_seen_at` set). After the quit
  and the unload, one direct message: one wake (`queued` 00:47:34), the agent replied, and
  `headless_wakes` was 1. Step 4 passes.
- Driving Codex through tmux: send the Enter about a second after the text. An Enter sent at
  once is taken as a newline in the composer, and the prompt is never submitted.

## #101 live checks (2026-12-17)

Codex CLI 0.178.0, app-server daemon 0.178.0, macOS arm64. Runs 1 and 2 used a throwaway
`CODEX_HOME` that was never signed in (the daemon started normally). Runs 3 and 4 used a signed-in
home with a scratch working directory and one test thread, four short turns.
Recordings: `internal/codexwake/testdata/spike-0.178.0-probe.jsonl`,
`internal/codexwake/testdata/spike-0.178.0-queue-status.jsonl` (only the test thread's status
lines) and `internal/codexwake/fakecodex/testdata/queue-resume-0.178.0.txt`. Raw recordings from the
signed-in home are not kept in the repository.

| Item | Observed | Box |
| --- | --- | --- |
| 1. `limit` | `thread/loaded/list` with `{"limit":100}` was accepted: `{"data":[],"nextCursor":null}`, the same as with `{}`. | ticked |
| 2. Opt-out | `initialize` with `optOutNotificationMethods` succeeded with the same reply as without it. Without the list `remoteControl/status/changed` arrived right after `initialize`; with it, it did not. A loaded-thread recording made with the list had no `account/updated` or `remoteControl/status/changed`; the unloaded one, made without it, had one of each. `thread/goal/updated` and `thread/closed` were not emitted in either run, so those two are unobserved. | ticked |
| 3. `--resume` output | All three commands (loaded twice, unloaded once) printed exactly one stdout line, `Queued message <message-id> for thread <thread-id>.`, exit 0, nothing on stderr. No warning line appeared. | ticked |
| 4. `thread/read` error | For a thread id the daemon does not know: code -32600, message `thread not loaded: <thread-id>`. The fake used -32603 `no rollout found for thread id` (the wording `codex queue` prints); it now uses the recorded code and message. | ticked |
| 5. Idle flicker | Command 2 was queued while turn 1 ran, so this is a measurement. Status lines for the thread: active at 4978 ms, idle at 33072, active at 33083, idle at 34921. The gap between turn 1's idle and turn 2's active is 11 ms, far under the default `Settle` (2 s). `TestIdleBlipAfterActiveNeverFires` already drives such a blip. | ticked |
| 6. Command duration | `real` 0.05 s and 0.04 s (loaded), 0.08 s (unloaded). `codex queue --resume` does not stay attached: command 1 returned in 0.05 s while its turn ran about 28 s. | ticked |
| 7. Turn during the command | The turn's `active` is emitted at about the moment the command returns (10 ms apart for turn 1); its `idle` always falls after the command has returned. For the unloaded thread, the load's idle and the turn's active came 17 ms apart, about 5 s into the recording, after the command had returned. No turn went active and back to idle inside a command. | ticked |
| #102 layout | With a `CODEX_HOME` whose standard socket path exceeds the limit, `<home>/app-server-control/app-server-control.sock` is a symlink to a 94-byte path under `/private/tmp/codex-daemon-<uid>/`, named by 64 hex characters. `codex app-server daemon version` reports `socketPath` as the long standard path, not the short target, so the `daemon version` fallback cannot help a long home; resolving the symlink is the fix that works. The 64-hex name is the SHA-256 of the long standard socket path (`<home>/app-server-control/app-server-control.sock`, checked with `shasum -a 256`), and `readlink` gave the same target before and after `codex app-server daemon restart` and after `stop` then `start` (macOS, Codex 0.178.0, 2026-12-17, one throwaway long `CODEX_HOME`), so a bridge or waker that keeps the resolved target keeps working across daemon restarts. | n/a |

Notes:

- Item 6 implies `queueTimeout` (60 s) bounds only the command's own run, never a turn. Whether to
  change it, or the outcome mapping, is a design decision and was not made here.
- Item 7 measured the turn's `active` about 10 ms before the command returned, and its `idle`
  after the return. No test drives that exact ordering against the bridge's settle and poll
  timing; it is not tested. No timing change was made.
- Side effects: the signed-in home's own hooks registered the test thread on the agent bus under a
  name taken from its working directory, and its Stop hook blocked once, so turn 1 holds a second
  short response. No message was sent to it, so no bridge wake added turns. No approval prompt
  appeared for `sleep 20`.
- All items ran; no box stays open.
