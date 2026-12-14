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
